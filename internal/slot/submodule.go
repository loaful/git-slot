package slot

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/gitx"
	"github.com/loaful/git-slot/internal/sanitize"
)

// The submodule problem codes (invariant I1 and the Free rule). A
// submodule's dirty, stranded, upstream, and operation problems reuse the
// parent's codes with Member set to the submodule's path.
const (
	// ProblemSubmoduleMissing: an active submodule's directory is gone.
	ProblemSubmoduleMissing ProblemCode = "submodule_missing"
	// ProblemHalfCheckout: the submodule has a git dir and a HEAD with
	// files, but its index lists nothing: a clone stopped before its
	// checkout (Unmaterialized{interrupted}).
	ProblemHalfCheckout ProblemCode = "half_checkout"
	// ProblemSubmoduleDetached: the slot holds a branch, the submodule is
	// detached.
	ProblemSubmoduleDetached ProblemCode = "submodule_detached"
	// ProblemSubmoduleOtherBranch: the submodule is on another branch than
	// the slot's.
	ProblemSubmoduleOtherBranch ProblemCode = "submodule_other_branch"
	// ProblemGitlinkNotInBranch: the submodule is on the slot's branch, but
	// that branch does not contain the commit its parent records (I1).
	ProblemGitlinkNotInBranch ProblemCode = "gitlink_not_in_branch"
	// ProblemGitDirMissing: the submodule's .git file names a git dir
	// that no longer exists.
	ProblemGitDirMissing ProblemCode = "gitdir_missing"
	// ProblemNotAtGitlink: a free slot's submodule is not detached at the
	// commit the parent records for it.
	ProblemNotAtGitlink ProblemCode = "not_at_gitlink"
	// ProblemInterruptedClone: the submodule's clone stopped before it
	// fetched a commit (a cancelled assign): its HEAD names no commit and
	// no branch, its store has no ref, and its index is empty, so it holds
	// nothing of anyone's. It alone leaves a slot free, like orphan_dir: the next
	// assign that takes the slot finishes the clone (heal).
	ProblemInterruptedClone ProblemCode = "interrupted_clone"
	// ProblemUnbornHead: the submodule's HEAD names no commit, but it is
	// not an interrupted clone (HEAD names a branch, or the store keeps
	// refs or staged files), so it may be someone's work in progress (an
	// orphan branch, say) and git-slot does not touch it.
	ProblemUnbornHead ProblemCode = "unborn_head"
)

// frame is a repository that contains submodules: the slot's parent, or
// a submodule with its own.
type frame struct {
	// dir is its worktree root.
	dir string
	// gitDir is its git dir; its submodules' stores are gitDir/modules/<name>.
	gitDir string
	// seedDir is slot 0's git dir of the same repository, "" when slot 0
	// has none. Its config decides which submodules are active, and its
	// modules/<name> are the local seeds for clones.
	seedDir string
	// rel is its path from the slot root ("" for the parent).
	rel string
	// url is its origin URL, the base of relative submodule URLs.
	url string
	// read is where git reads its commits: the main worktree for the
	// parent, the worktree of a materialized submodule, else (planning a
	// dry run) its store or slot 0's; "" when none has them.
	read string
	// live: dir is a checkout whose HEAD is the frame's current commit.
	live bool
}

// sub is one active submodule of a slot, a member beside the parent.
type sub struct {
	name string
	// rel is its path from the slot root.
	rel string
	dir string
	// store is this slot's module store (its git dir when materialized by
	// git-slot); seed is slot 0's module store of the same submodule.
	store, seed string
	// modules is the directory store lies in: its container's modules/.
	modules string
	// url is its real origin URL, resolved from .gitmodules.
	url string
	// gitlink is the commit its container records for it at the commit
	// the walk read.
	gitlink string
	// branch and head are its HEAD as the walk read it: the branch it is on
	// ("" when detached) and its commit ("" when unborn).
	branch, head string
	git          gitx.Runner
	repo         *Repo
}

// declared is one submodule a commit's .gitmodules declares, with a
// gitlink at that commit.
type declared struct {
	name, path, url, gitlink string
	active                   bool
}

// rootFrame is the slot's parent repository as a frame.
func (r *Repo) rootFrame(ctx context.Context, s Slot) (frame, error) {
	cfg, err := r.git.ConfigList(ctx)
	if err != nil {
		return frame{}, err
	}
	url := lastValue(cfg, "remote.origin.url")
	if url == "" {
		url = r.Main
	}
	_, err = os.Stat(s.Path)
	return frame{dir: s.Path, gitDir: s.adminDir, seedDir: r.CommonDir, url: url, read: r.Main, live: err == nil}, nil
}

// declaredAt lists the submodules f's commit declares in .gitmodules and
// records as gitlinks, and which are active by git's own rule on slot 0's
// config. found is false when the commit has no .gitmodules.
func (r *Repo) declaredAt(ctx context.Context, f frame, commit string) ([]declared, error) {
	return r.declaredWith(ctx, r.gitAt(f.read), f, commit)
}

