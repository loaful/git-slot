package gitx

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// opsRepo is a clone of a bare origin (default branch main, one commit)
// with origin/HEAD set, the shape git-slot works on.
func opsRepo(t *testing.T) (env []string, root, repo string) {
	t.Helper()
	env = testEnv(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin := filepath.Join(root, "origin.git")
	repo = filepath.Join(root, "repo")
	git(t, env, root, "init", "-q", "--bare", "-b", "main", origin)
	git(t, env, root, "init", "-q", "-b", "main", repo)
	git(t, env, repo, "remote", "add", "origin", origin)
	git(t, env, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "root")
	git(t, env, repo, "push", "-q", "origin", "main")
	git(t, env, repo, "remote", "set-head", "origin", "main")
	return env, root, repo
}

func TestRunnerOpsReadWorktreesRefsAndChanges(t *testing.T) {
	env, root, repo := opsRepo(t)
	r := Runner{Dir: repo, Environ: env}
	head, found, err := r.Commit(ctx(t), "HEAD")
	if err != nil || !found || !IsFullOID(head) {
		t.Fatalf("Commit(HEAD) = %q, %v, %v", head, found, err)
	}
	if _, found, err := r.Commit(ctx(t), "nosuch"); found || err != nil {
		t.Fatalf("Commit(nosuch) found=%v err=%v; want absent without error", found, err)
	}

	wt := filepath.Join(root, "repo.slots", "slot-01")
	if err := r.AddLockedDetached(ctx(t), wt, head, "git-slot:free"); err != nil {
		t.Fatal(err)
	}
	list, err := r.Worktrees(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Path != repo || list[0].Branch != "refs/heads/main" {
		t.Fatalf("main entry: %+v", list)
	}
	if w := list[1]; w.Path != wt || w.Head != head || w.Branch != "" || !w.Locked || w.LockReason != "git-slot:free" {
		t.Fatalf("slot entry: %+v", w)
	}

	branch, sha, err := r.RemoteHead(ctx(t))
	if err != nil || branch != "main" || sha != head {
		t.Fatalf("RemoteHead = %q %q %v", branch, sha, err)
	}
	branch, sha, found, err = r.LocalRemoteHead(ctx(t))
	if err != nil || !found || branch != "main" || sha != head {
		t.Fatalf("LocalRemoteHead = %q %q %v %v", branch, sha, found, err)
	}

	s := r.In(wt)
	if paths, err := s.Changes(ctx(t)); err != nil || len(paths) != 0 {
		t.Fatalf("clean slot Changes = %v, %v", paths, err)
	}
	if err := os.WriteFile(filepath.Join(wt, "new file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if paths, err := s.Changes(ctx(t)); err != nil || !slices.Equal(paths, []string{"new file.txt"}) {
		t.Fatalf("Changes = %q, %v", paths, err)
	}
	if stranded, err := s.Stranded(ctx(t), head); err != nil || stranded {
		t.Fatalf("pushed head stranded=%v err=%v", stranded, err)
	}
	git(t, env, wt, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "detached work")
	local, _, _ := s.Commit(ctx(t), "HEAD")
	if stranded, err := s.Stranded(ctx(t), local); err != nil || !stranded {
		t.Fatalf("detached commit stranded=%v err=%v", stranded, err)
	}

	if err := s.SwitchNew(ctx(t), "feat", head); err != nil {
		t.Fatal(err)
	}
	if up, err := s.Upstream(ctx(t), "feat"); err != nil || up != "" {
		t.Fatalf("new branch upstream = %q, %v; want none", up, err)
	}
	if up, err := r.Upstream(ctx(t), "main"); err != nil || up != "" {
		t.Fatalf("main upstream = %q, %v", up, err)
	}
}

func TestRunnerOpsSwitchNeverGuessesARemoteBranch(t *testing.T) {
	env, _, repo := opsRepo(t)
	git(t, env, repo, "push", "-q", "origin", "main:remote-only")
	git(t, env, repo, "fetch", "-q", "origin")
	err := Runner{Dir: repo, Environ: env}.SwitchTo(ctx(t), "remote-only")
	if err == nil || !strings.Contains(err.Error(), "git_failed") {
		t.Fatalf("switch to a remote-only branch = %v; want git_failed (no --guess)", err)
	}
}

func TestRunnerOpsRemoteHeadFailsWithoutOrigin(t *testing.T) {
	env, _, repo := opsRepo(t)
	git(t, env, repo, "remote", "remove", "origin")
	r := Runner{Dir: repo, Environ: env}
	if _, _, err := r.RemoteHead(ctx(t)); err == nil {
		t.Fatal("RemoteHead without origin succeeded")
	}
	if _, _, found, err := r.LocalRemoteHead(ctx(t)); found || err != nil {
		t.Fatalf("LocalRemoteHead without origin found=%v err=%v", found, err)
	}
}

// TestRunnerOpsSquashOracle drives the plumbing park's exact delivery rule
// reads, on real git: the merge bases of a squash-merged branch and main,
// the paths the branch changed, and the paths where the branch and main
// differ (a whitespace-only difference, a binary change, and a mode change
// each count); criss-cross history has two merge bases; and a commit no
// origin ref reaches is listed until it is excluded.
func TestRunnerOpsSquashOracle(t *testing.T) {
	env, _, repo := opsRepo(t)
	r := Runner{Dir: repo, Environ: env}
	commit := func(msg string, files map[string]string) string {
		t.Helper()
		for p, c := range files {
			if err := os.WriteFile(filepath.Join(repo, p), []byte(c), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		git(t, env, repo, "add", ".")
		git(t, env, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", msg)
		sha, _, err := r.Commit(ctx(t), "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	pathsOf := func(from, to string, trees bool) string {
		t.Helper()
		ps, err := r.ChangedPaths(ctx(t), from, to, trees)
		if err != nil {
			t.Fatalf("ChangedPaths(%s, %s, %v): %v", from, to, trees, err)
		}
		return strings.Join(ps, ",")
	}
	paths := func(from, to string) string { t.Helper(); return pathsOf(from, to, false) }
	base := commit("base", map[string]string{"f.txt": "a\n", "b.bin": "\x00\x01", "sp.txt": "value = \"x\"\n"})
	git(t, env, repo, "switch", "-q", "-c", "feat")
	commit("feat one", map[string]string{"f.txt": "a\nb\n"})
	tip := commit("feat two", map[string]string{"f.txt": "a\nb\nc\n", "sp.txt": "value = \"a b\"\n"})
	git(t, env, repo, "switch", "-q", "main")
	commit("unrelated", map[string]string{"g.txt": "g\n"})
	git(t, env, repo, "merge", "-q", "--squash", "feat")
	squashed := commit("squash", nil)

	if mbs, err := r.MergeBases(ctx(t), squashed, tip); err != nil || len(mbs) != 1 || mbs[0] != base {
		t.Fatalf("MergeBases = %v %v, want [%s]", mbs, err, base)
	}
	if got := paths(base, tip); got != "f.txt,sp.txt" {
		t.Fatalf("paths the branch changed: %q", got)
	}
	if got := paths(tip, squashed); got != "g.txt" {
		t.Fatalf("paths where the squash differs from the branch: %q", got)
	}
	if got := paths(tip, tip); got != "" {
		t.Fatalf("a commit against itself: %q", got)
	}

	// A whitespace-only difference, a binary change, and a mode change are
	// all differences.
	git(t, env, repo, "switch", "-q", "-c", "other", base)
	ws := commit("no space", map[string]string{"sp.txt": "value = \"ab\"\n", "b.bin": "\x00\x07"})
	if got := paths(tip, ws); !strings.Contains(got, "sp.txt") || !strings.Contains(got, "b.bin") {
		t.Fatalf("whitespace and binary differences: %q", got)
	}
	if err := os.Chmod(filepath.Join(repo, "f.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	exec := commit("mode", nil)
	if got := paths(ws, exec); got != "f.txt" {
		t.Fatalf("a mode change: %q", got)
	}

	// A file that became a directory: leaves alone name only the new file,
	// trees name the path itself too; an unrelated changed directory is
	// named at its own path, not at its siblings'.
	git(t, env, repo, "switch", "-q", "-c", "gone", base)
	git(t, env, repo, "rm", "-q", "f.txt")
	gone := commit("drop f.txt", nil)
	if err := os.MkdirAll(filepath.Join(repo, "f.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	asDir := commit("f.txt is a directory", map[string]string{"f.txt/child": "c\n"})
	if got := paths(gone, asDir); got != "f.txt/child" {
		t.Fatalf("leaves only: %q", got)
	}
	if got := pathsOf(gone, asDir, true); got != "f.txt,f.txt/child" {
		t.Fatalf("with trees: %q", got)
	}

	// Criss-cross merges leave two best common ancestors.
	git(t, env, repo, "switch", "-q", "-c", "x1", base)
	x1 := commit("x1", map[string]string{"x1.txt": "1\n"})
	git(t, env, repo, "switch", "-q", "-c", "x2", base)
	x2 := commit("x2", map[string]string{"x2.txt": "2\n"})
	git(t, env, repo, "-c", "user.name=t", "-c", "user.email=t@t", "merge", "-q", "--no-edit", x1)
	git(t, env, repo, "switch", "-q", "x1")
	git(t, env, repo, "-c", "user.name=t", "-c", "user.email=t@t", "merge", "-q", "--no-edit", x2)
	a, _, _ := r.Commit(ctx(t), "x1")
	b, _, _ := r.Commit(ctx(t), "x2")
	if mbs, err := r.MergeBases(ctx(t), a, b); err != nil || len(mbs) != 2 {
		t.Fatalf("criss-cross MergeBases = %v %v, want two", mbs, err)
	}

	unpushed, truncated, err := r.Unpushed(ctx(t), tip, "")
	if err != nil || truncated || len(unpushed) != 3 || unpushed[0] != tip {
		t.Fatalf("Unpushed(tip) = %v %v %v; want feat two, feat one, base", unpushed, truncated, err)
	}
	if none, _, err := r.Unpushed(ctx(t), base, squashed); err != nil || len(none) != 0 {
		t.Fatalf("Unpushed(base, also main) = %v %v", none, err)
	}
	if _, err := r.ChangedPaths(ctx(t), base, strings.Repeat("e", 40), false); envelopeCode(err) != "git_failed" {
		t.Fatalf("an unknown commit: %v", err)
	}
}

func envelopeCode(err error) string {
	if err == nil {
		return ""
	}
	code, _, _ := strings.Cut(err.Error(), ":")
	return code
}
