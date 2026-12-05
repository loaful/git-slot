package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
)

// Exact delivery (goal OWL-37 07): an unpushed branch counts as delivered
// only when its commits are in the release target, or when the target
// holds the identical entry for every path the branch changed since its
// one merge base with it, and that change is not empty.

func writeExact(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// commitFiles writes files in dir and commits them.
func (w *repoWorld) commitFiles(dir, msg string, files map[string]string) string {
	w.t.Helper()
	for p, body := range files {
		writeExact(w.t, filepath.Join(dir, p), body)
	}
	w.git(dir, "add", "-A")
	w.git(dir, "commit", "-q", "--allow-empty", "-m", msg)
	return w.git(dir, "rev-parse", "HEAD")
}

// wantKept asserts park refuses unpushed_commits for the parent and
// leaves the slot exactly as it was.
func (w *repoWorld) wantKept(t *testing.T, target string) {
	t.Helper()
	before := w.snapshot(1, w.slot(1))
	e := wantError(t, w.do("park", target), 5, envelope.CodeUnpushedCommits)
	d, _ := e["details"].(map[string]any)
	members, _ := d["members"].([]any)
	if len(members) == 0 || members[0].(map[string]any)["member"] != "." {
		t.Fatalf("unpushed_commits does not name the parent: %v", e)
	}
	if got := w.snapshot(1, w.slot(1)); got != before {
		t.Fatalf("a refused park changed the slot:\n%s\nwant\n%s", got, before)
	}
}

// TestSquashWhitespacePairIsKept: the branch sets value = "a b", origin's
// main took value = "ab". A whitespace-blind patch-id calls the two one
// change; the bytes "a b" are on no branch, so park keeps the slot.
func TestSquashWhitespacePairIsKept(t *testing.T) {
	w := newRepoWorld(t)
	w.commitFiles(w.repo, "config", map[string]string{"cfg.txt": "value = \"x\"\n"})
	w.git(w.repo, "push", "-q", "origin", "main")
	data(t, w.do("assign", "feat"))
	w.commitFiles(w.slot(1), "spaced value", map[string]string{"cfg.txt": "value = \"a b\"\n"})
	w.commitFiles(w.repo, "squash feat (whitespace lost)", map[string]string{"cfg.txt": "value = \"ab\"\n"})
	w.git(w.repo, "push", "-q", "origin", "main")
	w.wantKept(t, "feat")
}

// TestSquashMergeDriverRepositoryIsKept: a merge driver that keeps main's
// side made origin's squash drop the branch's version of cfg.txt. Park
// keeps the slot, and judging delivery never runs the driver.
func TestSquashMergeDriverRepositoryIsKept(t *testing.T) {
	w := newRepoWorld(t)
	marker := filepath.Join(w.root, "driver-ran")
	w.git(w.repo, "config", "merge.keepside.driver", fmt.Sprintf("touch '%s'", marker))
	w.commitFiles(w.repo, "attributes", map[string]string{".gitattributes": "cfg.txt merge=keepside\n", "cfg.txt": "base\n"})
	w.git(w.repo, "push", "-q", "origin", "main")
	data(t, w.do("assign", "feat"))
	w.commitFiles(w.slot(1), "topic", map[string]string{"cfg.txt": "topic\n", "new.txt": "new\n"})
	w.commitFiles(w.repo, "main side", map[string]string{"cfg.txt": "main\n"})
	w.git(w.repo, "merge", "-q", "--squash", "feat")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("fixture: the squash merge must run the driver: %v", err)
	}
	w.git(w.repo, "commit", "-q", "-m", "squash feat (driver kept main's cfg.txt)")
	if got := w.git(w.repo, "show", "HEAD:cfg.txt"); got != "main" {
		t.Fatalf("fixture: origin's cfg.txt is %q", got)
	}
	w.git(w.repo, "push", "-q", "origin", "main")
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	w.wantKept(t, "feat")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("judging delivery ran the merge driver: %v", err)
	}
}

