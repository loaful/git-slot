package slot

import (
	"context"
	"errors"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/gitx"
	"github.com/loaful/git-slot/internal/lock"
	"github.com/loaful/git-slot/internal/sanitize"
)

// AssignRequest is one `git-slot assign`.
type AssignRequest struct {
	Branch string
	// From is --from; "" means origin's default branch.
	From string
	// Slot is --slot; nil means any.
	Slot *int
	// NewBranch is --new-branch: refuse branch_exists, before any write,
	// when Branch already exists locally, at origin, or in a worktree.
	NewBranch bool
	DryRun    bool
	// Wait bounds each lock wait: pool.lock, and the slot assign must have.
	Wait time.Duration
	// MaxSlots caps the pool; 0 means no cap.
	MaxSlots int
	// Gate runs on the plan under the slot lock, after the start point is
	// fetched and before the first write; it is skipped in a dry run. An
	// error stops assign with nothing changed. The CLI compares the plan
	// with the one its pre-* hooks saw here.
	Gate func(AssignPlan) error
	// Created runs when assign has created a new slot and materialized its
	// submodules, under the slot lock and before the branch is checked
	// out (the slot is still Free). An error stops assign there: the new
	// slot stays Free. The CLI runs post-create hooks here.
	Created func(CreateResult) error
}

// AssignPlan is what assign will do, as a dry run reports it. It is what
// pre-create and pre-assign hooks receive.
type AssignPlan struct {
	Slot          int    `json:"slot"`
	SlotID        string `json:"slot_id"`
	Path          string `json:"path"`
	Branch        string `json:"branch"`
	Head          string `json:"head"`
	CreatedSlot   bool   `json:"created_slot"`
	CreatedBranch bool   `json:"created_branch"`
	// StartPoint is where the branch the slot holds came from: --from,
	// origin's default branch, origin/<branch>, or the existing branch.
	StartPoint StartEcho `json:"start_point"`
	// Submodules lists every submodule the parent declares, active or not
	// (empty in a dry run).
	Submodules []SubmoduleResult `json:"submodules"`
	// SubmodulesInitialized and SubmodulesUninitialized are the slot paths
	// of the active submodules that are, and are not, cloned in the slot:
	// the values hooks get as GIT_SLOT_SUBMODULES_INITIALIZED and
	// GIT_SLOT_SUBMODULES_UNINITIALIZED.
	SubmodulesInitialized   []string `json:"submodules_initialized"`
	SubmodulesUninitialized []string `json:"submodules_uninitialized"`
}

// AssignResult is assign's data: the plan and what came of it. An error
// after the slot changed still returns it, so a caller can tell from
// Attached whether the slot is theirs.
type AssignResult struct {
	AssignPlan
	Changed bool `json:"changed"`
	DryRun  bool `json:"dry_run"`
	// Attached: the slot's mark says attached, so the slot holds the
	// branch for this occupancy. A dry run and an error before the mark
	// was written report false.
	Attached bool `json:"attached"`
	// Lease names this occupancy: minted when assign attaches a slot, the
	// same on every idempotent assign of it, "" for a legacy mark and in a
	// dry run. park --lease releases exactly this occupancy.
	Lease string `json:"lease"`
	// NextAction accompanies the no_active_submodules warning.
	NextAction string `json:"next_action,omitempty"`
}

// CreateResult is a slot assign has just created, Free at Head with its
// active submodules materialized: what post-create hooks receive. Branch
// is the branch the slot is being created for.
type CreateResult struct {
	Slot                    int      `json:"slot"`
	SlotID                  string   `json:"slot_id"`
	Path                    string   `json:"path"`
	Head                    string   `json:"head"`
	Branch                  string   `json:"branch"`
	SubmodulesInitialized   []string `json:"submodules_initialized"`
	SubmodulesUninitialized []string `json:"submodules_uninitialized"`
}

// choice is what selection settled on, under the slot lock it returns.
type choice struct {
	slot Slot
	// holds: the slot already holds the branch (idempotent path).
	holds bool
	// fresh: a new slot number with no worktree yet.
	fresh bool
}

