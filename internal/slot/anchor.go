package slot

import (
	"context"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/gitx"
	"github.com/loaful/git-slot/internal/sanitize"
)

// SubmoduleResult is one submodule in assign's data.
type SubmoduleResult struct {
	Path string `json:"path"`
	Name string `json:"name"`
	// State is anchored (on the slot's branch), inactive (slot 0's config
	// excludes it), uninitialized (not cloned; Reason says why), or
	// unanchored (left as it was; Reason says why).
	State  string `json:"state"`
	Branch string `json:"branch,omitempty"`
	Head   string `json:"head,omitempty"`
	// Gitlink is the commit its container records for it: the baseline
	// Head is compared with (a Head past it keeps commits the parent has
	// not recorded yet).
	Gitlink string `json:"gitlink,omitempty"`
	// Action is what assign did (or, in a dry run, will do) to its
	// branch: created, switched, fast_forwarded, or none.
	Action string `json:"action,omitempty"`
	// Materialize is how it came (or will come) into the slot: present,
	// heal, reattach (this slot's store), clone_seed (slot 0's store), or
	// clone_origin.
	Materialize string `json:"materialize,omitempty"`
	Reason      string `json:"reason,omitempty"`
	// Dirty: an anchored submodule that has uncommitted or untracked
	// changes after assign (one already on the branch is never moved, so
	// assign keeps its changes).
	Dirty bool `json:"dirty,omitempty"`
	// Skipped marks an uninitialized submodule assign left out on purpose:
	// it has no module store in this slot or slot 0, its checkout was
	// absent or empty, and origin could not be cloned (no access,
	// unreachable). It does not make assign incomplete;
	// rerunning assign tries again.
	Skipped bool `json:"skipped,omitempty"`
}

// The submodule states and actions in SubmoduleResult.
const (
	SubAnchored      = "anchored"
	SubInactive      = "inactive"
	SubUninitialized = "uninitialized"
	SubUnanchored    = "unanchored"

	ActionCreated       = "created"
	ActionSwitched      = "switched"
	ActionFastForwarded = "fast_forwarded"
	ActionNone          = "none"
	// ActionDetached: park detaches the member at at (its release target).
	ActionDetached = "detached"
)

// step is one member's part of anchoring: how its branch b comes to be
// checked out, and what undoes it.
type step struct {
	// rel is the member's path from the slot root; "." is the parent.
	rel string
	dir string
	git gitx.Runner
	// action is created (b at at, --no-track), switched (b as it is), or
	// fast_forwarded (b moved from from to at, then checked out).
	action string
	branch string
	at     string
	from   string
	// stripUpstream: b tracks origin's default branch (I1).
	stripUpstream bool
	// Where HEAD was: on prevBranch, else detached at prevHead.
	prevBranch, prevHead string

	// What apply did, for rollback.
	moved, switched bool
}

// plan is a preflight's outcome: the steps that anchor the submodules,
// parents before their own submodules, and the result rows.
type plan struct {
	steps []*step
	rows  []SubmoduleResult
}

