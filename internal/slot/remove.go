package slot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/gitx"
	"github.com/loaful/git-slot/internal/sanitize"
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
	held, err := r.lockPool(dryRun).Slot(ctx, n, wait)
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
	if err := r.checkSlotRoot(s); err != nil {
		return RemoveResult{}, err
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
	// From here on the slot has changed: its submodules are gone.
	if err := r.git.UnlockWorktree(ctx, s.Path); err != nil {
		return RemoveResult{}, changed(err)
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
		return RemoveResult{}, changed(err)
	}
	return res, nil
}

// checkSlotRoot refuses to delete anything in slot s unless its directory
// is the worktree git registered: a real directory (not a symlink) whose
// canonical path is the pool dir's slot-NN, and whose .git names the
// slot's own admin dir. Otherwise a deletion could reach another slot or a
// directory outside the pool.
func (r *Repo) checkSlotRoot(s Slot) error {
	fail := func(why string) error {
		return envelope.New(envelope.CodePreconditionFailed, "%s is not the worktree git registered for %s: %s; git-slot will not delete anything through it", s.Path, ID(s.N), why).
			WithHint("put the slot's own directory back at that path, then remove it").
			WithNextAction(sanitize.Command("ls", "-ld", s.Path)).
			WithDetails(map[string]any{"slot": s.N, "path": s.Path, "admin_dir": s.adminDir})
	}
	fi, err := os.Lstat(s.Path)
	switch {
	case err != nil:
		return fail(err.Error())
	case fi.Mode()&os.ModeSymlink != 0:
		return fail("it is a symlink")
	case !fi.IsDir():
		return fail("it is not a directory")
	case s.adminDir == "":
		return fail("its admin dir under the git common dir is unknown")
	}
	pool, err := filepath.EvalSymlinks(r.PoolDir)
	if err != nil {
		return fail(err.Error())
	}
	real, err := filepath.EvalSymlinks(s.Path)
	if err != nil {
		return fail(err.Error())
	}
	if want := filepath.Join(pool, filepath.Base(s.Path)); real != want {
		return fail("it resolves to " + real + ", not " + want)
	}
	gitDir, err := gitDirOf(s.Path)
	if err != nil {
		return fail("its .git cannot be read: " + err.Error())
	}
	if evalPath(gitDir) != evalPath(s.adminDir) {
		return fail("its .git names " + gitDir + ", not " + s.adminDir)
	}
	return nil
}

