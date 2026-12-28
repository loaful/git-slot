package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
)

// subWorld is a repoWorld whose parent has two submodules, each with its
// own local bare origin: libs/a (absolute URL) with a nested submodule
// deep/n, and libs/b named "bee" (name differs from path) with the
// relative URL ../b.git. Slot 0 has them all initialized.
type subWorld struct {
	*repoWorld
	// a, b, n are the bare origins.
	a, b, n string
}

func newSubWorld(t *testing.T) *subWorld {
	t.Helper()
	w := &subWorld{repoWorld: newRepoWorld(t)}
	w.n = w.bare("n", "n.txt")
	w.a = w.bare("a", "a.txt")
	work := filepath.Join(w.root, "a-work")
	w.git(w.root, "clone", "-q", w.a, work)
	w.git(work, "-c", "protocol.file.allow=always", "submodule", "add", "-q", w.n, "deep/n")
	w.git(work, "commit", "-q", "-m", "nest n")
	w.git(work, "push", "-q", "origin", "main")
	w.b = w.bare("b", "b.txt")
	w.git(w.repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", w.a, "libs/a")
	w.git(w.repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", "--name", "bee", "../b.git", "libs/b")
	w.git(w.repo, "commit", "-q", "-m", "add submodules")
	w.git(w.repo, "push", "-q", "origin", "main")
	w.git(w.repo, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive", "-q")
	return w
}

// bare makes <root>/<name>.git with two commits on main, each changing
// file, and returns its path.
func (w *subWorld) bare(name, file string) string {
	origin := filepath.Join(w.root, name+".git")
	work := filepath.Join(w.root, name+"-seed")
	w.git(w.root, "init", "-q", "--bare", "-b", "main", origin)
	w.git(w.root, "init", "-q", "-b", "main", work)
	for _, v := range []string{"one", "two"} {
		w.write(filepath.Join(work, file), v+"\n")
		w.write(filepath.Join(work, "dir", "keep.txt"), name+"\n")
		w.git(work, "add", ".")
		w.git(work, "commit", "-q", "-m", name+" "+v)
	}
	w.git(work, "push", "-q", origin, "main")
	return origin
}

func (w *subWorld) write(path, content string) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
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

// store is slot n's module store of submodule name (nested: "a/modules/x").
func (w *subWorld) store(n int, name string) string {
	return filepath.Join(w.repo, ".git", "worktrees", filepathID(n), "modules", name)
}

func filepathID(n int) string { return filepath.Base((&repoWorld{root: "/"}).slot(n)) }

// gitlink is the commit the parent (or a submodule) records for path.
func (w *subWorld) gitlink(dir, rev, path string) string {
	f := strings.Fields(w.git(dir, "ls-tree", rev, path))
	if len(f) < 3 {
		w.t.Fatalf("no gitlink %s at %s:%s", path, dir, rev)
	}
	return f[2]
}

// park does by hand what park will: every submodule detached at its
// gitlink, the branch deleted everywhere, the parent detached at
// origin/main, the slot marked free.
func (w *subWorld) park(n int, branch string) {
	w.t.Helper()
	s := w.slot(n)
	w.git(s, "switch", "-q", "--detach", "origin/main")
	for _, sm := range []struct{ dir, container, path string }{
		{filepath.Join(s, "libs/a"), s, "libs/a"},
		{filepath.Join(s, "libs/b"), s, "libs/b"},
		{filepath.Join(s, "libs/a/deep/n"), filepath.Join(s, "libs/a"), "deep/n"},
	} {
		if _, err := os.Stat(filepath.Join(sm.dir, ".git")); err != nil {
			continue
		}
		link := w.gitlink(sm.container, "HEAD", sm.path)
		if sm.container != s {
			// The nested gitlink is the one the parked libs/a records.
			link = w.gitlink(sm.container, w.gitlink(s, "HEAD", "libs/a"), sm.path)
		}
		w.git(sm.dir, "switch", "-q", "--detach", link)
		if w.has(sm.dir, "refs/heads/"+branch) {
			w.git(sm.dir, "branch", "-q", "-D", branch)
		}
	}
	w.git(w.repo, "branch", "-q", "-D", branch)
	w.git(w.repo, "worktree", "unlock", s)
	w.git(w.repo, "worktree", "lock", "--reason", "git-slot:free", s)
}

func (w *subWorld) has(dir, ref string) bool {
	w.t.Helper()
	out := w.git(dir, "for-each-ref", "--format=%(refname)", ref)
	return out == ref
}

func (w *subWorld) head(dir string) (branch, sha string) {
	return w.git(dir, "branch", "--show-current"), w.git(dir, "rev-parse", "HEAD")
}

func subRows(t *testing.T, d map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, it := range d["submodules"].([]any) {
		row := it.(map[string]any)
		out[row["path"].(string)] = row
	}
	return out
}

func TestSubmoduleMaterializeHardlinksWithoutAlternates(t *testing.T) {
	w := newSubWorld(t)
	sharedConfig, err := os.ReadFile(filepath.Join(w.repo, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	res := data(t, w.do("assign", "feat"))
	if after, _ := os.ReadFile(filepath.Join(w.repo, ".git", "config")); string(after) != string(sharedConfig) {
		t.Fatalf("assign wrote slot 0's shared config:\n%s\n---\n%s", sharedConfig, after)
	}
	s := w.slot(1)
	subs := subRows(t, res)
	for path, store := range map[string]string{
		"libs/a":        w.store(1, "libs/a"),
		"libs/b":        w.store(1, "bee"),
		"libs/a/deep/n": filepath.Join(w.store(1, "libs/a"), "modules", "deep/n"),
	} {
		dir := filepath.Join(s, path)
		container, rel := s, path
		if path == "libs/a/deep/n" {
			container, rel = filepath.Join(s, "libs/a"), "deep/n"
		}
		link := w.gitlink(container, "HEAD", rel)
		if b, sha := w.head(dir); b != "feat" || sha != link {
			t.Errorf("%s on %q at %s, want feat at the gitlink %s", path, b, sha, link)
		}
		if up := w.git(dir, "branch", "--list", "--format=%(upstream)", "feat"); up != "" {
			t.Errorf("%s: feat tracks %q; I1 wants --no-track", path, up)
		}
		if got := w.git(dir, "rev-parse", "--absolute-git-dir"); got != store {
			t.Errorf("%s git dir %s, want this slot's store %s", path, got, store)
		}
		if _, err := os.Stat(filepath.Join(store, "objects", "info", "alternates")); !os.IsNotExist(err) {
			t.Errorf("%s borrows objects through alternates (a --shared clone): %v", path, err)
		}
		if !hasHardlink(t, filepath.Join(store, "objects")) {
			t.Errorf("%s: no object file is hardlinked to slot 0's store", path)
		}
		if refs := w.git(dir, "for-each-ref", "--format=%(refname)", "refs/remotes/"); refs != "" {
			t.Errorf("%s kept refs the borrowed store brought: %s", path, refs)
		}
		if branches := w.git(dir, "for-each-ref", "--format=%(refname)", "refs/heads/"); branches != "refs/heads/feat" {
			t.Errorf("%s has branches %q, want only feat", path, branches)
		}
		if subs[path]["state"] != "anchored" || subs[path]["action"] != "created" || subs[path]["head"] != link {
			t.Errorf("%s result row: %v", path, subs[path])
		}
	}
	// The real origin URL, the relative ../b.git resolved against the
	// parent's origin.
	if u := w.git(filepath.Join(s, "libs/b"), "remote", "get-url", "origin"); u != w.b {
		t.Errorf("libs/b origin %s, want %s", u, w.b)
	}
	if u := w.git(filepath.Join(s, "libs/a"), "remote", "get-url", "origin"); u != w.a {
		t.Errorf("libs/a origin %s, want %s", u, w.a)
	}
	if u := w.git(filepath.Join(s, "libs/a/deep/n"), "remote", "get-url", "origin"); u != w.n {
		t.Errorf("deep/n origin %s, want %s", u, w.n)
	}
	init := res["submodules_initialized"].([]any)
	if len(init) != 3 || len(res["submodules_uninitialized"].([]any)) != 0 {
		t.Errorf("initialized %v uninitialized %v", init, res["submodules_uninitialized"])
	}
	if got := w.git(w.repo, "config", "--get-regexp", "^remote\\."); strings.Contains(got, "git-slot-seed") {
		t.Errorf("slot 0's shared config gained a remote: %s", got)
	}
	ls := rows(t, w.do("ls"))
	if ls[0]["state"] != "attached" || len(ls[0]["problems"].([]any)) != 0 {
		t.Fatalf("ls after a submodule assign: %v", ls[0])
	}
	if st := w.git(s, "status", "--porcelain"); st != "" {
		t.Fatalf("slot dirty after assign: %q", st)
	}
}

func hasHardlink(t *testing.T, dir string) bool {
	t.Helper()
	found := false
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || found {
			return nil
		}
		fi, err := os.Stat(p)
		if err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
				found = true
			}
		}
		return nil
	})
	return found
}

func TestSubmoduleHalfCheckoutIsHealed(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	b := filepath.Join(w.slot(1), "libs/b")
	// An interrupted checkout: no index, one file never written, one
	// written half.
	if err := os.Remove(filepath.Join(w.store(1, "bee"), "index")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(b, "dir")); err != nil {
		t.Fatal(err)
	}
	w.write(filepath.Join(b, "b.txt"), "half")

	ls := rows(t, w.do("ls"))
	probs := ls[0]["problems"].([]any)
	if ls[0]["state"] != "broken" || len(probs) != 1 {
		t.Fatalf("half checkout: %v", ls[0])
	}
	p := probs[0].(map[string]any)
	if p["code"] != "half_checkout" || p["member"] != "libs/b" || !strings.Contains(p["next_action"].(string), "checkout-index") {
		t.Fatalf("half checkout problem: %v", p)
	}

	res := data(t, w.do("assign", "feat"))
	if res["changed"] != true {
		t.Fatalf("healing assign reports changed false: %v", res)
	}
	if got, err := os.ReadFile(filepath.Join(b, "dir", "keep.txt")); err != nil || string(got) != "b\n" {
		t.Fatalf("missing file not restored: %q %v", got, err)
	}
	if got, _ := os.ReadFile(filepath.Join(b, "b.txt")); string(got) != "half" {
		t.Fatalf("heal overwrote an existing file: %q", got)
	}
	if st := w.git(b, "status", "--porcelain"); st != "M b.txt" {
		t.Fatalf("after heal, status %q; want only the kept file modified", st)
	}
	if ls := rows(t, w.do("ls")); ls[0]["state"] != "attached" {
		t.Fatalf("after heal: %v", ls[0])
	}
}

func TestSubmoduleLsReportsMemberViolations(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	s := w.slot(1)
	w.git(filepath.Join(s, "libs/a"), "switch", "-q", "--detach")
	w.git(filepath.Join(s, "libs/b"), "switch", "-q", "-c", "other")
	w.git(filepath.Join(s, "libs/a/deep/n"), "fetch", "-q", "origin")
	w.git(filepath.Join(s, "libs/a/deep/n"), "remote", "set-head", "origin", "main")
	w.git(filepath.Join(s, "libs/a/deep/n"), "branch", "-q", "--set-upstream-to", "origin/main", "feat")

	got := map[string]string{}
	for _, it := range rows(t, w.do("ls"))[0]["problems"].([]any) {
		p := it.(map[string]any)
		if p["next_action"] == "" {
			t.Errorf("problem without next_action: %v", p)
		}
		got[p["member"].(string)] = p["code"].(string)
	}
	want := map[string]string{"libs/a": "submodule_detached", "libs/b": "submodule_other_branch", "libs/a/deep/n": "upstream_default"}
	for m, code := range want {
		if got[m] != code {
			t.Errorf("member %s: problem %q, want %q (all: %v)", m, got[m], code, got)
		}
	}

	// A missing submodule directory.
	w.git(filepath.Join(s, "libs/a"), "switch", "-q", "feat")
	w.git(filepath.Join(s, "libs/b"), "switch", "-q", "feat")
	if err := os.RemoveAll(filepath.Join(s, "libs/b")); err != nil {
		t.Fatal(err)
	}
	probs := rows(t, w.do("ls"))[0]["problems"].([]any)
	codes := []string{}
	for _, it := range probs {
		p := it.(map[string]any)
		codes = append(codes, p["member"].(string)+":"+p["code"].(string))
	}
	if !slices.Contains(codes, "libs/b:submodule_missing") {
		t.Fatalf("missing submodule dir not reported: %v", codes)
	}
	// assign brings it back from this slot's own module store.
	data(t, w.do("assign", "feat"))
	if b, _ := w.head(filepath.Join(s, "libs/b")); b != "feat" {
		t.Fatalf("libs/b after reattach on %q", b)
	}
	if _, err := os.Stat(filepath.Join(s, "libs/b", "dir", "keep.txt")); err != nil {
		t.Fatalf("reattach did not restore the files: %v", err)
	}
}

func TestSubmoduleFreeSlotNeedsSubmodulesAtTheirGitlinks(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	w.park(1, "feat")
	if ls := rows(t, w.do("ls")); ls[0]["state"] != "free" {
		t.Fatalf("parked slot: %v", ls[0])
	}
	a := filepath.Join(w.slot(1), "libs/a")
	w.git(a, "switch", "-q", "--detach", "HEAD~1")
	w.write(filepath.Join(w.slot(1), "libs/b", "new.txt"), "x")
	got := map[string]bool{}
	for _, it := range rows(t, w.do("ls"))[0]["problems"].([]any) {
		p := it.(map[string]any)
		got[p["member"].(string)+":"+p["code"].(string)] = true
	}
	for _, want := range []string{"libs/a:not_at_gitlink", "libs/b:dirty"} {
		if !got[want] {
			t.Errorf("free-rule problem %s missing: %v", want, got)
		}
	}
	// A broken slot is not handed out: the next assign takes a new one.
	if res := data(t, w.do("assign", "next")); res["slot"] != float64(2) {
		t.Fatalf("assign took the broken slot: %v", res)
	}
}

func TestSubmoduleActivationFollowsSlot0Config(t *testing.T) {
	w := newSubWorld(t)
	w.git(w.repo, "config", "submodule.bee.active", "false")
	res := data(t, w.do("assign", "one"))
	subs := subRows(t, res)
	if subs["libs/b"]["state"] != "inactive" || subs["libs/a"]["state"] != "anchored" {
		t.Fatalf("explicitly excluded submodule: %v", subs)
	}
	if _, err := os.Stat(filepath.Join(w.slot(1), "libs/b", ".git")); !os.IsNotExist(err) {
		t.Fatalf("an inactive submodule was cloned")
	}
	if ls := rows2(t, w); ls["state"] != "attached" {
		t.Fatalf("an inactive submodule broke the slot: %v", ls)
	}

	w.git(w.repo, "config", "submodule.libs/a.active", "false")
	m := wantOK(t, w.do("assign", "two"))
	d := m["data"].(map[string]any)
	if ws := m["warnings"].([]any); len(ws) != 1 || ws[0] != "no_active_submodules" {
		t.Fatalf("warnings %v", ws)
	}
	if d["next_action"] != "git -C "+w.repo+" submodule update --init" {
		t.Fatalf("next_action %v", d["next_action"])
	}
	// submodule.active pathspecs decide when <name>.active is unset.
	w.git(w.repo, "config", "--unset", "submodule.libs/a.active")
	w.git(w.repo, "config", "--unset", "submodule.bee.active")
	w.git(w.repo, "config", "--add", "submodule.active", "libs/*")
	w.git(w.repo, "config", "--add", "submodule.active", ":(exclude)libs/b")
	rows3 := subRows(t, data(t, w.do("assign", "three")))
	if rows3["libs/a"]["state"] != "anchored" || rows3["libs/b"]["state"] != "inactive" {
		t.Fatalf("pathspec activation: %v", rows3)
	}
}

func rows2(t *testing.T, w *subWorld) map[string]any { return rows(t, w.do("ls"))[0] }

// TestSubmoduleInaccessibleCloneIsSkippedAndRetries: a submodule with no
// store in the slot or slot 0 whose origin cannot be cloned (no access,
// unreachable) is skipped: assign exits 0 with the submodule listed as
// uninitialized and skipped, says nothing about it on stderr or in text,
// and the slot reads attached, parks, and reads free. Once origin answers,
// assign clones it.
func TestSubmoduleInaccessibleCloneIsSkippedAndRetries(t *testing.T) {
	w := newSubWorld(t)
	// Slot 0 never cloned bee, and its origin is unreachable.
	if err := os.RemoveAll(filepath.Join(w.repo, ".git", "modules", "bee")); err != nil {
		t.Fatal(err)
	}
	hidden := w.b + ".away"
	if err := os.Rename(w.b, hidden); err != nil {
		t.Fatal(err)
	}
	r := w.do("assign", "feat")
	m := envelopeOf(t, r)
	if r.code != 0 || m["ok"] != true || m["meta"].(map[string]any)["complete"] != true || len(m["warnings"].([]any)) != 0 {
		t.Fatalf("inaccessible submodule: exit %d %v", r.code, m)
	}
	d := m["data"].(map[string]any)
	if u := d["submodules_uninitialized"].([]any); len(u) != 1 || u[0] != "libs/b" {
		t.Fatalf("uninitialized %v", u)
	}
	if row := subRows(t, d)["libs/b"]; row["state"] != "uninitialized" || row["skipped"] != true || !strings.Contains(row["reason"].(string), "b.git") {
		t.Fatalf("libs/b row: %v", row)
	}
	pretty := w.do("--pretty", "assign", "feat")
	if pretty.code != 0 || pretty.err != "" || strings.Contains(pretty.out, "libs/b") {
		t.Fatalf("a skipped submodule must stay silent in text: exit %d out %q err %q", pretty.code, pretty.out, pretty.err)
	}
	if b, _ := w.head(filepath.Join(w.slot(1), "libs/a")); b != "feat" {
		t.Fatalf("libs/a not anchored after the other clone failed: %q", b)
	}
	if ls := rows2(t, w); ls["state"] != "attached" || len(ls["problems"].([]any)) != 0 || len(ls["submodules"].([]any)) != 0 {
		t.Fatalf("slot with a skipped submodule: %v", ls)
	}
	data(t, w.do("park", "feat"))
	if ls := rows2(t, w); ls["state"] != "free" || len(ls["problems"].([]any)) != 0 {
		t.Fatalf("parked slot with a skipped submodule: %v", ls)
	}

	// Files in the uncloned checkout are local data, not an access problem:
	// the clone that fails on them is loud, even with origin unreachable.
	precious := filepath.Join(w.slot(1), "libs/b", "precious.txt")
	w.write(precious, "mine\n")
	r = w.do("assign", "feat")
	e := wantError(t, r, 7, envelope.CodeSubmodulesIncomplete)
	if fmt.Sprint(e["details"].(map[string]any)["submodules_uninitialized"]) != "[libs/b]" {
		t.Fatalf("a non-empty checkout must stay incomplete: %v", e)
	}
	if row := subRows(t, envelopeOf(t, r)["data"].(map[string]any))["libs/b"]; row["skipped"] == true {
		t.Fatalf("a non-empty checkout was skipped: %v", row)
	}
	if err := os.Rename(hidden, w.b); err != nil {
		t.Fatal(err)
	}
	wantError(t, w.do("assign", "feat"), 7, envelope.CodeSubmodulesIncomplete)
	if b, err := os.ReadFile(precious); err != nil || string(b) != "mine\n" {
		t.Fatalf("the file in the checkout was lost: %q %v", b, err)
	}
	if err := os.Remove(precious); err != nil {
		t.Fatal(err)
	}

	res := data(t, w.do("assign", "feat"))
	if row := subRows(t, res)["libs/b"]; row["state"] != "anchored" || row["action"] != "created" {
		t.Fatalf("retry from origin: %v", row)
	}
	if u := w.git(filepath.Join(w.slot(1), "libs/b"), "remote", "get-url", "origin"); u != w.b {
		t.Fatalf("origin clone url %s", u)
	}
}

// TestSubmoduleCloneWithoutTheGitlinkIsExit7: a clone origin answered but
// whose gitlink it does not have is not an access problem: assign holds
// the branch and fails loudly with submodules_incomplete (exit 7).
func TestSubmoduleCloneWithoutTheGitlinkIsExit7(t *testing.T) {
	w := newSubWorld(t)
	addUnfetchable(w)
	r := w.do("assign", "feature")
	e := wantError(t, r, 7, envelope.CodeSubmodulesIncomplete)
	if fmt.Sprint(e["details"].(map[string]any)["submodules_uninitialized"]) != "[libs/c]" {
		t.Fatalf("libs/c must be the incomplete one: %v", e)
	}
	d := envelopeOf(t, r)["data"].(map[string]any)
	if row := subRows(t, d)["libs/c"]; row["state"] != "uninitialized" || row["skipped"] == true {
		t.Fatalf("libs/c row: %v", row)
	}
	pretty := w.do("--pretty", "assign", "feature")
	if pretty.code != 7 || !strings.Contains(pretty.err, "libs/c") {
		t.Fatalf("an incomplete submodule must be loud: exit %d err %q", pretty.code, pretty.err)
	}
}

// addUnfetchable declares libs/c, active in slot 0's config, with origin b
// (which answers) and a gitlink b does not have: the parent's own commit.
func addUnfetchable(w *subWorld) {
	w.git(w.repo, "config", "-f", ".gitmodules", "submodule.c.path", "libs/c")
	w.git(w.repo, "config", "-f", ".gitmodules", "submodule.c.url", w.b)
	w.git(w.repo, "update-index", "--add", "--cacheinfo", "160000,"+w.git(w.repo, "rev-parse", "HEAD")+",libs/c")
	w.git(w.repo, "add", ".gitmodules")
	w.git(w.repo, "commit", "-q", "-m", "add libs/c at a commit its origin lacks")
	w.git(w.repo, "push", "-q", "origin", "main")
	w.git(w.repo, "config", "submodule.c.url", w.b)
}

// TestSubmoduleRemoveFreeSlot (D1): a free slot with initialized
// submodules goes through the non-force worktree remove; slot 0 and its
// submodules stay. A dirty submodule, a module store holding branches, or
// a submodule reached through a symlink each refuse with nothing deleted.
func TestSubmoduleRemoveFreeSlot(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "a1"))
	data(t, w.do("assign", "a2"))
	w.park(1, "a1")
	w.park(2, "a2")
	admin := filepath.Join(w.repo, ".git", "worktrees", "slot-01")

	// A dirty submodule fails the Free proof.
	stray := filepath.Join(w.slot(1), "libs/b", "stray.txt")
	w.write(stray, "x")
	e := wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodeSlotNotFree)
	if !strings.Contains(fmt.Sprint(e["details"]), "libs/b") {
		t.Fatalf("dirty submodule refusal: %v", e)
	}
	if err := os.Remove(stray); err != nil {
		t.Fatal(err)
	}

	// A branch only this slot's store has.
	w.git(filepath.Join(w.slot(1), "libs/a"), "branch", "-q", "keepme")
	e = wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodePreconditionFailed)
	if !strings.Contains(fmt.Sprint(e["details"]), "keepme") {
		t.Fatalf("store-branch refusal: %v", e)
	}
	w.git(filepath.Join(w.slot(1), "libs/a"), "branch", "-q", "-D", "keepme")

	dry := data(t, w.do("remove", "1", "--confirm", "1", "--dry-run"))
	if dry["dry_run"] != true {
		t.Fatalf("dry run: %v", dry)
	}
	if _, err := os.Stat(filepath.Join(w.slot(1), "libs/a", "a.txt")); err != nil {
		t.Fatalf("remove --dry-run touched the submodule: %v", err)
	}
	gone := data(t, w.do("remove", "1", "--confirm", "1"))
	if gone["changed"] != true {
		t.Fatalf("remove: %v", gone)
	}
	for _, p := range []string{w.slot(1), admin} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s survived remove: %v", p, err)
		}
	}
	for _, p := range []string{
		filepath.Join(w.repo, "libs/a", "a.txt"), filepath.Join(w.repo, "libs/a/deep/n", "n.txt"), filepath.Join(w.repo, "libs/b", "b.txt"),
		filepath.Join(w.repo, ".git", "modules", "libs/a"), filepath.Join(w.repo, ".git", "modules", "bee"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("slot 0 lost %s: %v", p, err)
		}
	}
	if st := w.git(w.repo, "status", "--porcelain"); st != "" {
		t.Fatalf("slot 0 dirty after remove: %q", st)
	}

	// Slot 2's libs goes through a symlink to a directory outside the
	// slot; whatever proof refuses first, nothing outside is deleted.
	outside := filepath.Join(w.root, "outside-libs")
	if err := os.Rename(filepath.Join(w.slot(2), "libs"), outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(w.slot(2), "libs")); err != nil {
		t.Fatal(err)
	}
	r := w.do("remove", "2", "--confirm", "2")
	if r.code != 5 {
		t.Fatalf("symlink escape: exit %d %s", r.code, r.out)
	}
	if _, err := os.Stat(filepath.Join(outside, "libs", "a", "a.txt")); err != nil {
		if _, err2 := os.Stat(filepath.Join(outside, "a", "a.txt")); err2 != nil {
			t.Fatalf("remove deleted through the symlink: %v", err2)
		}
	}
}

