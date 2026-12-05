package slot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/gitx"
)

// How many submodules materialize at once: clones from a local store are
// disk-bound, clones from origin network-bound.
const (
	localJobs   = 8
	networkJobs = 3
)

// Uninit is an active submodule assign could not clone.
type Uninit struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
	// Skipped: neither this slot's store nor slot 0's copy exists and
	// origin refused or did not answer, so nothing local could be lost and
	// assign leaves it out rather than failing (see SubmoduleResult.Skipped).
	Skipped bool `json:"skipped"`
}

// matReport is what one materialize pass found and did.
type matReport struct {
	mu sync.Mutex
	// declared: the parent's HEAD declares submodules in .gitmodules.
	declared bool
	active   int
	uninit   []Uninit
	// how maps each active submodule's path to what materialize did:
	// present, heal, reattach, clone_seed, or clone_origin (attempted).
	how     map[string]string
	changed bool
	err     error
}

func (m *matReport) add(f func(*matReport)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f(m)
}

// materialize brings every active submodule of the slot's HEAD, nested
// ones too, into the slot at the gitlink its container records: from this
// slot's module store (reattached), else a hardlink clone of slot 0's
// store, else a clone of origin. A clone that stopped before its checkout
// is checked out (heal). A submodule nobody can clone is reported, not an
// error; the rest still materialize.
func (r *Repo) materialize(ctx context.Context, s Slot) (*matReport, error) {
	root, err := r.rootFrame(ctx, s)
	if err != nil {
		return nil, err
	}
	rep := &matReport{how: map[string]string{}}
	local, network := make(chan struct{}, localJobs), make(chan struct{}, networkJobs)
	var wg sync.WaitGroup
	var visit func(f frame)
	visit = func(f frame) {
		_, head, err := r.git.In(f.dir).HeadBranch(ctx)
		var decl []declared
		if err == nil && head != "" {
			decl, err = r.declaredAt(ctx, f, head)
		}
		if err != nil {
			rep.add(func(m *matReport) { m.err = firstErr(m.err, err) })
			return
		}
		for _, d := range decl {
			if f.rel == "" {
				rep.add(func(m *matReport) { m.declared = true })
			}
			if !d.active {
				continue
			}
			sm, err := r.subOf(f, d)
			if err != nil {
				rep.add(func(m *matReport) { m.err = firstErr(m.err, err) })
				continue
			}
			rep.add(func(m *matReport) { m.active++ })
			wg.Add(1)
			go func() {
				defer wg.Done()
				how, ok, changed, reason, skipped, err := r.materializeOne(ctx, sm, local, network)
				rep.add(func(m *matReport) {
					m.how[sm.rel] = how
					m.changed = m.changed || changed
					m.err = firstErr(m.err, err)
					if reason != "" {
						m.uninit = append(m.uninit, Uninit{Path: sm.rel, Name: sm.name, Reason: reason, Skipped: skipped})
					}
				})
				if ok {
					visit(sm.frameOf())
				}
			}()
		}
	}
	visit(root)
	wg.Wait()
	sort.Slice(rep.uninit, func(i, j int) bool { return rep.uninit[i].Path < rep.uninit[j].Path })
	return rep, rep.err
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

func acquire(ctx context.Context, sem chan struct{}) (func(), error) {
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, envelope.New(envelope.CodeCancelled, "materializing submodules stopped: %v", ctx.Err())
	}
}

// materializeOne makes sm a checked-out repository; how says which way. ok
// says it is one now;
// reason says why it is not, when a clone failed; skipped says that failure
// is only origin refusing or not answering the clone of a submodule with no
// store in this slot or slot 0 and an absent or empty checkout (one the
// user cannot access, with nothing local in it); err is a failure that
// stops assign.
func (r *Repo) materializeOne(ctx context.Context, sm *sub, local, network chan struct{}) (how string, ok, changed bool, reason string, skipped bool, err error) {
	if sm.materialized() {
		half, err := sm.halfCheckout(ctx)
		if err != nil || !half {
			return MatPresent, err == nil, false, "", false, err
		}
		release, err := acquire(ctx, local)
		if err != nil {
			return MatHeal, false, false, "", false, err
		}
		defer release()
		if err := sm.finishClone(ctx); err != nil {
			return MatHeal, false, true, "the interrupted checkout could not be healed: " + envelope.As(err).Message, false, nil
		}
		return MatHeal, true, true, "", false, nil
	}
	if isGitDir(sm.store) {
		release, err := acquire(ctx, local)
		if err != nil {
			return MatReattach, false, false, "", false, err
		}
		defer release()
		if err := sm.reattach(ctx); err != nil {
			return MatReattach, false, true, "reattaching its module store failed: " + envelope.As(err).Message, false, nil
		}
		return MatReattach, true, true, "", false, nil
	}
	var seedErr error
	if isGitDir(sm.seed) {
		release, err := acquire(ctx, local)
		if err != nil {
			return MatCloneSeed, false, false, "", false, err
		}
		_, seedErr = r.clone(ctx, sm, sm.seed, network)
		release()
		if seedErr == nil {
			return MatCloneSeed, true, true, "", false, nil
		}
	}
	release, err := acquire(ctx, network)
	if err != nil {
		return MatCloneOrigin, false, false, "", false, err
	}
	defer release()
	// Read before the clone, which may leave a partial store or checkout
	// behind: a skip needs no local copy and a checkout with nothing in it.
	untouched := !sm.restorable() && emptyCheckout(sm.dir)
	// This goroutine holds a network slot already; nil keeps ensureCommit
	// from waiting for a second one (three such clones would deadlock).
	if cloned, err := r.clone(ctx, sm, "", nil); err != nil {
		msg := "cloning " + sm.url + " failed: " + envelope.As(err).Message
		if seedErr != nil {
			msg = "cloning slot 0's copy failed (" + envelope.As(seedErr).Message + "), then " + msg
		}
		// A cancelled run says nothing about access; a clone into a
		// checkout that already holds files fails for that, not for access.
		skip := !cloned && ctx.Err() == nil && untouched
		return MatCloneOrigin, false, false, msg, skip, nil
	}
	return MatCloneOrigin, true, true, "", false, nil
}

