package cli

import (
	"os"
	"os/exec"
	"path/filepath"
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
