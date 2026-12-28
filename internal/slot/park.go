package slot

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/gitx"
	"github.com/loaful/git-slot/internal/sanitize"
)

// Outcome is how park disposes of a slot's work, a closed set.
type Outcome string

const (
	// OutcomeDeliver (the default) releases a slot whose work every
	// origin already has; anything else refuses the whole slot.
	OutcomeDeliver Outcome = "deliver"
	// OutcomeAbandon (--discard --confirm) drops the slot's changes and
	// unpushed commits, then releases it the same way.
	OutcomeAbandon Outcome = "abandon"
)

// How a member's work reached origin, in ParkMember.Delivered.
const (
	// DeliveredReachable: every commit of the member's tip is on an
	// origin remote-tracking ref or in its release target.
	DeliveredReachable = "reachable"
	// DeliveredSquash: the tip's commits are not in the target, but its
	// work is, byte for byte (a squash merge, a cherry-pick, a rebase):
	// the tip shares exactly one merge base with the target, changed at
	// least one path since it, and the target holds the identical entry
	// (mode, and object id or absence) at every path the tip changed.
	DeliveredSquash = "squash"
)

// ParkRequest is one `git-slot park`.
type ParkRequest struct {
	// Target is a slot (3, slot-03) or the branch a slot holds.
	Target  string
	Discard bool
	DryRun  bool
	// Lease is --lease: park only the occupancy assign returned this lease
	// for, compared under the slot lock before anything else; "" parks
	// whatever the slot holds.
	Lease string
	// Wait bounds the wait for the slot's lock.
	Wait time.Duration
	// Gate runs on the plan under the slot lock, before the first write
	// and before a refusal is reported; it is skipped in a dry run.
	// refusal is the error park returns when the gate passes (nil: park
	// will write). An error stops park with nothing changed. The CLI checks
	// --confirm here, and compares the plan with its pre-park hooks' plan.
	Gate func(plan ParkPlan, refusal error) error
}

// ParkPlan is everything park will do, computed before any write. It is
// what a pre-park hook receives.
type ParkPlan struct {
	Slot   int    `json:"slot"`
	SlotID string `json:"slot_id"`
	Path   string `json:"path"`
	// State is the state park found: free (nothing to do), attached, or
	// broken (a slot whose only problems break the anchor rules).
	State Kind `json:"state"`
	// Branch is the parent's branch; "" when the user detached HEAD.
	Branch         string  `json:"branch"`
	DetachedByUser bool    `json:"detached_by_user"`
	Outcome        Outcome `json:"outcome"`
	// StartPoint is R', where the parent is released (zero for a free
	// slot): origin's default branch, or, in a repository with no origin
	// remote, slot 0's attached branch (source slot0; branches are kept).
	StartPoint StartEcho    `json:"start_point"`
	Members    []ParkMember `json:"members"`
	// Discard lists, relative to the slot, every path an abandon discards:
	// changed tracked files and untracked files, never ignored ones.
	Discard []string `json:"discard"`
	// OrphanDirs are the directories of submodules R' no longer declares,
	// which stay (relative to the slot).
	OrphanDirs []string `json:"orphan_dirs"`
}

// ParkMember is one member's part of a park: the parent (".") or an
// initialized submodule.
type ParkMember struct {
	Path string `json:"path"`
	// Branch is the branch it is on and park deletes (keeps, in a local
	// release); "" when detached.
	Branch string `json:"branch"`
	Tip    string `json:"tip"`
	// Target is where it is released: R' for the parent, the commit
	// R' records for a submodule, its own tip when R' drops it (Orphan).
	Target string `json:"target"`
	Orphan bool   `json:"orphan"`
	// Delivered is how its work reached origin (reachable or squash); ""
	// when it did not.
	Delivered string `json:"delivered"`
	// Unpushed are its commits that no origin ref reaches and that are not
	// in its target's history (counted only when origin has the target; an
	// orphan has none), newest first, at most gitx.UnpushedLimit (Truncated: there are
	// more). An abandon drops them.
	Unpushed  []string `json:"unpushed"`
	Truncated bool     `json:"truncated"`
}

// ParkResult is park's data: the plan and what came of it.
type ParkResult struct {
	ParkPlan
	Changed bool `json:"changed"`
	DryRun  bool `json:"dry_run"`
	// Released: this park marked the slot free, so the occupancy is over;
	// an exit-7 result after that still says true. False for a dry run, a
	// slot that was already free, and an error before the mark was freed.
	Released bool `json:"released"`
	// Head is the parent's commit afterwards (R' once parked).
	Head string `json:"head"`
}

// parkMember is a member as park works on it.
type parkMember struct {
	rel, dir string
	// gitDir is its git dir; its modules/ holds its own submodule stores.
	gitDir string
	git    gitx.Runner
	// sub is the submodule, nil for the parent.
	sub         *sub
	branch, tip string
	// frame is the member as the container of its submodules, and links the
	// gitlinks its target declares for them.
	frame  frame
	links  map[string]string
	target string
	// base is the history counted as delivered (B): the parent's R', or a
	// submodule's target once an origin ref of that submodule is proven to
	// reach it. An orphan has none: origin refs alone judge it.
	base   string
	orphan bool
	// baseInSeed: only slot 0's store has base (a dry run fetches nothing).
	baseInSeed bool
	// unresolved says why target's history is not in the member's store
	// (a dry run fetches nothing); delivery is then judged without it.
	unresolved string
	// unproven says why a submodule's target is not counted as delivered:
	// no origin ref of that submodule reaches it.
	unproven string
	// keep are its orphan dirs (member-relative), which a discard keeps.
	keep []string
}