// releaseDeclared is declaredAt for the commit park releases at, read as a
// proof (original objects only, nothing fetched: a missing one fails). The
// release checkout sees git's ordinary view, so when local replace refs or
// grafts make that view record other gitlinks, park cannot release onto
// what it proved and refuses. Neither read fetches; an object either one
// lacks fails.
func (r *Repo) releaseDeclared(ctx context.Context, f frame, commit string) ([]declared, error) {
	g := r.gitAt(f.read)
	proved, err := r.declaredWith(ctx, g.Proof(), f, commit)
	if err != nil {
		return nil, err
	}
	seen, err := r.declaredWith(ctx, g.NoFetch(), f, commit)
	if err != nil {
		return nil, err
	}
	want, got := map[string]string{}, map[string]string{}
	for _, d := range proved {
		want[d.path] = d.gitlink
	}
	for _, d := range seen {
		got[d.path] = d.gitlink
	}
	for _, m := range []map[string]string{want, got} {
		for path := range m {
			if want[path] != got[path] {
				return nil, envelope.New(envelope.CodePreconditionFailed, "%s records %s for %s, but local replace refs or grafts make it show %s; park cannot release onto what it proved", short(commit), orNone(want[path]), path, orNone(got[path])).
					WithHint("remove the replacement (git replace -d) or the graft, then park again").
					WithDetails(map[string]any{"commit": commit, "path": path, "recorded": want[path], "shown": got[path]})
			}
		}
	}
	return proved, nil
}

func orNone(s string) string {
	if s == "" {
		return "nothing"
	}
	return short(s)
}

func (r *Repo) declaredWith(ctx context.Context, g gitx.Runner, f frame, commit string) ([]declared, error) {
	entries, found, err := g.Gitmodules(ctx, commit)
	if err != nil || !found {
		return nil, err
	}
	byName := map[string]*declared{}
	var order []string
	for _, kv := range entries {
		name, key, ok := submoduleKey(kv.Key)
		if !ok {
			continue
		}
		d := byName[name]
		if d == nil {
			d = &declared{name: name}
			byName[name] = d
			order = append(order, name)
		}
		switch key {
		case "path":
			d.path = strings.TrimSuffix(kv.Value, "/")
		case "url":
			d.url = kv.Value
		}
	}
	var paths []string
	for _, name := range order {
		if d := byName[name]; validRel(d.path) && d.url != "" {
			paths = append(paths, d.path)
		}
	}
	links, err := g.Gitlinks(ctx, commit, paths)
	if err != nil {
		return nil, err
	}
	cfg, err := r.activationConfig(ctx, f)
	if err != nil {
		return nil, err
	}
	var out []declared
	for _, name := range order {
		d := byName[name]
		link, ok := links[d.path]
		if !ok || !validRel(d.path) || d.url == "" {
			continue
		}
		if !validName(d.name) {
			return nil, envelope.New(envelope.CodePreconditionFailed, "submodule %s: its name %q in .gitmodules is not a plain relative path; git-slot keeps a submodule's store at modules/<name> and will not use it", joinRel(f.rel, d.path), d.name).
				WithHint("give the submodule a name without '..', '.', empty, or absolute components (git submodule refuses such names too)").
				WithDetails(map[string]any{"member": joinRel(f.rel, d.path), "name": d.name})
		}
		d.gitlink = link
		d.url = resolveURL(f.url, d.url)
		d.active = isActive(cfg, d.name, d.path)
		out = append(out, *d)
	}
	return out, nil
}

// activationConfig is slot 0's config for f: the shared repository config
// for the parent, the seed store's config for a nested submodule (none when
// slot 0 never cloned the container).
func (r *Repo) activationConfig(ctx context.Context, f frame) ([]gitx.KV, error) {
	if f.rel == "" {
		return r.git.ConfigList(ctx)
	}
	if !isGitDir(f.seedDir) {
		return nil, nil
	}
	return r.git.InGitDir(f.seedDir).ConfigList(ctx)
}

// subOf places a declared submodule of f in the slot. It is the only way a
// sub comes to exist, and it refuses one whose store is reached through a
// symlink (checkStore), so every read and write through a sub's store,
// whatever the caller, runs after the ownership check.
func (r *Repo) subOf(f frame, d declared) (*sub, error) {
	dir := filepath.Join(f.dir, filepath.FromSlash(d.path))
	s := &sub{
		name: d.name, rel: joinRel(f.rel, d.path), dir: dir, url: d.url, gitlink: d.gitlink,
		git: r.git.In(dir), repo: r,
	}
	if f.gitDir != "" {
		s.modules = filepath.Join(f.gitDir, "modules")
		s.store = filepath.Join(s.modules, filepath.FromSlash(d.name))
	}
	if f.seedDir != "" {
		s.seed = filepath.Join(f.seedDir, "modules", filepath.FromSlash(d.name))
	}
	if err := s.checkStore(); err != nil {
		return nil, err
	}
	return s, nil
}

