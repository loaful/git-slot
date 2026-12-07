//go:build unix

package cli

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
)

const (
	tuiSignalHelperRepoEnv = "GIT_SLOT_TUI_SIGNAL_HELPER_REPO"
	tuiSignalHelperOutEnv  = "GIT_SLOT_TUI_SIGNAL_HELPER_OUT"
)

// TestPlainTuiCtrlCKillsInFlightTransportAndExitsCleanly verifies S1-2:
// pressing Ctrl-C (raw 0x03) in the TUI while Assign is fetching restores the
// alternate screen, exits 0, and cancels + reaps the isolated git/transport
// subprocess group before returning.
func TestPlainTuiCtrlCKillsInFlightTransportAndExitsCleanly(t *testing.T) {
	w := newRepoWorld(t)
	pidFile := setupSlowSSH(t, w)

	rPipe, wPipe := io.Pipe()
	term := &fakeTerminal{Reader: rPipe}
	defer wPipe.Close()

	go func() {
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if s, _ := term.screen(); strings.Contains(s, "slot-00") || strings.Contains(s, w.repo) {
				break
			}
			if time.Now().After(end) {
				_ = wPipe.Close()
				return
			}
		}
		_, _ = wPipe.Write([]byte("afeat\r"))
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(pidFile); err == nil {
				break
			}
		}
		_, _ = wPipe.Write([]byte("\x03"))
	}()

	res := w.runAtTerminal(t, term, "tui")
	if res.code != 0 || res.out != "" {
		t.Fatalf("ctrl+c in tui must exit 0 with empty stdout, got: %+v", res)
	}
	drawn, closed := term.screen()
	if !closed {
		t.Fatal("tui did not close terminal")
	}
	if !strings.Contains(drawn, "\x1b[?1049l") {
		t.Fatalf("tui did not emit alternate-screen restore sequence on ctrl+c")
	}
	assertRecordedChildDead(t, pidFile)
}

// TestTuiSignalHelperSubprocess is invoked as an isolated subprocess by
// TestPlainTuiSignalsRestoreTerminalAndKillTransport so OS signals target only
// the TUI process under test.
func TestTuiSignalHelperSubprocess(t *testing.T) {
	repo := os.Getenv(tuiSignalHelperRepoEnv)
	outPath := os.Getenv(tuiSignalHelperOutEnv)
	if repo == "" || outPath == "" {
		return
	}
	rPipe, wPipe := io.Pipe()
	term := &fakeTerminal{Reader: rPipe}
	defer wPipe.Close()

	go func() {
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if s, _ := term.screen(); strings.Contains(s, "slot-00") || strings.Contains(s, repo) {
				break
			}
			if time.Now().After(end) {
				_ = wPipe.Close()
				return
			}
		}
		_, _ = wPipe.Write([]byte("afeat\r"))
	}()

	var out, errOut bytes.Buffer
	code := Execute(Build(), Process{
		Args:    []string{"tui"},
		Getenv:  os.Getenv,
		Home:    os.Getenv("HOME"),
		Cwd:     repo,
		Now:     time.Now,
		Streams: envelope.Streams{Out: &out, Err: &errOut, OutTTY: true},
		OpenTerminal: func() (io.ReadWriteCloser, error) {
			return term, nil
		},
	})
	drawn, _ := term.screen()
	_ = os.WriteFile(outPath, []byte(drawn), 0o600)
	os.Exit(code)
}

// TestPlainTuiSignalsRestoreTerminalAndKillTransport verifies S1-3: Bubble Tea
// remains the sole SIGINT/SIGTERM owner in the TUI so terminal restoration
// (alternate screen exit) finishes before exit and matches baseline exit codes
// (0 on SIGTERM, 1 on SIGINT), while backend shutdown still kills the isolated
// transport subprocess group.
func TestPlainTuiSignalsRestoreTerminalAndKillTransport(t *testing.T) {
	cases := []struct {
		name     string
		sig      syscall.Signal
		wantExit int
	}{
		{name: "SIGTERM", sig: syscall.SIGTERM, wantExit: 0},
		{name: "SIGINT", sig: syscall.SIGINT, wantExit: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newRepoWorld(t)
			pidFile := setupSlowSSH(t, w)
			screenOut := filepath.Join(w.root, "screen.out")

			cmd := exec.Command(os.Args[0], "-test.run=^TestTuiSignalHelperSubprocess$")
			cmd.Env = append(os.Environ(),
				"HOME="+w.home,
				"GIT_SLOT_STATE_DIR="+w.env["GIT_SLOT_STATE_DIR"],
				tuiSignalHelperRepoEnv+"="+w.repo,
				tuiSignalHelperOutEnv+"="+screenOut,
			)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
			})

			_ = waitForRecordedPID(t, pidFile, 10*time.Second)
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			err := cmd.Wait()
			ws, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
			if ws.Signaled() || ws.ExitStatus() != tc.wantExit {
				t.Fatalf("%s in tui: want clean exit %d (not killed by signal), got err=%v status=%v", tc.name, tc.wantExit, err, ws)
			}
			drawn, rerr := os.ReadFile(screenOut)
			if rerr != nil {
				t.Fatalf("read screen output: %v", rerr)
			}
			if !strings.Contains(string(drawn), "\x1b[?1049l") {
				t.Fatalf("%s in tui did not restore alternate screen before exit", tc.name)
			}
			assertRecordedChildDead(t, pidFile)
		})
	}
}