// TestSubmoduleHalfCheckoutHealsAnInterruptedSeedClone: git-slot died
// right after the hardlink clone, before it dropped the lent remote,
// recorded origin, checked out, and deleted the lent branch (slot 0's
// libs/a is on a branch away from the gitlink). The next assign finishes
// the clone as if it had never stopped.
func TestSubmoduleHalfCheckoutHealsAnInterruptedSeedClone(t *testing.T) {
	w := newSubWorld(t)
	seedWork := filepath.Join(w.repo, "libs/a")
	w.git(seedWork, "switch", "-q", "-c", "wip")
	w.write(filepath.Join(seedWork, "wip.txt"), "w")
	w.git(seedWork, "add", ".")
	w.git(seedWork, "commit", "-q", "-m", "wip")
	data(t, w.do("assign", "x"))
	s := w.slot(1)
	a := filepath.Join(s, "libs/a")
	store := w.store(1, "libs/a")
	for _, p := range []string{store, a} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(a, 0o755); err != nil {
		t.Fatal(err)
	}
	w.git(s, "clone", "-q", "--no-checkout", "--origin=git-slot-seed", "--separate-git-dir="+store, filepath.Join(w.repo, ".git", "modules", "libs/a"), a)
	if b, _ := w.head(a); b != "wip" {
		t.Fatalf("fixture: the interrupted clone should sit on the lent branch, got %q", b)
	}

	res := data(t, w.do("assign", "x"))
	g := w.gitlink(s, "HEAD", "libs/a")
	if b, sha := w.head(a); b != "x" || sha != g {
		t.Fatalf("healed libs/a on %q at %s, want x at %s (%v)", b, sha, g, subRows(t, res)["libs/a"])
	}
	if u := w.git(a, "remote"); u != "origin" {
		t.Fatalf("remotes after heal: %q", u)
	}
	if u := w.git(a, "remote", "get-url", "origin"); u != w.a {
		t.Fatalf("origin after heal: %s", u)
	}
	if refs := w.git(a, "for-each-ref", "--format=%(refname)"); refs != "refs/heads/x" {
		t.Fatalf("refs after heal: %q", refs)
	}
	if st := w.git(a, "status", "--porcelain"); st != "" {
		t.Fatalf("healed libs/a dirty: %q", st)
	}
	if ls := rows2(t, w); ls["state"] != "attached" {
		t.Fatalf("slot after heal: %v", ls)
	}
}

