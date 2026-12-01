package gitx

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
)

// testEnv isolates git from the user's and system config.
func testEnv(t *testing.T) []string {
	t.Helper()
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_SLOT_STATE_DIR=" + t.TempDir(),
	}
}

func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-git")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestRunnerSetsPromptLocaleAndDropsRedirection(t *testing.T) {
	r := Runner{
		Dir:     t.TempDir(),
		Environ: append(testEnv(t), "GIT_DIR=/elsewhere", "GIT_WORK_TREE=/elsewhere", "GIT_INDEX_FILE=/x", "LC_ALL=en_US.UTF-8", "GIT_TERMINAL_PROMPT=1", "KEEP_ME=yes"),
		program: script(t, "env; cat\n"),
	}
	out, err := r.Run(ctx(t), newCmd("rev-parse", "--show-toplevel"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	count := map[string]int{}
	for _, l := range lines {
		k, _, _ := strings.Cut(l, "=")
		count[k]++
		switch k {
		case "GIT_TERMINAL_PROMPT":
			if l != "GIT_TERMINAL_PROMPT=0" {
				t.Errorf("want GIT_TERMINAL_PROMPT=0, got %s", l)
			}
		case "LC_ALL":
			if l != "LC_ALL=C" {
				t.Errorf("want LC_ALL=C, got %s", l)
			}
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE":
			t.Errorf("redirection variable leaked: %s", l)
		}
	}
	if count["GIT_TERMINAL_PROMPT"] != 1 || count["LC_ALL"] != 1 || count["KEEP_ME"] != 1 {
		t.Fatalf("env counts %v in %q", count, out)
	}
}

func TestRunnerRefusesForbiddenArgvBeforeExec(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	r := Runner{Dir: t.TempDir(), Environ: testEnv(t), program: script(t, "touch "+marker+"\n")}
	_, err := r.Run(ctx(t), newCmd("stash"))
	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != envelope.CodeInternal || !strings.Contains(e.Message, "I2") {
		t.Fatalf("want internal I2 refusal, got %v", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("a refused argv still executed")
	}
}

func git(t *testing.T, env []string, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestRunnerCommonDirFromLinkedWorktree(t *testing.T) {
	env := testEnv(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	git(t, env, root, "init", "-q", "-b", "main", repo)
	git(t, env, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "root")
	wt := filepath.Join(root, "wt")
	git(t, env, repo, "worktree", "add", "-q", "--detach", wt)

	for _, dir := range []string{repo, wt} {
		r := Runner{Dir: dir, Environ: env}
		got, err := r.CommonDir(ctx(t))
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(repo, ".git"); got != want {
			t.Errorf("CommonDir from %s = %s, want %s", dir, got, want)
		}
	}
	top, err := Runner{Dir: wt, Environ: env}.TopLevel(ctx(t))
	if err != nil || top != wt {
		t.Fatalf("TopLevel = %q, %v; want %s", top, err, wt)
	}
}

func TestRunnerGitFailureIsTyped(t *testing.T) {
	r := Runner{Dir: t.TempDir(), Environ: append(testEnv(t), "GIT_CEILING_DIRECTORIES=/")}
	_, err := r.CommonDir(ctx(t))
	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != envelope.CodeGitFailed {
		t.Fatalf("want git_failed, got %v", err)
	}
	d, _ := e.Details.(map[string]any)
	if d["argv"] == nil || !strings.Contains(d["stderr"].(string), "not a git repository") {
		t.Fatalf("details must carry argv and stderr: %+v", e.Details)
	}
}

func TestRunnerRefusesEmptyDir(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	r := Runner{Environ: testEnv(t), program: script(t, "touch "+marker+"\n")}
	_, err := r.Run(ctx(t), newCmd("rev-parse", "--show-toplevel"))
	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != envelope.CodeInternal {
		t.Fatalf("empty Dir must be internal, got %v", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("ran git with no directory")
	}
}

func TestRunnerCancellationIsTyped(t *testing.T) {
	r := Runner{Dir: t.TempDir(), Environ: testEnv(t), program: script(t, "sleep 5\n")}
	c, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := r.Run(c, newCmd("rev-parse", "--show-toplevel"))
	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != envelope.CodeCancelled || !e.Retryable {
		t.Fatalf("want retryable cancelled, got %v", err)
	}
}

func TestRunnerStripsControlsFromGitStderr(t *testing.T) {
	r := Runner{Dir: t.TempDir(), Environ: testEnv(t), program: script(t, `printf 'fatal: \033[31mred\342\200\256evil\302\205x\n' >&2; exit 1`+"\n")}
	_, err := r.Run(ctx(t), newCmd("rev-parse", "--show-toplevel"))
	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != envelope.CodeGitFailed {
		t.Fatalf("want git_failed, got %v", err)
	}
	for _, s := range []string{e.Message, e.Details.(map[string]any)["stderr"].(string)} {
		if strings.ContainsAny(s, "\x1b\u202e\u0085") {
			t.Errorf("control or bidi bytes survived: %q", s)
		}
	}
	if !strings.Contains(e.Message, "fatal: [31mredevil") {
		t.Errorf("text around the controls must survive: %q", e.Message)
	}
}

func touch(t *testing.T, root string, rels ...string) {
	t.Helper()
	for _, rel := range rels {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func exists(root, rel string) bool {
	_, err := os.Stat(filepath.Join(root, rel))
	return err == nil
}

// TestCleanUntrackedKeepsLiteralDirsInRealGit drives real git: kept dirs
// (spaces, Unicode, glob and negation characters) survive, ignored files
// survive (never -x), and every other untracked file goes.
func TestCleanUntrackedKeepsLiteralDirsInRealGit(t *testing.T) {
	env := testEnv(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	git(t, env, root, "init", "-q", "-b", "main", repo)
	touch(t, repo, ".gitignore")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, env, repo, "add", ".gitignore")
	git(t, env, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "root")
	kept := []string{"orphan module/work", "\u6a21\u5757/x", "!*/y", "*/z", "nested/keep me/w"}
	gone := []string{"loose", "sub/loose2", "orphan/q", "nested/other"}
	touch(t, repo, append(append([]string{"build/out"}, kept...), gone...)...)

	c, err := CleanUntracked("orphan module", "\u6a21\u5757", "!*", "*", "nested/keep me")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (Runner{Dir: repo, Environ: env}).Run(ctx(t), c.With(AllowDiscard)); err != nil {
		t.Fatal(err)
	}
	for _, rel := range append([]string{"build/out", ".gitignore"}, kept...) {
		if !exists(repo, rel) {
			t.Errorf("%s was removed", rel)
		}
	}
	for _, rel := range gone {
		if exists(repo, rel) {
			t.Errorf("%s survived clean", rel)
		}
	}
}

func TestRunnerTakesNoOptionalLocks(t *testing.T) {
	r := Runner{
		Dir:     t.TempDir(),
		Environ: append(testEnv(t), "GIT_OPTIONAL_LOCKS=1"),
		program: script(t, "env\n"),
	}
	out, err := r.Run(ctx(t), newCmd("rev-parse", "--show-toplevel"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(l, "GIT_OPTIONAL_LOCKS=") {
			got = append(got, l)
		}
	}
	if len(got) != 1 || got[0] != "GIT_OPTIONAL_LOCKS=0" {
		t.Fatalf("GIT_OPTIONAL_LOCKS lines = %q; want exactly GIT_OPTIONAL_LOCKS=0", got)
	}
}

// TestRunnerClassifiesAuthRefusals pins carry-over (b): a remote that
// refuses credentials is remote_auth (exit 3), while an unreachable remote
// stays git_failed so the offline fallback can apply.
func TestRunnerClassifiesAuthRefusals(t *testing.T) {
	cases := map[string]envelope.Code{
		"git@example.com: Permission denied (publickey).\nfatal: Could not read from remote repository.": envelope.CodeRemoteAuth,
		"remote: HTTP Basic: Access denied\nfatal: Authentication failed for 'https://x/y.git/'":         envelope.CodeRemoteAuth,
		"fatal: could not read Username for 'https://x': terminal prompts disabled":                      envelope.CodeRemoteAuth,
		"fatal: unable to access 'https://x/': The requested URL returned error: 403":                    envelope.CodeRemoteAuth,
		"fatal: '/gone.git' does not appear to be a git repository\nfatal: Could not read from remote":   envelope.CodeGitFailed,
		"ssh: Could not resolve hostname example.com: nodename nor servname provided":                    envelope.CodeGitFailed,
		"fatal: unable to access 'https://x/': Failed to connect to x port 443":                          envelope.CodeGitFailed,
	}
	for stderr, want := range cases {
		r := Runner{Dir: t.TempDir(), Environ: testEnv(t), program: script(t, "cat >&2 <<'X'\n"+stderr+"\nX\nexit 128\n")}
		_, err := r.Run(ctx(t), newCmd("ls-remote", "--symref", "origin", "HEAD"))
		if got := envelope.As(err).Code; got != want {
			t.Errorf("stderr %q: code %s, want %s", stderr, got, want)
		}
	}
}
