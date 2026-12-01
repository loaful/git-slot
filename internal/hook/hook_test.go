package hook

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/git-slot/internal/config"
	"github.com/loaful/git-slot/internal/envelope"
)

func now() time.Time { return time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC) }

func proj(p config.Phase, name, cmd string) config.Hook {
	return config.Hook{Origin: config.Project, Phase: p, Name: name, Command: cmd}
}

func user(p config.Phase, name, cmd string) config.Hook {
	return config.Hook{Origin: config.User, Phase: p, Name: name, Command: cmd}
}

func TestHookDigestBindsEveryFieldAndCannotBeSpliced(t *testing.T) {
	base := proj(config.PrePark, "guard", "exit 0")
	d := Digest("/repo/.git", base)
	if len(d) != 64 || strings.ToLower(d) != d {
		t.Fatalf("digest must be 64 lowercase hex: %q", d)
	}
	variants := map[string]string{
		"command": Digest("/repo/.git", proj(config.PrePark, "guard", "exit 1")),
		"name":    Digest("/repo/.git", proj(config.PrePark, "guard2", "exit 0")),
		"phase":   Digest("/repo/.git", proj(config.PostPark, "guard", "exit 0")),
		"repo":    Digest("/other/.git", base),
		"splice":  Digest("/repo/.git", proj(config.PrePark, "guar", "dexit 0")),
	}
	for what, v := range variants {
		if v == d {
			t.Errorf("changing the %s must change the digest", what)
		}
	}
	if Digest("/repo/.git", base) != d {
		t.Fatal("digest must be deterministic")
	}
}

func TestHookVerifyRefusesEveryUnapprovedProjectHookAndWritesNothing(t *testing.T) {
	state := t.TempDir()
	cfg := config.Config{Hooks: []config.Hook{
		user(config.PreAssign, "mine", "true"),
		proj(config.PreAssign, "a", "true"),
		proj(config.PostCreate, "b", "true"),
		proj(config.PrePark, "c", "true"),
	}}
	_, err := Verify(state, "/r", cfg, "assign", now, config.PreCreate, config.PostCreate, config.PreAssign, config.PostAssign)
	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != envelope.CodeHookUnapproved || e.ExitStatus() != 6 {
		t.Fatalf("want hook_unapproved exit 6, got %v", err)
	}
	un := e.Details.(map[string]any)["unapproved"].([]map[string]any)
	if len(un) != 2 || un[0]["name"] != "b" || un[1]["name"] != "a" {
		t.Fatalf("must list exactly the unapproved project hooks of the verified phases: %v", un)
	}
	if !strings.Contains(e.NextAction, "git-slot hook approve --confirm "+Digest("/r", cfg.Hooks[1])) {
		t.Fatalf("next_action must approve each digest: %q", e.NextAction)
	}
	if entries, _ := os.ReadDir(state); len(entries) != 0 {
		t.Fatalf("Verify wrote into the state dir: %v", entries)
	}
	// A phase set without project hooks verifies.
	r, err := Verify(state, "/r", cfg, "remove", now, config.PreRemove, config.PostRemove)
	if err != nil || r.Has(config.PreRemove) {
		t.Fatalf("remove has no hooks: %v %v", r, err)
	}
}

func TestHookApproveExactDigestAtomic0600(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	h := proj(config.PrePark, "guard", "exit 0")
	cfg := config.Config{Hooks: []config.Hook{user(config.PrePark, "mine", "true"), h}}
	d := Digest("/r", h)

	if _, _, err := Approve(state, "/r", cfg, Digest("/r", cfg.Hooks[0]), now()); !isCode(err, envelope.CodeNotFound) {
		t.Fatalf("a user hook's digest is not approvable: %v", err)
	}
	if _, _, err := Approve(state, "/r", cfg, strings.Repeat("0", 64), now()); !isCode(err, envelope.CodeNotFound) {
		t.Fatalf("unknown digest: %v", err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("a refused approval must not create the state dir")
	}
	e, changed, err := Approve(state, "/r", cfg, d, now())
	if err != nil || !changed || e.Name != "guard" || !e.Approved {
		t.Fatalf("approve: %+v %v %v", e, changed, err)
	}
	fi, err := os.Stat(ApprovalsFile(state))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("approvals.json must be 0600: %v %v", fi, err)
	}
	if entries, _ := os.ReadDir(state); len(entries) != 1 {
		t.Fatalf("the atomic write left temp files: %v", entries)
	}
	if _, changed, err := Approve(state, "/r", cfg, d, now()); err != nil || changed {
		t.Fatalf("approving again is changed:false: %v %v", changed, err)
	}
	if _, err := Verify(state, "/r", cfg, "park", now, config.PrePark); err != nil {
		t.Fatalf("approved hook must verify: %v", err)
	}
	// The same name with another command is another hook.
	cfg.Hooks[1].Command = "exit 1"
	if _, err := Verify(state, "/r", cfg, "park", now, config.PrePark); !isCode(err, envelope.CodeHookUnapproved) {
		t.Fatalf("an edited command must need approval again: %v", err)
	}
	list, err := List(state, "/r", cfg)
	if err != nil || len(list) != 2 || !list[0].Approved || list[0].Source != config.User || list[1].Approved {
		t.Fatalf("list: %+v %v", list, err)
	}
}

