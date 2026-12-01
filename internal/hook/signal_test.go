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

const helperEnv = "GIT_SLOT_HOOK_HELPER_DIR"

// TestMain doubles as a git-slot stand-in: with helperEnv set, the test
// binary runs one hook that starts a background child and waits, as a
// long hook would, until a signal ends the process.
func TestMain(m *testing.M) {
	if dir := os.Getenv(helperEnv); dir != "" {
		cmd := `sleep 60 & echo $! > "` + dir + `/child.tmp"; mv "` + dir + `/child.tmp" "` + dir + `/child"; wait`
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
// as it would without a hook running.
func TestHookInterruptKillsTheGroupAndStillExitsBySignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		dir := t.TempDir()
		cmd := exec.Command(os.Args[0], "-test.run=^$")
		cmd.Env = append(os.Environ(), helperEnv+"="+dir)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var child int
		for deadline := time.Now().Add(10 * time.Second); child == 0; time.Sleep(10 * time.Millisecond) {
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
}
