package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
)

// stillborn replaces the checkout of submodule bee (libs/b) in slot n with
// what a clone killed before it fetched anything leaves: a module store
// whose HEAD names no commit (git clone points it at refs/heads/.invalid
// until the fetch ends), an empty index, no local branch, and a checkout
// holding only its .git file. remote names the one remote the clone was
// started from, at url.
func (w *subWorld) stillborn(n int, remote, url string) string {
	w.t.Helper()
	dir := filepath.Join(w.slot(n), "libs/b")
	store := w.store(n, "bee")
	for _, p := range []string{dir, store} {
		if err := os.RemoveAll(p); err != nil {
			w.t.Fatal(err)
		}
	}
	w.git(w.root, "init", "-q", "--separate-git-dir="+store, dir)
	w.write(filepath.Join(store, "HEAD"), "ref: refs/heads/.invalid\n")
	w.git(dir, "remote", "add", remote, url)
	if got := w.git(dir, "for-each-ref"); got != "" {
		w.t.Fatalf("stillborn store has refs: %s", got)
	}
	return dir
}

func problemOf(t *testing.T, row map[string]any, member string) map[string]any {
	t.Helper()
	for _, it := range row["problems"].([]any) {
		if p := it.(map[string]any); p["member"] == member {
			return p
		}
	}
	t.Fatalf("no problem for %s: %v", member, row)
	return nil
}

// TestSubmoduleStillbornCloneKeepsTheSlotFree: a clone of origin that
// stopped before it fetched (a cancelled cold assign) leaves a free slot
// free. ls exits 0 and names it as interrupted_clone beside the healthy
// slots, remove can still prove it, and the next assign takes the slot
// and finishes the clone.
func TestSubmoduleStillbornCloneKeepsTheSlotFree(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "a1"))
	data(t, w.do("assign", "a2"))
	w.park(1, "a1")
	dir := w.stillborn(1, "origin", w.b)

	ls := rows(t, w.do("ls"))
	if len(ls) != 2 || ls[0]["state"] != "free" || ls[1]["state"] != "attached" || len(ls[1]["problems"].([]any)) != 0 {
		t.Fatalf("ls with a stillborn submodule clone: %v", ls)
	}
	p := problemOf(t, ls[0], "libs/b")
	if p["code"] != "interrupted_clone" || p["next_action"] == "" {
		t.Fatalf("stillborn clone problem: %v", p)
	}

	if dry := data(t, w.do("remove", "1", "--confirm", "1", "--dry-run")); dry["dry_run"] != true {
		t.Fatalf("remove --dry-run of the slot: %v", dry)
	}

	res := data(t, w.do("assign", "a3"))
	if res["slot"] != float64(1) || res["attached"] != true {
		t.Fatalf("assign did not take the free slot: %v", res)
	}
	link := w.gitlink(w.slot(1), "HEAD", "libs/b")
	if on := w.git(dir, "branch", "--show-current"); on != "a3" {
		t.Fatalf("healed submodule is on %q, want a3", on)
	}
	if head := w.git(dir, "rev-parse", "HEAD"); head != link {
		t.Fatalf("healed submodule at %s, want gitlink %s", head, link)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "b.txt")); err != nil || string(got) != "two\n" {
		t.Fatalf("healed submodule checkout: %q %v", got, err)
	}
	ls = rows(t, w.do("ls"))
	if ls[0]["state"] != "attached" || len(ls[0]["problems"].([]any)) != 0 {
		t.Fatalf("after the healing assign: %v", ls[0])
	}
}

