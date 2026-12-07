//go:build unix

package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/git-slot/internal/envelope"
)

const (
	pgidProbeEnv     = "GIT_SLOT_GITX_PGID_PROBE"
	escapedHelperEnv = "GIT_SLOT_GITX_ESCAPED_HELPER_DIR"
	escapedChildEnv  = "GIT_SLOT_GITX_ESCAPED_CHILD"
	signalHelperEnv  = "GIT_SLOT_GITX_SIGNAL_HELPER_DIR"
	signalSubEnv     = "GIT_SLOT_GITX_SIGNAL_SUB_PIDFILE"
)

// TestMain doubles as a subprocess helper for process-group, WaitDelay, and
// signal tests without depending on external commands such as setsid(1) or
// newly written executable scripts in temp dirs.
func TestMain(m *testing.M) {
	if os.Getenv(pgidProbeEnv) != "" {
		pid := os.Getpid()
		pgid, _ := unix.Getpgid(0)
		_, _ = fmt.Fprintf(os.Stdout, "%d %d\n", pid, pgid)
		os.Exit(0)
	}
	if os.Getenv(escapedChildEnv) != "" {
		// Hold inherited stdout/stderr pipes open in a detached session until killed or timeout.
		time.Sleep(6 * time.Second)
		os.Exit(0)
	}
	if dir := os.Getenv(escapedHelperEnv); dir != "" {
		child := exec.Command(os.Args[0], "-test.run=^$")
		child.Env = append(os.Environ(), escapedHelperEnv+"=", escapedChildEnv+"=1")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			os.Exit(11)
		}
		tmp := filepath.Join(dir, "escaped.tmp")
		dst := filepath.Join(dir, "escaped")
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(child.Process.Pid)+"\n"), 0o600); err != nil {
			_ = child.Process.Kill()
			os.Exit(12)
		}
		if err := os.Rename(tmp, dst); err != nil {
			_ = child.Process.Kill()
			os.Exit(13)
		}
		time.Sleep(6 * time.Second)
		os.Exit(0)
	}
	if pidFile := os.Getenv(signalSubEnv); pidFile != "" {
		// Stay in the git subprocess's process group and spawn a sleeping grandchild.
		child := exec.Command("/bin/sleep", "30")
		if err := child.Start(); err != nil {
			os.Exit(22)
		}
		tmp := pidFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(child.Process.Pid)+"\n"), 0o600); err != nil {
			_ = child.Process.Kill()
			os.Exit(23)
		}
		if err := os.Rename(tmp, pidFile); err != nil {
			_ = child.Process.Kill()
			os.Exit(24)
		}
		_ = child.Wait()
		os.Exit(0)
	}
	if dir := os.Getenv(signalHelperEnv); dir != "" {
		// Run two concurrent gitx.Runner commands (like submodule materialization)
		// to verify a signal kills every active git process group and still exits
		// git-slot by that signal.
		var wg sync.WaitGroup
		for i := 1; i <= 2; i++ {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				pidFile := filepath.Join(dir, fmt.Sprintf("child-%d", idx))
				env := append(os.Environ(), signalHelperEnv+"=", signalSubEnv+"="+pidFile)
				r := Runner{Dir: dir, Environ: env, program: os.Args[0]}
				_, _ = r.Run(context.Background(), newCmd("rev-parse", "--show-toplevel"))
			}()
		}
		wg.Wait()
		os.Exit(4)
	}
	os.Exit(m.Run())
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pid file %s", path)
	return 0
}

// processAlive reports whether pid is still a live (non-zombie) process.
// In Linux containers without --init, a killed reparented child remains in
// state Z (<defunct>) where kill(pid, 0) still succeeds; treating state Z as
// dead keeps the oracle accurate while still failing on any live sleeper.
func processAlive(pid int) (bool, string) {
	err := syscall.Kill(pid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return false, "esrch"
	}
	if err != nil {
		return true, fmt.Sprintf("kill(0)=%v", err)
	}
	if b, rerr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); rerr == nil {
		if idx := strings.LastIndexByte(string(b), ')'); idx >= 0 && idx+2 < len(b) {
			st := strings.TrimSpace(string(b[idx+2:]))
			if strings.HasPrefix(st, "Z") {
				return false, "zombie"
			}
			if len(st) > 0 {
				return true, "proc:" + st[:1]
			}
		}
	}
	out, perr := exec.Command("ps", "-o", "state=", "-p", strconv.Itoa(pid)).Output()
	if perr != nil {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return false, "esrch"
		}
		return true, fmt.Sprintf("ps=%v", perr)
	}
	st := strings.TrimSpace(string(out))
	if st == "" || strings.HasPrefix(st, "Z") {
		return false, "ps:" + st
	}
	return true, "ps:" + st
}

