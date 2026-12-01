// Package slot is git-slot's pool of warm worktrees: where slots live, what
// state each is in, and the operations that move a slot between states.
//
// Nothing here is stored outside Git. A slot's state is derived on every
// call from the worktree registration, its HEAD and operation markers, the
// worktree lock reason in <git-common-dir>/worktrees/<id>/locked (the intent
// mark), and the slot's flock (internal/lock).
package slot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/gitx"
	"github.com/loaful/git-slot/internal/lock"
)

// Repo is one repository's pool, opened from any of its worktrees.
type Repo struct {
	// Main is the main worktree's root: slot 0.
	Main string
	// CommonDir is the git common dir shared by every worktree.
	CommonDir string
	// PoolDir is <main-parent>/<repo>.slots, where slot-NN directories live.
	PoolDir string

	git   gitx.Runner
	locks *lock.Pool
	// peek are the same locks for a dry run, which creates no lock file.
	peek *lock.Pool
	// fault is the test seam on each member's apply and rollback step
	// (internal tests set it); nil runs every step.
	fault func(ctx context.Context, phase, member string) error
}

// Open finds the repository that contains dir. environ is the base
// environment for git (nil: the process's).
func Open(ctx context.Context, dir string, environ []string) (*Repo, error) {
	g := gitx.Runner{Dir: dir, Environ: environ}
	common, err := g.CommonDir(ctx)
	if err != nil {
		var e *envelope.Error
		if errors.As(err, &e) && e.Code == envelope.CodeGitFailed {
			return nil, envelope.New(envelope.CodePreconditionFailed, "%s is not inside a git repository", dir).
				WithHint("run git-slot inside a repository, or pass -C <repo>").WithDetails(e.Details)
		}
		return nil, err
	}
	wts, err := g.Worktrees(ctx)
	if err != nil {
		return nil, err
	}
	main := wts[0]
	if main.Bare {
		return nil, envelope.New(envelope.CodePreconditionFailed, "%s is a bare repository; git-slot needs a main worktree to be slot 0", main.Path)
	}
	parent, name := filepath.Split(main.Path)
	return &Repo{
		Main:      main.Path,
		CommonDir: common,
		PoolDir:   filepath.Join(parent, name+".slots"),
		git:       g.In(main.Path),
		locks:     lock.Open(common),
		peek:      lock.OpenReadOnly(common),
	}, nil
}

// lockPool is the lock pool a command uses: a dry run takes the same locks
// without creating a lock file.
func (r *Repo) lockPool(dry bool) *lock.Pool {
	if dry {
		return r.peek
	}
	return r.locks
}

// ID is a slot's directory name: slot-01, slot-1000.
func ID(n int) string { return fmt.Sprintf("slot-%02d", n) }

// Path is where slot n lives (n >= 1).
func (r *Repo) Path(n int) string { return filepath.Join(r.PoolDir, ID(n)) }

// Slot is one pool slot as found on disk and in git's worktree registry.
type Slot struct {
	N    int
	Path string
	// wt is git's registration, nil when a slot-NN directory exists in the
	// pool dir without one.
	wt *gitx.Worktree
	// adminDir is <common-dir>/worktrees/<id>, "" when it is unknown.
	adminDir string
}

// slotNumber parses a pool directory name; slot-01 and slot-1 are both 1,
// and only the canonical spelling is a slot (so slot-1 and slot-01 cannot
// both claim number 1).
func slotNumber(name string) (int, bool) {
	digits, ok := strings.CutPrefix(name, "slot-")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n < 1 || ID(n) != name {
		return 0, false
	}
	return n, true
}

// pool is one read of the registry: every worktree and the pool's slots.
type pool struct {
	worktrees []gitx.Worktree
	slots     []Slot
}

func (p pool) find(n int) (Slot, bool) {
	for _, s := range p.slots {
		if s.N == n {
			return s, true
		}
	}
	return Slot{}, false
}

// scan reads git's worktree list, the admin dirs, and the pool directory.
// It runs one git command, so it is cheap enough to run under pool.lock.
func (r *Repo) scan(ctx context.Context) (pool, error) {
	wts, err := r.git.Worktrees(ctx)
	if err != nil {
		return pool{}, err
	}
	admin, err := r.adminDirs()
	if err != nil {
		return pool{}, err
	}
	byN := map[int]*Slot{}
	for i := range wts {
		w := &wts[i]
		if i == 0 || filepath.Dir(w.Path) != r.PoolDir {
			continue
		}
		n, ok := slotNumber(filepath.Base(w.Path))
		if !ok || byN[n] != nil {
			continue
		}
		byN[n] = &Slot{N: n, Path: w.Path, wt: w, adminDir: admin[w.Path]}
	}
	entries, err := os.ReadDir(r.PoolDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return pool{}, envelope.New(envelope.CodeInternal, "read pool dir: %v", err)
	}
	for _, e := range entries {
		n, ok := slotNumber(e.Name())
		if ok && byN[n] == nil {
			byN[n] = &Slot{N: n, Path: r.Path(n)}
		}
	}
	p := pool{worktrees: wts}
	for _, s := range byN {
		p.slots = append(p.slots, *s)
	}
	sort.Slice(p.slots, func(i, j int) bool { return p.slots[i].N < p.slots[j].N })
	return p, nil
}

// adminDirs maps each linked worktree's path to its admin dir by reading
// <common-dir>/worktrees/*/gitdir: git suffixes an id on a name collision,
// so the id is not always the directory's name.
func (r *Repo) adminDirs() (map[string]string, error) {
	root := filepath.Join(r.CommonDir, "worktrees")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read %s: %v", root, err)
	}
	out := map[string]string{}
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		b, err := os.ReadFile(filepath.Join(dir, "gitdir"))
		if err != nil {
			continue
		}
		// gitdir holds "<worktree>/.git".
		out[filepath.Dir(filepath.Clean(strings.TrimSpace(string(b))))] = dir
	}
	return out, nil
}