// A submodule whose module store was deleted (its .git file now names
// nothing) is a problem in ls, not a failure of ls.
func TestSubmoduleLsSurvivesAGoneModuleStore(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	if err := os.RemoveAll(w.store(1, "bee")); err != nil {
		t.Fatal(err)
	}
	ls := rows2(t, w)
	got := ""
	for _, it := range ls["problems"].([]any) {
		p := it.(map[string]any)
		got += p["member"].(string) + ":" + p["code"].(string) + " "
	}
	if ls["state"] != "broken" || !strings.Contains(got, "libs/b:gitdir_missing") {
		t.Fatalf("gone module store: %v", ls)
	}
}

// A submodule assign would move (detached at its gitlink) that has
// changes stops the whole assign with dirty, exit 5, nothing moved.
func TestAnchorDirtySubmoduleRefusesWithDirty(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	b := filepath.Join(w.slot(1), "libs/b")
	w.git(b, "switch", "-q", "--detach")
	w.write(filepath.Join(b, "wip.txt"), "x")
	m := envelopeOf(t, w.do("assign", "feat"))
	e := m["error"].(map[string]any)
	if m["exit"] != float64(5) || e["code"] != string(envelope.CodeDirty) || e["details"].(map[string]any)["member"] != "libs/b" || m["changed"] != false {
		t.Fatalf("dirty submodule: %v", m)
	}
	if br, _ := w.head(b); br != "" {
		t.Fatalf("dirty libs/b was moved to %q", br)
	}
}

