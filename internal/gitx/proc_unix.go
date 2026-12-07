//go:build unix

package gitx

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// configureProcessGroup puts git in its own process group so context
// cancellation kills git and every transport descendant together instead of
// leaving children holding inherited stdout/stderr pipes open.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return os.ErrProcessDone
		}
		err := killProcessGroup(cmd.Process.Pid)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

func killProcessGroup(pid int) error {
	if pid <= 0 {
		return syscall.ESRCH
	}
	return syscall.Kill(-pid, syscall.SIGKILL)
}

// signalForwarder shares one signal watcher across concurrent gitx.Runner
// calls (such as parallel submodule materialization). Because git runs in its
// own process group, foreground and process signals sent to git-slot no longer
// reach git automatically; each forwarder kills every active git process group
// and re-raises the signal with its default (or Go runtime) action, leaving
// ignored signals untouched.
type signalForwarder struct {
	signals  []os.Signal
	mu       sync.Mutex
	active   map[int]struct{}
	sigs     chan os.Signal
	done     chan struct{}
	finished chan struct{}
}

var (
	interruptForwarder = &signalForwarder{signals: []os.Signal{syscall.SIGINT, syscall.SIGTERM}}
	fatalForwarder     = &signalForwarder{signals: []os.Signal{syscall.SIGHUP, syscall.SIGQUIT}}
)

func (f *signalForwarder) watch(pid int) func() {
	if pid <= 0 {
		return func() {}
	}
	f.mu.Lock()
	if f.sigs == nil {
		var watch []os.Signal
		for _, s := range f.signals {
			if !signal.Ignored(s) {
				watch = append(watch, s)
			}
		}
		if len(watch) == 0 {
			f.mu.Unlock()
			return func() {}
		}
		sigs := make(chan os.Signal, 1)
		done := make(chan struct{})
		finished := make(chan struct{})
		signal.Notify(sigs, watch...)
		f.sigs = sigs
		f.done = done
		f.finished = finished
		go f.run(sigs, done, finished)
	}
	if f.active == nil {
		f.active = make(map[int]struct{})
	}
	f.active[pid] = struct{}{}
	mySigs, myFinished := f.sigs, f.finished
	f.mu.Unlock()

	return func() {
		f.mu.Lock()
		delete(f.active, pid)
		var waitCh chan struct{}
		switch {
		case len(f.active) == 0 && f.sigs == mySigs:
			sigs, done := f.sigs, f.done
			waitCh = myFinished
			f.sigs, f.done, f.finished = nil, nil, nil
			signal.Stop(sigs)
			close(done)
		case f.sigs != mySigs:
			// This watcher already tore down or is forwarding a signal to
			// os.Getpid(); wait for it to finish so the caller cannot race
			// ahead and exit before the signal is re-raised.
			waitCh = myFinished
		}
		f.mu.Unlock()
		if waitCh != nil {
			<-waitCh
		}
	}
}

func (f *signalForwarder) run(sigs chan os.Signal, done, finished chan struct{}) {
	defer close(finished)
	forward := func(sig os.Signal) {
		f.mu.Lock()
		for p := range f.active {
			_ = killProcessGroup(p)
		}
		if f.sigs == sigs {
			f.sigs, f.done, f.finished = nil, nil, nil
		}
		signal.Stop(sigs)
		f.mu.Unlock()
		_ = syscall.Kill(os.Getpid(), sig.(syscall.Signal))
		if sig == syscall.SIGQUIT {
			// Go's runtime SIGQUIT handler prints goroutine stacks on a signal
			// thread before calling exit(2); pause briefly so stop() does not
			// race ahead to os.Exit(1) while the traceback is still printing.
			time.Sleep(250 * time.Millisecond)
		}
	}
	select {
	case sig := <-sigs:
		forward(sig)
	case <-done:
		// Re-raise any signal queued before signal.Stop(sigs) so it is never dropped.
		select {
		case sig := <-sigs:
			forward(sig)
		default:
		}
	}
}

// watchGroup arms signal forwarding and context-cancellation group kill across
// the entire cmd.Wait lifecycle, including post-exit stdout/stderr pipe
// draining after os/exec's internal watchCtx has returned.
func watchGroup(ctx context.Context, pid int) func(cmdErr error) (killedByCtx bool) {
	if pid <= 0 {
		return func(error) bool { return false }
	}
	stopFatal := fatalForwarder.watch(pid)
	stopInterrupt := func() {}
	if !withoutInterruptSignals(ctx) {
		stopInterrupt = interruptForwarder.watch(pid)
	}

	var ctxDone chan struct{}
	var ctxFinished chan struct{}
	var killedByCtx bool
	if ctx != nil && ctx.Done() != nil {
		ctxDone = make(chan struct{})
		ctxFinished = make(chan struct{})
		go func() {
			defer close(ctxFinished)
			select {
			case <-ctx.Done():
				if err := killProcessGroup(pid); err == nil {
					killedByCtx = true
				}
			case <-ctxDone:
			}
		}()
	}

	return func(cmdErr error) bool {
		if ctxDone != nil {
			close(ctxDone)
			<-ctxFinished
		}
		if errors.Is(cmdErr, exec.ErrWaitDelay) {
			// Reap any same-group descendant that held inherited stdio pipes
			// open past WaitDelay. Ordinary completed git failures with drained
			// pipes are left alone.
			_ = killProcessGroup(pid)
		}
		stopInterrupt()
		stopFatal()
		return killedByCtx
	}
}
