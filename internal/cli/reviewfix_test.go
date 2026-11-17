package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/est7/git-slot/internal/envelope"
)

// The TestReviewfix* tests are the regression tests of the s8 review: each
// reproduces one finding of the combined review of the merged stack.

// hasObject: the repository at dir (a worktree or a git dir) has commit.
func hasObject(dir, commit string) bool {
	return exec.Command("git", "-C", dir, "cat-file", "-e", commit+"^{commit}").Run() == nil
}

// unpushedSubmoduleBump commits in slot 1's libs/b without pushing it,
// records that commit in the parent, and pushes only the parent to origin's
// main: origin's default branch now records a commit libs/b's origin lacks.
func (w *subWorld) unpushedSubmoduleBump() string {
	w.t.Helper()
	s := w.slot(1)
	dir := filepath.Join(s, "libs/b")
	w.write(filepath.Join(dir, "b.txt"), "only in this slot\n")
	w.git(dir, "add", "b.txt")
	sub := w.commit(dir, "never pushed")
	w.git(s, "add", "libs/b")
	w.commit(s, "record the unpushed submodule commit")
	w.git(s, "push", "-q", "origin", "feature:main")
	if hasObject(w.b, sub) {
		w.t.Fatalf("fixture: libs/b's origin has %s", sub)
	}
	return sub
}

func TestReviewfixParkRefusesUnpushedSubmoduleCommit(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feature"))
	sub := w.unpushedSubmoduleBump()
	dir := filepath.Join(w.slot(1), "libs/b")

	e := wantError(t, w.do("park", "feature"), 5, envelope.CodeUnpushedCommits)
	members := e["details"].(map[string]any)["members"].([]any)
	found := false
	for _, m := range members {
		if m.(map[string]any)["member"] == "libs/b" {
			found = true
		}
	}
	if !found {
		t.Fatalf("unpushed_commits does not name libs/b: %v", members)
	}
	if br := w.git(dir, "branch", "--show-current"); br != "feature" {
		t.Fatalf("libs/b left its branch: %q", br)
	}
	if br := w.git(w.slot(1), "branch", "--show-current"); br != "feature" {
		t.Fatalf("the parent left its branch: %q", br)
	}
	if got := w.mark(1); got != "git-slot:attached\n" {
		t.Fatalf("mark changed: %q", got)
	}
	if !hasObject(dir, sub) {
		t.Fatalf("the unpushed commit %s is gone", sub)
	}

	// Once libs/b's origin has the commit, the same slot parks.
	w.git(dir, "push", "-q", "origin", "feature:main")
	wantOK(t, w.do("park", "feature"))
}

func TestReviewfixRemoveRefusesStrandedSubmoduleCommit(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feature"))
	sub := w.unpushedSubmoduleBump()
	// Release by hand as the old park did: every member detached at what
	// origin's main records, the branch deleted everywhere.
	w.park(1, "feature")
	dir := filepath.Join(w.slot(1), "libs/b")
	if _, head := w.head(dir); head != sub {
		t.Fatalf("fixture: libs/b at %s, want %s", head, sub)
	}

	ls := rows(t, w.do("ls"))
	if ls[0]["state"] != "broken" || !hasProblem(ls[0], "stranded_commits", "libs/b") {
		t.Fatalf("ls must report libs/b's stranded commit: %v", ls[0])
	}
	wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodeSlotNotFree)
	if !hasObject(dir, sub) {
		t.Fatalf("remove destroyed the only copy of %s", sub)
	}
	if _, err := os.Stat(filepath.Join(w.store(1, "bee"), "HEAD")); err != nil {
		t.Fatalf("remove deleted libs/b's store: %v", err)
	}
}

// hasProblem: the ls row has a problem with code for member.
func hasProblem(row map[string]any, code, member string) bool {
	ps, _ := row["problems"].([]any)
	for _, p := range ps {
		m := p.(map[string]any)
		if m["code"] == code && m["member"] == member {
			return true
		}
	}
	return false
}

// parkedSubWorld is a subWorld whose slot 1 was assigned feature and then
// released by hand: free, every submodule detached at its gitlink.
func parkedSubWorld(t *testing.T) *subWorld {
	w := newSubWorld(t)
	data(t, w.do("assign", "feature"))
	w.park(1, "feature")
	return w
}

func TestReviewfixRemoveKeepsTagOnlyCommit(t *testing.T) {
	for _, keep := range []struct {
		name string
		// name the unique commit with a ref that is not a branch
		ref func(w *subWorld, dir, commit string)
	}{
		{"tag", func(w *subWorld, dir, commit string) { w.git(dir, "tag", "rescue-local", commit) }},
		{"annotated tag", func(w *subWorld, dir, commit string) {
			w.git(dir, "tag", "-a", "-m", "keep", "rescue-annotated", commit)
		}},
		{"other namespace", func(w *subWorld, dir, commit string) { w.git(dir, "update-ref", "refs/keep/work", commit) }},
	} {
		t.Run(keep.name, func(t *testing.T) {
			w := parkedSubWorld(t)
			dir := filepath.Join(w.slot(1), "libs/b")
			base := w.git(dir, "rev-parse", "HEAD")
			w.write(filepath.Join(dir, "unpublished.txt"), "only copy\n")
			w.git(dir, "add", "unpublished.txt")
			unique := w.commit(dir, "unpublished work")
			keep.ref(w, dir, unique)
			w.git(dir, "switch", "-q", "--detach", base)

			e := wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodePreconditionFailed)
			if m, _ := e["message"].(string); m == "" {
				t.Fatalf("refusal without a message: %v", e)
			}
			if !hasObject(dir, unique) {
				t.Fatalf("remove destroyed %s, which only a %s kept", unique, keep.name)
			}
			if _, err := os.Stat(w.slot(1)); err != nil {
				t.Fatalf("the slot is gone: %v", err)
			}
			if b, err := os.ReadFile(filepath.Join(dir, "b.txt")); err != nil || len(b) == 0 {
				t.Fatalf("libs/b's checkout was emptied: %q %v", b, err)
			}
		})
	}
}

