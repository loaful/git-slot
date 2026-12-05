package slot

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

func testEnv(t *testing.T) []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
}

func run(t *testing.T, env []string, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestRollbackIncompleteNamesTheRecovery: the parent's switch fails, then
// undoing the submodule's switch fails too (both through the fault seam).
// assign returns rollback_incomplete, exit 1, whose next_action, run as it
// is, finishes the rollback and leaves the slot free.
func TestRollbackIncompleteNamesTheRecovery(t *testing.T) {
	env := testEnv(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	git := func(dir string, args ...string) string {
		return run(t, env, dir, "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "protocol.file.allow=always"}, args...)...)
	}
	git(root, "init", "-q", "--bare", "-b", "main", "s.git")
	git(root, "init", "-q", "--bare", "-b", "main", "origin.git")
	git(root, "init", "-q", "-b", "main", "s-seed")
	if err := os.WriteFile(filepath.Join(root, "s-seed", "f"), []byte("f\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(filepath.Join(root, "s-seed"), "add", ".")
	git(filepath.Join(root, "s-seed"), "commit", "-q", "-m", "s")
	git(filepath.Join(root, "s-seed"), "push", "-q", filepath.Join(root, "s.git"), "main")
	repo := filepath.Join(root, "repo")
	git(root, "clone", "-q", filepath.Join(root, "origin.git"), repo)
	git(repo, "commit", "-q", "--allow-empty", "-m", "root")
	git(repo, "submodule", "add", "-q", filepath.Join(root, "s.git"), "libs/s")
	git(repo, "commit", "-q", "-m", "sub")
	git(repo, "push", "-q", "origin", "main")
	git(repo, "remote", "set-head", "origin", "main")

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r, err := Open(ctx, repo, env)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Assign(ctx, AssignRequest{Branch: "x", Wait: time.Second}); err != nil {
		t.Fatal(err)
	}
	slot := r.Path(1)
	sub := filepath.Join(slot, "libs/s")
	gitlink := strings.Fields(git(slot, "ls-tree", "HEAD", "libs/s"))[2]
	// Park by hand.
	git(slot, "switch", "-q", "--detach", "origin/main")
	git(sub, "switch", "-q", "--detach", gitlink)
	git(sub, "branch", "-q", "-D", "x")
	git(repo, "branch", "-q", "-D", "x")
	git(repo, "worktree", "unlock", slot)
	git(repo, "worktree", "lock", "--reason", MarkFree, slot)

	r.fault = func(_ context.Context, phase, member string) error {
		if (phase == "apply" && member == ".") || (phase == "rollback" && member == "libs/s") {
			return envelope.New(envelope.CodeGitFailed, "injected %s fault in %s", phase, member)
		}
		return nil
	}
	res, _, err := r.Assign(ctx, AssignRequest{Branch: "c", Wait: time.Second})
	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != envelope.CodeRollbackIncomplete || envelope.ExitCode(e.Code) != 1 || !e.Changed {
		t.Fatalf("want rollback_incomplete marked changed, got %v", err)
	}
	// The slot changed, so the result names it, not attached.
	if res.SlotID != "slot-01" || res.Path != slot || res.Attached || res.Lease != "" {
		t.Fatalf("result of a changed failure: %+v", res)
	}
	recover := e.Details.(map[string]any)["recover"].([]string)
	want := []string{
		"git -C " + sub + " switch --detach " + gitlink,
		"git -C " + sub + " update-ref -d refs/heads/c " + gitlink,
	}
	if strings.Join(recover, "\n") != strings.Join(want, "\n") || e.NextAction != strings.Join(want, " && ") {
		t.Fatalf("recover %q next_action %q, want %q", recover, e.NextAction, want)
	}
	if b := git(sub, "branch", "--show-current"); b != "c" {
		t.Fatalf("fixture: the failed rollback should leave libs/s on c, got %q", b)
	}

	run(t, env, root, "/bin/sh", "-c", e.NextAction)
	r.fault = nil
	rows, err := r.List(ctx, false)
	if err != nil || len(rows) != 1 || rows[0].State != KindFree {
		t.Fatalf("after running next_action: %+v %v", rows, err)
	}
	if out := git(sub, "for-each-ref", "refs/heads/c"); out != "" {
		t.Fatalf("branch c survived the recovery: %s", out)
	}
}
