package cli

import (
	"path/filepath"
	"testing"

	"github.com/est7/git-slot/internal/envelope"
)

// TestAnchorUniformNoTrackRule walks rule 2 of assign through a reused
// free slot whose libs/a store holds branches in every ancestry relation
// to the gitlink G the parent records:
//
//	ahead  (G is in T)    -> kept
//	behind (T is behind)  -> fast-forwarded to G
//	div    (diverged)     -> anchor_conflict, zero changes
//	up     (tracks origin/main) -> kept, upstream stripped
//	remote (origin/b only)      -> created at origin/b, --no-track
//
// and finally a parent target whose gitlink differs from the slot's HEAD.
func TestAnchorUniformNoTrackRule(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "x"))
	s := w.slot(1)
	a := filepath.Join(s, "libs/a")
	g := w.gitlink(s, "HEAD", "libs/a")

	w.git(a, "switch", "-q", "-c", "ahead")
	w.write(filepath.Join(a, "ahead.txt"), "x")
	w.git(a, "add", ".")
	w.git(a, "commit", "-q", "-m", "ahead")
	aheadTip := w.git(a, "rev-parse", "HEAD")
	w.git(a, "switch", "-q", "-c", "div", g+"~1")
	w.write(filepath.Join(a, "div.txt"), "x")
	w.git(a, "add", ".")
	w.git(a, "commit", "-q", "-m", "div")
	divTip := w.git(a, "rev-parse", "HEAD")
	w.git(a, "switch", "-q", "x")
	w.git(a, "branch", "-q", "behind", g+"~1")
	w.git(a, "fetch", "-q", "origin")
	w.git(a, "branch", "-q", "--track", "up", "origin/main")
	// origin has a branch the slot only knows as origin/remote.
	w.git(filepath.Join(w.root, "a-work"), "switch", "-q", "-c", "remote")
	w.write(filepath.Join(w.root, "a-work", "r.txt"), "r")
	w.git(filepath.Join(w.root, "a-work"), "add", ".")
	w.git(filepath.Join(w.root, "a-work"), "commit", "-q", "-m", "remote")
	remoteTip := w.git(filepath.Join(w.root, "a-work"), "rev-parse", "HEAD")
	w.git(filepath.Join(w.root, "a-work"), "push", "-q", "origin", "remote")
	w.git(a, "fetch", "-q", "origin")
	w.park(1, "x")

	anchor := func(branch, action, head string) {
		t.Helper()
		res := data(t, w.do("assign", branch))
		row := subRows(t, res)["libs/a"]
		if res["slot"] != float64(1) || row["state"] != "anchored" || row["action"] != action || row["head"] != head {
			t.Fatalf("assign %s: libs/a %v (slot %v)", branch, row, res["slot"])
		}
		if b, sha := w.head(a); b != branch || sha != head {
			t.Fatalf("assign %s: libs/a on %q at %s, want %s", branch, b, sha, head)
		}
		if up := w.git(a, "branch", "--list", "--format=%(upstream)", branch); up != "" {
			t.Fatalf("assign %s: libs/a branch tracks %q", branch, up)
		}
	}

	anchor("ahead", "switched", aheadTip)
	w.park(1, "ahead")
	anchor("behind", "fast_forwarded", g)
	w.park(1, "behind")
	anchor("up", "switched", g)
	w.park(1, "up")
	anchor("remote", "created", remoteTip)
	w.park(1, "remote")

	e := wantError(t, w.do("assign", "div"), 5, envelope.CodeAnchorConflict)
	if d := e["details"].(map[string]any); d["member"] != "libs/a" || d["ref_sha"] != divTip || d["gitlink"] != g {
		t.Fatalf("anchor_conflict details: %v", e)
	}
	m := envelopeOf(t, w.do("assign", "div"))
	if m["changed"] != false {
		t.Fatalf("anchor_conflict reports a change: %v", m)
	}
	if b, sha := w.head(a); b != "" || sha != g {
		t.Fatalf("anchor_conflict moved libs/a: %q %s", b, sha)
	}
	if w.has(w.repo, "refs/heads/div") || w.has(filepath.Join(s, "libs/b"), "refs/heads/div") {
		t.Fatalf("anchor_conflict created a branch")
	}
	if tip := w.git(a, "rev-parse", "div"); tip != divTip {
		t.Fatalf("anchor_conflict moved div to %s", tip)
	}
	if ls := rows2(t, w); ls["state"] != "free" {
		t.Fatalf("slot after anchor_conflict: %v", ls)
	}

	// The gitlink comes from the parent's target commit, not the slot's
	// HEAD: slot 0 records a newer libs/a commit and pushes it.
	main := filepath.Join(w.repo, "libs/a")
	w.git(main, "switch", "-q", "-c", "next")
	w.write(filepath.Join(main, "next.txt"), "n")
	w.git(main, "add", ".")
	w.git(main, "commit", "-q", "-m", "next")
	g2 := w.git(main, "rev-parse", "HEAD")
	w.git(main, "push", "-q", "origin", "next:main")
	w.git(w.repo, "add", "libs/a")
	w.git(w.repo, "commit", "-q", "-m", "bump libs/a")
	w.git(w.repo, "push", "-q", "origin", "main")
	if g2 == g || w.gitlink(s, "HEAD", "libs/a") != g {
		t.Fatalf("fixture: the free slot must still record the old gitlink")
	}
	anchor("bumped", "created", g2)
}

// TestRollbackParentFailureUndoesSubmodules: the submodules switch first,
// then the parent's switch fails (a ref refs/heads/c/x makes refs/heads/c
// impossible). Every submodule goes back to detached at its gitlink, the
// branches this run created in them are deleted, and the slot is free and
// unchanged.
func TestRollbackParentFailureUndoesSubmodules(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "x"))
	w.park(1, "x")
	s := w.slot(1)
	w.git(w.repo, "update-ref", "refs/heads/c/x", "HEAD")

	m := envelopeOf(t, w.do("assign", "c"))
	if m["exit"] != float64(1) || m["error"].(map[string]any)["code"] != string(envelope.CodeGitFailed) || m["changed"] != false {
		t.Fatalf("parent switch failure: %v", m)
	}
	for _, sm := range []struct{ dir, container, path string }{
		{filepath.Join(s, "libs/a"), s, "libs/a"},
		{filepath.Join(s, "libs/b"), s, "libs/b"},
		{filepath.Join(s, "libs/a/deep/n"), filepath.Join(s, "libs/a"), "deep/n"},
	} {
		if b, sha := w.head(sm.dir); b != "" || sha != w.gitlink(sm.container, "HEAD", sm.path) {
			t.Errorf("%s not back at its gitlink: on %q at %s", sm.path, b, sha)
		}
		if w.has(sm.dir, "refs/heads/c") {
			t.Errorf("%s kept branch c that the failed assign created", sm.path)
		}
	}
	if ls := rows2(t, w); ls["state"] != "free" {
		t.Fatalf("slot after rollback: %v", ls)
	}
	w.git(w.repo, "update-ref", "-d", "refs/heads/c/x")
	if res := data(t, w.do("assign", "c")); res["slot"] != float64(1) {
		t.Fatalf("assign after the cause is gone: %v", res)
	}
}