// submoduleTeardown checks that a Free slot's submodules can go and
// returns the step that removes them, so the non-force `git worktree
// remove` accepts the slot (git refuses a worktree whose admin dir has
// modules/, or whose submodules are populated). The step deletes the
// slot's whole modules/ directory, so the proof covers everything in it,
// read from disk rather than from what slot 0's config activates (I2):
//
//   - every checkout of a store (each initialized submodule, active or not,
//     and each orphan dir): no operation in progress, no change in its
//     worktree or index, and no path through a symlink;
//   - every store under modules/: no operation in progress, an index equal
//     to its HEAD, no local branch, and its HEAD and every other ref (tags,
//     notes, stash, any namespace) at commits that outlive it, on a
//     remote-tracking ref or in slot 0's store of the same submodule.
//
// The step deletes the orphan dirs outside every submodule directory (the
// parent sees them as untracked), empties each top-level submodule
// directory (an empty gitlink directory reads as not cloned, so the
// worktree stays clean), and deletes the slot's module stores. orphans
// lists the orphan dirs. Every error the step returns after its first
// deletion says it changed the slot.
func (r *Repo) submoduleTeardown(ctx context.Context, s Slot, orphanProblems []Problem) (teardown func() error, orphans []string, err error) {
	subs, missing, uncloned, err := r.walkSubs(ctx, s, true)
	if err != nil {
		return nil, nil, err
	}
	for _, sm := range missing {
		return nil, nil, envelope.New(envelope.CodePreconditionFailed, "submodule %s of %s names a git dir that is gone; its files cannot be proven safe to delete", sm.rel, ID(s.N)).
			WithHint("restore that module store, or move the directory out of the slot").
			WithNextAction(sanitize.Command("cat", filepath.Join(sm.dir, ".git"))).
			WithDetails(map[string]any{"member": sm.rel})
	}
	for _, sm := range uncloned {
		if err := provenUncloned(s, sm); err != nil {
			return nil, nil, err
		}
	}
	var tops []string
	orphanRels := []string{}
	for _, o := range orphanProblems {
		orphanRels = append(orphanRels, o.Member)
	}
	for _, sm := range subs {
		if err := insideWithoutSymlinks(s.Path, sm.dir); err != nil {
			return nil, nil, err
		}
		nested, err := provenCheckout(ctx, sm)
		if err != nil {
			return nil, nil, err
		}
		for _, o := range nested {
			if rel := joinRel(sm.rel, o); !slices.Contains(orphanRels, rel) {
				orphanRels = append(orphanRels, rel)
			}
		}
		if !insideAny(sm.dir, tops) {
			tops = append(tops, sm.dir)
		}
	}
	// owners maps a store to the member whose checkout uses it, so a
	// store's refusal names the member.
	owners := map[string]string{}
	for _, sm := range subs {
		if gitDir, err := gitDirOf(sm.dir); err == nil {
			owners[evalPath(gitDir)] = sm.rel
		}
	}
	var gone []string
	orphans = []string{}
	for _, rel := range orphanRels {
		dir := filepath.Join(s.Path, filepath.FromSlash(rel))
		if err := insideWithoutSymlinks(s.Path, dir); err != nil {
			return nil, nil, err
		}
		if err := r.provenOrphan(ctx, s, rel, dir); err != nil {
			return nil, nil, err
		}
		if gitDir, err := gitDirOf(dir); err == nil {
			owners[evalPath(gitDir)] = rel
		}
		orphans = append(orphans, rel)
		if !insideAny(dir, tops) {
			gone = append(gone, dir)
		}
	}
	modules := filepath.Join(s.adminDir, "modules")
	stores, err := moduleStores(modules)
	if err != nil {
		return nil, nil, err
	}
	for _, store := range stores {
		if err := r.provenStore(ctx, s, store, owners[evalPath(store)]); err != nil {
			return nil, nil, err
		}
	}
	// A checkout whose git dir is not one of those stores but lies inside
	// the slot (its own .git directory: a hand clone) goes when its
	// directory is emptied, so it is proven the same way.
	for gitDir, member := range owners {
		if within(evalPath(modules), gitDir) || !within(evalPath(s.Path), gitDir) {
			continue
		}
		if err := r.provenStore(ctx, s, gitDir, member); err != nil {
			return nil, nil, err
		}
	}
	if len(stores) > 0 {
		if err := insideWithoutSymlinks(s.adminDir, modules); err != nil {
			return nil, nil, err
		}
	}
	return func() error {
		mutated := false
		fail := func(format string, args ...any) error {
			e := envelope.New(envelope.CodeInternal, format, args...)
			if mutated {
				e.MarkChanged()
			}
			return e
		}
		for _, dir := range gone {
			mutated = true
			if err := os.RemoveAll(dir); err != nil {
				return fail("delete orphan dir %s: %v", dir, err)
			}
		}
		for _, dir := range tops {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return fail("read %s: %v", dir, err)
			}
			for _, e := range entries {
				mutated = true
				if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
					return fail("empty submodule %s: %v", dir, err)
				}
			}
		}
		mutated = true
		if err := os.RemoveAll(modules); err != nil {
			return fail("delete the slot's module stores %s: %v", modules, err)
		}
		return nil
	}, orphans, nil
}

