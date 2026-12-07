//go:build unix

package gitx

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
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
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// groupWatch shares one signal watcher across concurrent gitx.Runner calls
// (such as parallel submodule materialization). Because git runs in its own
// process group, SIGINT/SIGTERM/SIGHUP sent to git-slot no longer reach git
// automatically; watchGroup kills every active git process group and re-raises
// the signal with its default action, leaving ignored signals untouched.
var groupWatch struct {
	mu       sync.Mutex
	active   map[int]struct{}
	sigs     chan os.Signal
	done     chan struct{}
	finished chan struct{}
}

func watchGroup(pid int) func() {
	if pid <= 0 {
		return func() {}
	}
	groupWatch.mu.Lock()
	if groupWatch.sigs == nil {
		var watch []os.Signal
		for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
			if !signal.Ignored(s) {
				watch = append(watch, s)
			}
		}
		if len(watch) == 0 {
			groupWatch.mu.Unlock()
			return func() {}
		}
		sigs := make(chan os.Signal, 1)
		done := make(chan struct{})
		finished := make(chan struct{})
		signal.Notify(sigs, watch...)
		groupWatch.sigs = sigs
		groupWatch.done = done
		groupWatch.finished = finished
		go runGroupWatcher(sigs, done, finished)
	}
	if groupWatch.active == nil {
		groupWatch.active = make(map[int]struct{})
	}
	groupWatch.active[pid] = struct{}{}
	mySigs, myFinished := groupWatch.sigs, groupWatch.finished
	groupWatch.mu.Unlock()

	return func() {
		groupWatch.mu.Lock()
		delete(groupWatch.active, pid)
		var waitCh chan struct{}
		switch {
		case len(groupWatch.active) == 0 && groupWatch.sigs == mySigs:
			sigs, done := groupWatch.sigs, groupWatch.done
			waitCh = myFinished
			groupWatch.sigs, groupWatch.done, groupWatch.finished = nil, nil, nil
			signal.Stop(sigs)
			close(done)
		case groupWatch.sigs != mySigs:
			// This watcher already tore down or is forwarding a signal to
			// os.Getpid(); wait for it to finish so the caller cannot race
			// ahead and exit before the signal is re-raised.
			waitCh = myFinished
		}
		groupWatch.mu.Unlock()
		if waitCh != nil {
			<-waitCh
		}
	}
}

func runGroupWatcher(sigs chan os.Signal, done, finished chan struct{}) {
	defer close(finished)
	forward := func(sig os.Signal) {
		groupWatch.mu.Lock()
		for p := range groupWatch.active {
			_ = syscall.Kill(-p, syscall.SIGKILL)
		}
		if groupWatch.sigs == sigs {
			groupWatch.sigs, groupWatch.done, groupWatch.finished = nil, nil, nil
		}
		signal.Stop(sigs)
		groupWatch.mu.Unlock()
		_ = syscall.Kill(os.Getpid(), sig.(syscall.Signal))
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
