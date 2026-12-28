package slot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/gitx"
	"github.com/loaful/git-slot/internal/sanitize"
)

// State is a slot's derived state, a closed sum: Busy, Free, Attached, or
// Broken. Only this package implements it.
type State interface {
	// Kind names the variant.
	Kind() Kind
	sealed()
}

// Kind is the name of a State variant.
type Kind string

const (
	KindBusy     Kind = "busy"
	KindFree     Kind = "free"
	KindAttached Kind = "attached"
	KindBroken   Kind = "broken"
)

// Busy: another git-slot process holds the slot's lock. Nothing else about
// the slot is read while it is busy.
type Busy struct{}

// Free: detached, marked git-slot:free, every member clean, no stranded
// commits. assign may hand it out. Orphans are orphan_dir problems: kept
// directories of submodules HEAD no longer has, which do not make the slot
// unclean. Interrupted are interrupted_clone problems: submodule clones a
// cancelled assign left holding nothing, which the next assign finishes.
type Free struct {
	Head        string
	Orphans     []Problem
	Interrupted []Problem
}

// Attached: the slot belongs to Branch (HEAD on it, or an operation that
// names it), or the user detached HEAD inside a slot marked attached.
type Attached struct {
	Branch string
	Head   string
	Op     Op
	// DetachedByUser: HEAD is detached but the mark says attached, so the
	// slot is still somebody's (spec 2.1 tier 3).
	DetachedByUser bool
	// Lease names the occupancy, read from the mark; "" when the mark
	// carries none (a legacy mark, or a crash before assign wrote it).
	Lease string
	// subs are its initialized submodules as they were when it was read.
	subs []*sub
}

// Broken: none of the above; each Problem says what and how to fix it.
type Broken struct {
	Branch   string
	Head     string
	Problems []Problem
	// Lease is the mark's lease, as in Attached.
	Lease string
}

func (Busy) Kind() Kind     { return KindBusy }
func (Free) Kind() Kind     { return KindFree }
func (Attached) Kind() Kind { return KindAttached }
func (Broken) Kind() Kind   { return KindBroken }
func (Busy) sealed()        {}
func (Free) sealed()        {}
func (Attached) sealed()    {}
func (Broken) sealed()      {}

// Op is a git operation in progress in a slot.
type Op string

const (
	OpNone       Op = ""
	OpRebase     Op = "rebase"
	OpBisect     Op = "bisect"
	OpMerge      Op = "merge"
	OpCherryPick Op = "cherry-pick"
	OpRevert     Op = "revert"
)

// ProblemCode is a closed set; the submodule codes are in submodule.go.
type ProblemCode string

const (
	// ProblemMissing: git registers the slot but its directory is gone.
	ProblemMissing ProblemCode = "missing"
	// ProblemUnregistered: a slot-NN directory git does not know.
	ProblemUnregistered ProblemCode = "unregistered"
	// ProblemUnlocked: a detached slot without git-slot's worktree lock.
	ProblemUnlocked ProblemCode = "unlocked"
	// ProblemForeignLock: the worktree lock reason is not git-slot's.
	ProblemForeignLock ProblemCode = "foreign_lock"
	// ProblemDirty: a slot marked free has changes.
	ProblemDirty ProblemCode = "dirty"
	// ProblemStrandedCommits: a detached HEAD has commits no ref reaches.
	ProblemStrandedCommits ProblemCode = "stranded_commits"
	// ProblemOperationInProgress: a free slot is mid-merge, -rebase, ...
	ProblemOperationInProgress ProblemCode = "operation_in_progress"
	// ProblemUpstreamDefault: the branch tracks origin's default branch,
	// which invariant I1 forbids.
	ProblemUpstreamDefault ProblemCode = "upstream_default"
	// ProblemOrphanDir: the directory of a submodule HEAD no longer
	// declares, kept with its checkout. It alone leaves a slot free:
	// cleanliness checks skip it, and nothing deletes it.
	ProblemOrphanDir ProblemCode = "orphan_dir"
)

