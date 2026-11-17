package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPlainAssignHandsItsSlotToTheShell: with GIT_SLOT_CD_FILE set (the
// `slot` shell function sets it), a successful or idempotent assign writes
// the slot's path there; --no-cd, --dry-run, and a failure write nothing.
func TestPlainAssignHandsItsSlotToTheShell(t *testing.T) {
	w := newRepoWorld(t)
	cd := filepath.Join(t.TempDir(), "cd")
	reset := func() {
		t.Helper()
		if err := os.WriteFile(cd, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(cd)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	reset()
	w.env["GIT_SLOT_CD_FILE"] = cd

	if d := data(t, w.do("assign", "feat")); d["changed"] != true {
		t.Fatalf("assign: %v", d)
	}
	if got := read(); got != w.slot(1) {
		t.Fatalf("assign wrote %q, want %q", got, w.slot(1))
	}
	reset()
	if d := data(t, w.do("assign", "feat")); d["changed"] != false {
		t.Fatalf("idempotent assign: %v", d)
	}
	if got := read(); got != w.slot(1) {
		t.Fatalf("an idempotent assign still hands its slot over, got %q", got)
	}

	reset()
	wantOK(t, w.do("assign", "feat", "--no-cd"))
	wantOK(t, w.do("assign", "other", "--dry-run"))
	wantError(t, w.do("assign", "feat", "--slot", "0"), 5, "main_worktree")
	if got := read(); got != "" {
		t.Fatalf("--no-cd, --dry-run, and a failure must not write the cd file: %q", got)
	}

	// Text at a terminal still prints the assignment on stdout.
	w.tty = true
	if r := w.do("assign", "feat"); r.code != 0 || !strings.Contains(r.out, w.slot(1)) {
		t.Fatalf("text assign: %+v", r)
	}
	w.tty = false

	// git-slot never creates the file: the shell function made it.
	missing := filepath.Join(t.TempDir(), "not-made")
	w.env["GIT_SLOT_CD_FILE"] = missing
	m := wantOK(t, w.do("assign", "feat"))
	if ws, _ := m["warnings"].([]any); len(ws) != 1 || !strings.Contains(ws[0].(string), "GIT_SLOT_CD_FILE") {
		t.Fatalf("a cd file that cannot be written is a warning: %v", m["warnings"])
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("assign created %s", missing)
	}
}
