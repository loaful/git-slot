package slot

import (
	"context"
	"time"

	"github.com/est7/git-slot/internal/envelope"
	"github.com/est7/git-slot/internal/sanitize"
)

// RemoveResult is remove's data.
type RemoveResult struct {
	Slot    int    `json:"slot"`
	SlotID  string `json:"slot_id"`
	Path    string `json:"path"`
	Changed bool   `json:"changed"`
	DryRun  bool   `json:"dry_run"`
}

// Remove deletes slot n's worktree. Only a Free slot (clean, detached,
// nothing stranded) goes, through git's own non-force remove; slot 0 never
// does. The caller has checked --confirm.
func (r *Repo) Remove(ctx context.Context, n int, dryRun bool, wait time.Duration) (RemoveResult, error) {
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
	if _, free := st.(Free); !free {
		return RemoveResult{}, notFree(s, st)
	}
	res := RemoveResult{Slot: n, SlotID: ID(n), Path: s.Path, Changed: true, DryRun: dryRun}
	if dryRun {
		return res, nil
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
