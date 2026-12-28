//go:build unix

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
