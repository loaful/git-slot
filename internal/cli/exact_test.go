package cli

import (
	"fmt"
	"os"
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