// planAnchor is the preflight of rule 2 of assign: for every active,
// materialized submodule of the parent's commit target (nested ones at
// their container's new commit) it resolves T, this slot's local b else
// origin/b, against G, the gitlink the container records:
//
//	no T            -> create b at G, --no-track
//	G is in T       -> keep T
//	T is behind G   -> fast-forward b to G
//	diverged        -> anchor_conflict
//
// It changes nothing: every member must be clean with no operation in
// progress, and a submodule HEAD is only ever moved from its current
// gitlink (where nothing can be stranded) or from a branch (which keeps
// its commits); a submodule detached elsewhere is refused, and one already
// on b must contain G (anchor_conflict otherwise). Objects a gitlink needs are
// fetched, which no ref or worktree sees.
//
// dry plans without materializing or fetching: a submodule not yet in the
// slot is planned as materialize would leave it (Materialize says how),
// read from its store or slot 0's, so a dry run shows the plan a real run
// applies.
//
// newBranch (assign --new-branch) never asks a submodule's origin: b is
// new, so T is only this slot's local b, and every other submodule's b is
// created at G. That spares one network round trip (ls-remote, then a
// fetch when origin has b) per submodule, one after another; I1 holds
// either way, since b starts at G or already contains it.
func (r *Repo) planAnchor(ctx context.Context, s Slot, target, branch string, dry, newBranch bool) (*plan, error) {
	root, err := r.rootFrame(ctx, s)
	if err != nil {
		return nil, err
	}
	p := &plan{}
	var visit func(f frame, commit string) error
	visit = func(f frame, commit string) error {
		decl, err := r.declaredAt(ctx, f, commit)
		if err != nil {
			return err
		}
		curHead := ""
		if f.live {
			if _, curHead, err = r.git.In(f.dir).HeadBranch(ctx); err != nil {
				return err
			}
		}
		for _, d := range decl {
			sm, err := r.subOf(f, d)
			if err != nil {
				return err
			}
			row := SubmoduleResult{Path: sm.rel, Name: sm.name, Gitlink: sm.gitlink}
			if !d.active {
				row.State = SubInactive
				p.rows = append(p.rows, row)
				continue
			}
			how, err := sm.materializeHow(ctx)
			if err != nil {
				return err
			}
			row.Materialize = how
			if how != MatPresent && !dry {
				// materialize ran first: what is not present now failed.
				row.State, row.Reason = SubUninitialized, "not cloned in this slot"
				if sm.materialized() {
					row.State, row.Reason = SubUnanchored, "its interrupted checkout could not be healed"
				}
				p.rows = append(p.rows, row)
				continue
			}
			st, why, err := r.planSub(ctx, sm, how, f, curHead, branch, dry, newBranch)
			if err != nil {
				return err
			}
			if st == nil {
				row.State, row.Reason = SubUnanchored, why
				p.rows = append(p.rows, row)
				continue
			}
			row.State, row.Branch, row.Head, row.Action, row.Reason = SubAnchored, branch, st.at, st.action, why
			p.rows = append(p.rows, row)
			p.steps = append(p.steps, st)
			next := sm.frameOf()
			if how != MatPresent {
				next = sm.predictedFrame()
			}
			if next.read == "" || st.at == "" {
				continue
			}
			if _, found, err := r.gitAt(next.read).Commit(ctx, st.at); err != nil || !found {
				if err != nil {
					return err
				}
				continue
			}
			if err := visit(next, st.at); err != nil {
				return err
			}
		}
		return nil
	}
	return p, visit(root, target)
}