// Park releases the slot req.Target names back to Free. It takes only the
// slot's lock (never pool.lock), resolves origin's default tip R', plans
// the whole slot, and only then writes: discard (abandon), detach every
// submodule at the commit R' records and the parent at R', delete each
// member's branch by compare-and-swap, mark the slot free.
func (r *Repo) Park(ctx context.Context, req ParkRequest) (ParkResult, []string, error) {
	loc, err := r.Locate(ctx, req.Target)
	if err != nil {
		return ParkResult{}, nil, err
	}
	if loc.Slot == 0 {
		return ParkResult{}, nil, mainWorktree(r.Main)
	}
	held, err := r.lockPool(req.DryRun).Slot(ctx, loc.Slot, req.Wait)
	if err != nil {
		return ParkResult{}, nil, err
	}
	defer held.Release()
	target := func() (StartEcho, []string, error) { return r.releaseTarget(ctx, req.DryRun) }
	if req.DryRun {
		// A dry run only asks origin where its default branch is, which
		// changes nothing, so the slot is read meanwhile.
		var stop func()
		target, stop = r.targetAhead(ctx)
		defer stop()
	}
	// Read again under the lock: the slot may have changed while we waited.
	s, st, err := r.claimed(ctx, loc.Slot)
	if err != nil {
		return ParkResult{}, nil, err
	}
	outcome := OutcomeDeliver
	if req.Discard {
		outcome = OutcomeAbandon
	}
	if req.Lease != "" {
		// The fence: before any fetch, hook, or write. The run after the
		// pre-park hooks compares again here.
		if err := fence(s, st, req.Lease, outcome); err != nil {
			return ParkResult{}, nil, err
		}
	}
	if loc.Branch != "" && branchOf(st) != loc.Branch {
		return ParkResult{}, nil, envelope.New(envelope.CodeNotFound, "no slot holds branch %s any more; %s let it go while park waited", loc.Branch, ID(s.N)).
			WithDetails(map[string]any{"branch": loc.Branch, "slot": s.N})
	}
	plan := ParkPlan{Slot: s.N, SlotID: ID(s.N), Path: s.Path, State: st.Kind(), Outcome: outcome,
		Members: []ParkMember{}, Discard: []string{}, OrphanDirs: []string{}}
	var attached Attached
	switch v := st.(type) {
	case Free:
		for _, o := range v.Orphans {
			plan.OrphanDirs = append(plan.OrphanDirs, o.Member)
		}
		if err := gate(req, plan, nil); err != nil {
			return ParkResult{}, nil, err
		}
		return ParkResult{ParkPlan: plan, DryRun: req.DryRun, Head: v.Head}, nil, nil
	case Attached:
		attached = v
	case Broken:
		// A slot that holds its branch but breaks only the anchor rules is
		// still released: planPark proves every member by itself, whatever
		// branch it is on.
		if stop := v.stopping(outcome); len(stop) > 0 {
			return ParkResult{}, nil, brokenSlot(s, stop)
		}
		op, _ := operation(s.adminDir)
		attached = Attached{Branch: v.Branch, Head: v.Head, Op: op}
	default:
		return ParkResult{}, nil, notFree(s, st)
	}
	plan.Branch, plan.DetachedByUser = attached.Branch, attached.DetachedByUser

	start, warnings, err := target()
	if err != nil {
		return ParkResult{}, nil, err
	}
	plan.StartPoint = start
	local := start.Source == SourceSlot0
	members, err := r.parkMembers(ctx, s, start, !req.DryRun)
	if err != nil {
		return ParkResult{}, nil, err
	}
	plan, refusal, err := r.planPark(ctx, plan, attached, members)
	if err != nil {
		return ParkResult{}, nil, err
	}
	if !req.DryRun {
		if err := gate(req, plan, refusal); err != nil {
			return ParkResult{}, nil, err
		}
	}
	if refusal != nil {
		return ParkResult{}, nil, refusal
	}
	res := ParkResult{ParkPlan: plan, Changed: true, DryRun: req.DryRun, Head: attached.Head}
	if req.DryRun {
		return res, warnings, nil
	}
	kept, err := r.applyPark(ctx, s, plan, members, local)
	if err != nil && envelope.As(err).ExitStatus() != envelope.ExitIncomplete {
		if envelope.As(err).Changed {
			// Not released, but something changed: say what was planned.
			return res, warnings, err
		}
		return ParkResult{}, nil, err
	}
	// Released (an exit-7 error says a branch stayed): the result stands.
	res.Head, res.Released = start.SHA, true
	if len(kept) > 0 {
		warnings = append(warnings, "kept "+strings.Join(kept, ", ")+": ignored before the abandon restored the tracked ignore rules, which do not ignore them; ls shows them as changes until you move or delete them")
	}
	return res, warnings, err
}

