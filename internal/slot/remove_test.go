package slot

import (
	"os"
	"path/filepath"
	"testing"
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