// frameOf is a materialized submodule as the frame of its own submodules.
func (s *sub) frameOf() frame {
	gitDir, _ := gitDirOf(s.dir)
	seed := s.seed
	if !isGitDir(seed) {
		seed = ""
	}
	return frame{dir: s.dir, gitDir: gitDir, seedDir: seed, rel: s.rel, url: s.url, read: s.dir, live: true}
}

// predictedFrame is a submodule not yet materialized as the frame of its
// own submodules, for a dry run: read from its store, else slot 0's.
func (s *sub) predictedFrame() frame {
	f := frame{dir: s.dir, gitDir: s.store, rel: s.rel, url: s.url}
	if isGitDir(s.seed) {
		f.seedDir = s.seed
	}
	switch {
	case isGitDir(s.store):
		f.read = s.store
	case f.seedDir != "":
		f.read = f.seedDir
	}
	return f
}

// How materialize brings a submodule into the slot.
const (
	MatPresent     = "present"
	MatHeal        = "heal"
	MatReattach    = "reattach"
	MatCloneSeed   = "clone_seed"
	MatCloneOrigin = "clone_origin"
)

// materializeHow is what materialize will do for s, read without changing
// anything.
func (s *sub) materializeHow(ctx context.Context) (string, error) {
	switch {
	case s.materialized():
		heal, err := s.interrupted(ctx)
		if heal {
			return MatHeal, err
		}
		return MatPresent, err
	case isGitDir(s.store):
		return MatReattach, nil
	case isGitDir(s.seed):
		return MatCloneSeed, nil
	}
	return MatCloneOrigin, nil
}

// materialized: the submodule has a git dir in the slot.
func (s *sub) materialized() bool {
	gitDir, err := gitDirOf(s.dir)
	return err == nil && isGitDir(gitDir)
}

// restorable: this slot's module store or slot 0's copy exists, so
// materialize can bring the submodule in without origin.
func (s *sub) restorable() bool { return isGitDir(s.store) || isGitDir(s.seed) }

// dangling: the submodule's .git exists but names no git dir (its module
// store was deleted).
func (s *sub) dangling() bool {
	_, err := os.Lstat(filepath.Join(s.dir, ".git"))
	return err == nil && !s.materialized()
}

// walk lists the slot's active submodules that are materialized, parents
// before their own submodules, each at the gitlink its container's HEAD
// records. missing are active submodules whose directory, or git dir, is gone.
func (r *Repo) walk(ctx context.Context, s Slot) (subs []*sub, missing []*sub, err error) {
	subs, missing, _, err = r.walkSubs(ctx, s, false)
	return subs, missing, err
}

// walkSubs is walk; inactive adds the materialized submodules slot 0's
// config does not activate (and their own), for remove, which deletes every
// store whatever activates it. An inactive submodule is missing only when
// its .git names a git dir that is gone; an absent one was never cloned.
// uncloned are the walked submodules with no git dir at their path, which
// may be absent, empty, or hold files git does not track.
func (r *Repo) walkSubs(ctx context.Context, s Slot, inactive bool) (subs, missing, uncloned []*sub, err error) {
	root, err := r.rootFrame(ctx, s)
	if err != nil {
		return nil, nil, nil, err
	}
	// Read level by level, the containers of one level at the same time,
	// then list depth first.
	type node struct {
		sm     *sub
		active bool
		// f is sm as a container; zero when sm is not materialized.
		f     frame
		found []declared
		kids  []*node
	}
	top := &node{f: root}
	for level := []*node{top}; len(level) > 0; {
		if err := each(len(level), func(i int) error {
			n := level[i]
			branch, head, err := r.git.In(n.f.dir).HeadBranch(ctx)
			if n.sm != nil {
				n.sm.branch, n.sm.head = branch, head
			}
			if err != nil || head == "" {
				return err
			}
			n.found, err = r.declaredAt(ctx, n.f, head)
			return err
		}); err != nil {
			return nil, nil, nil, err
		}
		var next []*node
		for _, n := range level {
			for _, d := range n.found {
				if !d.active && !inactive {
					continue
				}
				sm, err := r.subOf(n.f, d)
				if err != nil {
					return nil, nil, nil, err
				}
				kid := &node{sm: sm, active: d.active}
				n.kids = append(n.kids, kid)
				if _, err := os.Stat(sm.dir); !errors.Is(err, os.ErrNotExist) && sm.materialized() {
					kid.f = sm.frameOf()
					next = append(next, kid)
				}
			}
		}
		level = next
	}
	var list func(n *node)
	list = func(n *node) {
		for _, k := range n.kids {
			_, statErr := os.Stat(k.sm.dir)
			absent := errors.Is(statErr, os.ErrNotExist)
			switch {
			case k.f.dir != "":
				subs = append(subs, k.sm)
				list(k)
			case (absent && k.active) || k.sm.dangling():
				missing = append(missing, k.sm)
			default:
				uncloned = append(uncloned, k.sm)
			}
		}
	}
	list(top)
	return subs, missing, uncloned, nil
}