// Assign gives req.Branch a slot: the slot already holding it (changed
// false), else the lowest Free slot, else a new slot under max_slots, else
// pool_full. pool.lock is held only while choosing; every write happens
// under the chosen slot's lock alone. req.Wait bounds both waits: for
// pool.lock, and for the lock of the one slot assign must have (the slot
// holding the branch, or --slot) when another process holds it.
func (r *Repo) Assign(ctx context.Context, req AssignRequest) (AssignResult, []string, error) {
	if req.Slot != nil && *req.Slot == 0 {
		return AssignResult{}, nil, mainWorktree(r.Main)
	}
	if req.NewBranch {
		// Asked before any lock, slot, or hook: origin may be slow.
		p, err := r.scan(ctx)
		if err != nil {
			return AssignResult{}, nil, err
		}
		if err := r.exclusive(ctx, &p, req.Branch, true); err != nil {
			return AssignResult{}, nil, err
		}
	}
	deadline := time.Now().Add(req.Wait)
	locks := r.lockPool(req.DryRun)
	for {
		var c choice
		held, err := locks.Select(ctx, until(deadline), func(cl *lock.Claimer) (*lock.Slot, error) {
			var err error
			var s *lock.Slot
			s, c, err = r.choose(ctx, cl, req)
			return s, err
		})
		var busy *busySlot
		if errors.As(err, &busy) {
			// Wait for that slot without holding pool.lock, then choose
			// again: what it holds may have changed meanwhile.
			s, err := locks.Slot(ctx, busy.n, until(deadline))
			if err != nil {
				return AssignResult{}, nil, err
			}
			_ = s.Release()
			if time.Now().After(deadline) {
				return AssignResult{}, nil, busy.err
			}
			continue
		}
		if err != nil {
			return AssignResult{}, nil, err
		}
		defer held.Release()
		if c.holds {
			return r.keep(ctx, req, c.slot)
		}
		return r.attach(ctx, req, c)
	}
}

func until(deadline time.Time) time.Duration { return max(0, time.Until(deadline)) }

// busySlot: the one slot assign must have is held by another process.
type busySlot struct {
	n   int
	err error
}

func (b *busySlot) Error() string { return b.err.Error() }

// claimTarget claims the slot assign must have; a busy one is busySlot.
func claimTarget(cl *lock.Claimer, n int) (*lock.Slot, error) {
	held, err := cl.TryClaim(n)
	if isLocked(err) {
		return nil, &busySlot{n: n, err: err}
	}
	return held, err
}

// choose runs under pool.lock. It inspects only slots it has claimed, so a
// state it acts on cannot change before the write.
func (r *Repo) choose(ctx context.Context, cl *lock.Claimer, req AssignRequest) (*lock.Slot, choice, error) {
	// Snapshot the held slot locks before reading the registry. Nobody can
	// claim a slot while we hold pool.lock, so a slot another assign is
	// creating is either still held at the snapshot or was registered
	// before it, and so before the scan; the other order loses a slot
	// finished between the two reads.
	held, err := r.locks.Held()
	if err != nil {
		return nil, choice{}, err
	}
	p, err := r.scan(ctx)
	if err != nil {
		return nil, choice{}, err
	}
	if req.NewBranch {
		// Again under pool.lock: holders and local branches (origin is
		// asked again under the slot lock, before the first write).
		if err := r.exclusive(ctx, &p, req.Branch, false); err != nil {
			return nil, choice{}, err
		}
	}
	if path, n, ok := p.holder(r, req.Branch); ok {
		if n == 0 || (req.Slot != nil && *req.Slot != n) {
			return nil, choice{}, checkedOut(req.Branch, path)
		}
		held, err := claimTarget(cl, n)
		if err != nil {
			return nil, choice{}, err
		}
		// Read again under the slot lock: a park may have released the
		// branch between the scan and the claim.
		if p, err = r.scan(ctx); err != nil {
			return nil, choice{}, err
		}
		if _, m, still := p.holder(r, req.Branch); still && m == n {
			s, _ := p.find(n)
			return held, choice{slot: s, holds: true}, nil
		}
		_ = held.Release()
		if path, _, ok := p.holder(r, req.Branch); ok {
			return nil, choice{}, checkedOut(req.Branch, path)
		}
	}
	if req.Slot != nil {
		s, ok := p.find(*req.Slot)
		if !ok {
			return nil, choice{}, slotNotFound(*req.Slot)
		}
		held, err := claimTarget(cl, s.N)
		if err != nil {
			return nil, choice{}, err
		}
		s, st, err := r.claimed(ctx, s.N)
		if err != nil {
			return nil, choice{}, err
		}
		if _, free := st.(Free); !free {
			return nil, choice{}, notFree(s, st)
		}
		return held, choice{slot: s}, nil
	}
	for _, s := range p.slots {
		held, err := cl.TryClaim(s.N)
		if isLocked(err) {
			continue
		}
		if err != nil {
			return nil, choice{}, err
		}
		s, st, err := r.claimed(ctx, s.N)
		if isCode(err, envelope.CodeNotFound) {
			// A remove deleted it before our claim.
			_ = held.Release()
			continue
		}
		if err != nil {
			return nil, choice{}, err
		}
		if _, free := st.(Free); free {
			return held, choice{slot: s}, nil
		}
		_ = held.Release()
	}
	return r.claimNew(cl, p, held, req.MaxSlots)
}

