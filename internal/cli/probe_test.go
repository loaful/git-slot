package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// countOrigins makes every submodule of slot n run origin's side of each
// ls-remote or fetch through a script that logs one line per call, and
// returns a function that reads how many calls were logged so far.
func (w *subWorld) countOrigins(n int) func() int {
	w.t.Helper()
	log := filepath.Join(w.root, "upload-pack.log")
	script := filepath.Join(w.root, "counting-upload-pack")
	w.write(script, "#!/bin/sh\necho \"$*\" >> '"+log+"'\nexec git upload-pack \"$@\"\n")
	if err := os.Chmod(script, 0o755); err != nil {
		w.t.Fatal(err)
	}
	for _, rel := range []string{"libs/a", "libs/b", "libs/a/deep/n"} {
		w.git(filepath.Join(w.slot(n), rel), "config", "remote.origin.uploadpack", script)
	}
	return func() int {
		b, err := os.ReadFile(log)
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			w.t.Fatal(err)
		}
		return strings.Count(string(b), "\n")
	}
}

// TestAnchorNewBranchAsksNoSubmoduleOrigin: assign --new-branch into a warm
// slot never calls a submodule's origin (no serial ls-remote per
// submodule): the branch is new, so each submodule's branch is created at
// the commit its container records (I1), even where the submodule's origin
// happens to have a branch of that name. A plain assign still asks each
// submodule's origin and takes origin/<branch> when it contains the
// recorded commit.
func TestAnchorNewBranchAsksNoSubmoduleOrigin(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "warm"))
	w.park(1, "warm")
	calls := w.countOrigins(1)
	g := w.gitlink(w.repo, "HEAD", "libs/b")
	w.originOnlyBranch(w.b, g, "nb")
	b := filepath.Join(w.slot(1), "libs/b")

	dry := data(t, w.do("assign", "nb", "--new-branch", "--dry-run"))
	if row := subRows(t, dry)["libs/b"]; row["head"] != g || row["action"] != "created" {
		t.Fatalf("dry run of --new-branch must plan libs/b at its gitlink: %v", row)
	}
	res := data(t, w.do("assign", "nb", "--new-branch"))
	if res["slot"] != float64(1) || res["attached"] != true {
		t.Fatalf("--new-branch did not take the warm slot: %v", res)
	}
	for rel, row := range subRows(t, res) {
		if row["state"] != "anchored" || row["action"] != "created" || row["head"] != row["gitlink"] {
			t.Errorf("--new-branch: %s %v", rel, row)
		}
	}
	if on, head := w.head(b); on != "nb" || head != g {
		t.Fatalf("libs/b on %q at %s, want nb at its gitlink %s", on, head, g)
	}
	for _, rel := range []string{"libs/a", "libs/b", "libs/a/deep/n"} {
		if up := w.git(filepath.Join(w.slot(1), rel), "branch", "--list", "--format=%(upstream)", "nb"); up != "" {
			t.Errorf("%s: nb tracks %q", rel, up)
		}
	}
	if n := calls(); n != 0 {
		t.Fatalf("assign --new-branch called submodule origins %d times, want 0", n)
	}

	w.park(1, "nb")
	tip := w.originOnlyBranch(w.b, g, "plain")
	res = data(t, w.do("assign", "plain"))
	if row := subRows(t, res)["libs/b"]; row["head"] != tip {
		t.Fatalf("plain assign must take libs/b's origin/plain %s: %v", tip, row)
	}
	if n := calls(); n < 3 {
		t.Fatalf("plain assign called submodule origins %d times, want one per submodule at least", n)
	}
}
