//go:build unix

package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
)

// What ls and park cost in a repository with submodules: a git process is
// the unit, since on a busy machine starting one is most of the time.

// gitRuns runs f and lists the argv of every git process git-slot started
// itself (git's own children are left out), read from git's trace2 events.
func gitRuns(t *testing.T, f func()) []string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("GIT_TRACE2_EVENT", dir)
	f()
	os.Unsetenv("GIT_TRACE2_EVENT")
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var runs []string
	for _, e := range files {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			var ev struct {
				Event, SID string
				Argv       []string
			}
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Event == "start" && !strings.Contains(ev.SID, "/") {
				runs = append(runs, strings.Join(ev.Argv[1:], " "))
			}
		}
	}
	return runs
}

// TestSubmoduleReadsPerMember: what one more submodule adds to ls and to a
// dry run of park. 29 of them took 12 to 22 s when each added about 30.
func TestSubmoduleReadsPerMember(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	count := func(args ...string) int {
		return len(gitRuns(t, func() { wantOK(t, w.do(args...)) }))
	}
	ls, dry := count("ls"), count("park", "1", "--dry-run")
	// Two more submodules of the parent, with no submodules of their own.
	for _, name := range []string{"c", "d"} {
		w.git(w.repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", w.bare(name, name+".txt"), "libs/"+name)
	}
	w.git(w.repo, "commit", "-q", "-m", "two more")
	w.git(w.repo, "push", "-q", "origin", "main")
	data(t, w.do("park", "1"))
	data(t, w.do("assign", "wide"))
	if more := count("ls") - ls; more > 2*4 {
		t.Errorf("ls: %d git processes for two more submodules, want at most 4 each", more)
	}
	if more := count("park", "1", "--dry-run") - dry; more > 2*10 {
		t.Errorf("park --dry-run: %d git processes for two more submodules, want at most 10 each", more)
	}
}

// TestParkSubmoduleFetchesOnlyWhatMoves: a submodule released at the commit
// it is on, which its origin is known to have, is not fetched; one that
// moves is, and the network is not asked for the others.
func TestParkSubmoduleFetchesOnlyWhatMoves(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	calls := w.countOrigins(1)
	data(t, w.do("park", "1"))
	if n := calls(); n != 0 {
		t.Errorf("park asked submodule origins %d times, though no submodule moves", n)
	}
	data(t, w.do("assign", "feat", "--new-branch"))
	next := w.bumpAtOrigin("libs/b", w.b)
	before := calls()
	data(t, w.do("park", "1"))
	if n := calls() - before; n < 1 || n > 2 {
		t.Errorf("park asked submodule origins %d times for the one that moves", n)
	}
	if _, head := w.head(filepath.Join(w.slot(1), "libs/b")); head != next {
		t.Errorf("libs/b at %s, want %s", head, next)
	}
}

// bumpAtOrigin commits to a submodule's origin and records that commit on
// the parent's origin/main, as a merged update does; no local repository
// sees either. It returns the commit.
func (w *subWorld) bumpAtOrigin(path, origin string) string {
	w.t.Helper()
	sm, p := filepath.Join(w.root, "bump-sub"), filepath.Join(w.root, "bump-parent")
	w.git(w.root, "clone", "-q", origin, sm)
	w.write(filepath.Join(sm, "bumped.txt"), "x\n")
	w.git(sm, "add", ".")
	next := w.commit(sm, "newer")
	w.git(sm, "push", "-q", "origin", "main")
	w.git(w.root, "clone", "-q", w.origin, p)
	w.git(p, "update-index", "--cacheinfo", "160000,"+next+","+path)
	w.git(p, "commit", "-q", "-m", "bump "+path)
	w.git(p, "push", "-q", "origin", "main")
	return next
}

// TestParkSubmoduleDryRunReadsSlot0: origin's main records a newer commit
// of a submodule. A park fetches it; a dry run must not refuse what the
// park would release: it reads the commit in slot 0's store, and when that
// lacks it too, says so and names the fetch that settles it.
func TestParkSubmoduleDryRunReadsSlot0(t *testing.T) {
	setup := func(t *testing.T, path string) (*subWorld, string) {
		w := newSubWorld(t)
		data(t, w.do("assign", "epic/x"))
		w.git(w.slot(1), "switch", "-q", "-c", "slice")
		next := w.bumpAtOrigin(path, map[string]string{"libs/a": w.a, "libs/b": w.b}[path])
		w.git(w.repo, "fetch", "-q", "--no-recurse-submodules", "origin")
		return w, next
	}
	member := func(d map[string]any, path string) map[string]any {
		for _, it := range d["members"].([]any) {
			if m := it.(map[string]any); m["path"] == path || m["member"] == path {
				return m
			}
		}
		return nil
	}
	t.Run("slot 0 has it", func(t *testing.T) {
		w, next := setup(t, "libs/b")
		w.git(filepath.Join(w.repo, "libs/b"), "fetch", "-q", "origin")
		before := w.snapshot(1, w.memberPaths()...)
		dry := member(data(t, w.do("park", "1", "--dry-run")), "libs/b")
		if dry["target"] != next || dry["delivered"] != "reachable" {
			t.Fatalf("dry run of libs/b: %v", dry)
		}
		if after := w.snapshot(1, w.memberPaths()...); after != before {
			t.Fatalf("the dry run changed the slot:\n%s\n---\n%s", before, after)
		}
		// A commit made in the slot is not in slot 0's store: still refused.
		b := filepath.Join(w.slot(1), "libs/b")
		tip := w.commit(b, "only here")
		w.git(w.slot(1), "add", "libs/b")
		w.git(w.slot(1), "commit", "-q", "-m", "record it")
		w.git(w.slot(1), "push", "-q", "origin", "slice")
		e := wantError(t, w.do("park", "1", "--dry-run"), 5, envelope.CodeUnpushedCommits)
		if m := member(e["details"].(map[string]any), "libs/b"); m == nil || m["tip"] != tip {
			t.Fatalf("an unpushed commit must be refused: %v", e)
		}
	})
	t.Run("slot 0 has it and it has submodules", func(t *testing.T) {
		w, next := setup(t, "libs/a")
		w.git(filepath.Join(w.repo, "libs/a"), "fetch", "-q", "--no-recurse-submodules", "origin")
		dry := data(t, w.do("park", "1", "--dry-run"))
		done := data(t, w.do("park", "1"))
		if got := member(dry, "libs/a")["target"]; got != next {
			t.Fatalf("libs/a: target %v, want %s", got, next)
		}
		for _, path := range []string{"libs/a", "libs/a/deep/n"} {
			d, p := member(dry, path), member(done, path)
			if d["orphan"] != p["orphan"] || d["target"] != p["target"] {
				t.Errorf("%s: the dry run says %v, the park %v", path, d, p)
			}
		}
	})
	t.Run("nobody has it", func(t *testing.T) {
		w, next := setup(t, "libs/b")
		e := wantError(t, w.do("park", "1", "--dry-run"), 5, envelope.CodeUnpushedCommits)
		msg, fix := e["message"].(string), e["next_action"].(string)
		if !strings.Contains(msg, "cannot tell") || !strings.Contains(msg, "libs/b") || !strings.Contains(fix, "fetch origin") {
			t.Fatalf("the refusal must say what is missing: %v", e)
		}
		if out, err := exec.Command("/bin/sh", "-c", fix).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", fix, err, out)
		}
		if dry := member(data(t, w.do("park", "1", "--dry-run")), "libs/b"); dry["target"] != next {
			t.Fatalf("after the fetch: %v", dry)
		}
	})
}

// TestParkDryRunEndsItsQuestionToOrigin: a dry run asks origin while it
// reads the slot. One that refuses without the answer does not wait for it,
// and leaves no transport process behind.
func TestParkDryRunEndsItsQuestionToOrigin(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "feat"))
	pidFile := setupSlowSSHBody(t, w, "sleep 60 &\npid=$!\necho \"$pid\" > '%s.tmp'\nmv '%s.tmp' '%s'\nwait \"$pid\"\n")
	start := time.Now()
	wantError(t, w.do("park", "1", "--dry-run", "--lease", strings.Repeat("ab", 16)), 5, codeLeaseMismatch)
	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("the refusal waited %v for origin", took)
	}
	if _, err := os.Stat(pidFile); err == nil {
		assertRecordedChildDead(t, pidFile)
	}
}