// claimed reads slot n again and inspects it, for a caller that has just
// claimed it: what the scan before the claim saw (HEAD, branch, mark) may
// have changed until the claim, for example by a holder that switched the
// slot to a branch and died before flipping its mark.
func (r *Repo) claimed(ctx context.Context, n int) (Slot, State, error) {
	p, err := r.scan(ctx)
	if err != nil {
		return Slot{}, nil, err
	}
	s, ok := p.find(n)
	if !ok {
		return Slot{}, nil, slotNotFound(n)
	}
	st, err := r.inspect(ctx, s)
	return s, st, err
}

// claimNew claims the lowest unused slot number while the pool is under
// max_slots. A number in held (the snapshot taken before p was read) that
// git has not registered is a slot another assign is creating right now: it
// counts against the cap and is skipped.
func (r *Repo) claimNew(cl *lock.Claimer, p pool, held []int, max int) (*lock.Slot, choice, error) {
	taken := map[int]bool{}
	for _, s := range p.slots {
		taken[s.N] = true
	}
	creating := 0
	for _, n := range held {
		if !taken[n] {
			taken[n] = true
			creating++
		}
	}
	for n := 1; ; n++ {
		if max > 0 && len(p.slots)+creating >= max {
			return nil, choice{}, envelope.New(envelope.CodePoolFull, "all %d slots are taken (max_slots = %d)", len(p.slots)+creating, max).
				WithHint("park a slot you are done with, remove a free one, or raise max_slots").
				WithDetails(map[string]any{"max_slots": max, "slots": len(p.slots), "being_created": creating})
		}
		if taken[n] {
			continue
		}
		s, err := cl.TryClaim(n)
		if isLocked(err) {
			taken[n] = true
			creating++
			continue
		}
		if err != nil {
			return nil, choice{}, err
		}
		return s, choice{slot: Slot{N: n, Path: r.Path(n)}, fresh: true}, nil
	}
}

