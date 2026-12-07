//go:build unix

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
)

func setupSlowSSHBody(t *testing.T, w *repoWorld, bodyTemplate string) string {
	t.Helper()
	pidFile := filepath.Join(w.root, "ssh-child.pid")
	t.Cleanup(func() {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	sshScript := filepath.Join(w.root, "slow-ssh.sh")
	body := fmt.Sprintf(bodyTemplate, pidFile, pidFile, pidFile)
	if err := os.WriteFile(sshScript, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	w.git(w.repo, "config", "ssh.variant", "ssh")
	w.git(w.repo, "remote", "set-url", "origin", "ssh://git@example.invalid/x.git")
	t.Setenv("GIT_SSH_COMMAND", fmt.Sprintf("/bin/sh '%s'", sshScript))
	return pidFile
}

func setupSlowSSH(t *testing.T, w *repoWorld) string {
	return setupSlowSSHBody(t, w, "sleep 5 &\npid=$!\necho \"$pid\" > '%s.tmp'\nmv '%s.tmp' '%s'\nwait \"$pid\"\n")
}

// processAlive reports whether pid is still a live (non-zombie) process.
// Treating state Z as dead keeps tests accurate in containers without --init
// while still failing when an actual sleeping process survives.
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

func waitForRecordedPID(t *testing.T, pidFile string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("slow SSH transport child did not record pid in %s within %v", pidFile, timeout)
	return 0
}

func assertRecordedChildDead(t *testing.T, pidFile string) {
	t.Helper()
	pid := waitForRecordedPID(t, pidFile, 200*time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for {
		alive, state := processAlive(pid)
		if !alive {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("transport child %d survived cancellation (state=%s)", pid, state)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestPlainAssignTimeoutKillsSlowSSHTransport reproduces OWL-46 end to end:
// `git-slot assign --new-branch --timeout` with a slow GIT_SSH_COMMAND child
// holding stdout/stderr open must return cancelled promptly near the deadline
// and kill the transport subprocess group without leaking the sleeping child.
func TestPlainAssignTimeoutKillsSlowSSHTransport(t *testing.T) {
	w := newRepoWorld(t)
	pidFile := setupSlowSSH(t, w)

	start := time.Now()
	r := w.do("assign", "feat", "--new-branch", "--timeout", "600ms")
	elapsed := time.Since(start)

	e := wantError(t, r, 1, envelope.CodeCancelled)
	if e["retryable"] != true {
		t.Fatalf("cancelled error must be retryable: %v", e)
	}
	if elapsed >= 2000*time.Millisecond {
		t.Fatalf("assign --timeout 600ms blocked for %v (sleep=5s)", elapsed)
	}
	assertRecordedChildDead(t, pidFile)
	if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
		t.Fatalf("cancelled assign must not create a slot")
	}
}

// TestPlainAssignTimeoutKillsOrphanedSameGroupChild reproduces S1-1 end to end:
// when the SSH wrapper backgrounds a sleeper inheriting stderr and immediately
// exits 1 (so git exits before --timeout), git-slot still cancels promptly at
// --timeout and kills the same-group sleeper instead of waiting for WaitDelay
// and leaking it.
func TestPlainAssignTimeoutKillsOrphanedSameGroupChild(t *testing.T) {
	w := newRepoWorld(t)
	pidFile := setupSlowSSHBody(t, w, "sleep 8 >/dev/null &\npid=$!\necho \"$pid\" > '%s.tmp'\nmv '%s.tmp' '%s'\nexit 1\n")

	start := time.Now()
	r := w.do("assign", "feat", "--new-branch", "--timeout", "600ms")
	elapsed := time.Since(start)

	e := wantError(t, r, 1, envelope.CodeCancelled)
	if e["retryable"] != true {
		t.Fatalf("cancelled error must be retryable: %v", e)
	}
	if elapsed >= 1800*time.Millisecond {
		t.Fatalf("assign --timeout 600ms waited %v for orphaned child (want < 1.8s, WaitDelay=2s)", elapsed)
	}
	assertRecordedChildDead(t, pidFile)
	if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
		t.Fatalf("cancelled assign must not create a slot")
	}
}

// TestPlainAssignSIGQUITKillsSlowSSHTransport verifies S1-4 end to end on the
// built CLI binary: sending SIGQUIT to git-slot's foreground process group
// kills the isolated git/transport group and preserves Go's exit-2 stack dump.
func TestPlainAssignSIGQUITKillsSlowSSHTransport(t *testing.T) {
	w := newRepoWorld(t)
	pidFile := setupSlowSSHBody(t, w, "sleep 8 &\npid=$!\necho \"$pid\" > '%s.tmp'\nmv '%s.tmp' '%s'\nwait \"$pid\"\n")

	bin := filepath.Join(t.TempDir(), "git-slot")
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/loaful/git-slot/cmd/git-slot").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	var stdout, stderr bytes.Buffer
	cmd := exec.Command(bin, "-C", w.repo, "assign", "feat", "--new-branch", "--timeout", "20s")
	cmd.Env = append(os.Environ(), "GIT_SLOT_STATE_DIR="+w.env["GIT_SLOT_STATE_DIR"])
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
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

	_ = waitForRecordedPID(t, pidFile, 5*time.Second)
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	ws, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if err == nil || !ws.Exited() || ws.ExitStatus() != 2 || !strings.Contains(stderr.String(), "SIGQUIT:") {
		t.Fatalf("SIGQUIT: want exit 2 with Go stack dump, got err=%v status=%v stderr=%q", err, ws, stderr.String())
	}
	assertRecordedChildDead(t, pidFile)
}

// TestParkTimeoutKillsSlowSSHTransport verifies `git-slot park --timeout`
// cancels promptly and kills the slow transport child group without falling
// back to the local origin/HEAD or releasing the slot.
func TestParkTimeoutKillsSlowSSHTransport(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "feat"))
	pidFile := setupSlowSSH(t, w)

	start := time.Now()
	r := w.do("park", "feat", "--timeout", "600ms")
	elapsed := time.Since(start)

	e := wantError(t, r, 1, envelope.CodeCancelled)
	if e["retryable"] != true {
		t.Fatalf("cancelled error must be retryable: %v", e)
	}
	if elapsed >= 2000*time.Millisecond {
		t.Fatalf("park --timeout 600ms blocked for %v (sleep=5s)", elapsed)
	}
	assertRecordedChildDead(t, pidFile)
	if row := rows(t, w.do("ls"))[0]; row["state"] != "attached" {
		t.Fatalf("cancelled park changed the slot: %v", row)
	}
}