// provenUncloned refuses a submodule the slot never cloned whose path is
// anything but absent or an empty directory: git tracks nothing inside an
// uncloned gitlink directory, so the slot reads clean while worktree
// remove would delete those files (I2). A symlink there is refused too.
func provenUncloned(s Slot, sm *sub) error {
	if _, err := os.Lstat(sm.dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := insideWithoutSymlinks(s.Path, sm.dir); err != nil {
		return err
	}
	entries, err := os.ReadDir(sm.dir)
	if err == nil && len(entries) == 0 {
		return nil
	}
	details := map[string]any{"member": sm.rel, "path": sm.dir}
	if err != nil {
		details["read_error"] = err.Error()
	}
	return envelope.New(envelope.CodePreconditionFailed, "submodule %s of %s was never cloned, but its directory holds files git does not track; removing the slot would delete them", sm.rel, ID(s.N)).
		WithHint("move those files out of the slot, or empty the directory, then remove the slot").
		WithNextAction(sanitize.Command("ls", "-la", sm.dir)).
		WithDetails(details)
}

// provenCheckout refuses a submodule checkout with an operation in
// progress or changes (worktree or index); nested are its orphan dirs
// (member-relative), which the caller proves on their own.
func provenCheckout(ctx context.Context, sm *sub) (nested []string, err error) {
	gitDir, _ := gitDirOf(sm.dir)
	status := sanitize.Command("git", "-C", sm.dir, "status")
	if op, _ := operation(gitDir); op != OpNone {
		return nil, envelope.New(envelope.CodeDirty, "submodule %s has a %s in progress; removing the slot would lose it", sm.rel, op).
			WithNextAction(status).
			WithDetails(map[string]any{"member": sm.rel, "op": op})
	}
	changes, nested, err := memberChanges(ctx, sm.git, gitDir)
	if err != nil {
		return nil, err
	}
	if len(changes) > 0 {
		return nil, envelope.New(envelope.CodeDirty, "submodule %s has uncommitted, staged, or untracked changes; removing the slot would lose them", sm.rel).
			WithNextAction(status).
			WithDetails(map[string]any{"member": sm.rel, "paths": changes})
	}
	return nested, nil
}

// provenStore refuses a module store of slot s that holds anything that
// exists only there: an operation in progress, staged changes, a local
// branch, or a HEAD or ref at a commit neither a remote-tracking ref nor
// slot 0's store of the same submodule reaches. member is the slot path of
// the checkout that uses it, "" when none does.
func (r *Repo) provenStore(ctx context.Context, s Slot, store, member string) error {
	g := r.git.InGitDir(store)
	log := sanitize.Command("git", "--git-dir="+store, "for-each-ref")
	refuse := func(code envelope.Code, why string, details map[string]any) error {
		details["store"] = store
		if member != "" {
			details["member"] = member
		}
		return envelope.New(code, "%s's submodule store %s %s; removing the slot would lose it", ID(s.N), store, why).
			WithHint("push that work, or move it to slot 0, then remove the slot").
			WithNextAction(log).
			WithDetails(details)
	}
	if op, _ := operation(store); op != OpNone {
		return refuse(envelope.CodeDirty, "has a "+string(op)+" in progress", map[string]any{"op": op})
	}
	branches, err := g.LocalBranches(ctx)
	if err != nil {
		return err
	}
	if len(branches) > 0 {
		names := make([]string, 0, len(branches))
		for _, ref := range branches {
			names = append(names, ref.Name)
		}
		return envelope.New(envelope.CodePreconditionFailed, "%s keeps local branches in a submodule store (%s): %s; removing the slot would lose them", ID(s.N), store, strings.Join(names, ", ")).
			WithHint("push or delete those branches, then remove the slot").
			WithNextAction(sanitize.Command("git", "--git-dir="+store, "branch", "--list", "-vv")).
			WithDetails(map[string]any{"store": store, "branches": names, "member": member})
	}
	_, head, err := g.HeadBranch(ctx)
	if err != nil {
		return err
	}
	tips := []gitx.StoredRef{}
	if head != "" {
		tips = append(tips, gitx.StoredRef{Name: "HEAD", Commit: head})
		same, err := g.IndexMatchesHead(ctx)
		if err != nil {
			return err
		}
		if !same {
			return refuse(envelope.CodeDirty, "has staged changes (its index differs from HEAD)", map[string]any{})
		}
	} else {
		// An unborn HEAD: anything the index lists is staged and in no
		// commit.
		empty, err := g.IndexEmpty(ctx)
		if err != nil {
			return err
		}
		if !empty {
			return refuse(envelope.CodeDirty, "has staged changes (its HEAD names no commit and its index lists files)", map[string]any{})
		}
	}
	refs, err := g.Refs(ctx)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		// Remote-tracking refs and git-slot's copies of origin's tags are
		// what outlives the store, not work in it.
		if !strings.HasPrefix(ref.Name, "refs/remotes/") && !strings.HasPrefix(ref.Name, gitx.OriginTagsNS) {
			tips = append(tips, ref)
		}
	}
	seed := r.seedOf(s, store)
	for _, tip := range tips {
		upstream, err := r.upstreamTag(ctx, g, seed, tip)
		if err != nil {
			return err
		}
		if upstream {
			continue
		}
		if tip.Commit == "" {
			return refuse(envelope.CodePreconditionFailed, "has "+tip.Name+", which names no commit and which neither origin nor slot 0 has", map[string]any{"ref": tip.Name})
		}
		kept, err := r.published(ctx, g, seed, tip.Commit)
		if err != nil {
			return err
		}
		if !kept {
			return refuse(envelope.CodePreconditionFailed, "has "+tip.Name+" at "+short(tip.Commit)+", which no remote-tracking ref and no ref of slot 0 reaches",
				map[string]any{"ref": tip.Name, "commit": tip.Commit})
		}
	}
	return nil
}