// emptyCheckout: dir is absent, or a real directory (not a symlink) with
// nothing in it, so nothing local lives there.
func emptyCheckout(dir string) bool {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || !fi.IsDir() {
		return false
	}
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) == 0
}

// clone makes sm a new clone with its git dir at sm.store, checked out
// detached at its gitlink: a hardlink clone of the local store seed, whose
// borrowed remote and branches are dropped and whose origin becomes the
// real URL, or (seed "") a clone of origin. A clone that cannot check out
// its gitlink is removed again, so the next assign retries it. cloned says
// the clone command itself succeeded (a later step failed when err is set).
func (r *Repo) clone(ctx context.Context, sm *sub, seed string, network chan struct{}) (cloned bool, err error) {
	if err := storeInside(sm.modules, sm.store); err != nil {
		return true, err
	}
	if err := os.MkdirAll(filepath.Dir(sm.store), 0o755); err != nil {
		return true, envelope.New(envelope.CodeInternal, "create %s: %v", filepath.Dir(sm.store), err)
	}
	g := r.git.In(r.Main)
	if seed != "" {
		err = g.CloneSeed(ctx, seed, sm.store, sm.dir)
	} else {
		err = g.CloneRemote(ctx, sm.url, sm.store, sm.dir)
	}
	if err != nil {
		return false, err
	}
	return true, r.cloned(ctx, sm, seed, network)
}

// cloned finishes a fresh clone of sm: the seed's borrowed remote and
// branches dropped, the gitlink fetched and checked out detached. On a
// failure it removes the clone again.
func (r *Repo) cloned(ctx context.Context, sm *sub, seed string, network chan struct{}) (err error) {
	defer func() {
		if err != nil {
			_ = os.RemoveAll(sm.store)
			_ = os.Remove(filepath.Join(sm.dir, ".git"))
		}
	}()
	if seed != "" {
		if err := sm.git.DropSeed(ctx); err != nil {
			return err
		}
		if err := sm.git.AddOrigin(ctx, sm.url); err != nil {
			return err
		}
	}
	if err := sm.ensureCommit(ctx, sm.gitlink, network); err != nil {
		return err
	}
	if err := sm.git.Detach(ctx, sm.gitlink); err != nil {
		return err
	}
	// Every local branch of a new clone is the source's, not this slot's.
	refs, err := sm.git.LocalBranches(ctx)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if err := sm.git.DeleteBranch(ctx, ref.Name, ref.SHA); err != nil {
			return err
		}
	}
	return nil
}

// ensureCommit fetches commit into sm's store when it lacks it: from slot
// 0's store, else from origin (holding a network slot; network nil means
// the caller already holds one).
func (sm *sub) ensureCommit(ctx context.Context, commit string, network chan struct{}) error {
	if _, found, err := sm.git.Commit(ctx, commit); err != nil || found {
		return err
	}
	if isGitDir(sm.seed) {
		if _, found, _ := sm.git.InGitDir(sm.seed).Commit(ctx, commit); found {
			if err := sm.git.FetchObject(ctx, sm.seed, commit); err != nil {
				return err
			}
			return nil
		}
	}
	if network != nil {
		release, err := acquire(ctx, network)
		if err != nil {
			return err
		}
		defer release()
	}
	// Fetching origin's branches leaves the commit under a remote-tracking
	// ref, so this store itself proves origin has it (Free and park rely on
	// that); a commit no branch of origin holds is then fetched by id.
	offline, err := sm.fetchOrigin(ctx)
	if err != nil {
		return err
	}
	if offline == "" {
		if _, found, err := sm.git.Commit(ctx, commit); err != nil || found {
			return err
		}
	}
	if err := sm.git.FetchObject(ctx, "origin", commit); err != nil {
		return err
	}
	if _, found, err := sm.git.Commit(ctx, commit); err != nil || found {
		return err
	}
	return envelope.New(envelope.CodeGitFailed, "submodule %s: origin sent no commit %s", sm.rel, commit)
}