// halfCheckout detects the interrupted-clone signature: a git dir whose
// index lists nothing while HEAD's tree has files.
func (s *sub) halfCheckout(ctx context.Context) (bool, error) {
	gitDir, err := gitDirOf(s.dir)
	if err != nil {
		return false, nil
	}
	if n, ok := indexEntries(gitDir); ok && n > 0 {
		return false, nil
	}
	// The header says empty or is unreadable (a split index keeps its
	// entries elsewhere): ask git.
	empty, err := s.git.IndexEmpty(ctx)
	if err != nil || !empty {
		return false, err
	}
	noTree, err := s.git.EmptyTree(ctx)
	return !noTree, err
}

// unborn reads whether the submodule's HEAD names no commit. stillborn
// says it is a clone that stopped before its fetch ended, and so holds
// nothing of anyone's: HEAD is still git clone's placeholder
// (clonePlaceholder; an orphan branch someone started names a real
// branch), the store has no ref at all, and the index is empty.
func (s *sub) unborn(ctx context.Context) (unborn, stillborn bool, err error) {
	if _, found, err := s.git.Commit(ctx, "HEAD"); err != nil || found {
		return false, false, err
	}
	gitDir, err := gitDirOf(s.dir)
	if err != nil {
		return true, false, nil
	}
	cfg, err := s.git.ConfigList(ctx)
	if err != nil || !clonePlaceholder(gitDir, cfg) {
		return true, false, err
	}
	if refs, err := s.git.Refs(ctx); err != nil || len(refs) > 0 {
		return true, false, err
	}
	empty, err := s.git.IndexEmpty(ctx)
	return true, empty, err
}

// clonePlaceholder: gitDir's HEAD is the placeholder git clone writes
// before its fetch ends, a symbolic ref to the invalid refs/heads/.invalid
// that no git command can check out or commit to. Only the files ref
// backend keeps HEAD in that file; under reftable the file is always that
// stub, so it proves nothing there.
func clonePlaceholder(gitDir string, cfg []gitx.KV) bool {
	if v := lastValue(cfg, "extensions.refstorage"); v != "" && v != "files" {
		return false
	}
	b, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	return err == nil && strings.TrimSpace(string(b)) == "ref: refs/heads/.invalid"
}

// interrupted: a clone stopped before its checkout (halfCheckout) or
// before its fetch ended (stillborn), which heal finishes (finishClone).
func (s *sub) interrupted(ctx context.Context) (bool, error) {
	if half, err := s.halfCheckout(ctx); err != nil || half {
		return half, err
	}
	_, stillborn, err := s.unborn(ctx)
	return stillborn, err
}

// unbornProblem reports a submodule whose HEAD names no commit. branch is
// the slot's branch, "" for a free slot.
func (s *sub) unbornProblem(stillborn bool, branch string) Problem {
	if !stillborn {
		return Problem{
			Code: ProblemUnbornHead, Member: s.rel,
			Message:    "submodule " + s.rel + " has no commit checked out (its HEAD is unborn) and is not a clone git-slot left unfinished (HEAD names a branch, or the store keeps refs or staged files); git-slot leaves it as it is",
			NextAction: sanitize.Command("git", "-C", s.dir, "status"),
		}
	}
	fix := sanitize.Command("git-slot", "assign", "<branch>", "--slot", strconv.Itoa(slotOf(s.repo.slotRootOf(s.dir))))
	if branch != "" {
		fix = sanitize.Command("git-slot", "assign", branch)
	}
	return Problem{
		Code: ProblemInterruptedClone, Member: s.rel,
		Message:    "submodule " + s.rel + "'s clone stopped before it fetched a commit (its HEAD names none); the next assign of this slot finishes it",
		NextAction: fix,
	}
}

// defaultBranch is the submodule's origin default branch: its own
// origin/HEAD, else slot 0's store's (a seeded clone has no remote refs).
func (s *sub) defaultBranch(ctx context.Context) (string, error) {
	for _, g := range []gitx.Runner{s.git, s.git.InGitDir(s.seed)} {
		if g.Dir == "" || (g.Dir == s.seed && !isGitDir(s.seed)) {
			continue
		}
		def, _, found, err := g.LocalRemoteHead(ctx)
		if err != nil || found {
			return def, err
		}
	}
	return "", nil
}

// upstreamProblem reports branch tracking origin's default branch.
func (s *sub) upstreamProblem(ctx context.Context, branch string) ([]Problem, error) {
	up, err := s.git.Upstream(ctx, branch)
	if err != nil || !strings.HasPrefix(up, "refs/remotes/origin/") {
		return nil, err
	}
	def, err := s.defaultBranch(ctx)
	if err != nil || def == "" || up != "refs/remotes/origin/"+def {
		return nil, err
	}
	return []Problem{{
		Code: ProblemUpstreamDefault, Member: s.rel,
		Message:    "submodule branch " + branch + " tracks origin/" + def + ", the default branch",
		NextAction: sanitize.Command("git", "-C", s.dir, "branch", "--unset-upstream", branch),
		release:    OutcomeDeliver,
	}}, nil
}

