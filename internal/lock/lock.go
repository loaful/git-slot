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
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/est7/git-slot/internal/envelope"
)

// DefaultWait is how long a command waits for a lock unless --wait says
// otherwise.
const DefaultWait = 10 * time.Second

// RetryAfter is the retry hint a resource_locked error carries.
const RetryAfter = time.Second

const pollInterval = 25 * time.Millisecond

// MaxSlot bounds slot numbers (slot-01 .. slot-999); slot 0 is the main
// worktree and is never locked.
const MaxSlot = 999

// Pool is one invocation's view of a repository's locks. Order is enforced
// per Pool value, so a command uses exactly one.
type Pool struct {
	dir string

	mu        sync.Mutex
	poolHeld  bool
	slotsHeld int
}

// Open returns the pool for the repository whose git common dir is
// commonDir. It touches nothing until a lock is taken.
func Open(commonDir string) *Pool {
	return &Pool{dir: filepath.Join(commonDir, "git-slot", "locks")}
}

// Slot is a held slot-NN.lock.
type Slot struct {
	n int
	f *os.File
	p *Pool

	once sync.Once
}

// N is the slot number.
func (s *Slot) N() int { return s.n }

// Release unlocks the slot by closing its descriptor. It is idempotent.
func (s *Slot) Release() error {
	var err error
	s.once.Do(func() {
		err = s.f.Close()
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
	done    bool
}

// TryClaim takes slot n without waiting: a resource_locked error means
// another process holds it (Busy).
func (c *Claimer) TryClaim(n int) (*Slot, error) {
	if c.done {
		return nil, orderError("TryClaim after Select returned")
	}
	s, err := c.p.take(c.ctx, n, 0)
	if err != nil {
		return nil, err
	}
	c.claimed = append(c.claimed, s)
	return s, nil
}

// Select takes pool.lock (waiting up to wait), runs choose, releases
// pool.lock, and returns the one slot choose returned still held. Every
// other slot choose claimed is released; if choose fails, all are, and its
// error is returned unchanged.
func (p *Pool) Select(ctx context.Context, wait time.Duration, choose func(*Claimer) (*Slot, error)) (*Slot, error) {
	p.mu.Lock()
	switch {
	case p.poolHeld:
		p.mu.Unlock()
		return nil, orderError("Select inside Select")
	case p.slotsHeld > 0:
		p.mu.Unlock()
		return nil, orderError("pool.lock requested while holding a slot lock")
	}
	p.mu.Unlock()

	pf, err := acquire(ctx, filepath.Join(p.dir, "pool.lock"), wait)
	if err != nil {
		return nil, err
	}
	p.setPoolHeld(true)
	c := &Claimer{p: p, ctx: ctx}
	chosen, chooseErr := choose(c)
	c.done = true
	p.setPoolHeld(false)
	closeErr := pf.Close()

	owned := false
	for _, s := range c.claimed {
		if s == chosen {
			owned = true
			continue
		}
		_ = s.Release()
	}
	switch {
	case chooseErr != nil:
		if owned {
			_ = chosen.Release()
		}
		return nil, chooseErr
	case chosen == nil:
		return nil, orderError("choose returned neither a slot nor an error")
	case !owned:
		return nil, orderError("choose returned a slot it did not claim")
	case closeErr != nil:
		_ = chosen.Release()
		return nil, envelope.New(envelope.CodeInternal, "release pool.lock: %v", closeErr)
	}
	return chosen, nil
}

// Slot waits up to wait for slot-NN.lock, without the pool lock: the path
// for commands that already know their slot (park, remove).
func (p *Pool) Slot(ctx context.Context, n int, wait time.Duration) (*Slot, error) {
	p.mu.Lock()
	held := p.poolHeld
	p.mu.Unlock()
	if held {
		return nil, orderError("blocking wait for a slot lock while holding pool.lock; use Claimer.TryClaim")
	}
	return p.take(ctx, n, wait)
}

// Busy reports whether another holder has slot n's lock, by trying it and
// releasing at once. A slot this Pool holds itself also reads as busy.
func (p *Pool) Busy(n int) (bool, error) {
	if err := checkSlot(n); err != nil {
		return false, err
	}
	f, err := acquire(context.Background(), p.slotPath(n), 0)
	var e *envelope.Error
	if errors.As(err, &e) && e.Code == envelope.CodeResourceLocked {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, f.Close()
}

func (p *Pool) take(ctx context.Context, n int, wait time.Duration) (*Slot, error) {
	if err := checkSlot(n); err != nil {
		return nil, err
	}
	f, err := acquire(ctx, p.slotPath(n), wait)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.slotsHeld++
	p.mu.Unlock()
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
	if n < 1 || n > MaxSlot {
		return envelope.New(envelope.CodeInternal, "slot lock %d is outside 1..%d", n, MaxSlot)
	}
	return nil
}

func orderError(what string) error {
	return envelope.New(envelope.CodeInternal, "lock order violation: %s", what)
}

// acquire opens path and polls a non-blocking exclusive flock until it is
// granted, wait elapses (resource_locked), or ctx ends (ctx.Err()).
func acquire(ctx context.Context, path string, wait time.Duration) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create lock dir: %v", err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "open lock %s: %v", path, err)
	}
	start := time.Now()
	deadline := start.Add(wait)
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		switch {
		case err == nil:
			return f, nil
		case errors.Is(err, unix.EINTR):
			continue
		case !errors.Is(err, unix.EWOULDBLOCK):
			_ = f.Close()
			return nil, envelope.New(envelope.CodeInternal, "flock %s: %v", path, err)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			_ = f.Close()
			return nil, locked(path, time.Since(start))
		}
		t := time.NewTimer(min(pollInterval, remaining))
		select {
		case <-ctx.Done():
			t.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

func locked(path string, waited time.Duration) error {
	return envelope.New(envelope.CodeResourceLocked, "%s is held by another git-slot process (waited %s)", filepath.Base(path), waited.Round(time.Millisecond)).
		WithHint("retry after retry_after_ms, or pass a longer --wait").
		WithDetails(map[string]any{"lock": path, "waited_ms": waited.Milliseconds(), "retry_after_ms": RetryAfter.Milliseconds()})
}