func assertProcessDead(t *testing.T, pid int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		alive, state := processAlive(pid)
		if !alive {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child process %d survived cancellation (state=%s)", pid, state)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func cleanupPIDFile(t *testing.T, path string) {
	t.Helper()
	t.Cleanup(func() {
		b, err := os.ReadFile(path)
		if err != nil {
			return
		}
		if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
}

func TestProcessAliveDistinguishesLiveFromZombie(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	if alive, state := processAlive(pid); !alive {
		t.Fatalf("live sleeper %d reported dead (state=%s)", pid, state)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// Do not reap yet: the killed child sits as a zombie while kill(pid, 0) == nil.
	assertProcessDead(t, pid, 2*time.Second)
	_ = cmd.Wait()
}

func TestRunnerProcessGroupIsIsolated(t *testing.T) {
	r := Runner{
		Dir:     t.TempDir(),
		Environ: append(testEnv(t), pgidProbeEnv+"=1"),
		program: os.Args[0],
	}
	out, err := r.Run(ctx(t), newCmd("rev-parse", "--show-toplevel"))
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 {
		t.Fatalf("unexpected probe output %q", out)
	}
	pid, err1 := strconv.Atoi(fields[0])
	pgid, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil {
		t.Fatalf("parse probe output %q: %v %v", out, err1, err2)
	}
	mine, _ := unix.Getpgid(0)
	if pgid != pid || pgid == mine {
		t.Fatalf("git subprocess must lead its own process group: pid=%d pgid=%d parent_pgid=%d", pid, pgid, mine)
	}
}

// TestRunnerCancellationKillsTransportProcessGroup drives real git ls-remote
// and fetch through a slow GIT_SSH_COMMAND whose child holds stdout/stderr open,
// verifying that context cancellation returns cancelled promptly (well before
// WaitDelay and the transport sleep duration) and leaves no sleeping child behind.
func TestRunnerCancellationKillsTransportProcessGroup(t *testing.T) {
	env := testEnv(t)
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	git(t, env, root, "init", "-q", "-b", "main", repo)
	git(t, env, repo, "config", "ssh.variant", "ssh")
	git(t, env, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "root")
	git(t, env, repo, "remote", "add", "origin", "ssh://git@example.invalid/repo.git")

	writeSlowSSH := func(t *testing.T, pidFile string) string {
		t.Helper()
		scriptPath := filepath.Join(t.TempDir(), "slow-ssh.sh")
		body := fmt.Sprintf("sleep 5 &\npid=$!\necho \"$pid\" > '%s.tmp'\nmv '%s.tmp' '%s'\nwait \"$pid\"\n", pidFile, pidFile, pidFile)
		if err := os.WriteFile(scriptPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("/bin/sh '%s'", scriptPath)
	}

	cases := []struct {
		name string
		run  func(context.Context, Runner) error
	}{
		{
			name: "ls-remote",
			run: func(c context.Context, r Runner) error {
				_, _, err := r.RemoteHead(c)
				return err
			},
		},
		{
			name: "fetch",
			run: func(c context.Context, r Runner) error {
				return r.FetchBranch(c, "main")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"_deadline", func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "transport.pid")
			cleanupPIDFile(t, pidFile)
			r := Runner{
				Dir:     repo,
				Environ: append(append([]string(nil), env...), "GIT_SSH_COMMAND="+writeSlowSSH(t, pidFile)),
			}
			c, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()

			start := time.Now()
			err := tc.run(c, r)
			elapsed := time.Since(start)

			var e *envelope.Error
			if !errors.As(err, &e) || e.Code != envelope.CodeCancelled || !e.Retryable {
				t.Fatalf("want retryable cancelled, got %v (elapsed %v)", err, elapsed)
			}
			if elapsed >= 1800*time.Millisecond {
				t.Fatalf("cancellation blocked past deadline: elapsed=%v (want < 1.8s, sleep=5s)", elapsed)
			}
			pid := waitForPIDFile(t, pidFile, 200*time.Millisecond)
			assertProcessDead(t, pid, 2*time.Second)
		})
	}

	t.Run("explicit_cancel_after_child_ready", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "transport.pid")
		cleanupPIDFile(t, pidFile)
		r := Runner{
			Dir:     repo,
			Environ: append(append([]string(nil), env...), "GIT_SSH_COMMAND="+writeSlowSSH(t, pidFile)),
		}
		c, cancel := context.WithCancel(context.Background())
		defer cancel()

		errCh := make(chan error, 1)
		go func() {
			_, _, err := r.RemoteHead(c)
			errCh <- err
		}()

		pid := waitForPIDFile(t, pidFile, 5*time.Second)
		cancelAt := time.Now()
		cancel()
		err := <-errCh
		afterCancel := time.Since(cancelAt)

		var e *envelope.Error
		if !errors.As(err, &e) || e.Code != envelope.CodeCancelled || !e.Retryable {
			t.Fatalf("want retryable cancelled, got %v", err)
		}
		if afterCancel >= 1500*time.Millisecond {
			t.Fatalf("cancel took %v after cancel() (want < 1.5s, below WaitDelay)", afterCancel)
		}
		assertProcessDead(t, pid, 2*time.Second)
	})
}

// TestRunnerCancellationKillsSameGroupOrphanAfterGitExits verifies S1-1:
// when git itself exits before ctx's deadline while a same-group transport
// descendant still holds stderr open, group cancellation stays armed through
// output collection and kills the descendant promptly at the deadline (instead
// of waiting for WaitDelay and leaking the sleeper).
func TestRunnerCancellationKillsSameGroupOrphanAfterGitExits(t *testing.T) {
	t.Run("real_git_exits_nonzero_orphan_holds_stderr", func(t *testing.T) {
		env := testEnv(t)
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		git(t, env, root, "init", "-q", "-b", "main", repo)
		git(t, env, repo, "config", "ssh.variant", "ssh")
		git(t, env, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "root")
		git(t, env, repo, "remote", "add", "origin", "ssh://git@example.invalid/repo.git")

		pidFile := filepath.Join(t.TempDir(), "orphan.pid")
		cleanupPIDFile(t, pidFile)
		sshScript := filepath.Join(t.TempDir(), "orphan-ssh.sh")
		body := fmt.Sprintf("sleep 8 >/dev/null &\npid=$!\necho \"$pid\" > '%s.tmp'\nmv '%s.tmp' '%s'\nexit 1\n", pidFile, pidFile, pidFile)
		if err := os.WriteFile(sshScript, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		r := Runner{
			Dir:     repo,
			Environ: append(append([]string(nil), env...), "GIT_SSH_COMMAND="+fmt.Sprintf("/bin/sh '%s'", sshScript)),
		}
		c, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, _, err := r.RemoteHead(c)
		elapsed := time.Since(start)

		var e *envelope.Error
		if !errors.As(err, &e) || e.Code != envelope.CodeCancelled || !e.Retryable {
			t.Fatalf("want retryable cancelled, got %v (elapsed=%v)", err, elapsed)
		}
		if elapsed >= 1800*time.Millisecond {
			t.Fatalf("deadline missed same-group orphan after git exited: elapsed=%v (want < 1.8s, WaitDelay=2s)", elapsed)
		}
		pid := waitForPIDFile(t, pidFile, 200*time.Millisecond)
		assertProcessDead(t, pid, 2*time.Second)
	})

	t.Run("child_exits_zero_orphan_holds_stderr", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "orphan0.pid")
		cleanupPIDFile(t, pidFile)
		fakeGit := script(t, fmt.Sprintf("sleep 8 >/dev/null &\npid=$!\necho \"$pid\" > '%s.tmp'\nmv '%s.tmp' '%s'\nexit 0\n", pidFile, pidFile, pidFile))
		r := Runner{
			Dir:     t.TempDir(),
			Environ: testEnv(t),
			program: fakeGit,
		}
		c, cancel := context.WithCancel(context.Background())
		defer cancel()

		errCh := make(chan error, 1)
		go func() {
			_, err := r.Run(c, newCmd("rev-parse", "--show-toplevel"))
			errCh <- err
		}()

		pid := waitForPIDFile(t, pidFile, 5*time.Second)
		cancelAt := time.Now()
		cancel()
		err := <-errCh
		afterCancel := time.Since(cancelAt)

		var e *envelope.Error
		if !errors.As(err, &e) || e.Code != envelope.CodeCancelled || !e.Retryable {
			t.Fatalf("want retryable cancelled when orphan was killed by ctx, got %v (afterCancel=%v)", err, afterCancel)
		}
		if afterCancel >= 1500*time.Millisecond {
			t.Fatalf("cancel after zero-exit parent took %v (want < 1.5s, below WaitDelay)", afterCancel)
		}
		assertProcessDead(t, pid, 2*time.Second)
	})
}

// TestRunnerNonCancelledFailureKeepsDetachedStdioHelper verifies S1-6: an
// ordinary non-cancelled git failure whose stdio pipes drained cleanly does
// not SIGKILL background helpers that already closed stdio.
func TestRunnerNonCancelledFailureKeepsDetachedStdioHelper(t *testing.T) {
	env := testEnv(t)
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	git(t, env, root, "init", "-q", "-b", "main", repo)
	git(t, env, repo, "config", "ssh.variant", "ssh")
	git(t, env, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "root")
	git(t, env, repo, "remote", "add", "origin", "ssh://git@example.invalid/repo.git")

	marker := filepath.Join(t.TempDir(), "helper.done")
	pidFile := filepath.Join(t.TempDir(), "helper.pid")
	cleanupPIDFile(t, pidFile)
	sshScript := filepath.Join(t.TempDir(), "audit-ssh.sh")
	body := fmt.Sprintf("(sleep 0.25; echo ok > '%s.tmp'; mv '%s.tmp' '%s') </dev/null >/dev/null 2>&1 &\npid=$!\necho \"$pid\" > '%s.tmp'\nmv '%s.tmp' '%s'\nexit 1\n",
		marker, marker, marker, pidFile, pidFile, pidFile)
	if err := os.WriteFile(sshScript, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	r := Runner{
		Dir:     repo,
		Environ: append(append([]string(nil), env...), "GIT_SSH_COMMAND="+fmt.Sprintf("/bin/sh '%s'", sshScript)),
	}
	c, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	start := time.Now()
	_, _, err := r.RemoteHead(c)
	elapsed := time.Since(start)
	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != envelope.CodeGitFailed {
		t.Fatalf("want git_failed on non-cancelled SSH exit 1, got %v (elapsed=%v)", err, elapsed)
	}
	if elapsed >= time.Second {
		t.Fatalf("ordinary git failure waited unexpectedly long: %v", elapsed)
	}
	pid := waitForPIDFile(t, pidFile, time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if b, rerr := os.ReadFile(marker); rerr == nil && strings.TrimSpace(string(b)) == "ok" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stdio-detached helper (pid=%d) was killed on an ordinary non-cancelled git failure", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	assertProcessDead(t, pid, 2*time.Second)
}

// TestRunnerWaitDelayUnblocksEscapedGrandchild verifies that even if a
// grandchild escapes the process group via setsid while holding inherited
// stdout/stderr open, WaitDelay closes the pipes and returns cancelled instead
// of blocking until the grandchild exits.
func TestRunnerWaitDelayUnblocksEscapedGrandchild(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "escaped")
	cleanupPIDFile(t, pidFile)

	r := Runner{
		Dir:     dir,
		Environ: append(testEnv(t), escapedHelperEnv+"="+dir),
		program: os.Args[0],
	}
	c, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := r.Run(c, newCmd("rev-parse", "--show-toplevel"))
		errCh <- err
	}()

	pid := waitForPIDFile(t, pidFile, 5*time.Second)
	cancelAt := time.Now()
	cancel()
	err := <-errCh
	afterCancel := time.Since(cancelAt)

	// Kill the escaped child immediately so it never lingers.
	_ = syscall.Kill(pid, syscall.SIGKILL)
	assertProcessDead(t, pid, 2*time.Second)

	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != envelope.CodeCancelled || !e.Retryable {
		t.Fatalf("want retryable cancelled, got %v (afterCancel=%v)", err, afterCancel)
	}
	if afterCancel >= 4*time.Second {
		t.Fatalf("WaitDelay did not bound inherited pipe wait: afterCancel=%v (sleep=6s)", afterCancel)
	}
}

// TestRunnerInterruptKillsGroupAndExitsBySignal verifies that because gitx
// isolates git in its own process group, SIGINT, SIGTERM, and foreground-group
// SIGQUIT sent to git-slot kill every active git process group (including
// concurrent runs) and preserve git-slot's normal signal termination behavior.
func TestRunnerInterruptKillsGroupAndExitsBySignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			dir := t.TempDir()
			pidFile1 := filepath.Join(dir, "child-1")
			pidFile2 := filepath.Join(dir, "child-2")
			cleanupPIDFile(t, pidFile1)
			cleanupPIDFile(t, pidFile2)

			var stderr bytes.Buffer
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = append(os.Environ(), signalHelperEnv+"="+dir)
			cmd.Stderr = &stderr
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if cmd.Process != nil {
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
					_ = cmd.Process.Kill()
				}
			})

			pid1 := waitForPIDFile(t, pidFile1, 10*time.Second)
			pid2 := waitForPIDFile(t, pidFile2, 10*time.Second)

			if sig == syscall.SIGQUIT {
				// Simulate terminal Ctrl-\ sent to the helper's foreground process group.
				if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := cmd.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
			}
			err := cmd.Wait()
			ws, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
			if sig == syscall.SIGQUIT {
				if err == nil || !ws.Exited() || ws.ExitStatus() != 2 || !strings.Contains(stderr.String(), "SIGQUIT:") {
					t.Fatalf("SIGQUIT: want exit 2 with Go stack dump, got err=%v status=%v stderr=%q", err, ws, stderr.String())
				}
			} else if err == nil || !ws.Signaled() || ws.Signal() != sig {
				t.Fatalf("%v: process must exit by signal, got err=%v status=%v", sig, err, ws)
			}
			assertProcessDead(t, pid1, 3*time.Second)
			assertProcessDead(t, pid2, 3*time.Second)
		})
	}
}