func (s *sub) halfProblem() Problem {
	return Problem{
		Code: ProblemHalfCheckout, Member: s.rel,
		Message:    "submodule " + s.rel + " was cloned but never checked out (its index is empty)",
		NextAction: sanitize.Command("git", "-C", s.dir, "reset", "--quiet") + " && " + sanitize.Command("git", "-C", s.dir, "checkout-index", "--all", "--quiet"),
	}
}

func (s *sub) attachedProblems(ctx context.Context, branch string) ([]Problem, error) {
	if half, err := s.halfCheckout(ctx); err != nil || half {
		return []Problem{s.halfProblem()}, err
	}
	if s.head == "" {
		_, stillborn, err := s.unborn(ctx)
		return []Problem{s.unbornProblem(stillborn, branch)}, err
	}
	on, head := s.branch, s.head
	if on == "" {
		gitDir, _ := gitDirOf(s.dir)
		_, on = operation(gitDir)
	}
	switch on {
	case branch:
		ps, err := s.upstreamProblem(ctx, branch)
		if err != nil {
			return nil, err
		}
		p, err := s.gitlinkProblem(ctx, branch)
		if err != nil {
			return nil, err
		}
		if p != nil {
			ps = append(ps, *p)
		}
		return ps, nil
	case "":
		p := s.strayProblem(ProblemSubmoduleDetached, "is detached", branch, head)
		if head != s.gitlink {
			// assign refuses to move it off a commit nothing may name.
			p.NextAction = s.rescueCommand()
		}
		return []Problem{p}, nil
	}
	return []Problem{s.strayProblem(ProblemSubmoduleOtherBranch, "is on "+on, branch, head)}, nil
}

// strayProblem reports a submodule that is not on the slot's branch: a
// plain git switch in the slot moves the parent alone. assign puts a clean
// one on that branch (creating it when it does not exist yet; the branch it
// was on keeps its commits). One still at the commit its container records
// does not keep the slot from being parked; at any other commit it may hold
// work the parent does not know of.
func (s *sub) strayProblem(code ProblemCode, where, branch, head string) Problem {
	p := Problem{
		Code: code, Member: s.rel,
		Message:    "submodule " + s.rel + " " + where + "; the slot holds " + branch,
		NextAction: sanitize.Command("git-slot", "assign", branch),
		release:    OutcomeDeliver,
	}
	if head != s.gitlink {
		p.Message += "; it is at " + short(head) + ", not " + short(s.gitlink) + " as the parent records"
		p.release = ""
	}
	return p
}

// rescueCommand detaches the submodule at the commit its container records
// after a branch names its current HEAD, so switching away strands nothing.
func (s *sub) rescueCommand() string {
	return sanitize.Command("git", "-C", s.dir, "branch", "rescue/"+filepath.Base(s.repo.slotRootOf(s.dir)), "HEAD") + " && " +
		sanitize.Command("git", "-C", s.dir, "switch", "--detach", s.gitlink)
}

// gitlinkProblem reports a submodule on branch whose branch does not
// contain G_HEAD(s), the commit its container's HEAD records; nil when it
// does.
func (s *sub) gitlinkProblem(ctx context.Context, branch string) (*Problem, error) {
	// Say, a submodule commit amended after the parent recorded it.
	p := &Problem{Code: ProblemGitlinkNotInBranch, Member: s.rel, release: OutcomeAbandon}
	head := s.head
	if head == s.gitlink {
		return nil, nil
	}
	_, found, err := s.git.Commit(ctx, s.gitlink)
	if err != nil {
		return nil, err
	}
	if !found {
		p.Message = "submodule " + s.rel + " does not have " + short(s.gitlink) + ", the commit its parent records, so its branch " + branch + " cannot contain it"
		p.NextAction = sanitize.Command("git-slot", "assign", branch)
		return p, nil
	}
	in, err := s.git.IsAncestor(ctx, s.gitlink, head)
	if err != nil || in {
		return nil, err
	}
	behind, err := s.git.IsAncestor(ctx, head, s.gitlink)
	if err != nil {
		return nil, err
	}
	p.Message = "submodule " + s.rel + "'s branch " + branch + " does not contain " + short(s.gitlink) + ", the commit its parent records"
	if behind {
		p.Message += " (it is behind it)"
		p.NextAction = sanitize.Command("git", "-C", s.dir, "merge", "--ff-only", s.gitlink)
	} else {
		p.NextAction = sanitize.Command("git", "-C", s.dir, "merge", s.gitlink)
	}
	return p, nil
}