// fence compares lease with the occupancy slot s is in (state st), read
// from its mark under the slot lock. A slot that is free, holds another
// occupancy, or has a mark without a lease is lease_mismatch; a broken
// slot under the lease is slot_broken, unless a park with this outcome may
// still release it. Nothing about the slot's work is read here.
func fence(s Slot, st State, lease string, outcome Outcome) error {
	var held string
	switch v := st.(type) {
	case Attached:
		held = v.Lease
	case Broken:
		held = v.Lease
	}
	if held != lease {
		d := map[string]any{"slot": s.N, "slot_id": ID(s.N), "path": s.Path, "state": st.Kind()}
		if b := branchOf(st); b != "" {
			d["branch"] = b
		}
		return envelope.New(envelope.CodeLeaseMismatch, "%s no longer holds the occupancy of that lease (it is %s now); nothing was changed", ID(s.N), st.Kind()).
			WithHint("the occupancy ended: it was parked, or the slot was reassigned, or removed and recreated").
			WithDetails(d)
	}
	if b, ok := st.(Broken); ok {
		if stop := b.stopping(outcome); len(stop) > 0 {
			return envelope.New(envelope.CodeSlotBroken, "%s holds the occupancy of that lease but is broken: %s; fix that, then park again", ID(s.N), inTheWay(stop)).
				WithNextAction(sharedFix(stop)).
				WithDetails(map[string]any{"slot": s.N, "slot_id": ID(s.N), "path": s.Path, "branch": b.Branch, "problems": stop})
		}
	}
	return nil
}

func gate(req ParkRequest, plan ParkPlan, refusal error) error {
	if req.DryRun || req.Gate == nil {
		return nil
	}
	return req.Gate(plan, refusal)
}

// branchOf is the branch a state says the slot holds, "" for none.
func branchOf(st State) string {
	switch v := st.(type) {
	case Attached:
		return v.Branch
	case Broken:
		return v.Branch
	}
	return ""
}

// releaseTarget is R': origin's default branch, asked of origin and
// fetched (offline: the local origin/HEAD, warning stale_base_source). A
// dry run fetches nothing; when R' is not local yet it plans against the
// local origin/HEAD and says so. A repository with no origin remote
// configured releases onto slot 0's attached branch instead (source
// slot0); a configured origin that does not answer keeps the rules above.
func (r *Repo) releaseTarget(ctx context.Context, dry bool) (StartEcho, []string, error) {
	configured, err := r.originConfigured(ctx)
	if err != nil {
		return StartEcho{}, nil, err
	}
	if !configured {
		echo, err := r.slot0Target(ctx)
		return echo, nil, err
	}
	start, warnings, err := r.resolveStart(ctx, "", !dry)
	if err != nil {
		return StartEcho{}, nil, err
	}
	echo := start.Echo()
	if !dry {
		return echo, warnings, nil
	}
	if _, found, err := r.git.Commit(ctx, echo.SHA); err != nil || found {
		return echo, warnings, err
	}
	branch, sha, found, err := r.git.LocalRemoteHead(ctx)
	if err != nil {
		return StartEcho{}, nil, err
	}
	if !found {
		return StartEcho{}, nil, envelope.New(envelope.CodeBaseUnset, "a dry run cannot fetch origin's default tip %s, and refs/remotes/origin/HEAD is not set", short(echo.SHA)).
			WithNextAction(sanitize.Command("git", "-C", r.Main, "fetch", "origin"))
	}
	local := RemoteDefault{Branch: branch, SHA: sha}.Echo()
	return local, append(warnings, "dry run: origin's "+branch+" is at "+short(echo.SHA)+", which is not fetched; the plan uses the local origin/"+branch+" at "+short(sha)), nil
}

// targetAhead starts a dry run's releaseTarget. wait returns its result;
// stop ends it when the answer is not needed, and returns once its git is
// gone.
func (r *Repo) targetAhead(ctx context.Context) (wait func() (StartEcho, []string, error), stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var start StartEcho
	var warnings []string
	var err error
	go func() {
		defer close(done)
		start, warnings, err = r.releaseTarget(ctx, true)
	}()
	wait = func() (StartEcho, []string, error) { <-done; return start, warnings, err }
	return wait, func() { cancel(); <-done }
}

