// Package lock is git-slot's mutual exclusion (spec I6): flock(LOCK_EX|
// LOCK_NB) on files under <git-common-dir>/git-slot/locks, polled up to a
// bounded wait. The kernel drops a lock when its descriptor closes, so a
// killed process never leaves a stale one, and lock files are never removed.
//
// Lock order is pool.lock -> slot-NN.lock, and the API admits no other: the
// pool lock is held only inside Select, where slots can be claimed only with
// non-blocking tries; a blocking wait for a slot (Slot) happens without the
// pool lock, and Select is refused while this Pool holds any slot.
package lock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/git-slot/internal/envelope"
)

// DefaultWait is how long a command waits for a lock unless --wait says
// otherwise.
const DefaultWait = 10 * time.Second

// RetryAfter is the retry hint a resource_locked error carries.
const RetryAfter = time.Second

const pollInterval = 25 * time.Millisecond

// claimBudget and claimPoll are TryClaim's retry window: long enough to
// outlast a Busy probe's momentary shared lock, short enough to stay a try.
const (
	claimBudget = 5 * time.Millisecond
	claimPoll   = 250 * time.Microsecond
)

// Pool is one invocation's view of a repository's locks. Order is enforced
// per Pool value, so a command uses exactly one.
type Pool struct {
	dir string
	// readOnly: taking a lock creates nothing (OpenReadOnly).
	readOnly bool

	// mu guards the two reservations. Each is taken under mu before the
	// blocking flock and undone if the flock fails, so the order check and
	// the acquisition cannot be split by a concurrent call on this Pool.
	mu sync.Mutex
	// poolHeld: pool.lock is held or being acquired.
	poolHeld bool
	// slotsHeld counts slot locks held or being acquired.
	slotsHeld int
}

// Open returns the pool for the repository whose git common dir is
// commonDir. It touches nothing until a lock is taken.
func Open(commonDir string) *Pool {
	return &Pool{dir: filepath.Join(commonDir, "git-slot", "locks")}
}

// OpenReadOnly is Open for a command that only previews (a dry run): its
// locks are the same flocks, but taking one creates neither the lock file
// nor its directory. A lock file that does not exist was never taken (a
// holder creates it first), so it is granted without a descriptor. A holder
// that creates it right after that check is not excluded; a preview writes
// nothing, so at worst it shows a state that has just changed.
func OpenReadOnly(commonDir string) *Pool {
	p := Open(commonDir)
	p.readOnly = true
	return p
}

// Slot is a held slot-NN.lock.
type Slot struct {
	n int
	// f is the locked descriptor; nil for a read-only lock whose file does
	// not exist.
	f *os.File
	p *Pool

	once     sync.Once
	released atomic.Bool
}

// N is the slot number.
func (s *Slot) N() int { return s.n }

// Release unlocks the slot by closing its descriptor. It is idempotent.
func (s *Slot) Release() error {
	var err error
	s.once.Do(func() {
		s.released.Store(true)
		if s.f != nil {
			err = s.f.Close()
		}
		s.p.mu.Lock()
		s.p.slotsHeld--
		s.p.mu.Unlock()
	})
	return err
}

// Claimer claims slots while Select holds pool.lock. It is valid only
// during the choose callback.
type Claimer struct {
	p       *Pool
	ctx     context.Context
	claimed []*Slot
	byN     map[int]*Slot
	done    bool
}

// TryClaim takes slot n without waiting for another holder: a
// resource_locked error means the slot is busy. It retries for a few
// milliseconds so a concurrent Busy probe (a momentary shared lock) cannot
// make an idle slot look taken.
func (c *Claimer) TryClaim(n int) (*Slot, error) {
	if c.done {
		return nil, orderError("TryClaim after Select returned")
	}
	if s := c.byN[n]; s != nil && !s.released.Load() {
		return nil, orderError(fmt.Sprintf("slot %d claimed twice in one Select", n))
	}
	c.p.mu.Lock()
	c.p.slotsHeld++
	c.p.mu.Unlock()
	s, err := c.p.take(c.ctx, n, claimBudget, claimPoll)
	if err != nil {
		return nil, err
	}
	c.claimed = append(c.claimed, s)
	c.byN[n] = s
	return s, nil
}

