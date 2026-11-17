package gitx

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/est7/git-slot/internal/envelope"
)

// This file holds one typed method per argv form git-slot runs. Each builds
// its Cmd here, so callers never assemble an argv and check sees every one.

// Worktree is one entry of `git worktree list --porcelain -z`.
type Worktree struct {
	Path string
	// Head is the checked-out commit; "" in an unborn or bare entry.
	Head string
	// Branch is the full ref ("refs/heads/b"), or "" when detached.
	Branch string
	Bare   bool
	// Locked says the worktree is locked; LockReason is its reason, if any.
	Locked     bool
	LockReason string
	// Prunable says git considers the entry stale (its directory is gone).
	Prunable bool
}

// Worktrees lists every worktree of the repository; the first is the main
// worktree.
func (r Runner) Worktrees(ctx context.Context) ([]Worktree, error) {
	out, err := r.Run(ctx, newCmd("worktree", "list", "--porcelain", "-z"))
	if err != nil {
		return nil, err
	}
	var list []Worktree
	var cur *Worktree
	for _, field := range strings.Split(string(out), "\x00") {
		if field == "" {
			cur = nil
			continue
		}
		key, val, _ := strings.Cut(field, " ")
		if key == "worktree" {
			list = append(list, Worktree{Path: filepath.Clean(val)})
			cur = &list[len(list)-1]
			continue
		}
		if cur == nil {
			return nil, envelope.New(envelope.CodeInternal, "git worktree list: field %q outside an entry", key)
		}
		switch key {
		case "HEAD":
			cur.Head = val
		case "branch":
			cur.Branch = val
		case "bare":
			cur.Bare = true
		case "locked":
			cur.Locked, cur.LockReason = true, val
		case "prunable":
			cur.Prunable = true
		}
	}
	if len(list) == 0 {
		return nil, envelope.New(envelope.CodeInternal, "git worktree list printed no worktrees")
	}
	return list, nil
}

// Commit resolves rev to a full commit id. found is false when rev names
// no commit (rev-parse --verify --quiet exits 1).
func (r Runner) Commit(ctx context.Context, rev string) (sha string, found bool, err error) {
	out, status, err := r.exec(ctx, newCmd("rev-parse", "--verify", "--quiet", rev+"^{commit}"))
	if status == 1 {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(string(out)), true, nil
}

// Changes lists the paths `git status` reports in this worktree: modified,
// staged, and untracked, never ignored ones (warm caches stay invisible).
func (r Runner) Changes(ctx context.Context) ([]string, error) {
	out, err := r.Run(ctx, newCmd("status", "--porcelain=v1", "-z", "--untracked-files=normal"))
	if err != nil {
		return nil, err
	}
	var paths []string
	fields := strings.Split(string(out), "\x00")
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if len(f) < 4 {
			continue
		}
		paths = append(paths, f[3:])
		// A rename or copy is followed by its source path.
		if f[0] == 'R' || f[0] == 'C' {
			i++
		}
	}
	return paths, nil
}

// Stranded reports whether commit sha has history no branch, tag, or
// remote-tracking ref reaches: work that only a detached HEAD keeps.
func (r Runner) Stranded(ctx context.Context, sha string) (bool, error) {
	out, err := r.Run(ctx, newCmd("rev-list", "--max-count=1", sha, "--not", "--branches", "--tags", "--remotes"))
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// RemoteHead asks origin for its default branch and tip (read-only).
func (r Runner) RemoteHead(ctx context.Context) (branch, sha string, err error) {
	out, err := r.Run(ctx, newCmd("ls-remote", "--symref", "origin", "HEAD"))
	if err != nil {
		return "", "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		left, right, _ := strings.Cut(line, "\t")
		if right != "HEAD" {
			continue
		}
		if ref, ok := strings.CutPrefix(left, "ref: "); ok {
			branch = strings.TrimPrefix(ref, "refs/heads/")
		} else if IsFullOID(left) {
			sha = left
		}
	}
	if branch == "" || sha == "" {
		return "", "", envelope.New(envelope.CodeGitFailed, "git ls-remote --symref origin HEAD named no default branch").
			WithDetails(map[string]any{"stdout": bounded(string(out))})
	}
	return branch, sha, nil
}

// FetchBranch fetches origin's branch, updating its remote-tracking ref
// through the configured refspec.
func (r Runner) FetchBranch(ctx context.Context, branch string) error {
	_, err := r.Run(ctx, newCmd("fetch", "--quiet", "origin", branch))
	return err
}

// LocalRemoteHead reads the local refs/remotes/origin/HEAD without the
// network. found is false when it is not set.
func (r Runner) LocalRemoteHead(ctx context.Context) (branch, sha string, found bool, err error) {
	out, status, err := r.exec(ctx, newCmd("rev-parse", "--verify", "--quiet", "--symbolic-full-name", "refs/remotes/origin/HEAD"))
	if status == 1 {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	ref := strings.TrimSpace(string(out))
	branch, ok := strings.CutPrefix(ref, "refs/remotes/origin/")
	if !ok || branch == "HEAD" {
		return "", "", false, nil
	}
	sha, found, err = r.Commit(ctx, ref)
	return branch, sha, found, err
}

// Upstream is branch's upstream ref ("refs/remotes/origin/main"), or "".
func (r Runner) Upstream(ctx context.Context, branch string) (string, error) {
	out, err := r.Run(ctx, newCmd("branch", "--list", "--format=%(upstream)", branch))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// UnsetUpstream removes branch's upstream.
func (r Runner) UnsetUpstream(ctx context.Context, branch string) error {
	_, err := r.Run(ctx, newCmd("branch", "--unset-upstream", branch))
	return err
}

// AddLockedDetached creates a worktree at path, detached at sha and locked
// with reason in the same command, so it is never unlocked.
func (r Runner) AddLockedDetached(ctx context.Context, path, sha, reason string) error {
	_, err := r.Run(ctx, newCmd("worktree", "add", "--quiet", "--detach", "--lock", "--reason", reason, path, sha))
	return err
}

// SwitchTo checks out the existing local branch; it never guesses a
// tracking branch from a remote one.
func (r Runner) SwitchTo(ctx context.Context, branch string) error {
	_, err := r.Run(ctx, newCmd("switch", "--quiet", "--no-guess", branch))
	return err
}

// SwitchNew creates branch at sha without an upstream and checks it out.
func (r Runner) SwitchNew(ctx context.Context, branch, sha string) error {
	_, err := r.Run(ctx, newCmd("switch", "--quiet", "--no-guess", "--no-track", "-c", branch, sha))
	return err
}

// LockWorktree locks the worktree at path with reason.
func (r Runner) LockWorktree(ctx context.Context, path, reason string) error {
	_, err := r.Run(ctx, newCmd("worktree", "lock", "--reason", reason, path))
	return err
}

// UnlockWorktree unlocks the worktree at path.
func (r Runner) UnlockWorktree(ctx context.Context, path string) error {
	_, err := r.Run(ctx, newCmd("worktree", "unlock", path))
	return err
}

// RemoveWorktree removes a clean, unlocked worktree; git refuses a dirty
// one (never --force).
func (r Runner) RemoveWorktree(ctx context.Context, path string) error {
	_, err := r.Run(ctx, newCmd("worktree", "remove", path))
	return err
}