// parkMembers lists the slot's members, parent first and every submodule
// before its own, each with its release target: R' for the parent, and
// for a submodule the commit its container's target records (fetched into
// its store when missing and fetch is set). With fetch, a submodule's
// origin branches are fetched first, so its remote-tracking refs say what
// origin has; one that is released at the commit it is on, which its origin
// is already known to have, needs no fetch: nothing in it moves. A
// submodule the container's target no longer declares is an orphan,
// released at its own tip.
func (r *Repo) parkMembers(ctx context.Context, s Slot, start StartEcho, fetch bool) ([]*parkMember, error) {
	pg := r.git.In(s.Path)
	on, head, err := pg.HeadBranch(ctx)
	if err != nil {
		return nil, err
	}
	root, err := r.rootFrame(ctx, s)
	if err != nil {
		return nil, err
	}
	parentM := &parkMember{rel: ".", dir: s.Path, gitDir: s.adminDir, git: pg, branch: on, tip: head, target: start.SHA, base: start.SHA, frame: root}
	members := []*parkMember{parentM}
	subs, _, err := r.walk(ctx, s)
	if err != nil {
		return nil, err
	}
	kids := map[*parkMember][]*parkMember{}
	for _, sm := range subs {
		if sm.head == "" {
			// Reached only through a slot detached by hand: an attached
			// slot with an unborn submodule is broken.
			return nil, envelope.New(envelope.CodePreconditionFailed, "submodule %s has no commit checked out (its HEAD is unborn), so park cannot prove or release it", sm.rel).
				WithHint("switch the slot back to its branch and run git-slot assign on it, which finishes a clone a cancelled assign left, or check out a commit in the submodule; then park again").
				WithNextAction(sanitize.Command("git", "-C", sm.dir, "status")).
				WithDetails(map[string]any{"member": sm.rel})
		}
		gitDir, _ := gitDirOf(sm.dir)
		m := &parkMember{rel: sm.rel, dir: sm.dir, gitDir: gitDir, git: sm.git, sub: sm, branch: sm.branch, tip: sm.head, frame: sm.frameOf()}
		cont := containerOf(members, sm.rel)
		kids[cont] = append(kids[cont], m)
		members = append(members, m)
	}
	// A submodule's target hangs on its container's, so the containers go
	// level by level, and the submodules of one level at the same time.
	rel := release{start: start, fetch: fetch, network: make(chan struct{}, networkJobs)}
	for level := []*parkMember{parentM}; len(level) > 0; {
		if err := each(len(level), func(i int) error {
			c := level[i]
			if len(kids[c]) == 0 || c.orphan || c.unresolved != "" {
				return nil
			}
			ds, err := r.releaseDeclared(ctx, c.frame, c.target)
			c.links = map[string]string{}
			for _, d := range ds {
				c.links[d.path] = d.gitlink
			}
			return err
		}); err != nil {
			return nil, err
		}
		var next, conts []*parkMember
		for _, c := range level {
			for _, m := range kids[c] {
				next, conts = append(next, m), append(conts, c)
			}
		}
		if err := each(len(next), func(i int) error { return rel.aim(ctx, conts[i], next[i]) }); err != nil {
			return nil, err
		}
		level = next
	}
	return members, nil
}

// release is what the members of one park are released by.
type release struct {
	start StartEcho
	// fetch: the park runs, so origins may be fetched, networkJobs at once.
	fetch   bool
	network chan struct{}
}

// local: no origin, the slot is released onto slot 0's branch.
func (l release) local() bool { return l.start.Source == SourceSlot0 }

// aim sets where submodule m of container cont is released, and what counts
// as delivered there.
func (l release) aim(ctx context.Context, cont, m *parkMember) error {
	sm := m.sub
	g, declared := cont.links[relIn(cont.frame, sm)]
	if cont.unresolved != "" {
		m.unresolved = cont.unresolved
		return nil
	}
	offline := ""
	switch {
	case !l.fetch:
	case declared && g == m.tip && !l.local():
		proven, err := sm.onOrigin(ctx, g)
		if err != nil {
			return err
		}
		if proven {
			m.target, m.base = g, g
			return nil
		}
		fallthrough
	default:
		done, err := acquire(ctx, l.network)
		if err != nil {
			return err
		}
		offline, err = sm.fetchOrigin(ctx)
		done()
		if err != nil {
			return err
		}
	}
	if !declared {
		m.orphan, m.target = true, m.tip
		if !l.local() {
			return nil
		}
		// With no origin, an orphan's own tip proves nothing; only a ref of
		// slot 0's store of it keeps it.
		kept, err := sm.inSeedRefs(ctx, m.tip)
		if kept {
			m.base = m.tip
		}
		return err
	}
	m.target = g
	records := "origin's default branch"
	if l.local() {
		records = "slot 0's " + strings.TrimPrefix(l.start.Ref, "refs/heads/")
	}
	if !l.fetch {
		here := g == m.tip
		if !here {
			var err error
			if _, here, err = sm.git.Commit(ctx, g); err != nil {
				return err
			}
		}
		if !here {
			return l.aimInSeed(ctx, m)
		}
	} else if err := sm.ensureCommit(ctx, g, l.network); err != nil {
		return envelope.New(envelope.CodePreconditionFailed, "submodule %s: %s records %s, which neither this slot, slot 0, nor its origin has", sm.rel, records, short(g)).
			WithDetails(map[string]any{"member": sm.rel, "target": g, "fetch_error": envelope.As(err)})
	}
	if l.local() {
		// Without an origin, only slot 0's own store keeps the commit
		// the slot is released at: a gitlink alone retains nothing.
		kept, err := sm.inSeedRefs(ctx, g)
		if err != nil {
			return err
		}
		if !kept {
			m.unproven = records + " records " + short(g) + " for " + sm.rel + ", which no ref of slot 0's " + sm.rel + " store reaches"
			return nil
		}
		m.base = g
		return nil
	}
	delivered, err := sm.onOrigin(ctx, g)
	if err != nil {
		return err
	}
	if !delivered {
		m.unproven = "origin's default branch records " + short(g) + " for " + sm.rel + ", which no origin ref of " + sm.rel + " reaches (was the parent pushed without the submodule?)"
		if offline != "" {
			m.unproven += "; fetching its origin failed: " + offline
		}
		return nil
	}
	m.base = g
	return nil
}