// Slot 0's module store keeps core.worktree after `git rm` deletes the
// submodule's directory there. Reading that store as a seed (its
// origin/HEAD, its commits) must not chdir into the dead worktree, so ls,
// assign, and park still work for slots that have the submodule.
func TestSubmoduleSeedStoreWithDeletedWorktree(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	w.git(w.repo, "rm", "-q", "libs/b")
	if _, err := os.Stat(filepath.Join(w.repo, "libs/b")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("slot 0 libs/b still there: %v", err)
	}
	if ls := rows2(t, w); ls["state"] != "attached" {
		t.Fatalf("ls with a dead seed worktree: %v", ls)
	}
	data(t, w.do("assign", "feat"))
	data(t, w.do("assign", "other", "--dry-run"))
	data(t, w.do("park", "feat"))
	if ls := rows2(t, w); ls["state"] != "free" {
		t.Fatalf("slot after park: %v", ls)
	}
	data(t, w.do("assign", "other"))
	// A second slot clones libs/b from the seed store itself.
	data(t, w.do("assign", "third", "--dry-run"))
	third := data(t, w.do("assign", "third"))
	if third["slot"] != float64(2) || subRows(t, third)["libs/b"]["materialize"] != "clone_seed" {
		t.Fatalf("third: %v", third)
	}
	if _, err := os.Stat(filepath.Join(w.slot(2), "libs/b", "b.txt")); err != nil {
		t.Fatalf("libs/b not materialized from the seed: %v", err)
	}
}