func (s *sub) freeProblems(ctx context.Context, _ string) ([]Problem, error) {
	if half, err := s.halfCheckout(ctx); err != nil || half {
		return []Problem{s.halfProblem()}, err
	}
	gitDir, _ := gitDirOf(s.dir)
	changes, orphans, err := memberChanges(ctx, s.git, gitDir)
	if err != nil {
		return nil, err
	}
	out := orphanProblems(s.rel, s.dir, orphans)
	if op, _ := operation(gitDir); op != OpNone {
		out = append(out, Problem{
			Code: ProblemOperationInProgress, Member: s.rel,
			Message:    "a " + string(op) + " is in progress in submodule " + s.rel,
			NextAction: sanitize.Command("git", "-C", s.dir, "status"),
		})
	}
	if s.head == "" {
		_, stillborn, err := s.unborn(ctx)
		if err != nil {
			return nil, err
		}
		// No commit is checked out, so none can be stranded.
		out = append(out, s.unbornProblem(stillborn, ""))
		if len(changes) > 0 {
			out = append(out, s.dirtyProblem())
		}
		return out, nil
	}
	on, head := s.branch, s.head
	if on != "" || head != s.gitlink {
		where := "detached at " + short(head)
		if on != "" {
			where = "on branch " + on
		}
		out = append(out, Problem{
			Code: ProblemNotAtGitlink, Member: s.rel,
			Message:    "submodule " + s.rel + " is " + where + ", not detached at " + short(s.gitlink) + " as the parent records",
			NextAction: s.rescueCommand(),
		})
	}
	if len(changes) > 0 {
		out = append(out, s.dirtyProblem())
	}
	reached, err := s.repo.reached(ctx, s.git, s.seed, head)
	if err != nil {
		return nil, err
	}
	if !reached {
		out = append(out, Problem{
			Code: ProblemStrandedCommits, Member: s.rel,
			Message: "submodule " + s.rel + " is at " + short(head) + ", which no branch, tag, or remote ref reaches (here or in slot 0); deleting the slot would lose it",
			// Publishing it is the fix; a local branch keeps it too.
			NextAction: sanitize.Command("git", "-C", s.dir, "branch", "rescue/"+filepath.Base(s.repo.slotRootOf(s.dir)), "HEAD"),
		})
	}
	return out, nil
}

func (s *sub) dirtyProblem() Problem {
	return Problem{
		Code: ProblemDirty, Member: s.rel,
		Message:    "submodule " + s.rel + " has uncommitted or untracked changes",
		NextAction: sanitize.Command("git", "-C", s.dir, "status"),
	}
}

// slotRootOf is the slot directory that contains dir.
func (r *Repo) slotRootOf(dir string) string {
	rel, err := filepath.Rel(r.PoolDir, dir)
	if err != nil {
		return dir
	}
	first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	return filepath.Join(r.PoolDir, first)
}

// missingProblem reports an active submodule whose directory is gone. In
// an attached slot assign brings it back; a free slot needs the empty
// directory back, then it reads as not yet cloned and the next assign
// materializes it.
func (s *sub) missingProblem(branch string) Problem {
	if s.dangling() {
		gitfile := filepath.Join(s.dir, ".git")
		return Problem{
			Code: ProblemGitDirMissing, Member: s.rel,
			Message:    "submodule " + s.rel + "'s .git names a git dir that is gone; restore that module store, or move the directory away and assign again",
			NextAction: sanitize.Command("cat", gitfile),
		}
	}
	fix := sanitize.Command("mkdir", "-p", s.dir)
	if branch != "" {
		fix = sanitize.Command("git-slot", "assign", branch)
	}
	return Problem{
		Code: ProblemSubmoduleMissing, Member: s.rel,
		Message:    "active submodule " + s.rel + " has no directory",
		NextAction: fix,
	}
}

// submoduleKey splits "submodule.<name>.<key>"; the name may hold dots.
func submoduleKey(k string) (name, key string, ok bool) {
	rest, ok := strings.CutPrefix(k, "submodule.")
	if !ok {
		return "", "", false
	}
	i := strings.LastIndex(rest, ".")
	if i <= 0 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

func lastValue(cfg []gitx.KV, key string) string {
	v := ""
	for _, kv := range cfg {
		if kv.Key == key {
			v = kv.Value
		}
	}
	return v
}

// isActive is git's is_submodule_active: submodule.<name>.active when set,
// else whether the submodule.active pathspecs match its path, else whether
// submodule.<name>.url is set.
func isActive(cfg []gitx.KV, name, path string) bool {
	var explicit *gitx.KV
	var specs []string
	hasURL := false
	for i, kv := range cfg {
		switch kv.Key {
		case "submodule." + name + ".active":
			explicit = &cfg[i]
		case "submodule.active":
			specs = append(specs, kv.Value)
		case "submodule." + name + ".url":
			hasURL = true
		}
	}
	switch {
	case explicit != nil:
		return explicit.Implicit || gitBool(explicit.Value)
	case len(specs) > 0:
		return matchPathspecs(specs, path)
	}
	return hasURL
}

func gitBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "yes", "on", "1":
		return true
	}
	return false
}

// matchPathspecs is git's match_pathspec for submodule.active: the path
// matches when an including spec matches it (every path, when all specs
// exclude) and no excluding spec does. It knows the magic git-slot can
// meet in a config value: exclude (:! :^), top (:/), literal, glob, icase.
// A spec with other magic matches nothing.
func matchPathspecs(specs []string, path string) bool {
	included, anyInclude := false, false
	for _, raw := range specs {
		m, ok := parseSpec(raw)
		if !ok {
			continue
		}
		hit := m.match(path)
		if m.exclude {
			if hit {
				return false
			}
			continue
		}
		anyInclude = true
		included = included || hit
	}
	return included || !anyInclude
}