// aimInSeed aims a dry run at a target this slot's store lacks. A park
// takes it from slot 0's store when that has it, so the dry run judges the
// submodule's commits there. A target slot 0 lacks too, or does not know to
// be on origin, waits for a fetch (unresolved).
func (l release) aimInSeed(ctx context.Context, m *parkMember) error {
	sm := m.sub
	keeps := sm.onOrigin
	if l.local() {
		keeps = sm.inSeedRefs
	}
	proven, err := keeps(ctx, m.target)
	if err != nil {
		return err
	}
	if !proven {
		m.unresolved = "a dry run does not fetch " + short(m.target) + ", the commit R' records for " + sm.rel
		return nil
	}
	m.base, m.baseInSeed = m.target, true
	m.frame.read = sm.seed // where its own submodules are declared at target
	return nil
}

// history is where delivery judges commit: the member's own store and base,
// or slot 0's store when only that one has base. A commit slot 0 lacks was
// made in this slot; base cannot be weighed against it before a fetch, so
// origin's refs alone judge it.
func (m *parkMember) history(ctx context.Context, commit string) (g gitx.Runner, base string, err error) {
	switch {
	case m.unresolved != "":
		return m.git, "", nil
	case !m.baseInSeed:
		return m.git, m.base, nil
	}
	seed := m.git.InGitDir(m.sub.seed)
	if _, found, err := seed.Commit(ctx, commit); err != nil || !found {
		return m.git, "", err
	}
	return seed, m.base, nil
}

// containerOf is the member whose directory most closely contains rel.
func containerOf(members []*parkMember, rel string) *parkMember {
	best := members[0]
	for _, m := range members[1:] {
		if strings.HasPrefix(rel, m.rel+"/") && len(m.rel) > len(best.rel) {
			best = m
		}
	}
	return best
}

// planPark fills plan from the members, reading only: what each member
// would lose (changes, unpushed commits), how its work was delivered, and
// the orphan dirs. refusal is the error that stops this outcome (the plan
// is still complete): an operation in progress (dirty), a change or an
// undelivered commit under deliver (dirty, unpushed_commits), or a
// repository git clean cannot remove under abandon.
func (r *Repo) planPark(ctx context.Context, plan ParkPlan, st Attached, members []*parkMember) (ParkPlan, error, error) {
	var busy, dirty, undelivered []map[string]any
	var nested []string
	local := plan.StartPoint.Source == SourceSlot0
	reads := make([]memberRead, len(members))
	if err := each(len(members), func(i int) (err error) {
		m := members[i]
		reads[i], err = m.read(ctx, local, plan.Outcome == OutcomeDeliver && m.stray(st))
		return err
	}); err != nil {
		return plan, nil, err
	}
	for i, m := range members {
		read := reads[i]
		pm := ParkMember{Path: m.rel, Branch: m.branch, Tip: m.tip, Target: m.target, Orphan: m.orphan, Unpushed: []string{}}
		if m.orphan {
			plan.OrphanDirs = append(plan.OrphanDirs, m.rel)
		}
		if op := m.operation(st); op != OpNone {
			busy = append(busy, map[string]any{"member": m.rel, "op": op})
		}
		m.keep = read.orphans
		for _, o := range read.orphans {
			plan.OrphanDirs = append(plan.OrphanDirs, slotRel(m.rel, o))
		}
		var paths []string
		for _, c := range read.changes {
			paths = append(paths, slotRel(m.rel, c))
			if strings.HasSuffix(c, "/") {
				nested = append(nested, slotRel(m.rel, c))
			}
		}
		if len(paths) > 0 {
			dirty = append(dirty, map[string]any{"member": m.rel, "paths": paths})
		}
		plan.Discard = append(plan.Discard, paths...)
		pm.Delivered, pm.Unpushed, pm.Truncated = read.delivered, append(pm.Unpushed, read.commits...), read.truncated
		if m.unresolved != "" || m.unproven != "" {
			// Released at a target origin is not proven to have: delivering
			// would strand the slot on it, however published the tip is.
			pm.Delivered = ""
		}
		if pm.Delivered == "" || len(read.left) > 0 {
			u := map[string]any{"member": m.rel, "branch": m.branch, "tip": m.tip, "unpushed": []string{}, "truncated": false}
			if pm.Delivered == "" {
				u["unpushed"], u["truncated"] = pm.Unpushed, pm.Truncated
			}
			if len(read.left) > 0 {
				u["left_behind"] = read.left
			}
			switch {
			case m.unresolved != "":
				u["reason"] = m.unresolved
			case m.unproven != "":
				u["reason"] = m.unproven
			}
			undelivered = append(undelivered, u)
		}
		plan.Members = append(plan.Members, pm)
	}
	sort.Strings(plan.Discard)
	sort.Strings(plan.OrphanDirs)
	if len(busy) > 0 {
		return plan, envelope.New(envelope.CodeDirty, "%s has an operation in progress in %s; finish or abort it first", plan.SlotID, memberNames(busy)).
			WithNextAction(sanitize.Command("git", "-C", plan.Path, "status")).
			WithDetails(map[string]any{"members": busy}), nil
	}
	if plan.Outcome == OutcomeAbandon {
		if len(nested) > 0 {
			return plan, envelope.New(envelope.CodePreconditionFailed, "%s holds repositories git clean does not remove: %s; an abandon could not discard them", plan.SlotID, strings.Join(nested, ", ")).
				WithHint("move them out of the slot, then park again").
				WithDetails(map[string]any{"paths": nested}), nil
		}
		return plan, nil, nil
	}
	if len(dirty) > 0 {
		return plan, envelope.New(envelope.CodeDirty, "%s has uncommitted or untracked changes in %s; commit and push them, or abandon them with --discard", plan.SlotID, memberNames(ownChanges(dirty))).
			WithNextAction(sanitize.Command("git-slot", "park", plan.SlotID, "--discard", "--dry-run")).
			WithDetails(map[string]any{"members": dirty}), nil
	}
	if waiting := unfetched(members); len(undelivered) > 0 && len(waiting) == len(undelivered) {
		var fixes, list []string
		for _, m := range waiting {
			list = append(list, m.rel)
			fixes = append(fixes, sanitize.Command("git", "-C", m.dir, "fetch", "origin"))
		}
		return plan, envelope.New(envelope.CodeUnpushedCommits, "%s: a dry run cannot tell whether the work in %s is delivered, because the commit it would be released at is not fetched; fetch it, or park without --dry-run", plan.SlotID, names(list)).
			WithNextAction(strings.Join(fixes, " && ")).
			WithDetails(map[string]any{"members": undelivered}), nil
	}
	if len(undelivered) > 0 {
		return plan, envelope.New(envelope.CodeUnpushedCommits, "%s has commits no origin has in %s: push them (and merge), or abandon them with --discard", plan.SlotID, memberNames(undelivered)).
			WithNextAction(sanitize.Command("git-slot", "park", plan.SlotID, "--discard", "--dry-run")).
			WithDetails(map[string]any{"members": undelivered}), nil
	}
	return plan, nil, nil
}