func TestReviewfixRemoveInactiveStagedBlob(t *testing.T) {
	w := parkedSubWorld(t)
	dir := filepath.Join(w.slot(1), "libs/b")
	original, err := os.ReadFile(filepath.Join(dir, "b.txt"))
	if err != nil {
		t.Fatal(err)
	}
	w.write(filepath.Join(dir, "b.txt"), "unique staged-only payload\n")
	w.git(dir, "add", "b.txt")
	blob := w.git(dir, "rev-parse", ":b.txt")
	w.write(filepath.Join(dir, "b.txt"), string(original))
	w.git(w.repo, "config", "submodule.bee.active", "false")
	w.git(w.repo, "config", "submodule.bee.ignore", "all")

	e := wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodeDirty)
	if e["details"].(map[string]any)["member"] != "libs/b" {
		t.Fatalf("dirty must name libs/b: %v", e)
	}
	if got := w.git(dir, "rev-parse", ":b.txt"); got != blob {
		t.Fatalf("the staged blob changed: %s, want %s", got, blob)
	}
	if _, err := os.Stat(filepath.Join(w.store(1, "bee"), "HEAD")); err != nil {
		t.Fatalf("remove deleted the inactive submodule's store: %v", err)
	}
}

func TestReviewfixRemoveRejectsSymlinkSlotRoot(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "first"))
	data(t, w.do("assign", "second"))
	w.park(1, "first")
	w.park(2, "second")
	if err := os.Rename(w.slot(1), filepath.Join(w.root, "original-slot1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(w.slot(2), w.slot(1)); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(w.slot(2), "libs/b/unique-cache.bin")
	w.write(payload, "irreplaceable cache payload\n")
	exclude := filepath.Join(w.root, "exclude-slot2-b")
	w.write(exclude, "unique-cache.bin\n")
	w.git(filepath.Join(w.slot(2), "libs/b"), "config", "core.excludesFile", exclude)

	wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodePreconditionFailed)
	if b, err := os.ReadFile(payload); err != nil || string(b) != "irreplaceable cache payload\n" {
		t.Fatalf("remove followed the symlinked root into slot-02: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(w.store(2, "bee"), "HEAD")); err != nil {
		t.Fatalf("slot-02's store is gone: %v", err)
	}
	if fi, err := os.Lstat(w.slot(1)); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the symlink itself must stay as it was: %v %v", fi, err)
	}
}

func TestReviewfixAbandonKeepsFilesIgnoredBeforeRestore(t *testing.T) {
	w := newRepoWorld(t)
	sw := w.subWorld()
	sw.write(filepath.Join(w.repo, ".gitignore"), "baseline-cache/\n")
	w.git(w.repo, "add", ".gitignore")
	w.git(w.repo, "commit", "-q", "-m", "baseline ignore")
	w.git(w.repo, "push", "-q", "origin", "main")
	data(t, w.do("assign", "feature"))
	sw.write(filepath.Join(w.slot(1), ".gitignore"), "baseline-cache/\nlocal-cache/\n")
	cache := filepath.Join(w.slot(1), "local-cache", "valuable")
	sw.write(cache, "warm payload\n")
	baseline := filepath.Join(w.slot(1), "baseline-cache", "kept")
	sw.write(baseline, "still ignored\n")
	stray := filepath.Join(w.slot(1), "stray.txt")
	sw.write(stray, "untracked, discarded\n")
	w.git(w.slot(1), "check-ignore", "local-cache/valuable")

	r := w.do("park", "1", "--discard", "--confirm", "1")
	m := wantOK(t, r)
	d := m["data"].(map[string]any)
	if got := d["discard"].([]any); len(got) != 2 || got[0] != ".gitignore" || got[1] != "stray.txt" {
		t.Fatalf("discard must list exactly what abandon drops: %v", got)
	}
	for _, f := range []string{cache, baseline} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("abandon deleted an ignored file %s: %v", f, err)
		}
	}
	if b, _ := os.ReadFile(cache); string(b) != "warm payload\n" {
		t.Fatalf("ignored file changed: %q", b)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatalf("the untracked file was not discarded: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(w.slot(1), ".gitignore")); string(b) != "baseline-cache/\n" {
		t.Fatalf(".gitignore not restored: %q", b)
	}
	warned := false
	for _, x := range m["warnings"].([]any) {
		if s, _ := x.(string); strings.Contains(s, "local-cache/valuable") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("park must say it kept a file the restored ignore rules no longer ignore: %v", m["warnings"])
	}
	ls := rows(t, w.do("ls"))
	if ls[0]["state"] != "broken" || !hasProblem(ls[0], "dirty", ".") {
		t.Fatalf("ls must show the kept file as a change: %v", ls[0])
	}
}

// originOnlyBranch makes branch exist only at origin (of the repository
// whose bare origin is origin), at a new commit on top of from, and
// returns that commit.
func (w *repoWorld) originOnlyBranch(origin, from, branch string) string {
	w.t.Helper()
	work := filepath.Join(w.root, "work-"+filepath.Base(origin)+"-"+strings.ReplaceAll(branch, "/", "-"))
	w.git(w.root, "clone", "-q", origin, work)
	w.git(work, "switch", "-q", "-c", branch, from)
	tip := w.commit(work, "only at origin: "+branch)
	w.git(work, "push", "-q", "origin", branch)
	return tip
}