// attach checks the branch out in a Free or new slot and marks it
// attached. Writes go in the order that leaves every crash point
// derivable: create the slot (free), materialize the submodules of its
// current commit, anchor them and then switch the parent (tier 2 now says
// Attached whatever the mark), flip the mark, and finally settle the
// submodules the new commit adds.
func (r *Repo) attach(ctx context.Context, req AssignRequest, c choice) (AssignResult, []string, error) {
	b := req.Branch
	var t target
	var warnings []string
	var err error
	if req.NewBranch {
		// Decided before anything is fetched or written: the branch is new
		// here and at origin, so it starts at the start point.
		if err := r.exclusive(ctx, nil, b, true); err != nil {
			return AssignResult{}, nil, err
		}
		// A worktree may have started b while origin was asked.
		if err := r.unheld(ctx, b); err != nil {
			return AssignResult{}, nil, err
		}
		t, warnings, err = r.newTarget(ctx, req.From, !req.DryRun)
	} else {
		t, warnings, err = r.branchTarget(ctx, req, !req.DryRun)
	}
	if err != nil {
		return AssignResult{}, nil, err
	}
	// Refuse a .gitmodules git-slot cannot use (an unsafe submodule name)
	// before the first write.
	root, err := r.rootFrame(ctx, c.slot)
	if err != nil {
		return AssignResult{}, nil, err
	}
	if _, err := r.declaredAt(ctx, root, t.sha); err != nil {
		return AssignResult{}, nil, err
	}
	res := newResult(c.slot, b, t)
	res.Changed, res.CreatedSlot, res.CreatedBranch, res.DryRun, res.Head = true, c.fresh, !t.local, req.DryRun, t.sha
	if req.DryRun || req.Gate != nil {
		w, err := r.preview(ctx, &res, c.slot, t.sha, req.NewBranch)
		if req.DryRun || err != nil {
			return res, append(warnings, w...), err
		}
		if err := req.Gate(res.AssignPlan); err != nil {
			return AssignResult{}, nil, err
		}
	}

	s := c.slot
	// Until the parent switches, a failure leaves the slot free; it has
	// changed only when it is new or materializing cloned something (or a
	// failed rollback says so). A failure after a change returns the
	// result, attached false.
	slotChanged := false
	fail := func(err error) (AssignResult, []string, error) {
		if slotChanged || envelope.As(err).Changed {
			return res, nil, changed(err)
		}
		return AssignResult{}, nil, err
	}
	if c.fresh {
		if err := r.git.AddLockedDetached(ctx, s.Path, res.Head, MarkFree); err != nil {
			return fail(err)
		}
		slotChanged = true
		dirs, err := r.adminDirs()
		if err != nil {
			return fail(err)
		}
		s.adminDir = dirs[s.Path]
	}
	rep, err := r.materialize(ctx, s)
	if rep != nil {
		slotChanged = slotChanged || rep.changed
	}
	if err != nil {
		return fail(err)
	}
	if c.fresh && req.Created != nil {
		cr, err := r.created(ctx, s, b, res.Head)
		if err == nil {
			err = req.Created(cr)
		}
		if err != nil {
			return fail(err)
		}
	}
	p, err := r.planAnchor(ctx, s, t.sha, b, false, req.NewBranch)
	if err != nil {
		return fail(err)
	}
	p.noteMaterialize(rep)
	g := r.git.In(s.Path)
	err = r.apply(ctx, p.steps, func() error {
		if err := r.inject(ctx, "apply", "."); err != nil {
			return err
		}
		var err error
		if req.NewBranch {
			// switch -c refuses an existing ref, not a worktree on an
			// unborn b, so the holders are read once more first.
			if err := r.unheld(ctx, b); err != nil {
				return err
			}
		}
		if t.local {
			err = g.SwitchTo(ctx, b)
		} else {
			err = g.SwitchNew(ctx, b, res.Head)
		}
		if err != nil {
			return r.explainSwitch(ctx, b, s.Path, !t.local, req.NewBranch, err)
		}
		return nil
	})
	if err != nil {
		return fail(err)
	}
	slotChanged = true
	if t.local {
		if _, err := r.stripDefaultUpstream(ctx, s.Path, b); err != nil {
			return fail(err)
		}
	}
	lease, err := newLease()
	if err != nil {
		return fail(err)
	}
	if err := writeMark(s.adminDir, attachedMark(lease)); err != nil {
		return fail(err)
	}
	// Committed: from here on every result says attached, errors included.
	res.Attached, res.Lease = true, lease
	rows, rep, err := r.settle(ctx, s, b, req.NewBranch)
	if err != nil {
		return res, warnings, changed(err)
	}
	warnings = append(warnings, r.report(&res, rows, p.rows, rep)...)
	return res, warnings, nil
}

// keep is the idempotent path: the slot already holds the branch. It
// reports changed false unless it had to repair: a stale mark or a
// default-branch upstream (with a warning naming the repair), or
// submodules to clone, heal, or anchor.
func (r *Repo) keep(ctx context.Context, req AssignRequest, s Slot) (AssignResult, []string, error) {
	t, _, err := r.branchTarget(ctx, req, false)
	if err != nil {
		return AssignResult{}, nil, err
	}
	res := newResult(s, req.Branch, t)
	res.Head, res.DryRun = s.wt.Head, req.DryRun
	if req.DryRun || req.Gate != nil {
		w, err := r.preview(ctx, &res, s, s.wt.Head, false)
		if req.DryRun || err != nil {
			return res, w, err
		}
		if err := req.Gate(res.AssignPlan); err != nil {
			return AssignResult{}, nil, err
		}
	}
	var warnings []string
	reason, locked, err := readMark(s.adminDir)
	if err != nil {
		return AssignResult{}, nil, err
	}
	// The occupancy keeps its lease (a legacy mark keeps having none); a
	// mark that does not say attached gets one minted with the repair.
	mark, lease := parseMark(reason)
	if !locked || mark != MarkAttached {
		if lease, err = newLease(); err != nil {
			return AssignResult{}, nil, err
		}
		if !locked {
			err = r.git.LockWorktree(ctx, s.Path, attachedMark(lease))
		} else {
			err = writeMark(s.adminDir, attachedMark(lease))
		}
		if err != nil {
			return AssignResult{}, nil, err
		}
		warnings = append(warnings, "repaired: worktree lock reason set to "+MarkAttached+" with a new lease")
	}
	res.Attached, res.Lease = true, lease
	stripped, err := r.stripDefaultUpstream(ctx, s.Path, req.Branch)
	if err != nil {
		return res, nil, err
	}
	if stripped {
		warnings = append(warnings, "repaired: removed the upstream of "+req.Branch+" (it tracked origin's default branch; invariant I1)")
	}
	rows, rep, err := r.settle(ctx, s, req.Branch, false)
	if err != nil {
		return res, nil, err
	}
	warnings = append(warnings, r.report(&res, rows, nil, rep)...)
	return res, warnings, nil
}

