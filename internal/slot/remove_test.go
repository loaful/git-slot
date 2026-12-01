package slot

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
)

func TestSubmoduleTeardownGuardRefusesSymlinksAndEscapes(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "libs", "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := insideWithoutSymlinks(root, filepath.Join(root, "libs", "a")); err != nil {
		t.Fatalf("plain path refused: %v", err)
	}
	for _, bad := range []string{
		filepath.Join(root, "link", "a"), filepath.Join(root, "link"),
		root, filepath.Dir(root), filepath.Join(root, "..", "x"), outside,
	} {
		if err := insideWithoutSymlinks(root, bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// TestSubmoduleRemoveUnclonedDirProof: an uncloned submodule's path may be
// absent or an empty directory; files in it, a file in its place, or a
// symlink (even to an empty directory) are refused as precondition_failed.
func TestSubmoduleRemoveUnclonedDirProof(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	s := Slot{N: 1, Path: root}
	at := func(rel string) *sub { return &sub{rel: rel, dir: filepath.Join(root, rel)} }
	write := func(path string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "libs", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(root, "libs", "full", "nested", "f.txt"))
	write(filepath.Join(root, "libs", "file"))
	if err := os.Symlink(outside, filepath.Join(root, "libs", "link")); err != nil {
		t.Fatal(err)
	}
	for _, ok := range []string{"libs/absent", "libs/empty"} {
		if err := provenUncloned(s, at(ok)); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"libs/full", "libs/file", "libs/link"} {
		var e *envelope.Error
		if err := provenUncloned(s, at(bad)); !errors.As(err, &e) || e.Code != envelope.CodePreconditionFailed {
			t.Errorf("%s: want precondition_failed, got %v", bad, err)
		}
	}
}