// unfetched are the submodules a dry run could not judge, because what
// they would be released at is in no local store.
func unfetched(members []*parkMember) []*parkMember {
	var out []*parkMember
	for _, m := range members {
		if m.unresolved != "" {
			out = append(out, m)
		}
	}
	return out
}

// memberRead is what planPark reads of one member.
type memberRead struct {
	// changes and orphans are memberChanges'.
	changes, orphans []string
	// delivered, commits, and truncated are delivery's of the tip.
	delivered string
	commits   []string
	truncated bool
	// left is leftBehind's, for a stray submodule.
	left []map[string]any
}

func (m *parkMember) read(ctx context.Context, local, stray bool) (d memberRead, err error) {
	if d.changes, d.orphans, err = memberChanges(ctx, m.git, m.gitDir); err != nil {
		return d, err
	}
	if d.delivered, d.commits, d.truncated, err = m.delivery(ctx, m.tip, local); err != nil || !stray {
		return d, err
	}
	d.left, err = m.leftBehind(ctx, local)
	return d, err
}

// delivery judges commit, the member's tip or another commit of its store:
// how its work reached origin ("" when it did not), and its commits that no
// origin ref reaches and that are not in the history counted as delivered.
// local: the repository has no origin, so only the commit the member is
// released at keeps its work (a leftover tracking ref, or a submodule's own
// origin, proves nothing about that target).
func (m *parkMember) delivery(ctx context.Context, commit string, local bool) (how string, commits []string, truncated bool, err error) {
	g, also, err := m.history(ctx, commit)
	if err != nil {
		return "", nil, false, err
	}
	if commit == also {
		return DeliveredReachable, nil, false, nil
	}
	proof := g.Proof()
	if local {
		commits, truncated, err = proof.Beyond(ctx, commit, also)
	} else {
		commits, truncated, err = proof.Unpushed(ctx, commit, also)
	}
	switch {
	case err != nil:
		return "", nil, false, err
	case len(commits) == 0:
		return DeliveredReachable, nil, false, nil
	case also == "":
		return "", commits, truncated, nil
	}
	exact, err := exactDelivered(ctx, proof, also, commit)
	if exact {
		how = DeliveredSquash
	}
	return how, commits, truncated, err
}

// stray: the slot holds a branch and the submodule is not on it, because
// the slot's branch was changed with git instead of assign.
func (m *parkMember) stray(st Attached) bool {
	return m.sub != nil && st.Branch != "" && m.branch != st.Branch
}

// leftBehind lists a stray submodule's other branches that hold work no
// origin has: nothing says the commits made in the slot are on the branch
// the submodule is on now. Park keeps those branches, but a free slot does
// not show them, so a deliver refuses.
func (m *parkMember) leftBehind(ctx context.Context, local bool) ([]map[string]any, error) {
	refs, err := m.git.LocalBranches(ctx)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, ref := range refs {
		if ref.Name == m.branch || ref.SHA == m.tip {
			continue
		}
		how, commits, truncated, err := m.delivery(ctx, ref.SHA, local)
		if err != nil {
			return nil, err
		}
		if how == "" {
			out = append(out, map[string]any{"branch": ref.Name, "tip": ref.SHA, "unpushed": commits, "truncated": truncated})
		}
	}
	return out, nil
}

// operation is the git operation in progress in the member.
func (m *parkMember) operation(st Attached) Op {
	if m.sub == nil {
		return st.Op
	}
	op, _ := operation(m.gitDir)
	return op
}

