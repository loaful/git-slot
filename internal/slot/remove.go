package slot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/est7/git-slot/internal/envelope"
	"github.com/est7/git-slot/internal/gitx"
	"github.com/est7/git-slot/internal/sanitize"
)

// RemoveRequest is one `git-slot remove`.
type RemoveRequest struct {
	Slot   int
	DryRun bool
	// Wait bounds the wait for the slot's lock.
	Wait time.Duration
	// Gate runs on the plan under the slot lock, after every check and
	// before the first write; it is skipped in a dry run. An error stops
	// remove with nothing changed.
	Gate func(RemovePlan) error
}

// RemovePlan is what remove will delete: what pre-remove hooks receive.
type RemovePlan struct {
	Slot   int    `json:"slot"`
	SlotID string `json:"slot_id"`
	Path   string `json:"path"`
	Head   string `json:"head"`
	// SubmodulesInitialized are the submodules whose checkouts and module
	// stores go with the slot; SubmodulesUninitialized the active ones the
	// slot never cloned (slot-relative).
	SubmodulesInitialized   []string `json:"submodules_initialized"`
	SubmodulesUninitialized []string `json:"submodules_uninitialized"`
	// OrphanDirs are the slot's orphan dirs (slot-relative), proven to
	// hold nothing that exists only there; they go with the slot.
	OrphanDirs []string `json:"orphan_dirs"`
}

// RemoveResult is remove's data.
type RemoveResult struct {
	RemovePlan
	Changed bool `json:"changed"`
	DryRun  bool `json:"dry_run"`
}

// Remove deletes slot req.Slot's worktree. Only a Free slot (clean,
// detached, nothing stranded) goes, through git's own non-force remove;
// slot 0 never does. The caller has checked --confirm.
func (r *Repo) Remove(ctx context.Context, req RemoveRequest) (RemoveResult, error) {
	n, dryRun, wait := req.Slot, req.DryRun, req.Wait
	if n == 0 {
		return RemoveResult{}, mainWorktree(r.Main)
	}
	p, err := r.scan(ctx)
	if err != nil {
		return RemoveResult{}, err
	}
	if _, ok := p.find(n); !ok {
		return RemoveResult{}, slotNotFound(n)
	}
	held, err := r.locks.Slot(ctx, n, wait)
	if err != nil {
		return RemoveResult{}, err
	}
	defer held.Release()
	// Read again under the lock: the slot may have changed while we waited.
	if p, err = r.scan(ctx); err != nil {
		return RemoveResult{}, err
	}
	s, ok := p.find(n)
	if !ok {
		return RemoveResult{}, slotNotFound(n)
	}
	st, err := r.inspect(ctx, s)
	if err != nil {
		return RemoveResult{}, err
	}
	free, isFree := st.(Free)
	if !isFree {
		return RemoveResult{}, notFree(s, st)
	}
	teardown, orphans, err := r.submoduleTeardown(ctx, s, free.Orphans)
	if err != nil {
		return RemoveResult{}, err
	}
	init, uninit, err := r.submodulePaths(ctx, s)
	if err != nil {
		return RemoveResult{}, err
	}
	res := RemoveResult{RemovePlan: RemovePlan{Slot: n, SlotID: ID(n), Path: s.Path, Head: free.Head,
		SubmodulesInitialized: init, SubmodulesUninitialized: uninit, OrphanDirs: orphans}, Changed: true, DryRun: dryRun}
	if dryRun {
		return res, nil
	}
	if req.Gate != nil {
		if err := req.Gate(res.RemovePlan); err != nil {
			return RemoveResult{}, err
		}
	}
	if err := teardown(); err != nil {
		return RemoveResult{}, err
	}
	if err := r.git.UnlockWorktree(ctx, s.Path); err != nil {
		return RemoveResult{}, err
	}
	if err := r.git.RemoveWorktree(ctx, s.Path); err != nil {
		// Put the lock back so the slot stays Free and protected.
		if lockErr := r.git.LockWorktree(ctx, s.Path, MarkFree); lockErr != nil {
			relock := sanitize.Command("git", "-C", r.Main, "worktree", "lock", "--reason", MarkFree, s.Path)
			return RemoveResult{}, envelope.New(envelope.CodeRollbackIncomplete, "removing %s failed and relocking it failed too", ID(n)).
				WithNextAction(relock).
				WithDetails(map[string]any{"remove_error": envelope.As(err), "relock_error": envelope.As(lockErr), "recover": []string{relock}}).
				MarkChanged()
		}
		return RemoveResult{}, err
	}
	return res, nil
}