func TestReviewfixAssignUsesRemoteBranch(t *testing.T) {
	t.Run("parent", func(t *testing.T) {
		w := newRepoWorld(t)
		tip := w.originOnlyBranch(w.origin, "main", "feature")
		if w.git(w.repo, "for-each-ref", "refs/remotes/origin/feature") != "" {
			t.Fatal("fixture: slot 0 already knows origin/feature")
		}
		dry := data(t, w.do("assign", "feature", "--dry-run"))
		if dry["head"] != tip || dry["start_point"].(map[string]any)["source"] != "origin_branch" {
			t.Fatalf("dry run must plan origin/feature: %v", dry)
		}
		d := data(t, w.do("assign", "feature"))
		sp := d["start_point"].(map[string]any)
		if d["head"] != tip || sp["source"] != "origin_branch" || sp["ref"] != "refs/remotes/origin/feature" {
			t.Fatalf("assign must start feature at origin/feature %s: %v", tip, d)
		}
		if got := w.git(w.slot(1), "rev-parse", "HEAD"); got != tip {
			t.Fatalf("slot HEAD %s, want %s", got, tip)
		}
		if up := w.git(w.slot(1), "branch", "--list", "--format=%(upstream)", "feature"); up != "" {
			t.Fatalf("feature must not track an upstream: %q", up)
		}
	})
	t.Run("submodule contains gitlink", func(t *testing.T) {
		w := newSubWorld(t)
		g := w.gitlink(w.repo, "HEAD", "libs/b")
		tip := w.originOnlyBranch(w.b, g, "feature")
		d := data(t, w.do("assign", "feature"))
		row := subRows(t, d)["libs/b"]
		if row["head"] != tip || row["state"] != "anchored" {
			t.Fatalf("libs/b must take origin/feature %s: %v", tip, row)
		}
		if _, head := w.head(filepath.Join(w.slot(1), "libs/b")); head != tip {
			t.Fatalf("libs/b at %s, want %s", head, tip)
		}
	})
	t.Run("submodule diverged", func(t *testing.T) {
		w := newSubWorld(t)
		g := w.gitlink(w.repo, "HEAD", "libs/b")
		w.originOnlyBranch(w.b, g+"~1", "feature")
		dry := data(t, w.do("assign", "feature", "--dry-run"))
		row := subRows(t, dry)["libs/b"]
		if row["head"] == g && row["reason"] == nil {
			t.Fatalf("dry run planned libs/b at its gitlink as if origin had no feature: %v", row)
		}
		e := wantError(t, w.do("assign", "feature"), 5, envelope.CodeAnchorConflict)
		if e["details"].(map[string]any)["member"] != "libs/b" {
			t.Fatalf("anchor_conflict must name libs/b: %v", e)
		}
		if _, err := os.Stat(filepath.Join(w.slot(1), "libs/b", ".git")); err == nil {
			if br, _ := w.head(filepath.Join(w.slot(1), "libs/b")); br == "feature" {
				t.Fatalf("libs/b was anchored despite the conflict")
			}
		}
		if br := w.git(w.slot(1), "branch", "--show-current"); br == "feature" {
			t.Fatalf("the parent switched despite the conflict")
		}
	})
}

// TestReviewfixHookPlanDetectsTargetMovement: a pre-* hook approves the
// plan it reads on stdin; when origin's default branch moves between the
// hook and the lock, the command would act on a commit the hook never saw,
// so it refuses with plan_changed before touching the worktree.
func TestReviewfixHookPlanDetectsTargetMovement(t *testing.T) {
	for _, tc := range []struct {
		verb, phase string
		setup       func(w *hookWorld)
		args        []string
		approved    func(plan map[string]any) any
	}{
		{"assign", "pre-assign", func(*hookWorld) {}, []string{"assign", "feature"},
			func(p map[string]any) any { return p["head"] }},
		{"park", "pre-park", func(w *hookWorld) { data(t, w.do("assign", "feature")) }, []string{"park", "1"},
			func(p map[string]any) any { return p["start_point"].(map[string]any)["sha"] }},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			w := newHookWorld(t)
			tc.setup(w)
			old := w.git(w.repo, "rev-parse", "HEAD")
			w.git(w.repo, "switch", "-q", "-c", "future")
			future := w.commit(w.repo, "a release the hook never saw")
			w.git(w.repo, "push", "-q", "origin", "future")
			w.git(w.repo, "switch", "-q", "main")
			capture := filepath.Join(w.root, "approved.json")
			// The hook approves, then origin's main moves before the lock.
			command := fmt.Sprintf("cat > %q; git --git-dir=%q update-ref refs/heads/main %s", capture, w.origin, future)
			w.user(hookLine(tc.phase, "policy", command))

			e := wantError(t, w.do(tc.args...), 5, envelope.CodePlanChanged)
			if e["changed"] == true {
				t.Fatalf("plan_changed must change nothing: %v", e)
			}
			b, err := os.ReadFile(capture)
			if err != nil {
				t.Fatal(err)
			}
			var pre map[string]any
			if err := json.Unmarshal(b, &pre); err != nil {
				t.Fatal(err)
			}
			if got := tc.approved(pre); got != old {
				t.Fatalf("fixture: the hook approved %v, want %s", got, old)
			}
			switch tc.verb {
			case "assign":
				if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
					t.Fatalf("plan_changed assign created the slot: %v", err)
				}
			case "park":
				if br := w.git(w.slot(1), "branch", "--show-current"); br != "feature" || w.mark(1) != "git-slot:attached\n" {
					t.Fatalf("plan_changed park changed the slot: branch %q mark %q", br, w.mark(1))
				}
			}
		})
	}
}