func isCode(err error, c envelope.Code) bool {
	var e *envelope.Error
	return errors.As(err, &e) && e.Code == c
}

// runner verifies cfg with every project hook approved.
func runner(t *testing.T, cfg config.Config) (*Runner, string) {
	t.Helper()
	state := t.TempDir()
	for _, h := range cfg.Hooks {
		if h.Origin == config.Project {
			if _, _, err := Approve(state, "/r", cfg, Digest("/r", h), now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	r, err := Verify(state, "/r", cfg, "test", now, config.Phases()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r, state
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestHookStdinJSONAndEnvDelivery(t *testing.T) {
	out := t.TempDir()
	slot := t.TempDir()
	var dump strings.Builder
	for _, v := range []string{"EVENT", "PHASE", "ID", "PATH", "MAIN", "BRANCH", "SUBMODULES_INITIALIZED", "SUBMODULES_UNINITIALIZED"} {
		dump.WriteString(`printf 'GIT_SLOT_` + v + `=%s\n' "$GIT_SLOT_` + v + `"; `)
	}
	cmd := `cat > "` + out + `/stdin.json"; { ` + dump.String() + `} > "` + out + `/env"; pwd -P > "` + out + `/pwd"`
	r, state := runner(t, config.Config{Hooks: []config.Hook{proj(config.PostAssign, "dump", cmd)}})
	data := map[string]any{"slot": 3, "branch": "feat/x", "note": "$(touch pwned) {{branch}}"}
	err := r.Run(context.Background(), Event{Phase: config.PostAssign, SlotID: "slot-03", Path: slot, Main: "/main",
		Branch: "feat/x", Initialized: []string{"libs/a", "libs/b"}, Uninitialized: []string{"libs/c"}, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(read(t, filepath.Join(out, "stdin.json"))), &got); err != nil || got["note"] != data["note"] || got["slot"] != float64(3) {
		t.Fatalf("stdin JSON: %v %v", got, err)
	}
	env := read(t, filepath.Join(out, "env"))
	for _, want := range []string{"GIT_SLOT_EVENT=assign\n", "GIT_SLOT_PHASE=post-assign\n", "GIT_SLOT_ID=slot-03\n", "GIT_SLOT_PATH=" + slot + "\n",
		"GIT_SLOT_MAIN=/main\n", "GIT_SLOT_BRANCH=feat/x\n", "GIT_SLOT_SUBMODULES_INITIALIZED=libs/a\nlibs/b\n", "GIT_SLOT_SUBMODULES_UNINITIALIZED=libs/c\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("env lacks %q:\n%s", want, env)
		}
	}
	real, _ := filepath.EvalSymlinks(slot)
	if strings.TrimSpace(read(t, filepath.Join(out, "pwd"))) != real {
		t.Errorf("the hook must run in the slot")
	}
	if _, err := os.Stat(filepath.Join(slot, "pwned")); err == nil {
		t.Fatal("data was interpolated into a shell")
	}
	if p := r.LogPath(); !strings.HasPrefix(p, filepath.Join(state, "logs")+"/") || !strings.Contains(read(t, p), "post-assign dump (project)") {
		t.Fatalf("log %q", p)
	}
}

func TestHookRunsInOwnSessionWithoutTerminal(t *testing.T) {
	out := t.TempDir()
	// The shell records its pid and whether it can open a terminal and
	// what its stdin is, then waits so the test can read its session.
	cmd := `if (exec 3</dev/tty) 2>/dev/null; then echo yes; else echo no; fi > "` + out + `/tty"; test -t 0 && echo tty > "` + out + `/stdin" || echo pipe > "` + out + `/stdin"; echo $$ > "` + out + `/pid.tmp"; mv "` + out + `/pid.tmp" "` + out + `/pid"; sleep 30`
	r, _ := runner(t, config.Config{Hooks: []config.Hook{user(config.PrePark, "probe", cmd)}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx, Event{Phase: config.PrePark, Path: t.TempDir(), Main: t.TempDir()}) }()
	var pid int
	for deadline := time.Now().Add(5 * time.Second); pid == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("hook never started")
		}
		if b, err := os.ReadFile(filepath.Join(out, "pid")); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
	}
	sid, err := unix.Getsid(pid)
	mine, _ := unix.Getsid(0)
	pgid, _ := unix.Getpgid(pid)
	cancel()
	<-done
	if err != nil || sid != pid || sid == mine || pgid != pid {
		t.Fatalf("the hook must lead a new session and group: pid %d sid %d (ours %d) pgid %d: %v", pid, sid, mine, pgid, err)
	}
	if strings.TrimSpace(read(t, filepath.Join(out, "tty"))) != "no" {
		t.Fatal("the hook must not be able to open a controlling terminal")
	}
	if strings.TrimSpace(read(t, filepath.Join(out, "stdin"))) != "pipe" {
		t.Fatal("stdin must be a pipe")
	}
}

func TestHookTimeoutKillsTheWholeGroup(t *testing.T) {
	out := t.TempDir()
	cmd := `sleep 60 & echo $! > "` + out + `/child"; wait`
	r, _ := runner(t, config.Config{Hooks: []config.Hook{proj(config.PostPark, "slow", cmd)}})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := r.Run(ctx, Event{Phase: config.PostPark, Path: t.TempDir(), Main: t.TempDir()})
	if time.Since(start) > 5*time.Second {
		t.Fatalf("timeout did not stop the hook promptly: %v", time.Since(start))
	}
	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != envelope.CodeHookFailed || e.ExitStatus() != 7 || e.Details.(map[string]any)["timed_out"] != true {
		t.Fatalf("a post hook killed by the deadline is hook_failed (7): %v", err)
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(read(t, filepath.Join(out, "child"))))
	if perr != nil {
		t.Fatal(perr)
	}
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("background child %d survived the group kill", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHookIgnoringStdinStillSucceeds(t *testing.T) {
	r, _ := runner(t, config.Config{Hooks: []config.Hook{user(config.PostRemove, "quiet", "exit 0")}})
	big := strings.Repeat("x", 1<<20)
	if err := r.Run(context.Background(), Event{Phase: config.PostRemove, Path: "/nonexistent/slot", Main: t.TempDir(), Data: big}); err != nil {
		t.Fatalf("a hook that never reads stdin must succeed: %v", err)
	}
}

func TestHookRejectedStopsAtFirstFailureUserFirst(t *testing.T) {
	out := t.TempDir()
	cfg := config.Config{Hooks: []config.Hook{
		user(config.PreRemove, "u", `echo u >> "`+out+`/order"`),
		proj(config.PreRemove, "a", `echo a >> "`+out+`/order"; echo nope >&2; exit 3`),
		proj(config.PreRemove, "b", `echo b >> "`+out+`/order"`),
	}}
	r, _ := runner(t, cfg)
	err := r.Run(context.Background(), Event{Phase: config.PreRemove, Path: t.TempDir(), Main: t.TempDir()})
	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != envelope.CodeHookRejected || e.ExitStatus() != 5 {
		t.Fatalf("pre hook exit 3 is hook_rejected (5): %v", err)
	}
	d := e.Details.(map[string]any)
	if d["name"] != "a" || d["exit_code"] != 3 || d["log_path"] != r.LogPath() {
		t.Fatalf("details: %v", d)
	}
	if got := read(t, filepath.Join(out, "order")); got != "u\na\n" {
		t.Fatalf("user hooks run first and a failure stops the phase: %q", got)
	}
	if !strings.Contains(read(t, r.LogPath()), "nope") {
		t.Fatal("hook stderr must reach the log")
	}
}

// TestHookApproveConcurrentApprovalsAllLand: approvals are a read-modify-
// write of one file; parallel `hook approve` runs of different hooks must
// each land, none overwriting another's.
func TestHookApproveConcurrentApprovalsAllLand(t *testing.T) {
	const n = 16
	var hooks []config.Hook
	for i := range n {
		hooks = append(hooks, proj(config.PreAssign, "h"+strconv.Itoa(i), "true"))
	}
	cfg := config.Config{Hooks: hooks}
	for round := range 5 {
		state := t.TempDir()
		errs := make(chan error, n)
		for _, h := range hooks {
			go func() {
				_, _, err := Approve(state, "/repo/.git", cfg, Digest("/repo/.git", h), now())
				errs <- err
			}()
		}
		for range n {
			if err := <-errs; err != nil {
				t.Fatalf("round %d: approve: %v", round, err)
			}
		}
		entries, err := List(state, "/repo/.git", cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !e.Approved {
				t.Fatalf("round %d: approval of %s was lost", round, e.Name)
			}
		}
	}
}
