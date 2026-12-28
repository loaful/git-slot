package hook

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/git-slot/internal/config"
)

const (
	helperEnv     = "GIT_SLOT_HOOK_HELPER_DIR"
	helperTestPID = "GIT_SLOT_HOOK_HELPER_TEST_PID"
)

// TestMain doubles as a git-slot stand-in: with helperEnv set, the test
// binary runs one hook that starts a background child and waits, as a
// long hook would, until a signal ends the process. The hook has its own
// session, so it outlives a test run that is killed: its child ends by
// itself soon after the test process (helperTestPID) is gone.
func TestMain(m *testing.M) {
	if dir := os.Getenv(helperEnv); dir != "" {
		alive := "kill -0 " + os.Getenv(helperTestPID) + " 2>/dev/null"
		cmd := `i=0; while [ $i -lt 300 ] && ` + alive + `; do sleep 0.2; i=$((i+1)); done & echo $! > "` + dir + `/child.tmp"; mv "` + dir + `/child.tmp" "` + dir + `/child"; wait`
		r, err := Verify(dir, "/r", config.Config{Hooks: []config.Hook{user(config.PrePark, "long", cmd)}}, "helper", now, config.PrePark)
		if err != nil {
			os.Exit(3)
		}
		_ = r.Run(context.Background(), Event{Phase: config.PrePark, Path: dir, Main: dir})
		os.Exit(4)
	}
	os.Exit(m.Run())
}

// TestHookInterruptKillsTheGroupAndStillExitsBySignal: the hook has its
// own session, so a Ctrl-C at the terminal reaches git-slot, not the hook.
// git-slot then kills the hook's whole group and dies of the same signal,
// as it would without a hook running. One run does not show a git-slot
// that exits before the signal it sent itself arrives, so several run at
// once, each signal many times.
func TestHookInterruptKillsTheGroupAndStillExitsBySignal(t *testing.T) {
	const workers, rounds = 8, 25
	for w := range workers {
		t.Run(strconv.Itoa(w), func(t *testing.T) {
			t.Parallel()
			for range rounds {
				interruptHook(t, syscall.SIGINT)
				interruptHook(t, syscall.SIGTERM)
			}
		})
	}
}

// interruptHook starts the helper, sends it sig once its hook runs, and
// checks how the helper ended and that the hook's child is gone.
func interruptHook(t *testing.T, sig syscall.Signal) {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), helperEnv+"="+dir, helperTestPID+"="+strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var child int
	for deadline := time.Now().Add(30 * time.Second); child == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatal("helper never started its hook")
		}
		if b, err := os.ReadFile(filepath.Join(dir, "child")); err == nil {
			child, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
	}
	_ = cmd.Process.Signal(sig)
	err := cmd.Wait()
	ws, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if err == nil || !ws.Signaled() || ws.Signal() != sig {
		_ = syscall.Kill(child, syscall.SIGKILL)
		t.Fatalf("%v: git-slot must die of the signal, got %v (status %v)", sig, err, ws)
	}
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(child, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(child, syscall.SIGKILL)
			t.Fatalf("%v: the hook's background child %d survived", sig, child)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