// TestSubmoduleRemoveFreeSlotWithAnOrphanDir: a free slot keeps libs/b as
// an orphan dir after origin dropped it. remove proves the orphan holds
// nothing that exists only there (no changes, no commits only it reaches;
// I2), refusing before any write when it does, and then deletes it with
// the slot instead of failing in git's non-force worktree remove.
func TestSubmoduleRemoveFreeSlotWithAnOrphanDir(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	drop := filepath.Join(w.root, "p-drop")
	w.git(w.root, "clone", "-q", w.origin, drop)
	w.git(drop, "rm", "-q", "libs/b")
	w.git(drop, "commit", "-q", "-m", "drop b")
	w.git(drop, "push", "-q", "origin", "main")
	data(t, w.do("park", "feat"))
	b := filepath.Join(w.slot(1), "libs/b")

	// Uncommitted work in the orphan: refused, nothing changed.
	stray := filepath.Join(b, "stray.txt")
	w.write(stray, "x")
	e := wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodeDirty)
	if e["details"].(map[string]any)["member"] != "libs/b" {
		t.Fatalf("dirty orphan refusal: %v", e)
	}
	wantError(t, w.do("remove", "1", "--confirm", "1", "--dry-run"), 5, envelope.CodeDirty)
	if _, err := os.Stat(stray); err != nil || strings.TrimSpace(w.mark(1)) != "git-slot:free" {
		t.Fatalf("refused remove changed the slot: %v, mark %q", err, w.mark(1))
	}
	if err := os.Remove(stray); err != nil {
		t.Fatal(err)
	}

	// A detached commit only the orphan reaches: refused.
	gitlink := w.git(b, "rev-parse", "HEAD")
	w.commit(b, "only here")
	e = wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodePreconditionFailed)
	if e["details"].(map[string]any)["member"] != "libs/b" {
		t.Fatalf("stranded orphan refusal: %v", e)
	}
	w.git(b, "switch", "-q", "--detach", gitlink)

	dry := data(t, w.do("remove", "1", "--confirm", "1", "--dry-run"))
	if fmt.Sprint(dry["orphan_dirs"]) != "[libs/b]" {
		t.Fatalf("dry run: %v", dry)
	}
	data(t, w.do("remove", "1", "--confirm", "1"))
	if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
		t.Fatalf("slot 1 survived remove: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.repo, ".git", "modules", "bee", "HEAD")); err != nil {
		t.Fatalf("slot 0's store of libs/b went with the slot: %v", err)
	}
}