// Problem is one reason a slot is Broken.
type Problem struct {
	Code ProblemCode `json:"code"`
	// Member is the repository it concerns, relative to the slot root:
	// "." for the parent repository.
	Member     string `json:"member"`
	Message    string `json:"message"`
	NextAction string `json:"next_action"`
	// release is the gentlest park that releases an attached slot in spite
	// of the problem: OutcomeDeliver when it only breaks the anchor rules
	// (which branch a member is on, what that branch tracks) and delivery is
	// proven member by member anyway, OutcomeAbandon when only a discard
	// may, "" when park cannot. Whoever reports the problem decides it.
	release Outcome
}

// stops: a park with this outcome does not release a slot that has p.
func (p Problem) stops(o Outcome) bool {
	return p.release != OutcomeDeliver && p.release != o
}

// stopping are the problems that keep a park with outcome o from releasing
// the slot; every problem does when the slot holds no branch.
func (b Broken) stopping(o Outcome) []Problem {
	if b.Branch == "" {
		return b.Problems
	}
	var out []Problem
	for _, p := range b.Problems {
		if p.stops(o) {
			out = append(out, p)
		}
	}
	return out
}

// The intent marks: the only reasons git-slot writes into a worktree lock.
// An attached mark carries the occupancy's lease after a space
// ("git-slot:attached lease=<32 hex>"); a legacy one has none.
const (
	MarkFree     = "git-slot:free"
	MarkAttached = "git-slot:attached"
)

// leasePrefix introduces the lease inside an attached mark.
const leasePrefix = " lease="

// attachedMark is the attached mark that carries lease.
func attachedMark(lease string) string { return MarkAttached + leasePrefix + lease }

// parseMark splits a lock reason into its intent mark and lease. A reason
// that is neither mark, or an attached mark whose lease is malformed, is
// returned whole as a foreign mark with no lease.
func parseMark(reason string) (mark, lease string) {
	if l, ok := strings.CutPrefix(reason, MarkAttached+leasePrefix); ok {
		if sanitize.Check(sanitize.Lease, l) == "" {
			return MarkAttached, l
		}
		return reason, ""
	}
	return reason, ""
}

// newLease mints the lease of a new occupancy: 128 random bits in hex.
func newLease() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", envelope.New(envelope.CodeInternal, "mint a lease: %v", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// member is one repository checked out in a slot: the parent, and one per
// initialized active submodule. Each member reports its own violations,
// so adding members never reshapes State.
type member interface {
	// attachedProblems: violations of invariant I1 while the slot holds
	// branch.
	attachedProblems(ctx context.Context, branch string) ([]Problem, error)
	// freeProblems: what keeps a detached slot marked free from being Free.
	freeProblems(ctx context.Context, head string) ([]Problem, error)
}

// parent is the slot's own repository.
type parent struct {
	repo *Repo
	git  gitx.Runner
	// gitDir is the worktree's admin dir; its modules/ holds the slot's
	// submodule stores.
	gitDir string
}

// members are the slot's parent and its initialized active submodules;
// missing are active submodules whose directory, or git dir, is gone.
func (r *Repo) members(ctx context.Context, s Slot) (all []member, subs, missing []*sub, err error) {
	subs, missing, err = r.walk(ctx, s)
	if err != nil {
		return nil, nil, nil, err
	}
	out := []member{parent{repo: r, git: r.git.In(s.Path), gitDir: s.adminDir}}
	for _, sm := range subs {
		out = append(out, sm)
	}
	return out, subs, missing, nil
}

// problemsOf asks every member at the same time and lists what they report
// in member order.
func problemsOf(members []member, ask func(m member) ([]Problem, error)) ([]Problem, error) {
	found := make([][]Problem, len(members))
	if err := each(len(members), func(i int) (err error) {
		found[i], err = ask(members[i])
		return err
	}); err != nil {
		return nil, err
	}
	return slices.Concat(found...), nil
}