// exactDelivered reports whether target holds tip's work exactly although
// not its commits (g is a Proof runner: original objects only, nothing
// fetched): tip and target have one merge base (several, or none,
// is ambiguous and kept), tip's net change since it is not empty (an empty
// or self-reverted branch proves nothing), and every path that change
// touches has the identical entry in target. It compares tree entries by
// object id with plumbing alone: no attributes, merge drivers, or object
// writes, so whitespace and content that merely merges cleanly never
// count.
func exactDelivered(ctx context.Context, g gitx.Runner, target, tip string) (bool, error) {
	bases, err := g.MergeBases(ctx, target, tip)
	if err != nil || len(bases) != 1 {
		return false, err
	}
	changed, err := g.ChangedPaths(ctx, bases[0], tip, false)
	if err != nil || len(changed) == 0 {
		return false, err
	}
	// With trees: a path the branch changed that target holds as a tree
	// differs, while a changed sibling elsewhere in target does not.
	differ, err := g.ChangedPaths(ctx, tip, target, true)
	if err != nil {
		return false, err
	}
	other := make(map[string]bool, len(differ))
	for _, p := range differ {
		other[p] = true
	}
	for _, p := range changed {
		if other[p] {
			return false, nil
		}
	}
	return true, nil
}

func slotRel(memberRel, p string) string {
	if memberRel == "." {
		return p
	}
	return memberRel + "/" + p
}

// applyPark writes the plan. An abandon first discards every member's
// changes (deepest first; nothing undoes that). Then every submodule is
// detached at its target, deepest first, and the parent at R', switching
// back what moved when one fails. Then each member's branch is deleted
// while it still points at the planned tip, and the slot is marked free
// last; a branch that moved after the plan checked it is kept, and the
// error says so with exit 7 (the slot is released). A process that dies midway (no rollback runs) leaves: before the
// parent moved, Broken (submodule_detached), whose fix is `assign <b>`
// then park again; after it moved, Attached{DetachedByUser}, which a rerun
// releases but whose branches it no longer knows, so they stay (nothing is
// lost either way). kept are the slot paths an abandon left as changes:
// files that were ignored until it restored the tracked ignore rules.
//
// A local release (no origin: R' is slot 0's branch) deletes no branch,
// since no compare-and-swap can see another worktree that has it checked
// out. It reads slot 0's branch again once the slot is detached: when that
// branch no longer contains R' (reset back, switched, detached), it
// switches every member back and refuses plan_changed.
func (r *Repo) applyPark(ctx context.Context, s Slot, plan ParkPlan, members []*parkMember, local bool) (kept []string, err error) {
	discarded := plan.Outcome == OutcomeAbandon
	if discarded {
		for i := len(members) - 1; i >= 0; i-- {
			left, err := members[i].discard(ctx)
			if err != nil {
				// Some of the discard may have run; say so.
				return nil, changed(err)
			}
			for _, p := range left {
				kept = append(kept, slotRel(members[i].rel, p))
			}
		}
		sort.Strings(kept)
	}
	var steps []*step
	for _, m := range members[1:] {
		steps = append(steps, &step{rel: m.rel, dir: m.dir, git: m.git, action: ActionDetached, branch: m.branch, at: m.target, prevBranch: m.branch, prevHead: m.tip})
	}
	parentM := members[0]
	err = r.apply(ctx, steps, func() error {
		if err := r.inject(ctx, "apply", "."); err != nil {
			return err
		}
		if err := parentM.git.Detach(ctx, parentM.target); err != nil {
			return err
		}
		if !local {
			return nil
		}
		// Slot 0's branch is read again after the slot is marked free, so
		// a move before the mark is seen. Any failure from here on puts
		// the mark and the parent back (apply then switches the
		// submodules back).
		prev, prevLocked, err := readMark(s.adminDir)
		if err != nil {
			return r.localBack(ctx, s, parentM, nil, err)
		}
		back := &markState{reason: prev, locked: prevLocked}
		if err := writeMark(s.adminDir, MarkFree); err != nil {
			return r.localBack(ctx, s, parentM, back, err)
		}
		if moved := r.baseMoved(ctx, plan); moved != nil {
			return r.localBack(ctx, s, parentM, back, moved)
		}
		return nil
	})
	if err != nil {
		if discarded {
			err = changed(err)
		}
		return nil, err
	}
	if local {
		return kept, nil
	}
	var failed []any
	var first error
	for i := len(members) - 1; i >= 0; i-- {
		m := members[i]
		if m.branch == "" {
			continue
		}
		if err := m.git.DeleteBranch(ctx, m.branch, m.tip); err != nil {
			first = firstErr(first, err)
			failed = append(failed, map[string]any{"member": m.rel, "branch": m.branch, "planned_tip": m.tip, "error": envelope.As(err)})
		}
	}
	if err := writeMark(s.adminDir, MarkFree); err != nil {
		return nil, changed(err)
	}
	if first != nil {
		// The slot is free; only the branches that moved are left (exit 7).
		return kept, envelope.New(envelope.CodeGitFailed, "%s is released, but %d branch(es) moved after park checked them and were kept: %s", plan.SlotID, len(failed), envelope.As(first).Message).
			WithDetails(map[string]any{"kept": failed}).MarkChanged().WithExit(envelope.ExitIncomplete)
	}
	return kept, nil
}