// planSub decides sm's step. A nil step with a reason leaves sm as it is.
// how is sm's materialize action; for a dry run of one not yet present,
// refs are read from its store (heal, reattach), and a new clone has none.
// newBranch: origin is not asked for branch (see planAnchor).
func (r *Repo) planSub(ctx context.Context, sm *sub, how string, f frame, containerHead, branch string, dry, newBranch bool) (*step, string, error) {
	q := sm.git
	fresh := how == MatCloneSeed || how == MatCloneOrigin
	if how == MatHeal || how == MatReattach {
		q = sm.git.InGitDir(sm.store)
		if how == MatHeal {
			gitDir, _ := gitDirOf(sm.dir)
			q = sm.git.InGitDir(gitDir)
		}
	}
	var on, head string
	if !fresh {
		var err error
		if on, head, err = q.HeadBranch(ctx); err != nil {
			return nil, "", err
		}
	}
	// healLater: a clone that stopped before its fetch ended (unborn HEAD)
	// which its container's current commit does not declare (an orphan dir
	// the target declares again). materialize skips it until the container
	// has moved, then heals it at G; nothing in it can be stranded. A half
	// checkout has a HEAD commit and keeps the ordinary detached rule.
	healLater := false
	if how == MatHeal && on == "" {
		unborn := head == ""
		// The heal leaves a detached clone at the gitlink its container
		// records now: materialize runs before the container moves.
		head = sm.gitlink
		if containerHead != "" {
			cur, err := r.gitAt(f.read).Gitlinks(ctx, containerHead, []string{relIn(f, sm)})
			if err != nil {
				return nil, "", err
			}
			if c := cur[relIn(f, sm)]; c != "" {
				head = c
			} else if unborn {
				healLater = true
			}
		}
	}
	st := &step{rel: sm.rel, dir: sm.dir, git: sm.git, branch: branch, prevBranch: on, prevHead: head}
	if !fresh && on == branch {
		// Already on b: nothing moves, so cleanliness does not matter, but
		// b must contain G (I1); only the upstream is repaired.
		st.action, st.at = ActionNone, head
		why, err := r.branchHasGitlink(ctx, sm, q, head, branch, dry)
		if err != nil || how != MatPresent {
			return st, why, err
		}
		ps, err := sm.upstreamProblem(ctx, branch)
		st.stripUpstream = len(ps) > 0
		return st, why, err
	}
	if !fresh && on == "" && containerHead != "" && !healLater {
		// A detached HEAD moves only from the commit its container records,
		// where nothing is stranded. On another branch it may move: that
		// branch keeps its commits.
		cur, err := r.gitAt(f.read).Gitlinks(ctx, containerHead, []string{relIn(f, sm)})
		if err != nil {
			return nil, "", err
		}
		if head == "" {
			return nil, "", envelope.New(envelope.CodePreconditionFailed, "submodule %s has no commit checked out (its HEAD is unborn) and is not a clone git-slot left unfinished (HEAD names a branch, or the store keeps refs or staged files); assign does not move it", sm.rel).
				WithHint("commit or unstage that work, or switch the submodule to the recorded commit, then assign again").
				WithNextAction(sanitize.Command("git", "-C", sm.dir, "status")).
				WithDetails(map[string]any{"member": sm.rel, "gitlink": cur[relIn(f, sm)]})
		}
		if head != cur[relIn(f, sm)] {
			return nil, "", envelope.New(envelope.CodePreconditionFailed, "submodule %s is detached at %s, not at the commit its parent records; switching it to %s could strand that commit", sm.rel, short(head), branch).
				WithHint("name that commit (git branch) or switch the submodule back to the recorded commit, then assign again").
				WithNextAction(sanitize.Command("git", "-C", sm.dir, "status")).
				WithDetails(map[string]any{"member": sm.rel, "head": head, "gitlink": cur[relIn(f, sm)]})
		}
	}
	if how == MatPresent {
		if err := sm.preflightClean(ctx); err != nil {
			return nil, "", err
		}
	}
	if fresh {
		// A new clone has no local branch: it is created at G unless
		// origin has b, which only the clone can weigh against G.
		st.action, st.at = ActionCreated, sm.gitlink
		if newBranch {
			return st, "", nil
		}
		if how == MatCloneOrigin {
			return st, "planned before cloning: origin/" + branch + " is checked once origin is cloned", nil
		}
		if _, found, _, err := originBranch(ctx, sm.git.InGitDir(sm.seed), branch, false); err != nil || found {
			return st, "planned before cloning: origin/" + branch + " exists and is weighed against " + short(sm.gitlink) + " once cloned", err
		}
		return st, "", nil
	}
	g := sm.gitlink
	hasG := true
	if dry {
		var err error
		if _, hasG, err = q.Commit(ctx, g); err != nil {
			return nil, "", err
		}
	} else if err := sm.ensureCommit(ctx, g, nil); err != nil {
		return nil, "", envelope.New(envelope.CodePreconditionFailed, "submodule %s: its parent records %s, which neither this slot, slot 0, nor origin has", sm.rel, short(g)).
			WithDetails(map[string]any{"member": sm.rel, "gitlink": g, "fetch_error": envelope.As(err)})
	}
	local, hasLocal, err := q.Commit(ctx, "refs/heads/"+branch)
	if err != nil {
		return nil, "", err
	}
	t, hasT := local, hasLocal
	if !hasT && !newBranch {
		if t, hasT, _, err = originBranch(ctx, q, branch, !dry); err != nil {
			return nil, "", err
		}
	}
	if hasT && dry {
		if _, found, err := q.Commit(ctx, t); err != nil || !found || !hasG {
			// The action waits for the fetch.
			return st, "planned before fetching " + short(g) + " and " + short(t) + ": the ancestry of " + branch + " is checked after the fetch", err
		}
	}
	switch {
	case !hasT && !hasG:
		st.action, st.at = ActionCreated, g
		return st, "planned before fetching " + short(g) + ": the ancestry of " + branch + " is checked after the fetch", nil
	case !hasT:
		st.action, st.at = ActionCreated, g
	default:
		gInT, err := q.IsAncestor(ctx, g, t)
		if err != nil {
			return nil, "", err
		}
		tInG := false
		if !gInT {
			if tInG, err = q.IsAncestor(ctx, t, g); err != nil {
				return nil, "", err
			}
		}
		switch {
		case gInT && hasLocal:
			st.action, st.at = ActionSwitched, t
		case gInT:
			st.action, st.at = ActionCreated, t
		case tInG && hasLocal:
			st.action, st.at, st.from = ActionFastForwarded, g, t
		case tInG:
			st.action, st.at = ActionCreated, g
		default:
			ref := "refs/heads/" + branch
			if !hasLocal {
				ref = "refs/remotes/origin/" + branch
			}
			return nil, "", envelope.New(envelope.CodeAnchorConflict, "submodule %s: %s (%s) and the commit its parent records (%s) have diverged", sm.rel, ref, short(t), short(g)).
				WithHint("merge one into the other in the submodule, or record the submodule's branch tip in the parent, then assign again").
				WithDetails(map[string]any{"member": sm.rel, "ref": ref, "ref_sha": t, "gitlink": g})
		}
	}
	if hasLocal && how == MatPresent {
		ps, err := sm.upstreamProblem(ctx, branch)
		if err != nil {
			return nil, "", err
		}
		st.stripUpstream = len(ps) > 0
	}
	return st, "", nil
}