// submoduleTeardown checks that a Free slot's submodules can go and
// returns the step that removes them, so the non-force `git worktree
// remove` accepts the slot (git refuses a worktree whose admin dir has
// modules/, or whose submodules are populated). The Free proof already
// showed every submodule clean and detached at its gitlink. Two things
// it does not cover are refused here: a module store with local branches
// (they exist only in this slot; I2), and a submodule path that passes a
// symlink (emptying it could reach outside the slot). Orphan dirs, which
// the Free proof skips, are proven here (provenOrphan). The step deletes
// the orphan dirs outside every submodule directory (the parent sees them
// as untracked), empties each top-level submodule directory (an empty
// gitlink directory reads as not cloned, so the worktree stays clean), and
// deletes the slot's module stores. orphans lists the orphan dirs.
func (r *Repo) submoduleTeardown(ctx context.Context, s Slot, orphanProblems []Problem) (teardown func() error, orphans []string, err error) {
	subs, _, err := r.walk(ctx, s)
	if err != nil {
		return nil, nil, err
	}
	modules := filepath.Join(s.adminDir, "modules")
	stores, err := moduleStores(modules)
	if err != nil {
		return nil, nil, err
	}
	for _, store := range stores {
		refs, err := r.git.InGitDir(store).LocalBranches(ctx)
		if err != nil {
			return nil, nil, err
		}
		if len(refs) > 0 {
			names := make([]string, 0, len(refs))
			for _, ref := range refs {
				names = append(names, ref.Name)
			}
			return nil, nil, envelope.New(envelope.CodePreconditionFailed, "%s keeps local branches in a submodule store (%s): %s; removing the slot would lose them", ID(s.N), store, strings.Join(names, ", ")).
				WithHint("push or delete those branches, then remove the slot").
				WithNextAction(sanitize.Command("git", "--git-dir="+store, "branch", "--list", "-vv")).
				WithDetails(map[string]any{"store": store, "branches": names})
		}
	}
	var tops []string
	for _, sm := range subs {
		nested := false
		for _, t := range tops {
			if strings.HasPrefix(sm.dir, t+string(filepath.Separator)) {
				nested = true
			}
		}
		if nested {
			continue
		}
		if err := insideWithoutSymlinks(s.Path, sm.dir); err != nil {
			return nil, nil, err
		}
		tops = append(tops, sm.dir)
	}
	var gone []string
	orphans = []string{}
	for _, o := range orphanProblems {
		dir := filepath.Join(s.Path, filepath.FromSlash(o.Member))
		if err := insideWithoutSymlinks(s.Path, dir); err != nil {
			return nil, nil, err
		}
		if err := r.provenOrphan(ctx, s, o.Member, dir); err != nil {
			return nil, nil, err
		}
		orphans = append(orphans, o.Member)
		if !insideAny(dir, tops) {
			gone = append(gone, dir)
		}
	}
	if len(stores) > 0 {
		if err := insideWithoutSymlinks(s.adminDir, modules); err != nil {
			return nil, nil, err
		}
	}
	return func() error {
		for _, dir := range gone {
			if err := os.RemoveAll(dir); err != nil {
				return envelope.New(envelope.CodeInternal, "delete orphan dir %s: %v", dir, err).MarkChanged()
			}
		}
		for _, dir := range tops {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return envelope.New(envelope.CodeInternal, "read %s: %v", dir, err)
			}
			for _, e := range entries {
				if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
					return envelope.New(envelope.CodeInternal, "empty submodule %s: %v", dir, err).MarkChanged()
				}
			}
		}
		if err := os.RemoveAll(modules); err != nil {
			return envelope.New(envelope.CodeInternal, "delete the slot's module stores %s: %v", modules, err).MarkChanged()
		}
		return nil
	}, orphans, nil
}