// baseMoved reads slot 0's branch again for a local release: nil while it
// is the planned branch and still contains R', else plan_changed.
func (r *Repo) baseMoved(ctx context.Context, plan ParkPlan) error {
	now, err := r.slot0Target(ctx)
	if err == nil && now.Ref == plan.StartPoint.Ref {
		var contains bool
		if contains, err = r.git.Proof().IsAncestor(ctx, plan.StartPoint.SHA, now.SHA); err == nil && contains {
			return nil
		}
	}
	d := map[string]any{"start_point": plan.StartPoint}
	if err == nil {
		d["now"] = now
	} else {
		d["now_error"] = envelope.As(err)
	}
	return envelope.New(envelope.CodePlanChanged, "slot 0's %s no longer contains %s, where park was releasing %s; the slot was switched back", strings.TrimPrefix(plan.StartPoint.Ref, "refs/heads/"), short(plan.StartPoint.SHA), plan.SlotID).
		WithHint("slot 0's branch moved back while park ran; check it, then park again").
		WithDetails(d)
}

// markState is a slot's worktree lock as read: its reason, and whether
// the lock file exists at all.
type markState struct {
	reason string
	locked bool
}

// localBack undoes a local release's parent step after the parent was
// detached: the mark as it was (back nil: never written), then the
// parent's checkout. It reports cause; when a step fails,
// rollback_incomplete (changed) names each command that finishes it.
func (r *Repo) localBack(ctx context.Context, s Slot, m *parkMember, back *markState, cause error) error {
	var failed []any
	var recover []string
	if back != nil {
		if cmd, err := restoreMark(s, r.Main, *back); err != nil {
			failed = append(failed, map[string]any{"member": ".", "command": cmd, "error": envelope.As(err)})
			recover = append(recover, cmd)
		}
	}
	var err error
	var cmd string
	if m.branch != "" {
		cmd = sanitize.Command("git", "-C", m.dir, "switch", "--no-guess", m.branch)
		err = m.git.SwitchTo(ctx, m.branch)
	} else {
		cmd = sanitize.Command("git", "-C", m.dir, "switch", "--detach", m.tip)
		err = m.git.Detach(ctx, m.tip)
	}
	if err != nil {
		failed = append(failed, map[string]any{"member": ".", "command": cmd, "error": envelope.As(err)})
		recover = append(recover, cmd)
	}
	if len(failed) == 0 {
		return cause
	}
	return envelope.New(envelope.CodeRollbackIncomplete, "%s, and putting the slot back failed too", envelope.As(cause).Message).
		WithNextAction(strings.Join(recover, " && ")).
		WithDetails(map[string]any{"cause": envelope.As(cause), "failed": failed, "recover": recover}).
		MarkChanged()
}

// restoreMark puts the slot's worktree lock back to was (no lock file
// when it had none); it does nothing when the lock already reads so. cmd
// is what a person runs when it fails.
func restoreMark(s Slot, main string, was markState) (cmd string, err error) {
	if was.locked {
		cmd = sanitize.Command("git", "-C", main, "worktree", "unlock", s.Path) + " ; " + sanitize.Command("git", "-C", main, "worktree", "lock", "--reason", was.reason, s.Path)
	} else {
		cmd = sanitize.Command("git", "-C", main, "worktree", "unlock", s.Path)
	}
	if now, locked, rerr := readMark(s.adminDir); rerr == nil && locked == was.locked && (!locked || now == was.reason) {
		return cmd, nil
	}
	if was.locked {
		return cmd, writeMark(s.adminDir, was.reason)
	}
	if err := os.Remove(filepath.Join(s.adminDir, "locked")); err != nil && !os.IsNotExist(err) {
		return cmd, envelope.New(envelope.CodeInternal, "remove worktree lock: %v", err)
	}
	return cmd, nil
}

// discard drops the member's changes: untracked files and directories
// removed, then tracked paths back to HEAD (index and worktree); ignored
// files and its orphan dirs are kept. The clean runs first, under the
// ignore rules the plan was made with, so it deletes exactly the untracked
// paths the plan lists; restoring a tracked .gitignore afterwards may stop
// ignoring a file, which stays (I3) and is returned in left.
func (m *parkMember) discard(ctx context.Context) (left []string, err error) {
	clean, err := gitx.CleanUntracked(m.keep...)
	if err != nil {
		return nil, err
	}
	if _, err := m.git.Run(ctx, clean.With(gitx.AllowDiscard)); err != nil {
		return nil, err
	}
	tracked, err := m.tracksAnything(ctx)
	if err != nil {
		return nil, err
	}
	// restore's "." matches nothing (and fails) when neither HEAD nor the
	// index lists a path; there is nothing tracked to restore then.
	if !tracked {
		return nil, nil
	}
	if _, err := m.git.Run(ctx, gitx.RestoreTracked().With(gitx.AllowDiscard)); err != nil {
		return nil, err
	}
	changes, _, err := memberChanges(ctx, m.git, m.gitDir)
	return changes, err
}

// tracksAnything: HEAD's tree or the index lists a path.
func (m *parkMember) tracksAnything(ctx context.Context) (bool, error) {
	empty, err := m.git.IndexEmpty(ctx)
	if err != nil || !empty {
		return true, err
	}
	noTree, err := m.git.EmptyTree(ctx)
	return !noTree, err
}