func (p parent) attachedProblems(ctx context.Context, branch string) ([]Problem, error) {
	up, err := p.git.Upstream(ctx, branch)
	if err != nil || !strings.HasPrefix(up, "refs/remotes/origin/") {
		return nil, err
	}
	def, _, found, err := p.git.LocalRemoteHead(ctx)
	if err != nil || !found || up != "refs/remotes/origin/"+def {
		return nil, err
	}
	return []Problem{{
		Code: ProblemUpstreamDefault, Member: ".",
		Message:    "branch " + branch + " tracks origin/" + def + ", the default branch",
		NextAction: sanitize.Command("git", "-C", p.git.Dir, "branch", "--unset-upstream", branch),
		release:    OutcomeDeliver,
	}}, nil
}

func (p parent) freeProblems(ctx context.Context, head string) ([]Problem, error) {
	changes, orphans, err := memberChanges(ctx, p.git, p.gitDir)
	if err != nil {
		return nil, err
	}
	out := orphanProblems(".", p.git.Dir, orphans)
	if len(changes) > 0 {
		out = append(out, Problem{
			Code: ProblemDirty, Member: ".",
			Message:    "the slot is marked free but has uncommitted or untracked changes",
			NextAction: sanitize.Command("git", "-C", p.git.Dir, "status"),
		})
	}
	stranded, err := p.git.Stranded(ctx, head)
	if err != nil {
		return nil, err
	}
	if stranded {
		out = append(out, Problem{
			Code: ProblemStrandedCommits, Member: ".",
			Message:    "detached HEAD " + short(head) + " has commits no branch, tag, or remote ref reaches",
			NextAction: sanitize.Command("git", "-C", p.git.Dir, "switch", "--create", "rescue/"+ID(slotOf(p.git.Dir))),
		})
	}
	return out, nil
}

func slotOf(path string) int {
	n, _ := slotNumber(filepath.Base(path))
	return n
}

// probe is tier 1: a slot another process holds is Busy. A caller that
// holds the slot itself skips the probe and calls inspect.
func (r *Repo) probe(s Slot) (busy bool, err error) {
	return r.locks.Busy(s.N)
}

// stateOf derives a slot's state for a caller that does not hold its lock.
func (r *Repo) stateOf(ctx context.Context, s Slot) (State, error) {
	busy, err := r.probe(s)
	if err != nil || busy {
		return Busy{}, err
	}
	return r.inspect(ctx, s)
}