type pathspec struct {
	pattern                string
	exclude, literal, glob bool
	icase                  bool
}

func parseSpec(raw string) (pathspec, bool) {
	var p pathspec
	switch {
	case strings.HasPrefix(raw, ":("):
		end := strings.Index(raw, ")")
		if end < 0 {
			return p, false
		}
		for _, m := range strings.Split(raw[2:end], ",") {
			switch strings.TrimSpace(m) {
			case "exclude":
				p.exclude = true
			case "top", "":
			case "literal":
				p.literal = true
			case "glob":
				p.glob = true
			case "icase":
				p.icase = true
			default:
				return p, false
			}
		}
		raw = raw[end+1:]
	case strings.HasPrefix(raw, ":"):
		i := 1
		for i < len(raw) && strings.ContainsRune("!^/", rune(raw[i])) {
			if raw[i] != '/' {
				p.exclude = true
			}
			i++
		}
		raw = strings.TrimPrefix(raw[i:], ":")
	}
	p.pattern = strings.TrimSuffix(raw, "/")
	return p, true
}

func (p pathspec) match(path string) bool {
	pat := p.pattern
	if p.icase {
		pat, path = strings.ToLower(pat), strings.ToLower(path)
	}
	if pat == "" || pat == "." {
		return true
	}
	if p.literal || !strings.ContainsAny(pat, "*?[\\") {
		return path == pat || strings.HasPrefix(path, pat+"/")
	}
	re, err := regexp.Compile("^" + globRegexp(pat, p.glob) + "(/.*)?$")
	return err == nil && re.MatchString(path)
}

// globRegexp translates a wildcard pathspec: * and ? cross "/" unless glob
// magic is on (then only ** does), [...] is a class, \ escapes.
func globRegexp(pat string, glob bool) string {
	var b strings.Builder
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		switch {
		case c == '\\' && i+1 < len(pat):
			i++
			b.WriteString(regexp.QuoteMeta(string(pat[i])))
		case c == '*' && glob && strings.HasPrefix(pat[i:], "**"):
			b.WriteString(".*")
			i++
		case c == '*' && glob:
			b.WriteString("[^/]*")
		case c == '*':
			b.WriteString(".*")
		case c == '?' && glob:
			b.WriteString("[^/]")
		case c == '?':
			b.WriteString(".")
		case c == '[':
			end := strings.IndexByte(pat[i+1:], ']')
			if end < 0 {
				b.WriteString(`\[`)
				continue
			}
			class := pat[i+1 : i+1+end]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
			i += end + 1
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return b.String()
}

// resolveURL is git's resolution of a relative submodule URL ("./x",
// "../x") against the containing repository's origin URL; any other URL is
// returned as it is.
func resolveURL(base, rel string) string {
	if !strings.HasPrefix(rel, "./") && !strings.HasPrefix(rel, "../") {
		return rel
	}
	remote := strings.TrimSuffix(base, "/")
	colon := false
	for {
		if r, ok := strings.CutPrefix(rel, "../"); ok {
			rel = r
			if i := strings.LastIndex(remote, "/"); i >= 0 {
				remote = remote[:i]
			} else if i := strings.LastIndex(remote, ":"); i >= 0 {
				remote, colon = remote[:i], true
			} else {
				remote = "."
			}
			continue
		}
		if r, ok := strings.CutPrefix(rel, "./"); ok {
			rel = r
			continue
		}
		break
	}
	sep := "/"
	if colon {
		sep = ":"
	}
	return strings.TrimPrefix(strings.TrimSuffix(remote+sep+rel, "/"), "./")
}

// gitDirOf is the git dir of the worktree at dir: the target of its .git
// file, or its .git directory.
func gitDirOf(dir string) (string, error) {
	p := filepath.Join(dir, ".git")
	fi, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		return p, nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
	if !ok {
		return "", envelope.New(envelope.CodeInternal, "%s is not a gitfile", p)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	return filepath.Clean(target), nil
}

// gitAt runs git in path, a worktree or a git dir: a git dir (a module
// store) runs with its worktree pinned to itself (gitx.Runner.InGitDir).
func (r *Repo) gitAt(path string) gitx.Runner {
	if _, err := os.Lstat(filepath.Join(path, ".git")); err != nil && isGitDir(path) {
		return r.git.InGitDir(path)
	}
	return r.git.In(path)
}

func isGitDir(dir string) bool {
	if dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, "HEAD"))
	return err == nil
}

// indexEntries reads the entry count from an index header ("DIRC", version,
// count). ok is false when there is no readable index.
func indexEntries(gitDir string) (n uint32, ok bool) {
	f, err := os.Open(filepath.Join(gitDir, "index"))
	if err != nil {
		return 0, false
	}
	defer f.Close()
	var h [12]byte
	if _, err := io.ReadFull(f, h[:]); err != nil || string(h[:4]) != "DIRC" {
		return 0, false
	}
	return binary.BigEndian.Uint32(h[8:]), true
}

