//go:build unix

package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
)

func setupSlowSSH(t *testing.T, w *repoWorld) string {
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
	body := fmt.Sprintf("sleep 5 &\npid=$!\necho \"$pid\" > '%s.tmp'\nmv '%s.tmp' '%s'\nwait \"$pid\"\n", pidFile, pidFile, pidFile)
	if err := os.WriteFile(sshScript, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	w.git(w.repo, "config", "ssh.variant", "ssh")
	w.git(w.repo, "remote", "set-url", "origin", "ssh://git@example.invalid/x.git")
	t.Setenv("GIT_SSH_COMMAND", fmt.Sprintf("/bin/sh '%s'", sshScript))
	return pidFile
}

func assertRecordedChildDead(t *testing.T, pidFile string) {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("slow SSH transport child did not record pid before timeout: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid pid %q: %v", string(b), err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		kerr := syscall.Kill(pid, 0)
		if errors.Is(kerr, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("transport child %d survived --timeout (kill 0 err=%v)", pid, kerr)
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
	if elapsed >= 2500*time.Millisecond {
		t.Fatalf("assign --timeout 600ms blocked for %v (sleep=5s)", elapsed)
	}
	assertRecordedChildDead(t, pidFile)
	if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
		t.Fatalf("cancelled assign must not create a slot")
	}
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
	if elapsed >= 2500*time.Millisecond {
		t.Fatalf("park --timeout 600ms blocked for %v (sleep=5s)", elapsed)
	}
	assertRecordedChildDead(t, pidFile)
	if row := rows(t, w.do("ls"))[0]; row["state"] != "attached" {
		t.Fatalf("cancelled park changed the slot: %v", row)
	}
}