// TestSubmoduleGitlinkIsTheTextBaseline: assign, park, and ls say nothing
// about a submodule at the commit its parent records and clean; they speak
// for one whose HEAD moved past that gitlink or that has changes.
func TestSubmoduleGitlinkIsTheTextBaseline(t *testing.T) {
	w := newSubWorld(t)
	r := w.do("--pretty", "assign", "feat")
	if r.code != 0 || strings.Contains(r.out, "libs/") {
		t.Fatalf("assign at every gitlink must not list submodules: exit %d %q", r.code, r.out)
	}
	if ls := rows2(t, w); len(ls["submodules"].([]any)) != 0 {
		t.Fatalf("ls at every gitlink lists submodules: %v", ls)
	}
	if r := w.do("--pretty", "ls", "--changes"); strings.Contains(r.out, "submodule") {
		t.Fatalf("ls text at every gitlink names a submodule: %q", r.out)
	}

	a := filepath.Join(w.slot(1), "libs/a")
	link := w.gitlink(w.slot(1), "HEAD", "libs/a")
	ahead := w.commit(a, "kept on the branch, not yet recorded by the parent")
	w.write(filepath.Join(w.slot(1), "libs/b", "b.txt"), "edited\n")
	drift := map[string]map[string]any{}
	for _, it := range rows2(t, w)["submodules"].([]any) {
		d := it.(map[string]any)
		drift[d["path"].(string)] = d
	}
	if d := drift["libs/a"]; d == nil || d["moved"] != true || d["dirty"] != false || d["head"] != ahead || d["gitlink"] != link {
		t.Fatalf("libs/a past its gitlink: %v", drift)
	}
	if d := drift["libs/b"]; d == nil || d["moved"] != false || d["dirty"] != true {
		t.Fatalf("libs/b with changes: %v", drift)
	}
	if _, ok := drift["libs/a/deep/n"]; ok || len(drift) != 2 {
		t.Fatalf("only the drifted submodules are listed: %v", drift)
	}
	ls := w.do("--pretty", "ls")
	if !strings.Contains(ls.out, "submodule libs/a: at "+ahead[:12]+", not "+link[:12]) || !strings.Contains(ls.out, "submodule libs/b: has changes") || strings.Contains(ls.out, "deep/n") {
		t.Fatalf("ls text: %q", ls.out)
	}
	again := w.do("--pretty", "assign", "feat")
	if again.code != 0 || !strings.Contains(again.out, "libs/a: at "+ahead[:12]) || !strings.Contains(again.out, "libs/b: has changes") || strings.Contains(again.out, "deep/n") {
		t.Fatalf("assign text: exit %d %q", again.code, again.out)
	}

	w.git(filepath.Join(w.slot(1), "libs/b"), "checkout", "--", "b.txt")
	w.git(a, "reset", "-q", "--keep", link)
	park := w.do("--pretty", "park", "feat")
	if park.code != 0 || strings.Contains(park.out, "libs/") || !strings.Contains(park.out, "  . (feat)") {
		t.Fatalf("park at every gitlink lists only the parent: exit %d %q", park.code, park.out)
	}
}