// TestSubmoduleStillbornCloneInAnAttachedSlotHeals: a stillborn clone of
// slot 0's store in an attached slot breaks the slot with a next_action
// that heals it, and park refuses the broken slot (slot_not_free).
// assign of the slot's branch finishes the clone at the gitlink and keeps a
// file someone put in the checkout; that file then stops the anchoring
// (dirty), as for any submodule with changes, and once it is moved away
// assign anchors the submodule.
func TestSubmoduleStillbornCloneInAnAttachedSlotHeals(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	dir := w.stillborn(1, "git-slot-seed", filepath.Join(w.repo, ".git", "modules", "bee"))
	notes := filepath.Join(dir, "notes.txt")
	w.write(notes, "mine\n")

	ls := rows(t, w.do("ls"))
	if ls[0]["state"] != "broken" {
		t.Fatalf("attached slot with a stillborn clone: %v", ls[0])
	}
	p := problemOf(t, ls[0], "libs/b")
	if p["code"] != "interrupted_clone" || !strings.Contains(p["next_action"].(string), "git-slot assign feat") {
		t.Fatalf("stillborn clone problem: %v", p)
	}
	wantError(t, w.do("park", "feat"), 5, envelope.CodeSlotNotFree)

	wantError(t, w.do("assign", "feat"), 5, envelope.CodeDirty)
	link := w.gitlink(w.slot(1), "HEAD", "libs/b")
	if head := w.git(dir, "rev-parse", "HEAD"); head != link {
		t.Fatalf("healed submodule at %s, want gitlink %s", head, link)
	}
	if got, err := os.ReadFile(notes); err != nil || string(got) != "mine\n" {
		t.Fatalf("heal lost a file in the checkout: %q %v", got, err)
	}
	if remotes := w.git(dir, "remote"); remotes != "origin" {
		t.Fatalf("healed seed clone keeps remotes %q, want origin", remotes)
	}
	if st := w.git(dir, "status", "--porcelain"); st != "?? notes.txt" {
		t.Fatalf("healed submodule status %q", st)
	}

	if err := os.Rename(notes, filepath.Join(w.root, "notes.txt")); err != nil {
		t.Fatal(err)
	}
	data(t, w.do("assign", "feat"))
	if on, head := w.git(dir, "branch", "--show-current"), w.git(dir, "rev-parse", "HEAD"); on != "feat" || head != link {
		t.Fatalf("anchored submodule on %q at %s, want feat at %s", on, head, link)
	}
	if ls := rows(t, w.do("ls")); ls[0]["state"] != "attached" || len(ls[0]["problems"].([]any)) != 0 {
		t.Fatalf("after the heal: %v", ls[0])
	}
}

// TestSubmoduleUnbornHeadWithWorkIsNeverTouched: an unborn HEAD that keeps
// someone's work (a local branch, staged files) is not an interrupted
// clone. The slot is broken with unborn_head, ls exits 0, assign of another
// branch passes it by, and the staged file and the branch stay.
func TestSubmoduleUnbornHeadWithWorkIsNeverTouched(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "a1"))
	w.park(1, "a1")
	dir := filepath.Join(w.slot(1), "libs/b")
	w.git(dir, "branch", "-q", "kept")
	w.git(dir, "switch", "-q", "--orphan", "fresh")
	w.write(filepath.Join(dir, "new.txt"), "staged\n")
	w.git(dir, "add", "new.txt")

	ls := rows(t, w.do("ls"))
	if ls[0]["state"] != "broken" {
		t.Fatalf("free slot with an unborn submodule HEAD: %v", ls[0])
	}
	if p := problemOf(t, ls[0], "libs/b"); p["code"] != "unborn_head" || p["next_action"] == "" {
		t.Fatalf("unborn HEAD problem: %v", p)
	}
	res := data(t, w.do("assign", "a2"))
	if res["slot"] != float64(2) {
		t.Fatalf("assign took the broken slot: %v", res)
	}
	wantError(t, w.do("assign", "a3", "--slot", "1"), 5, envelope.CodeSlotNotFree)
	if got := w.git(dir, "diff", "--cached", "--name-only"); got != "new.txt" {
		t.Fatalf("staged file: %q", got)
	}
	if got := w.git(dir, "symbolic-ref", "HEAD"); got != "refs/heads/fresh" {
		t.Fatalf("HEAD moved: %q", got)
	}
	w.git(dir, "rev-parse", "--verify", "-q", "refs/heads/kept")
}

// TestSubmoduleUnbornHeadInAnAttachedSlotRefusesToMove: in an attached
// slot, a submodule on an orphan branch with staged files is unborn_head,
// and assign refuses to move it (precondition_failed) and keeps the work.
func TestSubmoduleUnbornHeadInAnAttachedSlotRefusesToMove(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	dir := filepath.Join(w.slot(1), "libs/b")
	w.git(dir, "switch", "-q", "--orphan", "fresh")
	w.write(filepath.Join(dir, "new.txt"), "staged\n")
	w.git(dir, "add", "new.txt")

	ls := rows(t, w.do("ls"))
	if p := problemOf(t, ls[0], "libs/b"); ls[0]["state"] != "broken" || p["code"] != "unborn_head" {
		t.Fatalf("attached slot with an unborn submodule HEAD: %v", ls[0])
	}
	e := wantError(t, w.do("assign", "feat"), 5, envelope.CodePreconditionFailed)
	if !strings.Contains(e["message"].(string), "unborn") {
		t.Fatalf("refusal: %v", e)
	}
	if got := w.git(dir, "diff", "--cached", "--name-only"); got != "new.txt" {
		t.Fatalf("staged file: %q", got)
	}
	if got := w.git(dir, "symbolic-ref", "HEAD"); got != "refs/heads/fresh" {
		t.Fatalf("HEAD moved: %q", got)
	}
}