// Select takes pool.lock (waiting up to wait), runs choose, releases
// pool.lock, and returns the one slot choose returned still held. Every
// other slot choose claimed is released; if choose fails or panics, all
// are, and its error (or panic) comes back unchanged.
func (p *Pool) Select(ctx context.Context, wait time.Duration, choose func(*Claimer) (*Slot, error)) (chosen *Slot, err error) {
	p.mu.Lock()
	switch {
	case p.poolHeld:
		p.mu.Unlock()
		return nil, orderError("Select inside Select")
	case p.slotsHeld > 0:
		p.mu.Unlock()
		return nil, orderError("pool.lock requested while holding a slot lock")
	}
	p.poolHeld = true
	p.mu.Unlock()

	pf, err := p.acquire(ctx, filepath.Join(p.dir, "pool.lock"), wait, pollInterval)
	if err != nil {
		p.setPoolHeld(false)
		return nil, err
	}
	c := &Claimer{p: p, ctx: ctx, byN: map[int]*Slot{}}
	defer func() {
		c.done = true
		p.setPoolHeld(false)
		if closeErr := closeFile(pf); closeErr != nil && err == nil {
			chosen, err = nil, envelope.New(envelope.CodeInternal, "release pool.lock: %v", closeErr)
		}
		for _, s := range c.claimed {
			if s != chosen || err != nil {
				_ = s.Release()
			}
		}
		if err != nil {
			chosen = nil
		}
	}()
	chosen, err = choose(c)
	switch {
	case err != nil:
		return nil, err
	case chosen == nil:
		return nil, orderError("choose returned neither a slot nor an error")
	case c.byN[chosen.n] != chosen:
		return nil, orderError("choose returned a slot it did not claim")
	case chosen.released.Load():
		return nil, orderError("choose returned a slot it already released")
	}
	return chosen, nil
}

// Slot waits up to wait for slot-NN.lock, holding no other lock: the path
// for commands that already know their slot (park, remove). Waiting while
// holding pool.lock or another slot could deadlock, so both are refused.
func (p *Pool) Slot(ctx context.Context, n int, wait time.Duration) (*Slot, error) {
	p.mu.Lock()
	switch {
	case p.poolHeld:
		p.mu.Unlock()
		return nil, orderError("blocking wait for a slot lock while holding or acquiring pool.lock; use Claimer.TryClaim")
	case p.slotsHeld > 0:
		p.mu.Unlock()
		return nil, orderError("blocking wait for a slot lock while holding or acquiring another slot lock")
	}
	p.slotsHeld++
	p.mu.Unlock()
	return p.take(ctx, n, wait, pollInterval)
}

// Busy reports whether some process holds slot n's lock. It is read-only:
// it creates neither the lock file nor its directory, and probes with a
// shared lock so concurrent probes never see each other. A slot this Pool
// holds itself also reads as busy.
func (p *Pool) Busy(n int) (bool, error) {
	if err := checkSlot(n); err != nil {
		return false, err
	}
	f, err := os.Open(p.slotPath(n))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, envelope.New(envelope.CodeInternal, "open lock %s: %v", p.slotPath(n), err)
	}
	defer f.Close()
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
		switch {
		case err == nil:
			return false, nil
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EWOULDBLOCK):
			return true, nil
		}
		return false, envelope.New(envelope.CodeInternal, "flock %s: %v", p.slotPath(n), err)
	}
}

// Held lists, in ascending order, the slot numbers whose lock some process
// holds now (this Pool included). Like Busy it creates nothing. assign uses
// it to count slots being created that git has not registered yet.
func (p *Pool) Held() ([]int, error) {
	entries, err := os.ReadDir(p.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read lock dir: %v", err)
	}
	var held []int
	for _, e := range entries {
		var n int
		if _, err := fmt.Sscanf(e.Name(), "slot-%d.lock", &n); err != nil || n < 1 || e.Name() != filepath.Base(p.slotPath(n)) {
			continue
		}
		busy, err := p.Busy(n)
		if err != nil {
			return nil, err
		}
		if busy {
			held = append(held, n)
		}
	}
	sort.Ints(held)
	return held, nil
}