// settle brings a slot that holds branch to invariant I1 where it can:
// it materializes the active submodules of the parent's HEAD and anchors
// every one not yet on branch, undoing its own steps if one fails.
// newBranch: branch was just created by assign --new-branch (planAnchor).
func (r *Repo) settle(ctx context.Context, s Slot, branch string, newBranch bool) ([]SubmoduleResult, *matReport, error) {
	rep, err := r.materialize(ctx, s)
	if err != nil {
		return nil, nil, err
	}
	_, head, err := r.git.In(s.Path).HeadBranch(ctx)
	if err != nil {
		return nil, nil, err
	}
	p, err := r.planAnchor(ctx, s, head, branch, false, newBranch)
	if err != nil {
		return nil, nil, err
	}
	p.noteMaterialize(rep)
	if err := r.apply(ctx, p.steps, nil); err != nil {
		return nil, nil, err
	}
	for _, st := range p.steps {
		rep.changed = rep.changed || st.action != ActionNone || st.stripUpstream
	}
	if err := p.noteDirty(ctx); err != nil {
		return nil, nil, err
	}
	return p.rows, rep, nil
}

// preview fills a dry run's submodule plan: the rows a real run would
// report, planned from the slot as it is (nothing is cloned or fetched).
func (r *Repo) preview(ctx context.Context, res *AssignResult, s Slot, target string, newBranch bool) ([]string, error) {
	p, err := r.planAnchor(ctx, s, target, res.Branch, true, newBranch)
	if err != nil {
		return nil, err
	}
	rep := &matReport{declared: len(p.rows) > 0, how: map[string]string{}}
	for _, row := range p.rows {
		if row.State != SubInactive {
			rep.active++
		}
	}
	changed := res.Changed
	w := r.report(res, p.rows, nil, rep)
	res.Changed = changed
	return w, nil
}

// noteDirty marks each anchored row whose submodule has changes.
func (p *plan) noteDirty(ctx context.Context) error {
	dirty := map[string]bool{}
	for _, st := range p.steps {
		gitDir, _ := gitDirOf(st.dir)
		changes, _, err := memberChanges(ctx, st.git, gitDir)
		if err != nil {
			return err
		}
		dirty[st.rel] = len(changes) > 0
	}
	for i := range p.rows {
		if p.rows[i].State == SubAnchored {
			p.rows[i].Dirty = dirty[p.rows[i].Path]
		}
	}
	return nil
}

// noteMaterialize records on each row how materialize brought it in.
func (p *plan) noteMaterialize(rep *matReport) {
	for i := range p.rows {
		if how, ok := rep.how[p.rows[i].Path]; ok {
			p.rows[i].Materialize = how
		}
	}
}

// WarnNoActiveSubmodules: the parent declares submodules but slot 0's
// config activates none, so the slot has none.
const WarnNoActiveSubmodules = "no_active_submodules"