// fetchOrigin fetches every branch of sm's origin into its store's
// remote-tracking refs. offline says why it could not when origin did not
// answer; a refused login or a deadline is an error.
func (sm *sub) fetchOrigin(ctx context.Context) (offline string, err error) {
	err = sm.git.FetchOrigin(ctx)
	if err == nil {
		return "", nil
	}
	if ctx.Err() != nil || isCode(err, envelope.CodeRemoteAuth) {
		return "", err
	}
	return envelope.As(err).Message, nil
}

// onOrigin: an origin branch or tag, as recorded in sm's store
// (refs/remotes/origin/*, refs/git-slot/origin-tags/*) or in slot 0's store
// of the same submodule, reaches commit, so origin has it. Nothing else
// counts as delivered: a commit that only exists locally (in this slot, or
// as an object fetched by id) does not.
func (sm *sub) onOrigin(ctx context.Context, commit string) (bool, error) {
	stores := []gitx.Runner{sm.git}
	if isGitDir(sm.seed) {
		stores = append(stores, sm.git.InGitDir(sm.seed))
	}
	for _, g := range stores {
		g = g.Proof()
		if _, found, err := g.Commit(ctx, commit); err != nil || !found {
			if err != nil {
				return false, err
			}
			continue
		}
		has, err := g.OriginHas(ctx, commit)
		if err != nil || has {
			return has, err
		}
	}
	return false, nil
}

// inSeedRefs: slot 0's store of the same submodule has commit and a
// branch, tag, or remote-tracking ref there reaches it, so releasing a
// slot at commit strands nothing when the repository has no origin.
func (sm *sub) inSeedRefs(ctx context.Context, commit string) (bool, error) {
	if !isGitDir(sm.seed) {
		return false, nil
	}
	g := sm.git.InGitDir(sm.seed).Proof()
	if _, found, err := g.Commit(ctx, commit); err != nil || !found {
		return false, err
	}
	stranded, err := g.Stranded(ctx, commit)
	return !stranded, err
}

// finishClone heals a clone that stopped before its checkout, wherever it
// stopped: it drops what the borrowed store lent (its remote, and each
// branch that is only a copy of a lent ref), records the real origin,
// checks the files out (heal), and detaches at the gitlink unless HEAD is
// on a branch of this slot. Every step is a no-op when already done.
func (sm *sub) finishClone(ctx context.Context) error {
	cfg, err := sm.git.ConfigList(ctx)
	if err != nil {
		return err
	}
	refs, err := sm.git.LocalBranches(ctx)
	if err != nil {
		return err
	}
	lent := map[string]string{}
	for _, ref := range refs {
		if ref.Upstream == "" {
			continue
		}
		if up, found, err := sm.git.Commit(ctx, ref.Upstream); err != nil {
			return err
		} else if found && up == ref.SHA {
			lent[ref.Name] = ref.SHA
		}
	}
	if lastValue(cfg, "remote."+gitx.SeedRemote+".url") != "" {
		if err := sm.git.DropSeed(ctx); err != nil {
			return err
		}
	}
	if lastValue(cfg, "remote.origin.url") == "" {
		if err := sm.git.AddOrigin(ctx, sm.url); err != nil {
			return err
		}
	}
	if err := sm.heal(ctx); err != nil {
		return err
	}
	on, head, err := sm.git.HeadBranch(ctx)
	if err != nil {
		return err
	}
	_, onLent := lent[on]
	if (on == "" && head != sm.gitlink) || onLent {
		if err := sm.ensureCommit(ctx, sm.gitlink, nil); err != nil {
			return err
		}
		if err := sm.git.Detach(ctx, sm.gitlink); err != nil {
			return err
		}
	}
	for name, sha := range lent {
		if err := sm.git.DeleteBranch(ctx, name, sha); err != nil {
			return err
		}
	}
	return nil
}

// heal checks out a clone that stopped before its checkout: the index from
// HEAD, then the files missing from the worktree. Files already there stay.
func (sm *sub) heal(ctx context.Context) error {
	if err := sm.git.ResetIndex(ctx); err != nil {
		return err
	}
	return sm.git.RestoreMissing(ctx)
}

// reattach points sm's directory back at this slot's own module store
// (its directory was emptied or deleted) and writes back the files its
// index lists.
func (sm *sub) reattach(ctx context.Context) error {
	if err := os.MkdirAll(sm.dir, 0o755); err != nil {
		return envelope.New(envelope.CodeInternal, "create %s: %v", sm.dir, err)
	}
	if err := os.WriteFile(filepath.Join(sm.dir, ".git"), []byte("gitdir: "+sm.store+"\n"), 0o644); err != nil {
		return envelope.New(envelope.CodeInternal, "write %s: %v", filepath.Join(sm.dir, ".git"), err)
	}
	half, err := sm.halfCheckout(ctx)
	if err != nil {
		return err
	}
	if half {
		return sm.finishClone(ctx)
	}
	return sm.git.RestoreMissing(ctx)
}