// wantUnclonedRefusal: remove (dry run and real) of slot 1 refuses with
// precondition_failed naming member, the slot stays locked free, and file
// keeps its content.
func wantUnclonedRefusal(t *testing.T, w *subWorld, member, file, content string) {
	t.Helper()
	for _, args := range [][]string{{"remove", "1", "--confirm", "1", "--dry-run"}, {"remove", "1", "--confirm", "1"}} {
		e := wantError(t, w.do(args...), 5, envelope.CodePreconditionFailed)
		d := e["details"].(map[string]any)
		if d["member"] != member || !strings.HasPrefix(fmt.Sprint(e["next_action"]), "ls -la ") {
			t.Fatalf("%v: refusal must name %s and list it: %v", args, member, e)
		}
		if b, err := os.ReadFile(file); err != nil || string(b) != content {
			t.Fatalf("%v lost %s: %q %v", args, file, b, err)
		}
		if strings.TrimSpace(w.mark(1)) != "git-slot:free" {
			t.Fatalf("%v: slot 1 is no longer locked free: %q", args, w.mark(1))
		}
	}
}

// TestSubmoduleRemoveRefusesFilesInUnclonedDir: an active submodule the
// slot skipped (no local store, origin unreachable) leaves a gitlink
// directory git does not track; a file in it makes remove refuse (dry run
// too) with nothing changed. Once the directory is empty again, remove
// goes.
func TestSubmoduleRemoveRefusesFilesInUnclonedDir(t *testing.T) {
	w := newSubWorld(t)
	if err := os.RemoveAll(filepath.Join(w.repo, ".git", "modules", "bee")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(w.b, w.b+".away"); err != nil {
		t.Fatal(err)
	}
	data(t, w.do("assign", "feat"))
	data(t, w.do("park", "feat"))
	precious := filepath.Join(w.slot(1), "libs/b", "precious.txt")
	w.write(precious, "mine\n")
	if ls := rows2(t, w); ls["state"] != "free" {
		t.Fatalf("a file in an uncloned checkout must leave the slot free: %v", ls)
	}
	wantUnclonedRefusal(t, w, "libs/b", precious, "mine\n")

	if err := os.Remove(precious); err != nil {
		t.Fatal(err)
	}
	gone := data(t, w.do("remove", "1", "--confirm", "1"))
	if gone["changed"] != true || fmt.Sprint(gone["submodules_uninitialized"]) != "[libs/b]" {
		t.Fatalf("remove with an empty uncloned checkout: %v", gone)
	}
	if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
		t.Fatalf("slot 1 survived remove: %v", err)
	}
}