func validRel(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "-") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.EqualFold(seg, ".git") {
			return false
		}
	}
	return sanitize.Strip(p) == p
}

// validName: a submodule name git-slot can use as a store path under
// modules/: relative, with no empty, ".", "..", or ".git" component, no
// backslash, and no control or invisible characters.
func validName(name string) bool {
	return validRel(name) && !strings.Contains(name, `\`)
}

// storeInside refuses a store path that is not strictly inside modules, or
// that reaches it through a symlink from the git dir down, so creating or
// deleting it cannot touch anything outside modules. Components that do
// not exist yet are fine: they are created as plain directories.
func storeInside(modules, store string) error {
	rel, err := filepath.Rel(modules, store)
	if err != nil || !filepath.IsLocal(rel) {
		return envelope.New(envelope.CodePreconditionFailed, "submodule store %s is not inside %s; git-slot will not write it", store, modules).
			WithDetails(map[string]any{"store": store, "modules": modules})
	}
	cur := filepath.Dir(modules)
	for _, seg := range strings.Split(filepath.Join("modules", rel), string(filepath.Separator)) {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return envelope.New(envelope.CodePreconditionFailed, "cannot check %s: %v", cur, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return envelope.New(envelope.CodePreconditionFailed, "%s is a symlink; git-slot will not write a submodule store through it", cur).
				WithDetails(map[string]any{"path": cur, "store": store})
		}
	}
	return nil
}

// checkStore refuses sm when the git dir it uses, or the store it would be
// reattached to, is this slot's store under modules/ reached through a
// symlink: a write there would land outside the slot. A git dir outside
// modules/ (a checkout's own .git) is not git-slot's store and is left to
// the other checks.
func (sm *sub) checkStore() error {
	if sm.modules == "" {
		return nil
	}
	gitDir := sm.store
	if _, err := os.Lstat(filepath.Join(sm.dir, ".git")); err == nil {
		if gd, err := gitDirOf(sm.dir); err == nil {
			gitDir = gd
		}
	}
	if !within(sm.modules, gitDir) {
		return nil
	}
	return storeInside(sm.modules, gitDir)
}

func joinRel(base, p string) string {
	if base == "" {
		return p
	}
	return base + "/" + p
}

// submodulePaths splits the slot's active submodules, nested ones under an
// initialized container included, into those materialized in the slot and
// those that are not (no clone, or a directory or git dir that is gone),
// as slot-relative paths in walk order: the values hooks get as
// GIT_SLOT_SUBMODULES_INITIALIZED and GIT_SLOT_SUBMODULES_UNINITIALIZED.
func (r *Repo) submodulePaths(ctx context.Context, s Slot) (initialized, uninitialized []string, err error) {
	initialized, uninitialized = []string{}, []string{}
	root, err := r.rootFrame(ctx, s)
	if err != nil {
		return nil, nil, err
	}
	var visit func(f frame) error
	visit = func(f frame) error {
		_, head, err := r.git.In(f.dir).HeadBranch(ctx)
		if err != nil || head == "" {
			return err
		}
		decl, err := r.declaredAt(ctx, f, head)
		if err != nil {
			return err
		}
		for _, d := range decl {
			if !d.active {
				continue
			}
			sm, err := r.subOf(f, d)
			if err != nil {
				return err
			}
			if _, err := os.Stat(sm.dir); errors.Is(err, os.ErrNotExist) || sm.dangling() || !sm.materialized() {
				uninitialized = append(uninitialized, sm.rel)
				continue
			}
			initialized = append(initialized, sm.rel)
			if err := visit(sm.frameOf()); err != nil {
				return err
			}
		}
		return nil
	}
	return initialized, uninitialized, visit(root)
}

// CreateData is the create event's data for slot n as it is now, for
// `hook run pre-create|post-create`: what post-create hooks get when
// assign creates a slot. It reads only.
func (r *Repo) CreateData(ctx context.Context, n int) (CreateResult, error) {
	if n == 0 {
		return CreateResult{}, mainWorktree(r.Main)
	}
	p, err := r.scan(ctx)
	if err != nil {
		return CreateResult{}, err
	}
	s, ok := p.find(n)
	if !ok || s.wt == nil {
		return CreateResult{}, slotNotFound(n)
	}
	branch, head, err := r.git.In(s.Path).HeadBranch(ctx)
	if err != nil {
		return CreateResult{}, err
	}
	return r.created(ctx, s, branch, head)
}

// SubmodulePaths is submodulePaths for slot n as it is now; a slot that
// does not exist has none.
func (r *Repo) SubmodulePaths(ctx context.Context, n int) (initialized, uninitialized []string, err error) {
	p, err := r.scan(ctx)
	if err != nil {
		return nil, nil, err
	}
	s, ok := p.find(n)
	if !ok || s.wt == nil {
		return []string{}, []string{}, nil
	}
	return r.submodulePaths(ctx, s)
}