// upstreamTag: ref is a tag whose exact object (a tag of a blob or tree
// included) origin has under the same name, as the store's last fetch of
// origin recorded it (refs/git-slot/origin-tags/<name>), or slot 0's store
// has as refs/tags/<name>: deleting this copy loses nothing.
func (r *Repo) upstreamTag(ctx context.Context, g gitx.Runner, seed string, ref gitx.StoredRef) (bool, error) {
	name, ok := strings.CutPrefix(ref.Name, "refs/tags/")
	if !ok || ref.Object == "" {
		return false, nil
	}
	copies := []struct {
		g   gitx.Runner
		ref string
	}{{g, gitx.OriginTagsNS + name}}
	if isGitDir(seed) {
		copies = append(copies, struct {
			g   gitx.Runner
			ref string
		}{r.git.InGitDir(seed), ref.Name})
	}
	for _, c := range copies {
		oid, found, err := c.g.ObjectID(ctx, c.ref)
		if err != nil || (found && oid == ref.Object) {
			return err == nil, err
		}
	}
	return false, nil
}

// published: commit outlives the store g reads: a remote-tracking ref of
// that store reaches it (its origin has it), or slot 0's store seed has it
// under a branch, tag, or remote-tracking ref.
func (r *Repo) published(ctx context.Context, g gitx.Runner, seed, commit string) (bool, error) {
	local, err := g.Unpublished(ctx, commit)
	if err != nil || !local {
		return !local, err
	}
	if !isGitDir(seed) {
		return false, nil
	}
	sg := r.git.InGitDir(seed)
	if _, found, err := sg.Commit(ctx, commit); err != nil || !found {
		return false, err
	}
	stranded, err := sg.Stranded(ctx, commit)
	return !stranded, err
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
	if err != nil || head == "" {
		// An unborn HEAD strands no commit; its store's refs and index
		// are proven with the slot's other stores.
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

// within: path is root or lies inside it (both already canonical).
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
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
