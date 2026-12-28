package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/loaful/git-slot/internal/config"
	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/sanitize"
)

// Runner runs the hooks one command verified. Its zero value runs nothing.
type Runner struct {
	hooks    []config.Hook
	stateDir string
	command  string
	now      func() time.Time
	// log is the command's hook log, created by the first hook that runs.
	log     *os.File
	logPath string
}

// Verify returns the Runner for cfg's hooks of phases, or hook_unapproved
// naming every project hook among them that has no approval. It only reads
// (the approvals file is not created), so a command calls it before its
// first write. command names the log file (the verb id).
func Verify(stateDir, repo string, cfg config.Config, command string, now func() time.Time, phases ...config.Phase) (*Runner, error) {
	r := &Runner{stateDir: stateDir, command: command, now: now}
	for _, p := range phases {
		r.hooks = append(r.hooks, cfg.HooksFor(p)...)
	}
	f, err := loadApprovals(stateDir)
	if err != nil {
		return nil, err
	}
	var missing []map[string]any
	var digests []string
	for _, h := range r.hooks {
		if h.Origin != config.Project {
			continue
		}
		if d := Digest(repo, h); !f.has(d) {
			missing = append(missing, map[string]any{"phase": h.Phase, "name": h.Name, "command": h.Command, "digest": d})
			digests = append(digests, d)
		}
	}
	if len(missing) > 0 {
		next := make([]string, 0, len(digests))
		for _, d := range digests {
			next = append(next, sanitize.Command("git-slot", "hook", "approve", "--confirm", d))
		}
		return nil, envelope.New(envelope.CodeHookUnapproved, "%d project hook(s) this command can run are not approved; read each command, then approve its digest", len(missing)).
			WithHint("`git-slot hook ls` shows every hook with its command; --no-hooks runs the command without any hook").
			WithNextAction(strings.Join(next, " && ")).
			WithDetails(map[string]any{"unapproved": missing, "approvals_file": ApprovalsFile(stateDir)})
	}
	return r, nil
}

// Has reports whether phase has a hook to run.
func (r *Runner) Has(phase config.Phase) bool {
	if r == nil {
		return false
	}
	for _, h := range r.hooks {
		if h.Phase == phase {
			return true
		}
	}
	return false
}

// LogPath is the log the hooks wrote to, "" until one ran.
func (r *Runner) LogPath() string {
	if r == nil {
		return ""
	}
	return r.logPath
}

// Close closes the log.
func (r *Runner) Close() {
	if r != nil && r.log != nil {
		_ = r.log.Close()
	}
}

// Event is what one phase's hooks are told: the scalar variables and the
// JSON value on stdin (the plan for pre-*, the result for post-*).
type Event struct {
	Phase config.Phase
	// SlotID is slot-NN; Path its directory (it may not exist yet, or any
	// more); Main is slot 0.
	SlotID, Path, Main string
	// Branch is the branch the command is about; "" for none.
	Branch                     string
	Initialized, Uninitialized []string
	Data                       any
}

// Event returns the event name of a phase: create, assign, park, remove.
func eventOf(p config.Phase) string {
	_, ev, _ := strings.Cut(string(p), "-")
	return ev
}

func isPre(p config.Phase) bool { return strings.HasPrefix(string(p), "pre-") }

// waitDelay bounds how long Run waits for a hook's output after it exited
// or was killed.
const waitDelay = 2 * time.Second

// signalGrace bounds how long a re-raised signal may take to end git-slot.
// It passes in full only when something else in git-slot handles the signal.
const signalGrace = time.Second

// Run runs ev.Phase's hooks in order (user, then project), each to
// completion, and stops at the first that fails. A failure is
// hook_rejected for a pre-* phase and hook_failed (exit 7) for a post-*
// one; ctx ending kills the hook's whole process group and counts as a
// failure of that hook.
func (r *Runner) Run(ctx context.Context, ev Event) error {
	if !r.Has(ev.Phase) {
		return nil
	}
	stdin, err := json.Marshal(ev.Data)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "encode the %s hook input: %v", ev.Phase, err)
	}
	if err := r.openLog(); err != nil {
		return err
	}
	for _, h := range r.hooks {
		if h.Phase != ev.Phase {
			continue
		}
		if err := r.runOne(ctx, h, ev, stdin); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) openLog() error {
	if r.log != nil {
		return nil
	}
	dir := filepath.Join(r.stateDir, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "create the hook log dir %s: %v", dir, err)
	}
	f, err := os.CreateTemp(dir, fmt.Sprintf("%s-%s-*.log", r.command, r.now().UTC().Format("20060102T150405Z")))
	if err != nil {
		return envelope.New(envelope.CodeInternal, "create a hook log in %s: %v", dir, err)
	}
	r.log, r.logPath = f, f.Name()
	return nil
}

