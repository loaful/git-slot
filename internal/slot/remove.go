package slot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/est7/git-slot/internal/envelope"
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
	teardown, err := r.submoduleTeardown(ctx, s)
	if err != nil {
		return RemoveResult{}, err
	}
	init, uninit, err := r.submodulePaths(ctx, s)
	if err != nil {
		return RemoveResult{}, err
	}
	res := RemoveResult{RemovePlan: RemovePlan{Slot: n, SlotID: ID(n), Path: s.Path, Head: free.Head,
		SubmodulesInitialized: init, SubmodulesUninitialized: uninit}, Changed: true, DryRun: dryRun}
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
// symlink (emptying it could reach outside the slot). The step empties
// each top-level submodule directory (an empty gitlink directory reads as
// not cloned, so the worktree stays clean) and deletes the slot's module
// stores.
func (r *Repo) submoduleTeardown(ctx context.Context, s Slot) (func() error, error) {
	subs, _, err := r.walk(ctx, s)
	if err != nil {
		return nil, err
	}
	modules := filepath.Join(s.adminDir, "modules")
	stores, err := moduleStores(modules)
	if err != nil {
		return nil, err
	}
	for _, store := range stores {
		refs, err := r.git.InGitDir(store).LocalBranches(ctx)
		if err != nil {
			return nil, err
		}
		if len(refs) > 0 {
			names := make([]string, 0, len(refs))
			for _, ref := range refs {
				names = append(names, ref.Name)
			}
			return nil, envelope.New(envelope.CodePreconditionFailed, "%s keeps local branches in a submodule store (%s): %s; removing the slot would lose them", ID(s.N), store, strings.Join(names, ", ")).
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
			return nil, err
		}
		tops = append(tops, sm.dir)
	}
	if len(stores) > 0 {
		if err := insideWithoutSymlinks(s.adminDir, modules); err != nil {
			return nil, err
		}
	}
	return func() error {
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
	}, nil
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
