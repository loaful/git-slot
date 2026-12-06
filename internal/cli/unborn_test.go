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

// fingerprint is everything in a submodule an unborn-HEAD fix could lose:
// HEAD as stored, every ref with its object, the index with each blob,
// and the checkout's files.
func (w *subWorld) fingerprint(dir string) string {
	w.t.Helper()
	gitDir := w.git(dir, "rev-parse", "--absolute-git-dir")
	head, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		w.t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		w.t.Fatal(err)
	}
	var files []string
	for _, e := range entries {
		files = append(files, e.Name())
	}
	return strings.Join([]string{string(head), w.git(dir, "for-each-ref", "--format=%(refname) %(objectname)"),
		w.git(dir, "ls-files", "-s"), strings.Join(files, ",")}, "\n--\n")
}

// TestSubmoduleUnbornHeadIsNeverTouched: an unborn HEAD that is not a
// clone git-slot left unfinished is unborn_head, each condition on its own:
// an orphan branch someone started (HEAD names a real branch, nothing else
// in it), staged files, a local branch, or any other ref (the last ref of a
// commit slot 0 no longer has). ls exits 0 with the slot broken, assign
// passes it by and refuses --slot, remove refuses it, and nothing in the
// submodule changes.
func TestSubmoduleUnbornHeadIsNeverTouched(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(w *subWorld) string
	}{
		{"orphan branch", func(w *subWorld) string {
			dir := filepath.Join(w.slot(1), "libs/b")
			w.git(dir, "switch", "-q", "--orphan", "fresh")
			return dir
		}},
		{"staged file", func(w *subWorld) string {
			dir := w.stillborn(1, "origin", w.b)
			w.write(filepath.Join(dir, "new.txt"), "staged\n")
			w.git(dir, "add", "new.txt")
			return dir
		}},
		{"local branch", func(w *subWorld) string {
			dir := w.stillborn(1, "origin", w.b)
			w.git(dir, "fetch", "-q", w.b, "main:refs/heads/kept")
			return dir
		}},
		{"other ref", func(w *subWorld) string {
			dir := w.stillborn(1, "git-slot-seed", filepath.Join(w.repo, ".git", "modules", "bee"))
			w.git(dir, "fetch", "-q", "git-slot-seed", "main:refs/remotes/git-slot-seed/seed-work")
			return dir
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSubWorld(t)
			data(t, w.do("assign", "a1"))
			w.park(1, "a1")
			dir := tc.make(w)
			before := w.fingerprint(dir)

			ls := rows(t, w.do("ls"))
			if p := problemOf(t, ls[0], "libs/b"); ls[0]["state"] != "broken" || p["code"] != "unborn_head" || p["next_action"] == "" {
				t.Fatalf("free slot with an unborn submodule HEAD: %v", ls[0])
			}
			if res := data(t, w.do("assign", "a2")); res["slot"] != float64(2) {
				t.Fatalf("assign took the broken slot: %v", res)
			}
			wantError(t, w.do("assign", "a3", "--slot", "1"), 5, envelope.CodeSlotNotFree)
			wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodeSlotNotFree)
			if after := w.fingerprint(dir); after != before {
				t.Fatalf("the unborn submodule changed:\n%s\nwant\n%s", after, before)
			}
		})
	}
}

// TestSubmoduleUnbornHeadInAnAttachedSlotRefusesToMove: in an attached
// slot an unborn submodule HEAD that is not an interrupted clone (an
// orphan branch with a staged file; a placeholder HEAD whose store keeps
// the last ref of a commit) is unborn_head, and assign refuses to move it
// (precondition_failed) and changes nothing in it.
func TestSubmoduleUnbornHeadInAnAttachedSlotRefusesToMove(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(w *subWorld) string
	}{
		{"orphan branch", func(w *subWorld) string {
			dir := filepath.Join(w.slot(1), "libs/b")
			w.git(dir, "switch", "-q", "--orphan", "fresh")
			w.write(filepath.Join(dir, "new.txt"), "staged\n")
			w.git(dir, "add", "new.txt")
			return dir
		}},
		{"other ref", func(w *subWorld) string {
			dir := w.stillborn(1, "git-slot-seed", filepath.Join(w.repo, ".git", "modules", "bee"))
			w.git(dir, "fetch", "-q", "git-slot-seed", "main:refs/remotes/git-slot-seed/seed-work")
			return dir
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSubWorld(t)
			data(t, w.do("assign", "feat"))
			dir := tc.make(w)
			before := w.fingerprint(dir)

			ls := rows(t, w.do("ls"))
			if p := problemOf(t, ls[0], "libs/b"); ls[0]["state"] != "broken" || p["code"] != "unborn_head" {
				t.Fatalf("attached slot with an unborn submodule HEAD: %v", ls[0])
			}
			e := wantError(t, w.do("assign", "feat"), 5, envelope.CodePreconditionFailed)
			if !strings.Contains(e["message"].(string), "unborn") {
				t.Fatalf("refusal: %v", e)
			}
			if after := w.fingerprint(dir); after != before {
				t.Fatalf("the unborn submodule changed:\n%s\nwant\n%s", after, before)
			}
		})
	}
}