// report fills res's submodule fields from the last pass's rows (earlier
// rows supply the action a submodule took before the last pass found it
// already anchored) and returns its warnings.
func (r *Repo) report(res *AssignResult, rows, earlier []SubmoduleResult, rep *matReport) []string {
	before := map[string]SubmoduleResult{}
	for _, row := range earlier {
		before[row.Path] = row
	}
	uninit := map[string]Uninit{}
	for _, u := range rep.uninit {
		uninit[u.Path] = u
	}
	res.Submodules = []SubmoduleResult{}
	res.SubmodulesInitialized, res.SubmodulesUninitialized = []string{}, []string{}
	for _, row := range rows {
		if prev, ok := before[row.Path]; ok {
			if row.Action == ActionNone && prev.Action != "" {
				row.Action = prev.Action
			}
			if row.Materialize == MatPresent && prev.Materialize != "" {
				row.Materialize = prev.Materialize
			}
		}
		switch row.State {
		case SubUninitialized:
			if u, ok := uninit[row.Path]; ok {
				row.Reason, row.Skipped = u.Reason, u.Skipped
			}
			res.SubmodulesUninitialized = append(res.SubmodulesUninitialized, row.Path)
		case SubAnchored, SubUnanchored:
			res.SubmodulesInitialized = append(res.SubmodulesInitialized, row.Path)
		}
		res.Submodules = append(res.Submodules, row)
	}
	res.Changed = res.Changed || rep.changed
	var warnings []string
	if rep.declared && rep.active == 0 {
		warnings = append(warnings, WarnNoActiveSubmodules)
		res.NextAction = sanitize.Command("git", "-C", r.Main, "submodule", "update", "--init")
	}
	for _, row := range res.Submodules {
		if row.State == SubUnanchored {
			warnings = append(warnings, "submodule "+row.Path+" left unanchored: "+row.Reason)
		}
	}
	return warnings
}

func newResult(s Slot, branch string, t target) AssignResult {
	return AssignResult{AssignPlan: AssignPlan{Slot: s.N, SlotID: ID(s.N), Path: s.Path, Branch: branch, StartPoint: t.echo,
		Submodules: []SubmoduleResult{}, SubmodulesInitialized: []string{}, SubmodulesUninitialized: []string{}}}
}

// created describes slot s as assign has just created it.
func (r *Repo) created(ctx context.Context, s Slot, branch, head string) (CreateResult, error) {
	init, uninit, err := r.submodulePaths(ctx, s)
	if err != nil {
		return CreateResult{}, err
	}
	return CreateResult{Slot: s.N, SlotID: ID(s.N), Path: s.Path, Head: head, Branch: branch,
		SubmodulesInitialized: init, SubmodulesUninitialized: uninit}, nil
}

// newTarget is where a branch --new-branch creates starts: --from, else
// origin's default branch (fetch false: only asked, for a dry run).
func (r *Repo) newTarget(ctx context.Context, from string, fetch bool) (target, []string, error) {
	start, warnings, err := r.resolveStart(ctx, from, fetch)
	if err != nil {
		return target{}, nil, err
	}
	echo := start.Echo()
	return target{sha: echo.SHA, echo: echo}, warnings, nil
}

// target is where the parent's branch b will point and where that came
// from.
type target struct {
	sha string
	// local: refs/heads/b exists and is reused as it is.
	local bool
	echo  StartEcho
}

// branchTarget applies the uniform rule T to the parent: the local b,
// else origin/b as origin has it now (a new local b starts there, without
// tracking it), else the start point (--from, or origin's default branch).
// --from must agree with an existing T. fetch false asks origin without
// fetching (a dry run).
func (r *Repo) branchTarget(ctx context.Context, req AssignRequest, fetch bool) (target, []string, error) {
	b := req.Branch
	var t target
	var warnings []string
	sha, found, err := r.git.Commit(ctx, "refs/heads/"+b)
	if err != nil {
		return target{}, nil, err
	}
	if found {
		t = target{sha: sha, local: true, echo: StartEcho{Ref: "refs/heads/" + b, SHA: sha, Source: SourceBranch}}
	} else {
		sha, found, offline, err := originBranch(ctx, r.git, b, fetch)
		if err != nil {
			return target{}, nil, err
		}
		if !found {
			start, warnings, err := r.resolveStart(ctx, req.From, fetch)
			if err != nil {
				return target{}, nil, err
			}
			echo := start.Echo()
			return target{sha: echo.SHA, echo: echo}, warnings, nil
		}
		t = target{sha: sha, echo: StartEcho{Ref: "refs/remotes/origin/" + b, SHA: sha, Source: SourceOriginBranch}}
		if offline != "" {
			warnings = append(warnings, WarnStaleBase)
		}
		if _, local, err := r.git.Commit(ctx, sha); err != nil {
			return target{}, nil, err
		} else if !local {
			warnings = append(warnings, "dry run: origin's "+b+" is at "+short(sha)+", which is not fetched; the submodule plan cannot read it")
		}
	}
	if req.From == "" {
		return t, warnings, nil
	}
	ex, err := r.sameStart(ctx, req.From, t.echo.Ref, t.sha)
	if err != nil {
		return target{}, nil, err
	}
	t.echo = ex.Echo()
	return t, warnings, nil
}