// inspect is tiers 2-4 of spec 2.1, read from git alone.
func (r *Repo) inspect(ctx context.Context, s Slot) (State, error) {
	main := r.Main
	if s.wt == nil {
		return Broken{Problems: []Problem{{
			Code: ProblemUnregistered, Member: ".",
			Message:    s.Path + " is in the pool directory but git does not know it as a worktree",
			NextAction: sanitize.Command("git", "-C", main, "worktree", "repair", s.Path),
		}}}, nil
	}
	head := s.wt.Head
	// The mark is read on every tier, so a slot that holds a branch reports
	// the lease of its own occupancy, never a predecessor's: assign writes
	// the lease only after the switch, and park frees the mark last.
	reason, locked, err := readMark(s.adminDir)
	if err != nil {
		return nil, err
	}
	mark, lease := parseMark(reason)
	if _, err := os.Stat(s.Path); s.wt.Prunable || errors.Is(err, os.ErrNotExist) {
		return Broken{Head: head, Lease: lease, Problems: []Problem{{
			Code: ProblemMissing, Member: ".",
			Message:    "git registers " + s.Path + " but the directory is gone",
			NextAction: sanitize.Command("git", "-C", main, "worktree", "unlock", s.Path) + " && " + sanitize.Command("git", "-C", main, "worktree", "prune"),
		}}}, nil
	}
	op, opBranch := operation(s.adminDir)
	branch := strings.TrimPrefix(s.wt.Branch, "refs/heads/")
	if branch == "" {
		branch = opBranch
	}
	members, subs, missing, err := r.members(ctx, s)
	if err != nil {
		return nil, err
	}

	// Tier 2: the slot holds a branch.
	if branch != "" {
		var problems []Problem
		for _, m := range missing {
			problems = append(problems, m.missingProblem(branch))
		}
		ps, err := problemsOf(members, func(m member) ([]Problem, error) { return m.attachedProblems(ctx, branch) })
		if err != nil {
			return nil, err
		}
		problems = append(problems, ps...)
		if len(problems) > 0 {
			return Broken{Branch: branch, Head: head, Problems: problems, Lease: lease}, nil
		}
		return Attached{Branch: branch, Head: head, Op: op, Lease: lease, subs: subs}, nil
	}

	// Tier 3: detached; the intent mark decides.
	if locked && mark == MarkAttached {
		return Attached{Head: head, Op: op, DetachedByUser: true, Lease: lease, subs: subs}, nil
	}
	var problems []Problem
	switch {
	case !locked:
		problems = append(problems, Problem{
			Code: ProblemUnlocked, Member: ".",
			Message:    "the slot is detached without git-slot's worktree lock, so other tools may remove it",
			NextAction: sanitize.Command("git", "-C", main, "worktree", "lock", "--reason", MarkFree, s.Path),
		})
	case mark != MarkFree:
		problems = append(problems, Problem{
			Code: ProblemForeignLock, Member: ".",
			Message:    "the worktree lock reason is " + quote(mark) + ", not " + MarkFree + " or " + MarkAttached,
			NextAction: sanitize.Command("git", "-C", main, "worktree", "unlock", s.Path) + " && " + sanitize.Command("git", "-C", main, "worktree", "lock", "--reason", MarkFree, s.Path),
		})
	}
	if op != OpNone {
		problems = append(problems, Problem{
			Code: ProblemOperationInProgress, Member: ".",
			Message:    "a " + string(op) + " is in progress on a detached HEAD",
			NextAction: sanitize.Command("git", "-C", s.Path, "status"),
		})
	}
	for _, m := range missing {
		problems = append(problems, m.missingProblem(""))
	}
	ps, err := problemsOf(members, func(m member) ([]Problem, error) { return m.freeProblems(ctx, head) })
	if err != nil {
		return nil, err
	}
	problems = append(problems, ps...)
	var orphans, interrupted []Problem
	for _, p := range problems {
		switch p.Code {
		case ProblemOrphanDir:
			orphans = append(orphans, p)
		case ProblemInterruptedClone:
			interrupted = append(interrupted, p)
		}
	}
	if len(problems) > len(orphans)+len(interrupted) {
		return Broken{Head: head, Problems: problems, Lease: lease}, nil
	}
	return Free{Head: head, Orphans: orphans, Interrupted: interrupted}, nil
}