// take acquires slot n's lock for a caller that already reserved it in
// slotsHeld; on failure it undoes the reservation.
func (p *Pool) take(ctx context.Context, n int, wait, poll time.Duration) (*Slot, error) {
	err := checkSlot(n)
	var f *os.File
	if err == nil {
		f, err = p.acquire(ctx, p.slotPath(n), wait, poll)
	}
	if err != nil {
		p.mu.Lock()
		p.slotsHeld--
		p.mu.Unlock()
		return nil, err
	}
	return &Slot{n: n, f: f, p: p}, nil
}

func (p *Pool) setPoolHeld(v bool) {
	p.mu.Lock()
	p.poolHeld = v
	p.mu.Unlock()
}

func (p *Pool) slotPath(n int) string {
	return filepath.Join(p.dir, fmt.Sprintf("slot-%02d.lock", n))
}

func checkSlot(n int) error {
	// Slot 0 is the main worktree and is never locked; spec I5 sets no
	// upper bound. File names pad to two digits: slot-01, slot-1000.
	if n < 1 {
		return envelope.New(envelope.CodeInternal, "slot lock %d is not a pool slot (slots start at 1)", n)
	}
	return nil
}

func orderError(what string) error {
	return envelope.New(envelope.CodeInternal, "lock order violation: %s", what)
}

// Dir takes an exclusive lock on the existing directory dir itself (the
// state dir, for approvals.json's read-modify-write), polled like the
// pool's locks; it creates no file. It stands apart from the pool order:
// take it holding no pool or slot lock. release drops it.
func Dir(ctx context.Context, dir string, wait time.Duration) (release func() error, err error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "open %s to lock it: %v", dir, err)
	}
	if err := poll(ctx, f, dir, wait, pollInterval); err != nil {
		return nil, err
	}
	return f.Close, nil
}

// acquire is the package acquire for a writable Pool. A read-only Pool
// opens only an existing file, and returns nil for one that does not exist.
func (p *Pool) acquire(ctx context.Context, path string, wait, interval time.Duration) (*os.File, error) {
	if !p.readOnly {
		return acquire(ctx, path, wait, interval)
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "open lock %s: %v", path, err)
	}
	if err := poll(ctx, f, path, wait, interval); err != nil {
		return nil, err
	}
	return f, nil
}

// acquire opens path, creating it and its directory, and polls its flock
// (poll).
func acquire(ctx context.Context, path string, wait, interval time.Duration) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create lock dir: %v", err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "open lock %s: %v", path, err)
	}
	if err := poll(ctx, f, path, wait, interval); err != nil {
		return nil, err
	}
	return f, nil
}

func closeFile(f *os.File) error {
	if f == nil {
		return nil
	}
	return f.Close()
}

// poll tries a non-blocking exclusive flock on f every interval until it
// is granted, wait elapses (resource_locked), or ctx ends (ctx.Err()). On
// failure it closes f.
func poll(ctx context.Context, f *os.File, path string, wait, interval time.Duration) error {
	start := time.Now()
	deadline := start.Add(wait)
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, unix.EINTR):
			continue
		case !errors.Is(err, unix.EWOULDBLOCK):
			_ = f.Close()
			return envelope.New(envelope.CodeInternal, "flock %s: %v", path, err)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			_ = f.Close()
			return locked(path, time.Since(start))
		}
		t := time.NewTimer(min(interval, remaining))
		select {
		case <-ctx.Done():
			t.Stop()
			_ = f.Close()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func locked(path string, waited time.Duration) error {
	return envelope.New(envelope.CodeResourceLocked, "%s is held by another git-slot process (waited %s)", filepath.Base(path), waited.Round(time.Millisecond)).
		WithHint("retry after retry_after_ms, or pass a longer --wait").
		WithDetails(map[string]any{"lock": path, "waited_ms": waited.Milliseconds(), "retry_after_ms": RetryAfter.Milliseconds()})
}