// runOne runs one hook as `/bin/sh -c <command>`: the command text exactly
// as configured, never interpolated. The hook starts a new session (so it
// has no controlling terminal and cannot stop on SIGTTIN), reads ev's JSON
// on a pipe, and writes stdout and stderr to the log.
func (r *Runner) runOne(ctx context.Context, h config.Hook, ev Event, stdin []byte) error {
	fmt.Fprintf(r.log, "=== %s %s %s (%s) in %s\n$ %s\n", r.now().UTC().Format(time.RFC3339), h.Phase, h.Name, h.Origin, ev.SlotID, h.Command)
	pr, pw, err := os.Pipe()
	if err != nil {
		return envelope.New(envelope.CodeInternal, "hook stdin pipe: %v", err)
	}
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", h.Command)
	cmd.Dir = workDir(ev)
	cmd.Env = environ(ev)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = pr, r.log, r.log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay
	// Caught from before the start: a signal that ended git-slot between the
	// start and the catch would leave the hook running.
	sigs := catchSignals()
	err = cmd.Start()
	_ = pr.Close()
	if err != nil {
		releaseSignals(sigs)
	}
	if err != nil && ctx.Err() == nil {
		_ = pw.Close()
		return envelope.New(envelope.CodeInternal, "start %s hook %s: %v", h.Phase, h.Name, err)
	}
	if err == nil {
		// A hook need not read its input: a write to a pipe nobody reads
		// fails (EPIPE), and closing pw after Wait unblocks a write that a
		// backgrounded child holding the pipe never drains.
		go func() {
			_, _ = pw.Write(stdin)
			_ = pw.Close()
		}()
		stop := killOnSignal(sigs, cmd.Process.Pid)
		err = cmd.Wait()
		stop()
	}
	_ = pw.Close()
	status := "exit 0"
	details := map[string]any{"phase": h.Phase, "name": h.Name, "source": h.Origin, "log_path": r.logPath}
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		status = "killed: " + ctx.Err().Error()
		details["timed_out"] = true
	case errors.As(err, &exit):
		status = exit.String()
		details["exit_code"] = exit.ExitCode()
	case err != nil:
		status = err.Error()
	}
	fmt.Fprintf(r.log, "=== %s %s: %s\n", h.Phase, h.Name, status)
	if ctx.Err() == nil && err == nil {
		return nil
	}
	details["status"] = status
	code := envelope.CodeHookFailed
	if isPre(h.Phase) {
		code = envelope.CodeHookRejected
	}
	return envelope.New(code, "%s hook %s (%s) failed: %s; its output is in %s", h.Phase, h.Name, h.Origin, status, r.logPath).
		WithDetails(details)
}

// catchSignals starts to catch the signals that end git-slot. A signal it
// ignores, as under nohup, is left alone; with none to catch it returns nil.
func catchSignals() chan os.Signal {
	var watch []os.Signal
	for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(s) {
			watch = append(watch, s)
		}
	}
	if len(watch) == 0 {
		// Notify with no signals would relay every signal.
		return nil
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, watch...)
	return sigs
}

// killOnSignal covers the time a hook runs. The hook has its own session,
// so a Ctrl-C (or a SIGTERM or SIGHUP) reaches git-slot and not the hook:
// on one, it kills the hook's whole group and then re-raises the signal,
// so git-slot ends as it would have without a hook running. stop ends the
// cover and releases sigs.
func killOnSignal(sigs chan os.Signal, pid int) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		select {
		case sig := <-sigs:
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			signal.Stop(sigs)
			reraise(sig)
		case <-done:
			releaseSignals(sigs)
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// releaseSignals ends the catch; a signal caught and not yet acted on is
// re-raised, never dropped.
func releaseSignals(sigs chan os.Signal) {
	signal.Stop(sigs)
	select {
	case sig := <-sigs:
		reraise(sig)
	default:
	}
}

// reraise sends git-slot a signal it no longer catches, so the signal takes
// its default action, unless something else in git-slot handles it. Kill may
// return before a thread has taken the signal (macOS), so reraise waits for
// it: git-slot could otherwise exit first, with a code of its own.
func reraise(sig os.Signal) {
	_ = syscall.Kill(os.Getpid(), sig.(syscall.Signal))
	time.Sleep(signalGrace)
}

// workDir is the slot when it exists, else slot 0 (pre-create, and
// post-remove after the slot is gone).
func workDir(ev Event) string {
	if fi, err := os.Stat(ev.Path); err == nil && fi.IsDir() {
		return ev.Path
	}
	return ev.Main
}

// redirect are inherited variables that would point git inside the hook at
// another repository than the slot it runs in.
var redirect = map[string]bool{"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true, "GIT_COMMON_DIR": true,
	"GIT_PREFIX": true, "GIT_OBJECT_DIRECTORY": true, "GIT_ALTERNATE_OBJECT_DIRECTORIES": true}

// environ is the process environment minus git redirection, with the
// hook's scalar variables set last (they win over inherited ones). The two
// submodule lists are newline-separated slot-relative paths.
func environ(ev Event) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+8)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if !redirect[k] {
			out = append(out, kv)
		}
	}
	return append(out,
		"GIT_SLOT_EVENT="+eventOf(ev.Phase),
		"GIT_SLOT_PHASE="+string(ev.Phase),
		"GIT_SLOT_ID="+ev.SlotID,
		"GIT_SLOT_PATH="+ev.Path,
		"GIT_SLOT_MAIN="+ev.Main,
		"GIT_SLOT_BRANCH="+ev.Branch,
		"GIT_SLOT_SUBMODULES_INITIALIZED="+strings.Join(ev.Initialized, "\n"),
		"GIT_SLOT_SUBMODULES_UNINITIALIZED="+strings.Join(ev.Uninitialized, "\n"),
	)
}