// memberChanges is a member's changes as cleanliness checks see them, and
// its orphan dirs: untracked directories that hold the checkout of one of
// its own submodule stores (gitDir/modules/...), left behind when HEAD
// stopped declaring that submodule. Paths are relative to the member.
// Every untracked file is listed on its own, so a stray file beside an
// orphan dir is still a change.
func memberChanges(ctx context.Context, g gitx.Runner, gitDir string) (changes, orphans []string, err error) {
	paths, err := g.ChangesAll(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range paths {
		if dir, ok := strings.CutSuffix(p, "/"); ok && gitDir != "" && ownsCheckout(gitDir, filepath.Join(g.Dir, filepath.FromSlash(dir))) {
			orphans = append(orphans, dir)
			continue
		}
		changes = append(changes, p)
	}
	return changes, orphans, nil
}

// ownsCheckout: dir's .git names a git dir inside gitDir/modules.
func ownsCheckout(gitDir, dir string) bool {
	target, err := gitDirOf(dir)
	if err != nil {
		return false
	}
	modules := filepath.Join(gitDir, "modules")
	if m, err := filepath.EvalSymlinks(modules); err == nil {
		modules = m
	}
	if t, err := filepath.EvalSymlinks(target); err == nil {
		target = t
	}
	rel, err := filepath.Rel(modules, target)
	return err == nil && rel != "." && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// orphanProblems reports the orphan dirs of the member at rel (dir is its
// worktree).
func orphanProblems(rel, dir string, orphans []string) []Problem {
	var out []Problem
	for _, o := range orphans {
		path := joinRel(strings.TrimPrefix(rel, "."), o)
		out = append(out, Problem{
			Code: ProblemOrphanDir, Member: path,
			Message:    path + " holds the checkout of a submodule HEAD no longer declares; git-slot keeps it and skips it in cleanliness checks",
			NextAction: sanitize.Command("rm", "-rf", filepath.Join(dir, filepath.FromSlash(o))),
		})
	}
	return out
}

// operation reads the operation markers in a worktree's admin dir and the
// branch the operation names, if any.
func operation(adminDir string) (Op, string) {
	if adminDir == "" {
		return OpNone, ""
	}
	read := func(name string) (string, bool) {
		b, err := os.ReadFile(filepath.Join(adminDir, name))
		return strings.TrimSpace(string(b)), err == nil
	}
	for _, f := range []string{"rebase-merge/head-name", "rebase-apply/head-name"} {
		if v, ok := read(f); ok {
			b, _ := strings.CutPrefix(v, "refs/heads/")
			if v == "detached HEAD" {
				b = ""
			}
			return OpRebase, b
		}
	}
	if v, ok := read("BISECT_START"); ok {
		// BISECT_START holds the branch bisect started from, or a commit id
		// when it started detached.
		if gitx.IsFullOID(v) {
			v = ""
		}
		return OpBisect, strings.TrimPrefix(v, "refs/heads/")
	}
	for _, m := range []struct {
		file string
		op   Op
	}{{"MERGE_HEAD", OpMerge}, {"CHERRY_PICK_HEAD", OpCherryPick}, {"REVERT_HEAD", OpRevert}} {
		if _, ok := read(m.file); ok {
			return m.op, ""
		}
	}
	return OpNone, ""
}

// readMark reads the worktree lock reason. locked is false when the
// worktree is not locked at all.
func readMark(adminDir string) (mark string, locked bool, err error) {
	if adminDir == "" {
		return "", false, nil
	}
	b, err := os.ReadFile(filepath.Join(adminDir, "locked"))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, envelope.New(envelope.CodeInternal, "read worktree lock: %v", err)
	}
	return strings.TrimSpace(string(b)), true, nil
}

// writeMark replaces the lock reason of a locked worktree atomically (temp
// file, then rename), so the worktree is never unlocked in between. The
// caller holds the slot's lock.
func writeMark(adminDir, mark string) error {
	if adminDir == "" {
		return envelope.New(envelope.CodeInternal, "cannot mark the slot %s: its worktree admin dir under the git common dir was not found", mark)
	}
	f, err := os.CreateTemp(adminDir, "locked.git-slot-*")
	if err != nil {
		return envelope.New(envelope.CodeInternal, "write worktree lock: %v", err)
	}
	tmp := f.Name()
	_, werr := f.WriteString(mark + "\n")
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmp)
		return envelope.New(envelope.CodeInternal, "write worktree lock: %v", err)
	}
	if err := os.Rename(tmp, filepath.Join(adminDir, "locked")); err != nil {
		_ = os.Remove(tmp)
		return envelope.New(envelope.CodeInternal, "write worktree lock: %v", err)
	}
	return nil
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func quote(s string) string { return "\"" + s + "\"" }
