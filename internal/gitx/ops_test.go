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

// TestRunnerOpsSquashOracle drives park's delivery oracle on real git: a
// branch squash-merged after an unrelated commit has its patch-id among
// main's; a different change to the same binary file does not; and a
// commit no origin ref reaches is listed until it is excluded.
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
		git(t, env, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", msg)
		sha, _, err := r.Commit(ctx(t), "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	base := commit("base", map[string]string{"f.txt": "a\n", "b.bin": "\x00\x01"})
	git(t, env, repo, "switch", "-q", "-c", "feat")
	commit("feat one", map[string]string{"f.txt": "a\nb\n"})
	tip := commit("feat two", map[string]string{"f.txt": "a\nb\nc\n"})
	git(t, env, repo, "switch", "-q", "main")
	commit("unrelated", map[string]string{"g.txt": "g\n"})
	git(t, env, repo, "merge", "-q", "--squash", "feat")
	squashed := commit("squash", nil)

	mb, found, err := r.MergeBase(ctx(t), squashed, tip)
	if err != nil || !found || mb != base {
		t.Fatalf("MergeBase = %q %v %v, want %s", mb, found, err, base)
	}
	id, err := r.PatchID(ctx(t), mb, tip)
	if err != nil || id == "" {
		t.Fatalf("PatchID = %q %v", id, err)
	}
	ids, err := r.PatchIDs(ctx(t), mb, squashed)
	if err != nil || len(ids) != 2 || !ids[id] {
		t.Fatalf("PatchIDs = %v %v; want the two main commits, the squash's being %s", ids, err, id)
	}
	if empty, err := r.PatchID(ctx(t), tip, tip); err != nil || empty != "" {
		t.Fatalf("an empty diff has patch-id %q %v", empty, err)
	}

	// Two different changes to one binary file must not share a patch-id.
	git(t, env, repo, "switch", "-q", "-c", "bin1", base)
	b1 := commit("bin one", map[string]string{"b.bin": "\x00\x09"})
	git(t, env, repo, "switch", "-q", "-c", "bin2", base)
	b2 := commit("bin two", map[string]string{"b.bin": "\x00\x07"})
	id1, err1 := r.PatchID(ctx(t), base, b1)
	id2, err2 := r.PatchID(ctx(t), base, b2)
	if err1 != nil || err2 != nil || id1 == "" || id1 == id2 {
		t.Fatalf("binary patch-ids %q %q (%v %v) must differ", id1, id2, err1, err2)
	}

	unpushed, truncated, err := r.Unpushed(ctx(t), tip, "")
	if err != nil || truncated || len(unpushed) != 3 || unpushed[0] != tip {
		t.Fatalf("Unpushed(tip) = %v %v %v; want feat two, feat one, base", unpushed, truncated, err)
	}
	if none, _, err := r.Unpushed(ctx(t), base, squashed); err != nil || len(none) != 0 {
		t.Fatalf("Unpushed(base, also main) = %v %v", none, err)
	}
	if _, err := r.PatchIDs(ctx(t), mb, strings.Repeat("e", 40)); envelopeCode(err) != "git_failed" {
		t.Fatalf("a failing pipeline stage: %v", err)
	}
}

func envelopeCode(err error) string {
	if err == nil {
		return ""
	}
	code, _, _ := strings.Cut(err.Error(), ":")
	return code
}