func TestReviewfixSubmoduleNameCannotEscapeStoreRoot(t *testing.T) {
	for _, name := range []string{"../../../../../escaped-store", "/abs/escaped-store", "libs/../../escaped-store"} {
		t.Run(name, func(t *testing.T) {
			w := newSubWorld(t)
			path := filepath.Join(w.repo, ".gitmodules")
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			w.write(path, strings.ReplaceAll(string(b), `submodule "bee"`, fmt.Sprintf("submodule %q", name)))
			w.git(w.repo, "add", ".gitmodules")
			w.git(w.repo, "commit", "-q", "-m", "hostile submodule name")
			w.git(w.repo, "push", "-q", "origin", "main")
			w.git(w.repo, "config", "submodule.active", "libs/b")

			e := wantError(t, w.do("assign", "feature"), 5, envelope.CodePreconditionFailed)
			if m, _ := e["message"].(string); !strings.Contains(m, "libs/b") {
				t.Fatalf("the refusal must name the submodule: %v", e)
			}
			if e["changed"] == true {
				t.Fatalf("refused before any write, yet changed: %v", e)
			}
			for _, escaped := range []string{filepath.Join(w.root, "escaped-store"), "/abs/escaped-store"} {
				if _, err := os.Stat(escaped); err == nil {
					t.Fatalf("a .gitmodules name wrote outside the store root: %s", escaped)
				}
			}
			if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
				t.Fatalf("the slot was created before the refusal: %v", err)
			}
		})
	}
}

func TestReviewfixAttachedRequiresAncestor(t *testing.T) {
	t.Run("diverged branch", func(t *testing.T) {
		w := newSubWorld(t)
		data(t, w.do("assign", "feature"))
		dir := filepath.Join(w.slot(1), "libs/b")
		g := w.gitlink(w.slot(1), "HEAD", "libs/b")
		w.git(dir, "switch", "-q", "--detach", g+"~1")
		other := w.commit(dir, "diverges from the recorded commit")
		w.git(dir, "branch", "-q", "-f", "feature", other)
		w.git(dir, "switch", "-q", "feature")

		ls := rows(t, w.do("ls"))[0]
		if ls["state"] != "broken" || !hasProblem(ls, "gitlink_not_in_branch", "libs/b") {
			t.Fatalf("ls must not call a diverged submodule branch attached: %v", ls)
		}
		e := wantError(t, w.do("assign", "feature"), 5, envelope.CodeAnchorConflict)
		if e["details"].(map[string]any)["member"] != "libs/b" || e["next_action"] == "" {
			t.Fatalf("anchor_conflict must name libs/b and a fix: %v", e)
		}
		if _, head := w.head(dir); head != other {
			t.Fatalf("assign moved libs/b: %s", head)
		}
	})
	t.Run("parent moved, submodules stayed", func(t *testing.T) {
		w := newSubWorld(t)
		data(t, w.do("assign", "first"))
		w.git(w.slot(1), "switch", "-q", "-c", "second")
		ls := rows(t, w.do("ls"))[0]
		var fix string
		for _, p := range ls["problems"].([]any) {
			p := p.(map[string]any)
			if p["code"] == "submodule_other_branch" && p["member"] == "libs/b" {
				fix, _ = p["next_action"].(string)
			}
		}
		if ls["state"] != "broken" || fix != "git-slot assign second" {
			t.Fatalf("ls must say libs/b is on first, with a runnable fix: %v", ls)
		}
		wantOK(t, w.do("assign", "second"))
		ls = rows(t, w.do("ls"))[0]
		if ls["state"] != "attached" {
			t.Fatalf("assign exited 0 but ls says %v", ls)
		}
		for _, m := range memberDirs(w.slot(1)) {
			if br := w.git(m.dir, "branch", "--show-current"); br != "second" {
				t.Errorf("%s is on %q, want second", m.rel, br)
			}
			if !w.has(m.dir, "refs/heads/first") {
				t.Errorf("%s lost branch first", m.rel)
			}
		}
	})
}

