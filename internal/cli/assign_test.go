package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/lock"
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

// TestPlainAssignKeepsAnIgnoredFile (I3): a free slot keeps an ignored
// local.properties; the branch assign hands it tracks that path. Whether
// the branch is new (from origin) or already local, assign refuses instead
// of overwriting the file, and the slot stays free.
func TestPlainAssignKeepsAnIgnoredFile(t *testing.T) {
	w := newRepoWorld(t)
	sw := w.subWorld()
	sw.write(filepath.Join(w.repo, ".gitignore"), "local.properties\n")
	w.git(w.repo, "add", ".")
	w.git(w.repo, "commit", "-q", "-m", "ignore")
	w.git(w.repo, "push", "-q", "origin", "main")
	data(t, w.do("assign", "x"))
	mine := filepath.Join(w.slot(1), "local.properties")
	sw.write(mine, "mine")
	data(t, w.do("park", "x"))

	tracked := filepath.Join(w.root, "p-track")
	w.git(w.root, "clone", "-q", w.origin, tracked)
	w.git(tracked, "switch", "-q", "-c", "remote-y")
	sw.write(filepath.Join(tracked, "local.properties"), "theirs")
	w.git(tracked, "add", "-f", "local.properties")
	w.git(tracked, "commit", "-q", "-m", "track it")
	w.git(tracked, "push", "-q", "origin", "remote-y")
	w.git(w.repo, "fetch", "-q", "origin")
	w.git(w.repo, "branch", "-q", "--no-track", "local-y", "origin/remote-y")

	for _, b := range []string{"remote-y", "local-y"} {
		r := w.do("assign", b, "--slot", "1")
		if r.code == 0 {
			t.Fatalf("assign %s overwrote or ignored the conflict: %s", b, r.out)
		}
		if got, _ := os.ReadFile(mine); string(got) != "mine" {
			t.Fatalf("assign %s overwrote the ignored file: %q", b, got)
		}
		if ls := rows(t, w.do("ls"))[0]; ls["state"] != "free" {
			t.Fatalf("slot after refused assign %s: %v", b, ls)
		}
	}
}