// branchHasGitlink checks that sm's branch b, checked out at head, contains
// G, the commit its container records (I1). b is never moved while it is
// checked out, so a b that lacks G is anchor_conflict: behind G (merge
// --ff-only fixes it) or diverged. A dry run that does not have G yet says
// so instead.
func (r *Repo) branchHasGitlink(ctx context.Context, sm *sub, q gitx.Runner, head, branch string, dry bool) (string, error) {
	g := sm.gitlink
	if dry {
		if _, found, err := q.Commit(ctx, g); err != nil || !found {
			return "planned before fetching " + short(g) + ": whether " + branch + " contains it is checked after the fetch", err
		}
	} else if err := sm.ensureCommit(ctx, g, nil); err != nil {
		return "", envelope.New(envelope.CodePreconditionFailed, "submodule %s: its parent records %s, which neither this slot, slot 0, nor origin has", sm.rel, short(g)).
			WithDetails(map[string]any{"member": sm.rel, "gitlink": g, "fetch_error": envelope.As(err)})
	}
	in, err := q.IsAncestor(ctx, g, head)
	if err != nil || in {
		return "", err
	}
	behind, err := q.IsAncestor(ctx, head, g)
	if err != nil {
		return "", err
	}
	ref := "refs/heads/" + branch
	e := envelope.New(envelope.CodeAnchorConflict, "submodule %s: %s (%s) and the commit its parent records (%s) have diverged", sm.rel, ref, short(head), short(g)).
		WithHint("merge one into the other in the submodule, or record the submodule's branch tip in the parent, then assign again").
		WithNextAction(sanitize.Command("git", "-C", sm.dir, "merge", g))
	if behind {
		e = envelope.New(envelope.CodeAnchorConflict, "submodule %s: %s (%s) is behind the commit its parent records (%s); git-slot does not move a checked-out branch", sm.rel, ref, short(head), short(g)).
			WithHint("fast-forward the submodule's branch, then assign again").
			WithNextAction(sanitize.Command("git", "-C", sm.dir, "merge", "--ff-only", g))
	}
	return "", e.WithDetails(map[string]any{"member": sm.rel, "ref": ref, "ref_sha": head, "gitlink": g, "behind": behind})
}

// relIn is sm's path inside its container f.
func relIn(f frame, sm *sub) string {
	if f.rel == "" {
		return sm.rel
	}
	return sm.rel[len(f.rel)+1:]
}

// preflightClean refuses a submodule with changes or an operation in
// progress: anchoring must not carry or strand work.
func (sm *sub) preflightClean(ctx context.Context) error {
	gitDir, _ := gitDirOf(sm.dir)
	if op, _ := operation(gitDir); op != OpNone {
		return envelope.New(envelope.CodeDirty, "submodule %s has a %s in progress", sm.rel, op).
			WithNextAction(sanitize.Command("git", "-C", sm.dir, "status")).
			WithDetails(map[string]any{"member": sm.rel, "op": op})
	}
	changes, _, err := memberChanges(ctx, sm.git, gitDir)
	if err != nil {
		return err
	}
	if len(changes) > 0 {
		return envelope.New(envelope.CodeDirty, "submodule %s has uncommitted or untracked changes", sm.rel).
			WithNextAction(sanitize.Command("git", "-C", sm.dir, "status")).
			WithDetails(map[string]any{"member": sm.rel, "paths": changes})
	}
	return nil
}