// originBranch is where origin's branch b is, for the repository g reads:
// asked of origin (ls-remote) and, with fetch, fetched into
// refs/remotes/origin/b. found is false when origin answers without b.
// When origin does not answer, the local refs/remotes/origin/b stands in
// and offline says why; a refused login or a deadline is an error.
func originBranch(ctx context.Context, g gitx.Runner, b string, fetch bool) (sha string, found bool, offline string, err error) {
	sha, found, err = g.RemoteBranch(ctx, b)
	if err != nil {
		if ctx.Err() != nil || isCode(err, envelope.CodeRemoteAuth) {
			return "", false, "", err
		}
		sha, found, lerr := g.Commit(ctx, "refs/remotes/origin/"+b)
		return sha, found, envelope.As(err).Message, lerr
	}
	if !found || !fetch {
		return sha, found, "", nil
	}
	if err := g.FetchBranch(ctx, b); err != nil {
		return "", false, "", err
	}
	if _, ok, err := g.Commit(ctx, sha); err != nil || ok {
		return sha, ok, "", err
	}
	// The configured refspec does not cover b (a single-branch clone).
	if err := g.FetchObject(ctx, "origin", sha); err != nil {
		return "", false, "", err
	}
	return sha, true, "", nil
}

// sameStart refuses --from when the branch the slot takes (ref, at tip)
// is another commit: taking it would silently ignore --from.
func (r *Repo) sameStart(ctx context.Context, from, ref, tip string) (Explicit, error) {
	sha, found, err := r.git.Commit(ctx, from)
	if err != nil {
		return Explicit{}, err
	}
	if !found {
		return Explicit{}, envelope.New(envelope.CodeNotFound, "--from %s names no commit", from).WithDetails(map[string]any{"from": from})
	}
	if sha != tip {
		return Explicit{}, envelope.New(envelope.CodeStartPointConflict, "%s already exists at %s, but --from %s is %s", ref, short(tip), from, short(sha)).
			WithHint("drop --from to take the branch as it is, or pick a new branch name").
			WithDetails(map[string]any{"ref": ref, "branch_sha": tip, "from": from, "from_sha": sha})
	}
	return Explicit{Rev: from, SHA: sha}, nil
}

// stripDefaultUpstream removes branch's upstream when it is origin's
// default branch (invariant I1).
func (r *Repo) stripDefaultUpstream(ctx context.Context, path, branch string) (bool, error) {
	g := r.git.In(path)
	ps, err := parent{repo: r, git: g}.attachedProblems(ctx, branch)
	if err != nil || len(ps) == 0 {
		return false, err
	}
	return true, g.UnsetUpstream(ctx, branch)
}

// explainSwitch turns git's refusal to check out a branch that a
// concurrent assign took meanwhile (it now holds the branch, or created it
// after our check) into resource_locked: a retry finds that slot and
// returns it; under --new-branch (exclusive) it is branch_exists. Any
// other failure stays as git reported it.
func (r *Repo) explainSwitch(ctx context.Context, branch, path string, created, exclusive bool, err error) error {
	p, scanErr := r.scan(ctx)
	if scanErr != nil {
		return err
	}
	sha, exists, _ := r.git.Commit(ctx, "refs/heads/"+branch)
	other, _, held := p.holder(r, branch)
	if exclusive && ((held && other != path) || (created && exists)) {
		return branchExists(branch, SourceBranch, other, sha)
	}
	if (held && other != path) || (created && exists) {
		return envelope.New(envelope.CodeResourceLocked, "another git-slot process assigned branch %s while this one ran", branch).
			WithHint("retry: the next assign returns the slot that holds it").
			WithDetails(map[string]any{"branch": branch, "holder": other, "retry_after_ms": lock.RetryAfter.Milliseconds(), "git_error": envelope.As(err)})
	}
	return err
}