// provenOrphan refuses to delete the orphan dir at rel (dir) when that
// would lose work (I2): changes or an operation in its checkout, or a HEAD
// that no ref reaches, in its own store or in slot 0's store of the same
// submodule (a hardlink clone of slot 0's store keeps no refs, so slot 0's
// refs are what reach the commits it was cloned with). Local branches in
// its store are refused with the slot's other stores.
func (r *Repo) provenOrphan(ctx context.Context, s Slot, rel, dir string) error {
	g := r.git.In(dir)
	gitDir, _ := gitDirOf(dir)
	status := sanitize.Command("git", "-C", dir, "status")
	if op, _ := operation(gitDir); op != OpNone {
		return envelope.New(envelope.CodeDirty, "orphan dir %s of %s has a %s in progress; removing the slot would lose it", rel, ID(s.N), op).
			WithNextAction(status).
			WithDetails(map[string]any{"member": rel, "op": op})
	}
	changes, err := g.ChangesAll(ctx)
	if err != nil {
		return err
	}
	if len(changes) > 0 {
		return envelope.New(envelope.CodeDirty, "orphan dir %s of %s has uncommitted or untracked changes; removing the slot would lose them", rel, ID(s.N)).
			WithNextAction(status).
			WithDetails(map[string]any{"member": rel, "paths": changes})
	}
	_, head, err := g.HeadBranch(ctx)
	if err != nil {
		return err
	}
	reached, err := r.reached(ctx, g, r.seedOf(s, gitDir), head)
	if err != nil {
		return err
	}
	if !reached {
		return envelope.New(envelope.CodePreconditionFailed, "orphan dir %s of %s is at %s, which no branch, tag, or remote ref reaches; removing the slot would lose it", rel, ID(s.N), short(head)).
			WithHint("push that commit, or name it with a branch and keep the slot").
			WithNextAction(sanitize.Command("git", "-C", dir, "log", "--oneline", "HEAD", "--not", "--branches", "--tags", "--remotes")).
			WithDetails(map[string]any{"member": rel, "head": head})
	}
	return nil
}

// reached: a ref (branch, tag, or remote-tracking ref) of the store g
// reads, or of slot 0's store seed of the same repository, reaches commit.
func (r *Repo) reached(ctx context.Context, g gitx.Runner, seed, commit string) (bool, error) {
	stranded, err := g.Stranded(ctx, commit)
	if err != nil || !stranded {
		return !stranded, err
	}
	if !isGitDir(seed) {
		return false, nil
	}
	sg := r.git.InGitDir(seed)
	if _, found, err := sg.Commit(ctx, commit); err != nil || !found {
		return false, err
	}
	stranded, err = sg.Stranded(ctx, commit)
	return !stranded, err
}

// seedOf is slot 0's store at the same modules/ path as gitDir, a module
// store of slot s; "" when gitDir is not one.
func (r *Repo) seedOf(s Slot, gitDir string) string {
	rel, err := filepath.Rel(evalPath(s.adminDir), evalPath(gitDir))
	if err != nil || !strings.HasPrefix(rel, "modules"+string(filepath.Separator)) {
		return ""
	}
	return filepath.Join(r.CommonDir, rel)
}

// evalPath is path with its symlinks resolved, or path when that fails.
func evalPath(path string) string {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p
	}
	return path
}

// insideAny: path lies strictly inside one of dirs.
func insideAny(path string, dirs []string) bool {
	for _, d := range dirs {
		if strings.HasPrefix(path, d+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// moduleStores lists every git dir under modules, nested stores included.
func moduleStores(modules string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(modules, func(p string, d os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) && p == modules {
			return filepath.SkipAll
		}
		if err != nil {
			return err
		}
		if d.IsDir() && isGitDir(p) {
			if _, err := os.Stat(filepath.Join(p, "objects")); err == nil {
				out = append(out, p)
			}
		}
		return nil
	})
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read module stores in %s: %v", modules, err)
	}
	return out, nil
}

// insideWithoutSymlinks refuses a path that is not strictly inside root or
// that reaches it through a symlink, so deleting it cannot touch anything
// outside root.
func insideWithoutSymlinks(root, path string) error {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return envelope.New(envelope.CodePreconditionFailed, "%s is not inside %s; git-slot will not delete it", path, root).
			WithDetails(map[string]any{"path": path, "root": root})
	}
	cur := root
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			return envelope.New(envelope.CodePreconditionFailed, "cannot check %s: %v", cur, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return envelope.New(envelope.CodePreconditionFailed, "%s is a symlink; git-slot will not delete through it", cur).
				WithHint("replace the symlink with the directory it points at, or remove the slot by hand").
				WithDetails(map[string]any{"path": cur, "root": root})
		}
	}
	return nil
}
