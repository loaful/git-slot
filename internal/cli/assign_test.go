package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/est7/git-slot/internal/envelope"
	"github.com/est7/git-slot/internal/lock"
)

func TestPlainIdempotentAssignEchoesStartPoint(t *testing.T) {
	w := newRepoWorld(t)
	first := data(t, w.do("assign", "a"))
	again := data(t, w.do("assign", "a"))
	sp, ok := again["start_point"].(map[string]any)
	if !ok || sp["ref"] != "refs/heads/a" || sp["sha"] != first["head"] || sp["source"] != "branch" {
		t.Fatalf("idempotent assign start_point: %v", again["start_point"])
	}
	dry := data(t, w.do("assign", "a", "--dry-run", "--from", "a"))
	if sp := dry["start_point"].(map[string]any); sp["source"] != "explicit" || sp["sha"] != first["head"] {
		t.Fatalf("--from on the held branch echoes explicit: %v", sp)
	}
}

// A branch only origin has is the start of the new local branch, which
// does not track it (carry-over c, the uniform rule T).
func TestPlainRemoteOnlyBranchStartsTheLocalBranch(t *testing.T) {
	w := newRepoWorld(t)
	w.git(w.repo, "switch", "-q", "-c", "remote-only")
	tip := w.commit(w.repo, "pushed elsewhere")
	w.git(w.repo, "push", "-q", "origin", "remote-only")
	w.git(w.repo, "switch", "-q", "main")
	w.git(w.repo, "branch", "-q", "-D", "remote-only")

	e := wantError(t, w.do("assign", "remote-only", "--from", "main"), 5, envelope.CodeStartPointConflict)
	if e["details"].(map[string]any)["ref"] != "refs/remotes/origin/remote-only" {
		t.Fatalf("--from against origin/b: %v", e)
	}
	res := data(t, w.do("assign", "remote-only"))
	sp := res["start_point"].(map[string]any)
	if res["head"] != tip || res["created_branch"] != true || sp["source"] != "origin_branch" || sp["ref"] != "refs/remotes/origin/remote-only" || sp["sha"] != tip {
		t.Fatalf("remote-only branch: %v", res)
	}
	if up := w.git(w.repo, "branch", "--list", "--format=%(upstream)", "remote-only"); up != "" {
		t.Fatalf("new branch tracks %q", up)
	}
}

// An origin that refuses the login is exit 3, never the offline fallback
// (carry-over b). A fake ssh plays the refusing server.
func TestPlainAuthRefusalIsExit3NotStale(t *testing.T) {
	w := newRepoWorld(t)
	ssh := filepath.Join(w.root, "fake-ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\necho 'git@example.invalid: Permission denied (publickey).' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.git(w.repo, "config", "core.sshCommand", ssh)
	w.git(w.repo, "remote", "set-url", "origin", "ssh://git@example.invalid/x.git")
	m := envelopeOf(t, w.do("assign", "x"))
	if m["exit"] != float64(3) || m["error"].(map[string]any)["code"] != string(envelope.CodeRemoteAuth) || len(m["warnings"].([]any)) != 0 {
		t.Fatalf("auth refusal: %v", m)
	}
	if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
		t.Fatalf("auth refusal created a slot")
	}
}

// --wait bounds the wait for the slot that holds the branch, not only
// pool.lock (carry-over d).
func TestLockWaitBoundsTheHoldersSlotLock(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "a"))
	pool := lock.Open(filepath.Join(w.repo, ".git"))
	held, err := pool.Slot(t.Context(), 1, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	e := wantError(t, w.do("assign", "a", "--wait", "300ms"), 5, envelope.CodeResourceLocked)
	if waited := time.Since(start); waited < 300*time.Millisecond {
		t.Fatalf("returned after %s, before --wait 300ms elapsed: %v", waited, e)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = held.Release()
	}()
	res := data(t, w.do("assign", "a", "--wait", "5s"))
	if res["slot"] != float64(1) || res["changed"] != false {
		t.Fatalf("after the holder released: %v", res)
	}
}