// holder finds the worktree whose HEAD, or whose operation in progress,
// is on branch. n is its slot number, 0 when it is not a pool slot.
func (p pool) holder(r *Repo, branch string) (path string, n int, ok bool) {
	admin, _ := r.adminDirs()
	for i, w := range p.worktrees {
		dir := admin[w.Path]
		if i == 0 {
			dir = r.CommonDir
		}
		b := w.Branch
		if b == "" {
			_, opBranch := operation(dir)
			b = "refs/heads/" + opBranch
		}
		if b != "refs/heads/"+branch {
			continue
		}
		for _, s := range p.slots {
			if s.Path == w.Path {
				return w.Path, s.N, true
			}
		}
		return w.Path, 0, true
	}
	return "", 0, false
}

// exclusive refuses branch_exists when b is already somewhere: a worktree
// that holds it (an unborn branch has no ref yet; p nil skips this), a
// local branch, or, with ask, origin's namesake (asked with ls-remote,
// never fetched; only when origin does not answer does the local
// refs/remotes/origin/b stand in). It writes nothing.
func (r *Repo) exclusive(ctx context.Context, p *pool, b string, ask bool) error {
	if p != nil {
		if path, _, ok := p.holder(r, b); ok {
			sha, _, err := r.git.Commit(ctx, "refs/heads/"+b)
			if err != nil {
				return err
			}
			return branchExists(b, "holder", path, sha)
		}
	}
	sha, found, err := r.git.Commit(ctx, "refs/heads/"+b)
	if err != nil {
		return err
	}
	if found {
		return branchExists(b, SourceBranch, "", sha)
	}
	if !ask {
		return nil
	}
	sha, found, _, err = originBranch(ctx, r.git, b, false)
	if err != nil || !found {
		return err
	}
	return branchExists(b, SourceOriginBranch, "", sha)
}

// unheld is exclusive's local half on a fresh scan: no worktree holds b
// (born or unborn) and no local branch is named b.
func (r *Repo) unheld(ctx context.Context, b string) error {
	p, err := r.scan(ctx)
	if err != nil {
		return err
	}
	return r.exclusive(ctx, &p, b, false)
}

// branchExists is --new-branch's refusal. reason is branch (a local
// branch), origin_branch (origin's namesake), or holder (a worktree holds
// it; path says which).
func branchExists(b, reason, path, sha string) error {
	d := map[string]any{"branch": b, "reason": reason}
	if path != "" {
		d["path"] = path
	}
	if sha != "" {
		d["sha"] = sha
	}
	return envelope.New(envelope.CodeBranchExists, "branch %s already exists (%s); --new-branch only creates a new one", b, reason).
		WithHint("pick another branch name, or drop --new-branch to take the existing branch").
		WithDetails(d)
}

func isLocked(err error) bool { return isCode(err, envelope.CodeResourceLocked) }

func isCode(err error, code envelope.Code) bool {
	var e *envelope.Error
	return errors.As(err, &e) && e.Code == code
}

func changed(err error) error { return envelope.As(err).MarkChanged() }

func mainWorktree(main string) error {
	return envelope.New(envelope.CodeMainWorktree, "slot 0 is the main worktree (%s); it is never assigned, parked, or removed", main).
		WithDetails(map[string]any{"slot": 0, "path": main})
}

func slotNotFound(n int) error {
	return envelope.New(envelope.CodeNotFound, "there is no %s", ID(n)).
		WithNextAction(sanitize.Command("git-slot", "ls")).
		WithDetails(map[string]any{"slot": n})
}

func checkedOut(branch, path string) error {
	return envelope.New(envelope.CodeBranchCheckedOut, "branch %s is checked out in %s", branch, path).
		WithHint("work there, or switch that worktree to another branch first").
		WithDetails(map[string]any{"branch": branch, "path": path})
}

func notFree(s Slot, st State) error {
	if b, ok := st.(Broken); ok {
		return brokenSlot(s, b.Problems)
	}
	return envelope.New(envelope.CodeSlotNotFree, "%s is %s, not free", ID(s.N), st.Kind()).
		WithDetails(map[string]any{"slot": s.N, "path": s.Path, "state": st.Kind()})
}

// brokenSlot is slot_not_free for a broken slot, over the problems that
// stand in the way of what was asked.
func brokenSlot(s Slot, ps []Problem) error {
	return envelope.New(envelope.CodeSlotNotFree, "%s is broken, not free: %s", ID(s.N), inTheWay(ps)).
		WithNextAction(sharedFix(ps)).
		WithDetails(map[string]any{"slot": s.N, "path": s.Path, "state": KindBroken, "problems": ps})
}