func TestReviewfixDiscardRestoreNoRecurse(t *testing.T) {
	w := newSubWorld(t)
	// libs/c is active in slot 0's config, but nobody can clone it: the slot
	// keeps it uninitialized.
	gone := filepath.Join(w.root, "gone.git")
	w.git(w.repo, "config", "-f", ".gitmodules", "submodule.c.path", "libs/c")
	w.git(w.repo, "config", "-f", ".gitmodules", "submodule.c.url", gone)
	link := w.git(filepath.Join(w.repo, "libs/b"), "rev-parse", "HEAD")
	w.git(w.repo, "update-index", "--add", "--cacheinfo", "160000,"+link+",libs/c")
	w.git(w.repo, "add", ".gitmodules")
	w.git(w.repo, "commit", "-q", "-m", "add libs/c, which nobody can clone")
	w.git(w.repo, "push", "-q", "origin", "main")
	w.git(w.repo, "config", "submodule.c.url", gone)
	e := wantError(t, w.do("assign", "feature"), 7, envelope.CodeSubmodulesIncomplete)
	if fmt.Sprint(e["details"].(map[string]any)["submodules_uninitialized"]) != "[libs/c]" {
		t.Fatalf("fixture: libs/c must be the uninitialized one: %v", e)
	}
	w.git(w.repo, "config", "submodule.recurse", "true")
	s := w.slot(1)
	w.write(filepath.Join(s, "libs/b", "b.txt"), "discard this\n")
	w.write(filepath.Join(s, "top.txt"), "discard this too\n")
	w.git(s, "add", "top.txt")

	wantOK(t, w.do("park", "1", "--discard", "--confirm", "1"))
	if _, err := os.Stat(filepath.Join(s, "top.txt")); !os.IsNotExist(err) {
		t.Fatalf("the staged file was not discarded: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(s, "libs/b", "b.txt")); string(b) == "discard this\n" {
		t.Fatal("libs/b's change was not discarded")
	}
	if br := w.git(s, "branch", "--show-current"); br != "" || strings.TrimSpace(w.mark(1)) != "git-slot:free" {
		t.Fatalf("the slot was not released: branch %q mark %q", br, w.mark(1))
	}
}

// incomplete asserts exit 7 with code, changed: true, data, and
// meta.complete: false: the target was reached, an attachment was not.
func incomplete(t *testing.T, r result, code envelope.Code) map[string]any {
	t.Helper()
	wantError(t, r, 7, code)
	m := envelopeOf(t, r)
	if m["changed"] != true || m["data"] == nil {
		t.Fatalf("exit 7 must carry the result and changed: true: %v", m)
	}
	if meta := m["meta"].(map[string]any); meta["complete"] != false {
		t.Fatalf("exit 7 must set meta.complete false: %v", meta)
	}
	return m["data"].(map[string]any)
}

func TestReviewfixExit7Incomplete(t *testing.T) {
	t.Run("post hooks", func(t *testing.T) {
		w := newHookWorld(t)
		w.project(hookLine("post-assign", "a", w.cmd("post-assign", 2)), hookLine("post-park", "p", w.cmd("post-park", 3)), hookLine("post-remove", "r", w.cmd("post-remove", 4)))
		w.approveAll()
		incomplete(t, w.do("assign", "feat"), envelope.CodeHookFailed)
		incomplete(t, w.do("park", "feat"), envelope.CodeHookFailed)
		incomplete(t, w.do("remove", "1", "--confirm", "1"), envelope.CodeHookFailed)
	})
	t.Run("park keeps a branch that moved", func(t *testing.T) {
		w := newRepoWorld(t)
		data(t, w.do("assign", "feature"))
		root := w.git(w.repo, "rev-list", "--max-parents=0", "HEAD")
		// A post-checkout hook moves feature away from the tip park checked,
		// right after park detaches the slot.
		hook := filepath.Join(w.repo, ".git", "hooks", "post-checkout")
		(&subWorld{repoWorld: w}).write(hook, "#!/bin/sh\ngit update-ref refs/heads/feature "+root+"\n")
		if err := os.Chmod(hook, 0o755); err != nil {
			t.Fatal(err)
		}
		w.commit(w.slot(1), "delivered")
		w.git(w.slot(1), "push", "-q", "origin", "feature")
		d := incomplete(t, w.do("park", "feature"), envelope.CodeGitFailed)
		if d["slot"] != float64(1) || d["outcome"] != "deliver" {
			t.Fatalf("data must be the park result: %v", d)
		}
		if got := w.git(w.repo, "rev-parse", "refs/heads/feature"); got != root {
			t.Fatalf("feature was deleted although it moved: %s", got)
		}
		if row := rows(t, w.do("ls"))[0]; row["state"] != "free" {
			t.Fatalf("the slot is released: %v", row)
		}
	})
}

// TestReviewfixShellInitSetE runs the bash/zsh wrapper in real shells under
// set -e: a failing git-slot must still have its temp file removed and its
// exit code returned; shell functions named mktemp, cat, or rm must not
// replace the commands; a trailing / in $TMPDIR must not double the slash.
func TestReviewfixShellInitSetE(t *testing.T) {
	const stub = `#!/bin/sh
printf '%s\n' "${GIT_SLOT_CD_FILE:-}" >> "$STUB_LOG"
case "$1" in
  assign) printf '%s' "$STUB_ROOT/slot-07" > "$GIT_SLOT_CD_FILE" ;;
  fail) exit 3 ;;
esac
exit 0
`
	const scene = `set -u
. "$INIT"
mktemp() { printf '%s\n' "$STUB_ROOT/shadow-mktemp"; }
cat() { printf 'shadow-cat'; }
rm() { :; }
cd "$START"
( set -e; slot fail x; echo unreachable )
echo "fail rc=$? left=$(ls -A "$TMPDIR" | wc -l | tr -d ' ')"
( set -e; slot assign y; echo "assign pwd=$PWD" )
echo "assign rc=$? left=$(ls -A "$TMPDIR" | wc -l | tr -d ' ')"
`
	ran := 0
	for _, s := range sessions(t) {
		if s.init == "fish" {
			continue
		}
		ran++
		t.Run(s.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range []string{"bin", "start", "slot-07", "tmp"} {
				if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			files := map[string]string{"bin/git-slot": stub, "init": shellInit(t, s.init), "scene": scene}
			for name, body := range files {
				if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			log := filepath.Join(root, "cdfile.log")
			cmd := exec.Command(s.argv[0], append(s.argv[1:], filepath.Join(root, "scene"))...)
			cmd.Env = []string{
				"PATH=" + filepath.Join(root, "bin") + ":/usr/bin:/bin",
				"HOME=" + root, "TMPDIR=" + filepath.Join(root, "tmp") + "/",
				"INIT=" + filepath.Join(root, "init"), "START=" + filepath.Join(root, "start"),
				"STUB_ROOT=" + root, "STUB_LOG=" + log,
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("session: %v\n%s", err, out)
			}
			for _, want := range []string{
				"fail rc=3 left=0",
				"assign pwd=" + filepath.Join(root, "slot-07"),
				"assign rc=0 left=0",
			} {
				if !strings.Contains(string(out), want+"\n") {
					t.Errorf("want line %q in:\n%s", want, out)
				}
			}
			b, _ := os.ReadFile(log)
			for _, f := range strings.Fields(string(b)) {
				if !strings.HasPrefix(f, filepath.Join(root, "tmp")+"/git-slot-cd.") || strings.Contains(f, "//") {
					t.Errorf("cd file %q is not a single-slash temp file under $TMPDIR", f)
				}
			}
		})
	}
	if ran == 0 {
		t.Skip("neither bash nor zsh is installed")
	}
}

// TestReviewfixDryRunCreatesNoLockFiles: a preview writes nothing, not
// even the lock files and their directory.
func TestReviewfixDryRunCreatesNoLockFiles(t *testing.T) {
	w := newRepoWorld(t)
	locks := filepath.Join(w.repo, ".git", "git-slot")
	data(t, w.do("assign", "feature", "--dry-run"))
	if _, err := os.Stat(locks); !os.IsNotExist(err) {
		t.Fatalf("assign --dry-run created %s: %v", locks, err)
	}
	data(t, w.do("assign", "feature"))
	data(t, w.do("assign", "other"))
	w.release(2, "other")
	// Lock files are never removed while git-slot runs; with none running,
	// deleting them by hand is safe and lets the next previews show theirs.
	if err := os.RemoveAll(locks); err != nil {
		t.Fatal(err)
	}
	data(t, w.do("assign", "third", "--dry-run"))
	data(t, w.do("park", "feature", "--dry-run"))
	data(t, w.do("remove", "2", "--dry-run"))
	if _, err := os.Stat(locks); !os.IsNotExist(err) {
		t.Fatalf("a dry run created %s: %v", locks, err)
	}
}

// TestReviewfixAssignExit7HandsOffCd: assign that holds the branch but
// could not clone a submodule (exit 7) still hands the slot's path to the
// slot shell function.
func TestReviewfixAssignExit7HandsOffCd(t *testing.T) {
	w := newSubWorld(t)
	gone := filepath.Join(w.root, "gone.git")
	w.git(w.repo, "config", "-f", ".gitmodules", "submodule.c.path", "libs/c")
	w.git(w.repo, "config", "-f", ".gitmodules", "submodule.c.url", gone)
	link := w.git(filepath.Join(w.repo, "libs/b"), "rev-parse", "HEAD")
	w.git(w.repo, "update-index", "--add", "--cacheinfo", "160000,"+link+",libs/c")
	w.git(w.repo, "add", ".gitmodules")
	w.git(w.repo, "commit", "-q", "-m", "add libs/c, which nobody can clone")
	w.git(w.repo, "push", "-q", "origin", "main")
	w.git(w.repo, "config", "submodule.c.url", gone)
	cd := filepath.Join(w.root, "cd-file")
	w.write(cd, "")
	w.env["GIT_SLOT_CD_FILE"] = cd
	wantError(t, w.do("assign", "feature"), 7, envelope.CodeSubmodulesIncomplete)
	if b, _ := os.ReadFile(cd); string(b) != w.slot(1) {
		t.Fatalf("exit 7 assign must hand off %s, cd file holds %q", w.slot(1), b)
	}
}

// TestReviewfixRemoveProvesHandClonedSubmodule: a submodule directory that
// holds its own .git directory (a hand clone, not a store under modules/)
// is emptied with the slot, so its refs are proven like a store's.
func TestReviewfixRemoveProvesHandClonedSubmodule(t *testing.T) {
	for _, inactive := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "inactive"}[inactive], func(t *testing.T) {
			w := parkedSubWorld(t)
			dir := filepath.Join(w.slot(1), "libs/b")
			g := w.git(dir, "rev-parse", "HEAD")
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			w.git(w.root, "clone", "-q", w.b, dir)
			w.git(dir, "switch", "-q", "--detach", g)
			w.write(filepath.Join(dir, "x.txt"), "only here\n")
			w.git(dir, "add", "x.txt")
			unique := w.commit(dir, "unique")
			w.git(dir, "tag", "keep", unique)
			w.git(dir, "switch", "-q", "--detach", g)
			if inactive {
				w.git(w.repo, "config", "submodule.bee.active", "false")
			}
			e := wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodePreconditionFailed)
			if e["details"].(map[string]any)["member"] != "libs/b" {
				t.Fatalf("the refusal must name libs/b: %v", e)
			}
			if !hasObject(dir, unique) {
				t.Fatalf("remove destroyed tagged commit %s in a hand-cloned submodule", unique)
			}
		})
	}
}