// TestSquashEmptyAndRevertedBranchesAreKept: unpushed commits whose net
// change is empty prove nothing about delivery.
func TestSquashEmptyAndRevertedBranchesAreKept(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		w := newRepoWorld(t)
		data(t, w.do("assign", "feat"))
		w.commit(w.slot(1), "an empty commit")
		w.wantKept(t, "feat")
	})
	t.Run("reverted", func(t *testing.T) {
		w := newRepoWorld(t)
		data(t, w.do("assign", "feat"))
		w.commitFiles(w.slot(1), "add", map[string]string{"f.txt": "f\n"})
		w.git(w.slot(1), "revert", "--no-edit", "HEAD")
		w.wantKept(t, "feat")
	})
}

// TestSquashExactContentIsDelivered: a squash of the branch, after an
// unrelated commit and with a later unrelated change, holds every path the
// branch changed byte for byte (a binary file and an executable bit
// included), so park releases the slot.
func TestSquashExactContentIsDelivered(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "feat"))
	s := w.slot(1)
	w.commitFiles(s, "one", map[string]string{"f.txt": "one\n", "b.bin": "\x00\x01\x02"})
	if err := os.Chmod(filepath.Join(s, "f.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	tip := w.commitFiles(s, "two", map[string]string{"g.txt": "two\n"})
	w.commitFiles(w.repo, "unrelated", map[string]string{"other.txt": "x\n"})
	w.git(w.repo, "merge", "-q", "--squash", "feat")
	w.git(w.repo, "commit", "-q", "-m", "squash feat")
	w.commitFiles(w.repo, "later", map[string]string{"other.txt": "y\n"})
	w.git(w.repo, "push", "-q", "origin", "main")

	res := data(t, w.do("park", "feat"))
	m := res["members"].([]any)[0].(map[string]any)
	if m["delivered"] != "squash" || m["tip"] != tip || res["changed"] != true {
		t.Fatalf("exact squash: %v", res)
	}
}

// TestSquashChangedAgainAfterTheSquashIsKept: origin squashed the branch,
// then changed one of its files again. The target no longer holds that
// entry, so the rule cannot tell the squash from a different change; the
// slot is kept (abandon it with --discard once checked).
func TestSquashChangedAgainAfterTheSquashIsKept(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "feat"))
	w.commitFiles(w.slot(1), "feature", map[string]string{"f.txt": "feature\n"})
	w.git(w.repo, "merge", "-q", "--squash", "feat")
	w.git(w.repo, "commit", "-q", "-m", "squash feat")
	w.commitFiles(w.repo, "edit it again", map[string]string{"f.txt": "feature, edited\n"})
	w.git(w.repo, "push", "-q", "origin", "main")
	w.wantKept(t, "feat")
}

// TestSquashDeletedFileBecameDirectoryIsKept: the branch deleted file p;
// origin's main holds a directory at p. A tree at p is not p's absence, so
// park keeps the slot.
func TestSquashDeletedFileBecameDirectoryIsKept(t *testing.T) {
	w := newRepoWorld(t)
	w.commitFiles(w.repo, "p is a file", map[string]string{"p": "file\n"})
	w.git(w.repo, "push", "-q", "origin", "main")
	data(t, w.do("assign", "feat"))
	w.git(w.slot(1), "rm", "-q", "p")
	w.commit(w.slot(1), "drop p")
	w.git(w.repo, "rm", "-q", "p")
	w.commitFiles(w.repo, "p is a directory", map[string]string{"p/child": "child\n"})
	w.git(w.repo, "push", "-q", "origin", "main")
	w.wantKept(t, "feat")
}