// TestSubmoduleRemoveKeepsTheStagedBlobOfAnUnbornStore: a module store
// whose HEAD names no commit but whose index lists a file holds that file
// only there, even when no checkout uses the store any more. remove and its
// dry run refuse with dirty, and the blob stays.
func TestSubmoduleRemoveKeepsTheStagedBlobOfAnUnbornStore(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "a1"))
	w.park(1, "a1")
	dir := w.stillborn(1, "origin", w.b)
	w.write(filepath.Join(dir, "new.txt"), "only staged\n")
	w.git(dir, "add", "new.txt")
	blob := w.git(dir, "rev-parse", ":new.txt")
	for _, f := range []string{"new.txt", ".git"} {
		if err := os.Remove(filepath.Join(dir, f)); err != nil {
			t.Fatal(err)
		}
	}
	store := w.store(1, "bee")

	wantError(t, w.do("remove", "1", "--confirm", "1", "--dry-run"), 5, envelope.CodeDirty)
	wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodeDirty)
	w.git(w.root, "--git-dir="+store, "cat-file", "-e", blob)
	if got := w.git(w.root, "--git-dir="+store, "ls-files", "-s"); !strings.Contains(got, blob) {
		t.Fatalf("store index after refused remove: %q", got)
	}
}

// TestSubmoduleOrphanDirWithAnUnbornHeadIsRemovable: a submodule origin's
// default branch dropped keeps its directory as an orphan; when that
// checkout's store is an interrupted clone, ls and remove still work (no
// empty HEAD reaches a reachability proof) and remove takes the slot.
func TestSubmoduleOrphanDirWithAnUnbornHeadIsRemovable(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	drop := filepath.Join(w.root, "p-drop")
	w.git(w.root, "clone", "-q", w.origin, drop)
	w.git(drop, "rm", "-q", "libs/b")
	w.git(drop, "commit", "-q", "-m", "drop b")
	w.git(drop, "push", "-q", "origin", "main")
	data(t, w.do("park", "feat"))
	w.stillborn(1, "origin", w.b)

	ls := rows(t, w.do("ls"))
	if p := problemOf(t, ls[0], "libs/b"); ls[0]["state"] != "free" || p["code"] != "orphan_dir" {
		t.Fatalf("free slot with an unborn orphan dir: %v", ls[0])
	}
	if dry := data(t, w.do("remove", "1", "--confirm", "1", "--dry-run")); dry["dry_run"] != true {
		t.Fatalf("remove --dry-run: %v", dry)
	}
	data(t, w.do("remove", "1", "--confirm", "1"))
	if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
		t.Fatalf("slot survived remove: %v", err)
	}
}

// TestSubmoduleStillbornCloneDryRunMatchesTheRun: assign heals an
// interrupted clone at the gitlink the slot's current commit records,
// before the parent moves; the dry run plans the same, so a target that
// records another gitlink is planned, not refused.
func TestSubmoduleStillbornCloneDryRunMatchesTheRun(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "a1"))
	w.park(1, "a1")
	w.stillborn(1, "origin", w.b)
	w.git(w.repo, "switch", "-q", "-c", "other-link")
	w.git(filepath.Join(w.repo, "libs/b"), "switch", "-q", "--detach", "HEAD~1")
	w.git(w.repo, "commit", "-q", "-am", "record b's first commit")
	other := w.gitlink(w.repo, "HEAD", "libs/b")
	w.git(w.repo, "switch", "-q", "main")

	dry := data(t, w.do("assign", "a2", "--from", "other-link", "--dry-run"))
	if row := subRows(t, dry)["libs/b"]; row["head"] != other || row["materialize"] != "heal" {
		t.Fatalf("dry run must plan the healed libs/b at %s: %v", other, row)
	}
	res := data(t, w.do("assign", "a2", "--from", "other-link"))
	if row := subRows(t, res)["libs/b"]; row["head"] != other || row["state"] != "anchored" {
		t.Fatalf("assign: %v", row)
	}
	if on, head := w.head(filepath.Join(w.slot(1), "libs/b")); on != "a2" || head != other {
		t.Fatalf("libs/b on %q at %s, want a2 at %s", on, head, other)
	}
}

// TestDetachedSlotWithAStillbornSubmoduleRefusesPark: a slot detached by
// hand is attached without member checks, so park is what meets the
// interrupted clone: it refuses with precondition_failed instead of sending
// an empty tip to a delivery proof, and changes nothing.
func TestDetachedSlotWithAStillbornSubmoduleRefusesPark(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	w.git(w.slot(1), "switch", "-q", "--detach")
	w.stillborn(1, "origin", w.b)
	mark := w.mark(1)

	wantError(t, w.do("park", "1", "--dry-run"), 5, envelope.CodePreconditionFailed)
	e := wantError(t, w.do("park", "1"), 5, envelope.CodePreconditionFailed)
	if e["details"].(map[string]any)["member"] != "libs/b" {
		t.Fatalf("refusal must name libs/b: %v", e)
	}
	if w.mark(1) != mark {
		t.Fatalf("mark changed: %q, was %q", w.mark(1), mark)
	}
}