// --- s8 review round 2 ---

func TestReviewfixLegitimateCleanSubmoduleRemove(t *testing.T) {
	w := parkedSubWorld(t)
	d := wantOK(t, w.do("remove", "1", "--confirm", "1"))["data"].(map[string]any)
	if d["changed"] != true {
		t.Fatalf("remove: %v", d)
	}
	if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
		t.Fatalf("slot 1 survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.repo, ".git", "modules", "bee", "HEAD")); err != nil {
		t.Fatalf("slot 0's store went with the slot: %v", err)
	}
}

func TestReviewfixReattachRefusesSymlinkedStore(t *testing.T) {
	w := parkedSubWorld(t)
	checkout := filepath.Join(w.slot(1), "libs/b")
	store := w.store(1, "bee")
	external := filepath.Join(w.root, "external-store")
	if err := os.Rename(store, external); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, store); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(checkout); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	w.git(w.repo, "--git-dir="+external, "config", "core.worktree", checkout)
	before, err := os.ReadFile(filepath.Join(external, "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	e := wantError(t, w.do("assign", "next"), 5, envelope.CodePreconditionFailed)
	if m, _ := e["message"].(string); !strings.Contains(m, "symlink") {
		t.Fatalf("the refusal must name the symlink: %v", e)
	}
	after, _ := os.ReadFile(filepath.Join(external, "HEAD"))
	if string(before) != string(after) {
		t.Fatalf("assign wrote through the symlinked store: HEAD %q -> %q", before, after)
	}
	if _, err := os.Lstat(filepath.Join(checkout, ".git")); err == nil {
		t.Fatal("assign wrote a gitfile pointing at the symlinked store")
	}
}

func TestReviewfixParkRejectsUnpublishedReleaseGitlink(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feature"))
	b := filepath.Join(w.slot(1), "libs/b")
	old := w.git(b, "rev-parse", "HEAD")
	future := w.commit(b, "unpublished release target")
	// feature stays at old, which origin has; only future is unpublished.
	w.git(b, "switch", "-q", "--detach", old)
	w.git(b, "update-ref", "refs/heads/feature", old, future)
	w.git(b, "switch", "-q", "feature")
	pc := filepath.Join(w.root, "release-parent")
	w.git(w.root, "clone", "-q", w.origin, pc)
	w.git(pc, "update-index", "--cacheinfo", "160000,"+future+",libs/b")
	w.git(pc, "commit", "-q", "-m", "origin's main records an unpublished libs/b commit")
	w.git(pc, "push", "-q", "origin", "main")

	e := wantError(t, w.do("park", "1"), 5, envelope.CodeUnpushedCommits)
	var reason string
	for _, m := range e["details"].(map[string]any)["members"].([]any) {
		if m := m.(map[string]any); m["member"] == "libs/b" {
			reason, _ = m["reason"].(string)
		}
	}
	if !strings.Contains(reason, "no origin ref") {
		t.Fatalf("libs/b must be refused for its unpublished release target: %v", e)
	}
	if br := w.git(b, "branch", "--show-current"); br != "feature" {
		t.Fatalf("park moved libs/b: %q", br)
	}
	// An abandon is not blocked by it.
	wantOK(t, w.do("park", "1", "--discard", "--confirm", "1"))
}

func TestReviewfixAttachedProblemsErrorNoPanic(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feature"))
	b := filepath.Join(w.slot(1), "libs/b")
	mid := w.commit(b, "between the gitlink and the tip")
	w.commit(b, "tip")
	gitDir := w.git(b, "rev-parse", "--absolute-git-dir")
	obj := filepath.Join(gitDir, "objects", mid[:2], mid[2:])
	if err := os.Chmod(obj, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(obj, []byte("corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := wantError(t, w.do("ls"), 1, envelope.CodeGitFailed)
	if m, _ := e["message"].(string); strings.Contains(m, "crashed") {
		t.Fatalf("ls panicked: %v", e)
	}
}

func TestReviewfixDiscardAfterSubmoduleAmend(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat-amend"))
	s := w.slot(1)
	b := filepath.Join(s, "libs/b")
	w.write(filepath.Join(b, "s2.txt"), "s2\n")
	w.git(b, "add", "s2.txt")
	w.commit(b, "s2")
	w.git(s, "add", "libs/b")
	w.commit(s, "record s2")
	w.git(b, "commit", "-q", "--amend", "-m", "s2 amended")
	ls := rows(t, w.do("ls"))[0]
	if !hasProblem(ls, "gitlink_not_in_branch", "libs/b") {
		t.Fatalf("fixture: %v", ls)
	}
	wantError(t, w.do("park", "1"), 5, envelope.CodeSlotNotFree)
	wantOK(t, w.do("park", "1", "--discard", "--confirm", "1"))
	if ls := rows(t, w.do("ls"))[0]; ls["state"] != "free" {
		t.Fatalf("abandon must release the slot: %v", ls)
	}
}

// tagOnlyCommit makes a commit in libs/b's origin that only tag v2.0
// reaches (no branch), pins origin's main to it, and returns it.
func (w *subWorld) tagOnlyCommit() string {
	w.t.Helper()
	work := filepath.Join(w.root, "b-tag-work")
	w.git(w.root, "clone", "-q", w.b, work)
	w.git(work, "switch", "-q", "--detach")
	w.write(filepath.Join(work, "release.txt"), "2.0\n")
	w.git(work, "add", "release.txt")
	tagged := w.commit(work, "release 2.0, only tagged")
	w.git(work, "tag", "v2.0")
	w.git(work, "push", "-q", "origin", "v2.0")
	w.git(filepath.Join(w.repo, "libs/b"), "fetch", "-q", "origin", "tag", "v2.0")
	w.git(filepath.Join(w.repo, "libs/b"), "switch", "-q", "--detach", tagged)
	w.git(w.repo, "add", "libs/b")
	w.commit(w.repo, "pin libs/b to v2.0")
	w.git(w.repo, "push", "-q", "origin", "main")
	return tagged
}

func TestReviewfixTagOnlyUpstreamNotUnpushed(t *testing.T) {
	w := newSubWorld(t)
	tagged := w.tagOnlyCommit()
	data(t, w.do("assign", "fix-doc"))
	s := w.slot(1)
	if _, head := w.head(filepath.Join(s, "libs/b")); head != tagged {
		t.Fatalf("fixture: libs/b at %s, want %s", head, tagged)
	}
	w.write(filepath.Join(s, "doc.txt"), "a parent-only change\n")
	w.git(s, "add", "doc.txt")
	w.commit(s, "doc")
	w.git(s, "push", "-q", "origin", "fix-doc")
	m := wantOK(t, w.do("park", "fix-doc"))
	for _, mm := range m["data"].(map[string]any)["members"].([]any) {
		if mm := mm.(map[string]any); mm["delivered"] == "" {
			t.Fatalf("%v reads undelivered", mm)
		}
	}
}

func TestReviewfixRemoveAcceptsUpstreamTags(t *testing.T) {
	w := newSubWorld(t)
	w.tagOnlyCommit()
	// A tag of a blob (like git's junio-gpg-pub) at libs/b's origin.
	work := filepath.Join(w.root, "b-tag-work")
	blob := w.git(work, "hash-object", "-w", "release.txt")
	w.git(work, "tag", "gpg-pub", blob)
	w.git(work, "push", "-q", "origin", "gpg-pub")
	w.git(filepath.Join(w.repo, "libs/b"), "fetch", "-q", "origin", "tag", "gpg-pub")
	data(t, w.do("assign", "t"))
	sub := filepath.Join(w.slot(1), "libs/b")
	w.git(sub, "fetch", "-q", "origin", "tag", "gpg-pub")
	w.git(sub, "fetch", "-q", "origin", "tag", "v2.0")
	data(t, w.do("park", "t"))
	wantOK(t, w.do("remove", "1", "--confirm", "1"))

	// A blob tag no other copy has is still refused.
	w2 := newSubWorld(t)
	data(t, w2.do("assign", "t"))
	sub2 := filepath.Join(w2.slot(1), "libs/b")
	w2.write(filepath.Join(w2.root, "only-here"), "only here\n")
	blob2 := w2.git(sub2, "hash-object", "-w", filepath.Join(w2.root, "only-here"))
	w2.git(sub2, "tag", "local-blob", blob2)
	data(t, w2.do("park", "t"))
	wantError(t, w2.do("remove", "1", "--confirm", "1"), 5, envelope.CodePreconditionFailed)
}

// --- s8 review round 3 ---

func TestReviewfixFetchTagsKeepsOtherRemote(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feature"))
	b := filepath.Join(w.slot(1), "libs/b")
	old := w.git(b, "rev-parse", "HEAD")
	// A remote named origin-tags whose tracking ref is the only name left
	// for a commit.
	w.git(b, "switch", "-q", "-c", "personal")
	w.write(filepath.Join(b, "unique-work.txt"), "only here\n")
	w.git(b, "add", "unique-work.txt")
	unique := w.commit(b, "only the other remote's ref keeps this")
	w.git(b, "switch", "-q", "feature")
	backup := filepath.Join(w.root, "other-origin.git")
	w.git(w.root, "init", "-q", "--bare", backup)
	w.git(b, "remote", "add", "origin-tags", backup)
	w.git(b, "push", "-q", "origin-tags", "personal:release")
	w.git(b, "fetch", "-q", "origin-tags")
	w.git(backup, "update-ref", "-d", "refs/heads/release")
	w.git(b, "branch", "-q", "-D", "personal")
	w.git(w.b, "tag", "release", old)
	refs := func() string { return w.git(b, "for-each-ref", "--format=%(refname) %(objectname)") }

	before := refs()
	data(t, w.do("park", "1", "--dry-run"))
	if after := refs(); after != before {
		t.Fatalf("a dry run fetched:\n%s\n->\n%s", before, after)
	}
	wantOK(t, w.do("park", "1"))
	if got := w.git(b, "rev-parse", "refs/remotes/origin-tags/release"); got != unique {
		t.Fatalf("park's fetch overwrote remote origin-tags' ref: %s -> %s", unique, got)
	}
	if got := w.git(b, "rev-parse", "refs/git-slot/origin-tags/release"); got != old {
		t.Fatalf("origin's tag must land in git-slot's own namespace: %s", got)
	}
}

func TestReviewfixAssignChecksStoreBeforeAnchor(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feature"))
	s := w.slot(1)
	// keep-subs (origin) declares the submodules; origin's main drops them.
	w.git(w.repo, "push", "-q", "origin", "main:keep-subs")
	pc := filepath.Join(w.root, "drop-parent")
	w.git(w.root, "clone", "-q", w.origin, pc)
	w.git(pc, "rm", "-q", "libs/a", "libs/b")
	w.commit(pc, "drop the submodules")
	w.git(pc, "push", "-q", "origin", "main")
	// Release slot 1 by hand onto the new main: the submodule checkouts
	// stay as orphan dirs, each on a branch of its own.
	w.git(s, "fetch", "-q", "origin")
	for _, rel := range []string{"libs/a", "libs/a/deep/n", "libs/b"} {
		w.git(filepath.Join(s, rel), "branch", "-q", "-m", "feature", "side")
	}
	w.git(s, "switch", "-q", "--detach", "origin/main")
	w.git(w.repo, "branch", "-q", "-D", "feature")
	w.git(w.repo, "worktree", "unlock", s)
	w.git(w.repo, "worktree", "lock", "--reason", "git-slot:free", s)
	if ls := rows(t, w.do("ls"))[0]; ls["state"] != "free" {
		t.Fatalf("fixture: %v", ls)
	}
	// The slot's modules/ becomes a symlink to a repository outside it.
	mods := filepath.Join(w.repo, ".git", "worktrees", "slot-01", "modules")
	external := filepath.Join(w.root, "external-modules")
	if err := os.Rename(mods, external); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, mods); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		var out []string
		for _, store := range []string{"bee", "libs/a", "libs/a/modules/deep/n"} {
			dir := filepath.Join(external, store)
			head, err := os.ReadFile(filepath.Join(dir, "HEAD"))
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, store+" "+string(head), w.git(w.root, "--git-dir="+dir, "for-each-ref", "--format=%(refname) %(objectname)"))
		}
		return strings.Join(out, "\n")
	}
	before := snapshot()
	e := wantError(t, w.do("assign", "keep-subs"), 5, envelope.CodePreconditionFailed)
	if e["changed"] == true {
		t.Fatalf("the refusal must come before any write: %v", e)
	}
	if after := snapshot(); after != before {
		t.Fatalf("assign wrote into the external repository:\n%s\n->\n%s", before, after)
	}
}