// apply carries out the steps, submodules first (deepest first), then the
// parent's step when there is one. When a step fails, the steps already
// done are undone in reverse; when that fails too the error is
// rollback_incomplete with the commands that finish it.
func (r *Repo) apply(ctx context.Context, steps []*step, parentStep func() error) error {
	var done []*step
	for i := len(steps) - 1; i >= 0; i-- {
		st := steps[i]
		done = append(done, st)
		if err := r.applyStep(ctx, st); err != nil {
			return r.rollback(ctx, done, err)
		}
	}
	if parentStep == nil {
		return nil
	}
	if err := parentStep(); err != nil {
		return r.rollback(ctx, done, err)
	}
	return nil
}

func (r *Repo) applyStep(ctx context.Context, st *step) error {
	if err := r.inject(ctx, "apply", st.rel); err != nil {
		return err
	}
	switch st.action {
	case ActionCreated:
		if err := st.git.SwitchNew(ctx, st.branch, st.at); err != nil {
			return err
		}
		st.switched = true
	case ActionFastForwarded:
		if err := st.git.MoveBranch(ctx, st.branch, st.at, st.from); err != nil {
			return err
		}
		st.moved = true
		fallthrough
	case ActionSwitched:
		if err := st.git.SwitchTo(ctx, st.branch); err != nil {
			return err
		}
		st.switched = true
	case ActionDetached:
		if err := st.git.Detach(ctx, st.at); err != nil {
			return err
		}
		st.switched = true
	}
	if st.stripUpstream {
		return st.git.UnsetUpstream(ctx, st.branch)
	}
	return nil
}

// rollback undoes done in reverse: HEAD back where it was, a branch this
// run created deleted and a branch it fast-forwarded moved back, each only
// while it still points where this run left it (compare-and-swap).
func (r *Repo) rollback(ctx context.Context, done []*step, cause error) error {
	var recover []string
	var failures []any
	for i := len(done) - 1; i >= 0; i-- {
		st := done[i]
		undo := func(cmd string, run func() error) {
			err := r.inject(ctx, "rollback", st.rel)
			if err == nil {
				err = run()
			}
			if err != nil {
				recover = append(recover, cmd)
				failures = append(failures, map[string]any{"member": st.rel, "command": cmd, "error": envelope.As(err)})
			}
		}
		if st.switched {
			if st.prevBranch != "" {
				undo(sanitize.Command("git", "-C", st.dir, "switch", "--no-guess", st.prevBranch), func() error { return st.git.SwitchTo(ctx, st.prevBranch) })
			} else {
				undo(sanitize.Command("git", "-C", st.dir, "switch", "--detach", st.prevHead), func() error { return st.git.Detach(ctx, st.prevHead) })
			}
		}
		switch {
		case st.action == ActionCreated && st.switched:
			undo(sanitize.Command("git", "-C", st.dir, "update-ref", "-d", "refs/heads/"+st.branch, st.at), func() error { return st.git.DeleteBranch(ctx, st.branch, st.at) })
		case st.moved:
			undo(sanitize.Command("git", "-C", st.dir, "update-ref", "refs/heads/"+st.branch, st.from, st.at), func() error { return st.git.MoveBranch(ctx, st.branch, st.from, st.at) })
		}
	}
	if len(recover) == 0 {
		return cause
	}
	// A cause that is itself an unfinished put-back (the parent step's)
	// keeps its commands first, so next_action finishes every member.
	if e := envelope.As(cause); e.Code == envelope.CodeRollbackIncomplete {
		if d, ok := e.Details.(map[string]any); ok {
			before, _ := d["recover"].([]string)
			was, _ := d["failed"].([]any)
			recover = append(append([]string{}, before...), recover...)
			failures = append(append([]any{}, was...), failures...)
		}
	}
	next := recover[0]
	for _, c := range recover[1:] {
		next += " && " + c
	}
	return envelope.New(envelope.CodeRollbackIncomplete, "the change failed (%s) and undoing its submodule changes failed too", envelope.As(cause).Message).
		WithNextAction(next).
		WithDetails(map[string]any{"cause": envelope.As(cause), "failed": failures, "recover": recover}).
		MarkChanged()
}

// inject is the test seam on the member-apply and rollback steps; it is
// nil outside tests.
func (r *Repo) inject(ctx context.Context, phase, member string) error {
	if r.fault == nil {
		return nil
	}
	return r.fault(ctx, phase, member)
}
