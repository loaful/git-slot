package cli

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
)

// A slot's branch changed with plain git (OWL-338): `git switch` moves the
// parent alone, so every submodule stays where it was. Park releases such a
// slot when nothing would be lost, and refuses it in one line otherwise.

func (w *subWorld) memberPaths() []string {
	var dirs []string
	for _, m := range memberDirs(w.slot(1)) {
		dirs = append(dirs, m.dir)
	}
	return dirs
}

// detach leaves every submodule of slot 1 as `git submodule update` does:
// detached at the commit its container records.
func (w *subWorld) detach() {
	for _, m := range memberDirs(w.slot(1))[1:] {
		w.git(m.dir, "switch", "-q", "--detach", w.gitlink(m.container, "HEAD", m.path))
	}
}

func TestParkSubmoduleLeftOnAnotherBranchIsReleased(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
		// branch is the submodule branch park deletes.
		branch string
		change func(w *subWorld, s string)
	}{
		{"switched", "submodule_other_branch", "epic/x", func(w *subWorld, s string) {
			w.git(s, "switch", "-q", "-c", "slice")
			w.commit(s, "slice work")
			w.git(s, "push", "-q", "origin", "slice")
		}},
		{"switched and updated", "submodule_detached", "", func(w *subWorld, s string) {
			w.git(s, "switch", "-q", "-c", "slice")
			w.detach()
		}},
		{"cut from the remote's default branch", "upstream_default", "epic/x", func(w *subWorld, s string) {
			w.git(s, "switch", "-q", "-c", "slice", "origin/main")
		}},
		{"submodule work recorded and pushed", "submodule_other_branch", "epic/x", func(w *subWorld, s string) {
			b := filepath.Join(s, "libs/b")
			w.commit(b, "b work")
			w.git(b, "push", "-q", "origin", "epic/x")
			w.git(s, "switch", "-q", "-c", "slice")
			w.git(s, "add", "libs/b")
			w.git(s, "commit", "-q", "-m", "record b")
			w.git(s, "push", "-q", "origin", "slice")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newSubWorld(t)
			held := leaseOf(t, data(t, w.do("assign", "epic/x")))
			s := w.slot(1)
			tc.change(w, s)
			member := "libs/b"
			if tc.code == "upstream_default" {
				member = "."
			}
			if ls := rows2(t, w); ls["state"] != "broken" || !hasProblem(ls, tc.code, member) {
				t.Fatalf("fixture: %v", ls)
			}
			before := w.snapshot(1, w.memberPaths()...)
			if res := data(t, w.do("park", "1", "--lease", held, "--dry-run")); res["released"] != false || res["changed"] != true || res["branch"] != "slice" {
				t.Fatalf("dry run: %v", res)
			}
			if after := w.snapshot(1, w.memberPaths()...); after != before {
				t.Fatalf("the dry run changed the slot:\n%s\n---\n%s", before, after)
			}
			if res := data(t, w.do("park", "1", "--lease", held)); res["released"] != true {
				t.Fatalf("park: %v", res)
			}
			if ls := rows2(t, w); ls["state"] != "free" || len(ls["problems"].([]any)) != 0 {
				t.Fatalf("released slot: %v", ls)
			}
			for _, m := range memberDirs(s)[1:] {
				if b, sha := w.head(m.dir); b != "" || sha != w.gitlink(m.container, "HEAD", m.path) {
					t.Errorf("%s on %q at %s, want detached at its gitlink", m.rel, b, sha)
				}
				if tc.branch != "" && w.has(m.dir, "refs/heads/"+tc.branch) {
					t.Errorf("%s kept %s, the branch it was on", m.rel, tc.branch)
				}
			}
		})
	}
}

func TestParkSubmoduleLeftWithWorkIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		code envelope.Code
		// want is in the refusal's line, beside the submodule's name.
		want   string
		change func(w *subWorld, s, b string)
	}{
		{"changes", envelope.CodeDirty, "uncommitted or untracked changes", func(w *subWorld, s, b string) {
			w.git(s, "switch", "-q", "-c", "slice")
			w.write(filepath.Join(b, "b.txt"), "wip\n")
		}},
		{"recorded commit on no origin", envelope.CodeUnpushedCommits, "commits no origin has", func(w *subWorld, s, b string) {
			w.commit(b, "only here")
			w.git(s, "switch", "-q", "-c", "slice")
			w.git(s, "add", "libs/b")
			w.git(s, "commit", "-q", "-m", "record b")
			w.git(s, "push", "-q", "origin", "slice")
		}},
		{"commits on its branch and on one it left", envelope.CodeUnpushedCommits, "commits no origin has", func(w *subWorld, s, b string) {
			w.commit(b, "only here")
			w.git(b, "switch", "-q", "-c", "other", "HEAD~1")
			w.commit(b, "only here too")
			w.git(s, "switch", "-q", "-c", "slice")
			w.git(s, "add", "libs/b")
			w.git(s, "commit", "-q", "-m", "record b")
			w.git(s, "push", "-q", "origin", "slice")
		}},
		{"commits on the branch it left", envelope.CodeUnpushedCommits, "commits no origin has", func(w *subWorld, s, b string) {
			w.commit(b, "only here")
			w.git(s, "switch", "-q", "-c", "slice")
			w.detach()
		}},
		{"another commit, on a branch", envelope.CodeSlotBroken, "another commit than the parent records", func(w *subWorld, s, b string) {
			w.commit(b, "pushed, not recorded")
			w.git(b, "push", "-q", "origin", "epic/x")
			w.git(s, "switch", "-q", "-c", "slice")
		}},
		{"another commit, detached", envelope.CodeSlotBroken, "another commit than the parent records", func(w *subWorld, s, b string) {
			w.git(s, "switch", "-q", "-c", "slice")
			w.detach()
			w.git(b, "switch", "-q", "--detach", "HEAD~1")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newSubWorld(t)
			// The parent's own status must not be what refuses the slot.
			w.git(w.repo, "config", "diff.ignoreSubmodules", "all")
			held := leaseOf(t, data(t, w.do("assign", "epic/x")))
			s := w.slot(1)
			tc.change(w, s, filepath.Join(s, "libs/b"))
			before := w.snapshot(1, w.memberPaths()...)
			for _, args := range [][]string{{"park", "1", "--lease", held, "--dry-run"}, {"park", "1", "--lease", held}, {"park", "1"}} {
				code := tc.code
				if code == envelope.CodeSlotBroken && len(args) == 2 {
					code = envelope.CodeSlotNotFree
				}
				e := wantError(t, w.do(args...), 5, code)
				msg := e["message"].(string)
				if !strings.Contains(msg, tc.want) || !strings.Contains(msg, "libs/b") || strings.Contains(msg, "libs/a") || strings.Contains(msg, "\n") {
					t.Errorf("%v: the refusal's line must name libs/b alone and why: %q", args, msg)
				}
				d := e["details"].(map[string]any)
				list, _ := d["members"].([]any)
				if list == nil {
					list, _ = d["problems"].([]any)
				}
				if len(list) != 1 || list[0].(map[string]any)["member"] != "libs/b" {
					t.Errorf("%v: the details must list libs/b once: %v", args, d)
				}
			}
			if after := w.snapshot(1, w.memberPaths()...); after != before {
				t.Fatalf("a refused park changed the slot:\n%s\n---\n%s", before, after)
			}
		})
	}
}

// TestParkSubmoduleStrayFixIsRunnable: the next_action of a submodule
// detached at another commit keeps that commit and leaves only it in the
// way; assign, which refuses to move it, is not offered.
func TestParkSubmoduleStrayFixIsRunnable(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "epic/x"))
	s := w.slot(1)
	b := filepath.Join(s, "libs/b")
	w.git(s, "switch", "-q", "-c", "slice")
	w.detach()
	tip := w.commit(b, "work on a detached HEAD")
	e := wantError(t, w.do("park", "1"), 5, envelope.CodeSlotNotFree)
	fix, _ := e["next_action"].(string)
	if fix == "" || strings.Contains(fix, "assign") {
		t.Fatalf("next_action %q", fix)
	}
	if out, err := exec.Command("/bin/sh", "-c", fix).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", fix, err, out)
	}
	if got := w.git(b, "rev-parse", "rescue/slot-01"); got != tip {
		t.Fatalf("rescue branch at %s, want %s", got, tip)
	}
	e = wantError(t, w.do("park", "1"), 5, envelope.CodeUnpushedCommits)
	m := e["details"].(map[string]any)["members"].([]any)[0].(map[string]any)
	left, _ := m["left_behind"].([]any)
	if len(left) != 1 || left[0].(map[string]any)["branch"] != "rescue/slot-01" || left[0].(map[string]any)["tip"] != tip {
		t.Fatalf("the rescued commit must be what is left in the way: %v", e)
	}
	w.git(b, "push", "-q", "origin", "rescue/slot-01")
	data(t, w.do("park", "1"))
}

// TestDiscardSubmoduleLeftOnAnotherBranch: the discard a dirty refusal
// proposes releases the slot too.
func TestDiscardSubmoduleLeftOnAnotherBranch(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "epic/x"))
	s := w.slot(1)
	w.git(s, "switch", "-q", "-c", "slice")
	w.write(filepath.Join(s, "libs/b", "b.txt"), "wip\n")
	wantOK(t, w.do("park", "1", "--discard", "--dry-run"))
	wantOK(t, w.do("park", "1", "--discard", "--confirm", "1"))
	if ls := rows2(t, w); ls["state"] != "free" {
		t.Fatalf("abandoned slot: %v", ls)
	}
}