// TestSubmoduleRemoveRefusesFilesInInactiveUnclonedDir: submodules slot 0
// does not activate are never cloned; a file in such a directory, at the
// parent or inside an initialized submodule, makes remove refuse, and so
// does a symlink in its place. An empty one removes cleanly.
func TestSubmoduleRemoveRefusesFilesInInactiveUnclonedDir(t *testing.T) {
	w := newSubWorld(t)
	w.git(w.repo, "config", "submodule.bee.active", "false")
	w.git(filepath.Join(w.repo, "libs/a"), "config", "submodule.deep/n.active", "false")
	data(t, w.do("assign", "a1"))
	data(t, w.do("park", "a1"))
	b := filepath.Join(w.slot(1), "libs/b")
	n := filepath.Join(w.slot(1), "libs/a/deep/n")
	for _, dir := range []string{b, n} {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("an inactive submodule must stay an empty directory: %v %v", entries, err)
		}
	}

	precious := filepath.Join(b, "notes", "precious.txt")
	w.write(precious, "mine\n")
	if ls := rows2(t, w); ls["state"] != "free" {
		t.Fatalf("slot with a file in an inactive submodule dir: %v", ls)
	}
	wantUnclonedRefusal(t, w, "libs/b", precious, "mine\n")
	if err := os.RemoveAll(filepath.Join(b, "notes")); err != nil {
		t.Fatal(err)
	}

	nested := filepath.Join(n, "precious.txt")
	w.write(nested, "deep\n")
	wantUnclonedRefusal(t, w, "libs/a/deep/n", nested, "deep\n")
	if err := os.Remove(nested); err != nil {
		t.Fatal(err)
	}

	// A symlink in the submodule's place: git itself refuses to read the
	// slot, so remove stops before any proof, and nothing changes.
	outside := filepath.Join(w.root, "outside-b")
	keep := filepath.Join(outside, "keep.txt")
	w.write(keep, "outside\n")
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, b); err != nil {
		t.Fatal(err)
	}
	if r := w.do("remove", "1", "--confirm", "1"); r.code == 0 || envelopeOf(t, r)["changed"] != false {
		t.Fatalf("remove through a symlinked submodule dir: exit %d %s", r.code, r.out)
	}
	if got, err := os.ReadFile(keep); err != nil || string(got) != "outside\n" || strings.TrimSpace(w.mark(1)) != "git-slot:free" {
		t.Fatalf("remove reached through the symlink: %q %v, mark %q", got, err, w.mark(1))
	}
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(b, 0o755); err != nil {
		t.Fatal(err)
	}

	// Empty again: nothing to lose, remove goes.
	gone := data(t, w.do("remove", "1", "--confirm", "1"))
	if gone["changed"] != true {
		t.Fatalf("remove with empty inactive submodule dirs: %v", gone)
	}
	if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
		t.Fatalf("slot 1 survived remove: %v", err)
	}
}