// TestSquashPartialCloneProofFetchesNothing: in a partial clone that lacks
// the trees of origin's main, judging delivery fetches no object (not even
// for --dry-run) and refuses instead of guessing; the slot is unchanged.
func TestSquashPartialCloneProofFetchesNothing(t *testing.T) {
	w := newRepoWorld(t)
	w.git(w.origin, "config", "uploadpack.allowFilter", "true")
	w.git(w.origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	if err := os.RemoveAll(w.repo); err != nil {
		t.Fatal(err)
	}
	w.git(w.root, "clone", "-q", "--filter=tree:0", "file://"+w.origin, w.repo)
	data(t, w.do("assign", "feat"))
	w.commitFiles(w.slot(1), "feature", map[string]string{"f.txt": "f\n"})
	other := filepath.Join(w.root, "other")
	w.git(w.root, "clone", "-q", w.origin, other)
	w.commitFiles(other, "advance", map[string]string{"g.txt": "g\n"})
	w.git(other, "push", "-q", "origin", "main")
	w.git(w.repo, "fetch", "-q", "origin")
	tree := w.git(other, "rev-parse", "HEAD^{tree}")
	missing := func() bool {
		cmd := exec.Command("git", "-C", w.repo, "cat-file", "-e", tree)
		cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
		return cmd.Run() != nil
	}
	if !missing() {
		t.Fatal("fixture: the partial clone must lack origin main's tree")
	}
	before := w.snapshot(1, w.slot(1))
	for _, argv := range [][]string{{"park", "feat", "--dry-run"}, {"park", "feat"}} {
		r := w.do(argv...)
		if r.code == 0 {
			t.Fatalf("%v released a slot it could not prove: %s", argv, r.out)
		}
		if !missing() {
			t.Fatalf("%v fetched origin main's tree", argv)
		}
		if got := w.snapshot(1, w.slot(1)); got != before {
			t.Fatalf("%v changed the slot:\n%s", argv, got)
		}
	}
}

// TestSquashLocalObjectReplacementIsIgnored: a local replace ref makes
// origin's main look like it holds the branch's bytes; origin's own object
// does not. Delivery reads the original objects, so park keeps the slot.
func TestSquashLocalObjectReplacementIsIgnored(t *testing.T) {
	w := newRepoWorld(t)
	base := w.git(w.repo, "rev-parse", "HEAD")
	data(t, w.do("assign", "feat"))
	w.commitFiles(w.slot(1), "topic", map[string]string{"config": "topic only\n"})
	target := w.commitFiles(w.repo, "different", map[string]string{"config": "different bytes\n"})
	w.git(w.repo, "push", "-q", "origin", "main")
	w.git(w.repo, "switch", "-q", "-c", "synthetic", base)
	synthetic := w.commitFiles(w.repo, "synthetic", map[string]string{"config": "topic only\n", "extra.txt": "x\n"})
	w.git(w.repo, "switch", "-q", "main")
	w.git(w.repo, "replace", target, synthetic)
	if got := w.git(w.repo, "show", target+":config"); got != "topic only" {
		t.Fatalf("fixture: the replacement must show the branch's bytes, got %q", got)
	}
	w.wantKept(t, "feat")
}

// TestSquashSubmoduleTargetProofFetchesNothing: a partial clone with
// submodules lacks the tree of origin's new main. Resolving what that
// commit records for each submodule fetches nothing, not even for
// --dry-run, and refuses instead of guessing.
func TestSquashSubmoduleTargetProofFetchesNothing(t *testing.T) {
	w := newSubWorld(t)
	w.git(w.origin, "config", "uploadpack.allowFilter", "true")
	w.git(w.origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	if err := os.RemoveAll(w.repo); err != nil {
		t.Fatal(err)
	}
	w.git(w.root, "clone", "-q", "--filter=tree:0", "file://"+w.origin, w.repo)
	w.git(w.repo, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive", "-q")
	data(t, w.do("assign", "feat"))
	other := filepath.Join(w.root, "other")
	w.git(w.root, "clone", "-q", w.origin, other)
	w.commitFiles(other, "advance", map[string]string{"g.txt": "g\n"})
	w.git(other, "push", "-q", "origin", "main")
	w.git(w.repo, "fetch", "-q", "--no-recurse-submodules", "origin")
	tree := w.git(other, "rev-parse", "HEAD^{tree}")
	missing := func() bool {
		cmd := exec.Command("git", "-C", w.repo, "cat-file", "-e", tree)
		cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
		return cmd.Run() != nil
	}
	if !missing() {
		t.Fatal("fixture: the partial clone must lack origin main's tree")
	}
	before := w.snapshot(1, w.slot(1))
	r := w.do("park", "feat", "--dry-run")
	if r.code == 0 {
		t.Fatalf("a dry run planned on a tree it could not read: %s", r.out)
	}
	if !missing() {
		t.Fatal("the dry run fetched origin main's tree")
	}
	if got := w.snapshot(1, w.slot(1)); got != before {
		t.Fatalf("the dry run changed the slot:\n%s", got)
	}
}

// TestSquashSubmoduleReplacedReleaseCommitIsRefused: a local replace ref
// makes origin's main show another gitlink for libs/b. Park proves
// delivery against what origin's commit records, and since the release
// checkout would show something else, it refuses and changes nothing.
func TestSquashSubmoduleReplacedReleaseCommitIsRefused(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	// The parent's own work is published, so its checkout is its commit,
	// which no replacement touches.
	w.commitFiles(w.slot(1), "parent work", map[string]string{"p.txt": "p\n"})
	w.git(w.slot(1), "push", "-q", "origin", "feat")
	target := w.git(w.repo, "rev-parse", "origin/main")
	sub := filepath.Join(w.repo, "libs", "b")
	w.git(w.repo, "switch", "-q", "-c", "synthetic")
	w.git(sub, "switch", "-q", "--detach", "HEAD~1")
	w.git(w.repo, "add", "libs/b")
	w.commit(w.repo, "older libs/b")
	synthetic := w.git(w.repo, "rev-parse", "HEAD")
	w.git(w.repo, "replace", target, synthetic)
	before := w.snapshot(1, w.slot(1), filepath.Join(w.slot(1), "libs", "b"))
	e := wantError(t, w.do("park", "feat"), 5, envelope.CodePreconditionFailed)
	if d, _ := e["details"].(map[string]any); d == nil || d["path"] != "libs/b" {
		t.Fatalf("details: %v", e)
	}
	if got := w.snapshot(1, w.slot(1), filepath.Join(w.slot(1), "libs", "b")); got != before {
		t.Fatalf("a refused park changed the slot:\n%s", got)
	}
}

// TestSquashSubmoduleShownGitlinksFetchNothing: a local replace ref points
// origin's main at a commit whose tree a partial clone lacks. Checking
// that the checkout would show what park proved reads that view too, and
// fetches nothing for it, not even for --dry-run.
func TestSquashSubmoduleShownGitlinksFetchNothing(t *testing.T) {
	w := newSubWorld(t)
	w.git(w.origin, "config", "uploadpack.allowFilter", "true")
	w.git(w.origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	if err := os.RemoveAll(w.repo); err != nil {
		t.Fatal(err)
	}
	w.git(w.root, "clone", "-q", "--filter=tree:0", "file://"+w.origin, w.repo)
	w.git(w.repo, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive", "-q")
	data(t, w.do("assign", "feat"))
	w.commitFiles(w.slot(1), "parent work", map[string]string{"p.txt": "p\n"})
	other := filepath.Join(w.root, "other")
	w.git(w.root, "clone", "-q", w.origin, other)
	w.git(other, "switch", "-q", "-c", "side")
	w.commitFiles(other, "side", map[string]string{"s.txt": "s\n"})
	w.git(other, "push", "-q", "origin", "side")
	w.git(w.repo, "fetch", "-q", "--no-recurse-submodules", "origin")
	side := w.git(w.repo, "rev-parse", "origin/side")
	tree := w.git(other, "rev-parse", "HEAD^{tree}")
	missing := func() bool {
		cmd := exec.Command("git", "-C", w.repo, "cat-file", "-e", tree)
		cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
		return cmd.Run() != nil
	}
	w.git(w.repo, "replace", w.git(w.repo, "rev-parse", "origin/main"), side)
	if !missing() {
		t.Fatal("fixture: the partial clone must lack the replacement's tree")
	}
	before := w.snapshot(1, w.slot(1))
	if r := w.do("park", "feat", "--dry-run"); r.code == 0 {
		t.Fatalf("a dry run planned on a view it could not read: %s", r.out)
	}
	if !missing() {
		t.Fatal("the dry run fetched the replacement's tree")
	}
	if got := w.snapshot(1, w.slot(1)); got != before {
		t.Fatalf("the dry run changed the slot:\n%s", got)
	}
}