// TestSubmoduleStillbornOrphanReintroducedDryRunMatchesTheRun: an orphan
// dir whose store is an interrupted clone, declared again by the target
// (slot 0's main still has libs/b, origin's default branch dropped it), is
// healed after the parent moves, at the target's gitlink. The dry run plans
// that instead of refusing.
func TestSubmoduleStillbornOrphanReintroducedDryRunMatchesTheRun(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	drop := filepath.Join(w.root, "p-drop")
	w.git(w.root, "clone", "-q", w.origin, drop)
	w.git(drop, "rm", "-q", "libs/b")
	w.git(drop, "commit", "-q", "-m", "drop b")
	w.git(drop, "push", "-q", "origin", "main")
	data(t, w.do("park", "feat"))
	w.stillborn(1, "origin", w.b)
	g := w.gitlink(w.repo, "main", "libs/b")

	dry := data(t, w.do("assign", "a2", "--from", "main", "--dry-run"))
	if row := subRows(t, dry)["libs/b"]; row["head"] != g || row["materialize"] != "heal" {
		t.Fatalf("dry run must plan the healed libs/b at %s: %v", g, row)
	}
	res := data(t, w.do("assign", "a2", "--from", "main"))
	if row := subRows(t, res)["libs/b"]; row["head"] != g || row["state"] != "anchored" {
		t.Fatalf("assign: %v", row)
	}
	if on, head := w.head(filepath.Join(w.slot(1), "libs/b")); on != "a2" || head != g {
		t.Fatalf("libs/b on %q at %s, want a2 at %s", on, head, g)
	}
}

// TestSubmoduleReintroducedOrphanWithACommitIsRefused: only an unborn
// clone is healed after the parent moves. An orphan dir the target declares
// again, detached at a commit only its HEAD keeps and with every path
// unstaged (the half-checkout signature), keeps the detached rule: the dry
// run refuses with precondition_failed instead of planning a heal that
// would strand that commit.
func TestSubmoduleReintroducedOrphanWithACommitIsRefused(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	drop := filepath.Join(w.root, "p-drop")
	w.git(w.root, "clone", "-q", w.origin, drop)
	w.git(drop, "rm", "-q", "libs/b")
	w.git(drop, "commit", "-q", "-m", "drop b")
	w.git(drop, "push", "-q", "origin", "main")
	data(t, w.do("park", "feat"))
	dir := filepath.Join(w.slot(1), "libs/b")
	w.commit(dir, "only here")
	w.git(dir, "rm", "-r", "-q", "--cached", ".")
	before := w.fingerprint(dir)

	e := wantError(t, w.do("assign", "a2", "--from", "main", "--dry-run"), 5, envelope.CodePreconditionFailed)
	if e["details"].(map[string]any)["member"] != "libs/b" {
		t.Fatalf("refusal must name libs/b: %v", e)
	}
	if after := w.fingerprint(dir); after != before {
		t.Fatalf("the orphan changed:\n%s\nwant\n%s", after, before)
	}
}

// TestSubmoduleNewBranchHealsAStillbornSlot is the OWL-42 incident: a
// cancelled cold assign left slot 1 free with a stillborn submodule clone,
// and the retry (rex-amq-adapter's epic open) runs assign --new-branch. The
// dry run and the run take slot 1, heal the clone, and anchor it on the new
// branch at its gitlink, and ls shows both slots attached and clean.
func TestSubmoduleNewBranchHealsAStillbornSlot(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "a1"))
	data(t, w.do("assign", "a2"))
	w.park(1, "a1")
	w.stillborn(1, "origin", w.b)
	g := w.gitlink(w.slot(1), "HEAD", "libs/b")

	dry := data(t, w.do("assign", "nb", "--new-branch", "--dry-run"))
	if row := subRows(t, dry)["libs/b"]; dry["slot"] != float64(1) || row["materialize"] != "heal" || row["head"] != g {
		t.Fatalf("dry run: %v", dry)
	}
	res := data(t, w.do("assign", "nb", "--new-branch"))
	if row := subRows(t, res)["libs/b"]; res["slot"] != float64(1) || res["attached"] != true || row["state"] != "anchored" {
		t.Fatalf("assign --new-branch: %v", res)
	}
	if on, head := w.head(filepath.Join(w.slot(1), "libs/b")); on != "nb" || head != g {
		t.Fatalf("libs/b on %q at %s, want nb at %s", on, head, g)
	}
	ls := rows(t, w.do("ls"))
	if ls[0]["state"] != "attached" || len(ls[0]["problems"].([]any)) != 0 || ls[1]["state"] != "attached" {
		t.Fatalf("ls after the retry: %v", ls)
	}
}
