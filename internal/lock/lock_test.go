package lock

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
)

const helperEnv = "GIT_SLOT_LOCK_HELPER_PATH"

// TestMain doubles as a lock-holding child process: with helperEnv set, the
// test binary takes that lock, says "held", and sleeps until killed.
func TestMain(m *testing.M) {
	if path := os.Getenv(helperEnv); path != "" {
		f, err := acquire(context.Background(), path, 0, pollInterval)
		if err != nil {
			os.Exit(3)
		}
		_, _ = os.NewFile(1, "stdout").WriteString("held\n")
		time.Sleep(time.Minute)
		_ = f.Close()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func bg(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

func wantLocked(t *testing.T, err error) *envelope.Error {
	t.Helper()
	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != envelope.CodeResourceLocked {
		t.Fatalf("want resource_locked, got %v", err)
	}
	if envelope.ExitCode(e.Code) != 5 || !e.Retryable {
		t.Fatalf("resource_locked must exit 5 and be retryable: %+v", e)
	}
	d := e.Details.(map[string]any)
	if ms, ok := d["retry_after_ms"].(int64); !ok || ms <= 0 {
		t.Fatalf("details.retry_after_ms missing: %+v", d)
	}
	return e
}

func TestLockLayoutUnderCommonDir(t *testing.T) {
	common := t.TempDir()
	p := Open(common)
	s, err := p.Slot(bg(t), 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Select(bg(t), 0, func(c *Claimer) (*Slot, error) { return c.TryClaim(1) }); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pool.lock", "slot-03.lock", "slot-01.lock"} {
		if _, err := os.Stat(filepath.Join(common, "git-slot", "locks", name)); err != nil {
			t.Errorf("%s must exist and stay after release: %v", name, err)
		}
	}
}

func TestLockContentionTimesOutWithRetryHint(t *testing.T) {
	common := t.TempDir()
	held, err := Open(common).Slot(bg(t), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	start := time.Now()
	_, err = Open(common).Slot(bg(t), 1, 300*time.Millisecond)
	wantLocked(t, err)
	if waited := time.Since(start); waited < 300*time.Millisecond {
		t.Fatalf("gave up after %s, before the 300ms wait", waited)
	}
}

func TestLockWaiterWinsWhenHolderReleases(t *testing.T) {
	common := t.TempDir()
	held, err := Open(common).Slot(bg(t), 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = held.Release()
	}()
	s, err := Open(common).Slot(bg(t), 2, 5*time.Second)
	if err != nil {
		t.Fatalf("waiter must win once the holder releases: %v", err)
	}
	_ = s.Release()
}

// TestLockKernelReleasesOnClose: closing the descriptor, with no unlock
// call, frees the lock; there is no stale-lock state to clean up.
func TestLockKernelReleasesOnClose(t *testing.T) {
	common := t.TempDir()
	held, err := Open(common).Slot(bg(t), 4, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := held.f.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(common).Slot(bg(t), 4, 0)
	if err != nil {
		t.Fatalf("lock must be free after close: %v", err)
	}
	_ = s.Release()
}

// TestLockSIGKILLedHolderReleases uses a real child process: while it holds
// pool.lock, Select times out; after SIGKILL the kernel frees the lock.
func TestLockSIGKILLedHolderReleases(t *testing.T) {
	common := t.TempDir()
	p := Open(common)
	if err := os.MkdirAll(p.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), helperEnv+"="+filepath.Join(p.dir, "pool.lock"))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "held" {
		t.Fatalf("helper did not take the lock: %q %v", line, err)
	}
	pick := func(c *Claimer) (*Slot, error) { return c.TryClaim(1) }
	_, err = p.Select(bg(t), 200*time.Millisecond, pick)
	wantLocked(t, err)

	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	s, err := p.Select(bg(t), 2*time.Second, pick)
	if err != nil {
		t.Fatalf("pool.lock must be free after the holder is SIGKILLed: %v", err)
	}
	_ = s.Release()
}

// TestLockSelectReleasesPoolAndUnchosenClaims: after Select returns, only
// the chosen slot is held; pool.lock and every other claimed slot are free.
func TestLockSelectReleasesPoolAndUnchosenClaims(t *testing.T) {
	common := t.TempDir()
	p := Open(common)
	other := Open(common)
	busy, err := other.Slot(bg(t), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Release()

	chosen, err := p.Select(bg(t), 0, func(c *Claimer) (*Slot, error) {
		if s, err := c.TryClaim(1); err == nil {
			t.Errorf("slot 1 is held elsewhere but TryClaim got it: %v", s)
		} else {
			wantLocked(t, err)
		}
		if _, err := c.TryClaim(2); err != nil {
			return nil, err
		}
		return c.TryClaim(3)
	})
	if err != nil {
		t.Fatal(err)
	}
	if chosen.N() != 3 {
		t.Fatalf("chosen slot %d, want 3", chosen.N())
	}
	for n, want := range map[int]bool{1: true, 2: false, 3: true} {
		if got, err := other.Busy(n); err != nil || got != want {
			t.Errorf("slot %d busy=%v (err %v), want %v", n, got, err, want)
		}
	}
	if _, err := Open(common).Select(bg(t), 0, func(c *Claimer) (*Slot, error) { return c.TryClaim(4) }); err != nil {
		t.Fatalf("pool.lock must be free after Select: %v", err)
	}
	if err := chosen.Release(); err != nil {
		t.Fatal(err)
	}
	if got, _ := other.Busy(3); got {
		t.Fatal("slot 3 still busy after Release")
	}
}

func TestLockSelectErrorReleasesEverything(t *testing.T) {
	common := t.TempDir()
	p := Open(common)
	full := errors.New("pool_full")
	_, err := p.Select(bg(t), 0, func(c *Claimer) (*Slot, error) {
		if _, err := c.TryClaim(1); err != nil {
			t.Fatal(err)
		}
		return nil, full
	})
	if !errors.Is(err, full) {
		t.Fatalf("choose's error must come back unchanged, got %v", err)
	}
	if got, _ := Open(common).Busy(1); got {
		t.Fatal("a claim must be released when choose fails")
	}
}

// TestLockOrderViolationsRefused: the API refuses every way to break the
// pool.lock -> slot-NN.lock order or to wait while holding pool.lock.
func TestLockOrderViolationsRefused(t *testing.T) {
	common := t.TempDir()
	p := Open(common)
	internal := func(name string, err error) {
		t.Helper()
		var e *envelope.Error
		if !errors.As(err, &e) || e.Code != envelope.CodeInternal || !strings.Contains(e.Message, "lock order") {
			t.Errorf("%s: want internal lock-order error, got %v", name, err)
		}
	}

	held, err := p.Slot(bg(t), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Select(bg(t), 0, func(c *Claimer) (*Slot, error) { return c.TryClaim(2) })
	internal("Select while holding a slot", err)
	_ = held.Release()

	var leaked *Claimer
	_, err = p.Select(bg(t), 0, func(c *Claimer) (*Slot, error) {
		leaked = c
		_, err := p.Slot(bg(t), 5, time.Second)
		internal("blocking Slot under pool.lock", err)
		_, err = p.Select(bg(t), 0, func(*Claimer) (*Slot, error) { return nil, nil })
		internal("nested Select", err)
		return c.TryClaim(2)
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = leaked.TryClaim(6)
	internal("TryClaim after Select returned", err)

	_, err = p.Select(bg(t), 0, func(*Claimer) (*Slot, error) { return nil, nil })
	internal("choose returning no slot and no error", err)

	foreign, err := Open(common).Slot(bg(t), 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer foreign.Release()
	_, err = p.Select(bg(t), 0, func(*Claimer) (*Slot, error) { return foreign, nil })
	internal("choose returning a slot it did not claim", err)
}

func TestLockSlotNumbersBounded(t *testing.T) {
	p := Open(t.TempDir())
	for _, n := range []int{0, -1} {
		if _, err := p.Slot(bg(t), n, 0); err == nil {
			t.Errorf("slot %d accepted", n)
		}
	}
	s, err := p.Slot(bg(t), 1000, 0)
	if err != nil {
		t.Fatalf("spec I5 sets no ceiling on slot numbers: %v", err)
	}
	_ = s.Release()
	if _, err := os.Stat(filepath.Join(p.dir, "slot-1000.lock")); err != nil {
		t.Fatalf("slot 1000's lock file: %v", err)
	}
}

func TestLockCancelledContextStopsWaiting(t *testing.T) {
	common := t.TempDir()
	held, err := Open(common).Slot(bg(t), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	c, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	start := time.Now()
	_, err = Open(common).Slot(c, 1, 10*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("cancellation did not stop the wait")
	}
}

// TestLockBusyProbeIsReadOnly: probing creates nothing (no locks dir, no
// lock file), works on a read-only locks dir, and reports a held slot.
func TestLockBusyProbeIsReadOnly(t *testing.T) {
	common := t.TempDir()
	p := Open(common)
	if busy, err := p.Busy(1); err != nil || busy {
		t.Fatalf("absent lock file: busy=%v err=%v", busy, err)
	}
	if _, err := os.Stat(filepath.Join(common, "git-slot")); !os.IsNotExist(err) {
		t.Fatalf("Busy created the locks dir: %v", err)
	}
	held, err := Open(common).Slot(bg(t), 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(p.dir, 0o700) })
	if busy, err := p.Busy(2); err != nil || !busy {
		t.Fatalf("held slot on a read-only dir: busy=%v err=%v", busy, err)
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	if busy, err := p.Busy(2); err != nil || busy {
		t.Fatalf("released slot on a read-only dir: busy=%v err=%v", busy, err)
	}
	if busy, err := p.Busy(3); err != nil || busy {
		t.Fatalf("absent file on a read-only dir: busy=%v err=%v", busy, err)
	}
}

// TestLockConcurrentProbesNeverCollide: probes take a shared lock, so
// probers never see each other as a holder, and a Select that claims the
// probed slot wins despite them.
func TestLockConcurrentProbesNeverCollide(t *testing.T) {
	common := t.TempDir()
	if s, err := Open(common).Slot(bg(t), 3, 0); err != nil {
		t.Fatal(err)
	} else {
		_ = s.Release()
	}
	if s, err := Open(common).Slot(bg(t), 4, 0); err != nil {
		t.Fatal(err)
	} else {
		_ = s.Release()
	}
	stop := make(chan struct{})
	falseBusy := make(chan int, 1000)
	done := make(chan struct{})
	for g := 0; g < 3; g++ {
		go func() {
			defer func() { done <- struct{}{} }()
			p := Open(common)
			for {
				select {
				case <-stop:
					return
				default:
				}
				if busy, err := p.Busy(3); err != nil || busy {
					falseBusy <- 3
				}
				_, _ = p.Busy(4)
				time.Sleep(200 * time.Microsecond)
			}
		}()
	}
	for i := 0; i < 200; i++ {
		s, err := Open(common).Select(bg(t), time.Second, func(c *Claimer) (*Slot, error) { return c.TryClaim(4) })
		if err != nil {
			close(stop)
			t.Fatalf("Select #%d lost slot 4 to a probe: %v", i, err)
		}
		_ = s.Release()
	}
	close(stop)
	for g := 0; g < 3; g++ {
		<-done
	}
	if n := len(falseBusy); n > 0 {
		t.Fatalf("an idle slot read as busy %d times under concurrent probes", n)
	}
}

// TestLockSelectPanicReleasesEverything: a panicking choose leaves no
// pool.lock, no claim, and no poolHeld state behind.
func TestLockSelectPanicReleasesEverything(t *testing.T) {
	common := t.TempDir()
	p := Open(common)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("panic did not propagate")
			}
		}()
		_, _ = p.Select(bg(t), 0, func(c *Claimer) (*Slot, error) {
			if _, err := c.TryClaim(1); err != nil {
				t.Fatal(err)
			}
			panic("choose blew up")
		})
	}()
	if busy, _ := Open(common).Busy(1); busy {
		t.Fatal("claim leaked after panic")
	}
	if _, err := Open(common).Select(bg(t), 0, func(c *Claimer) (*Slot, error) { return c.TryClaim(2) }); err != nil {
		t.Fatalf("pool.lock leaked after panic: %v", err)
	}
	s, err := p.Slot(bg(t), 5, 0)
	if err != nil {
		t.Fatalf("poolHeld leaked after panic: %v", err)
	}
	_ = s.Release()
}

func TestLockMoreOrderViolationsRefused(t *testing.T) {
	common := t.TempDir()
	p := Open(common)
	internal := func(name string, err error) {
		t.Helper()
		var e *envelope.Error
		if !errors.As(err, &e) || e.Code != envelope.CodeInternal || !strings.Contains(e.Message, "lock order") {
			t.Errorf("%s: want internal lock-order error, got %v", name, err)
		}
	}
	held, err := p.Slot(bg(t), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Slot(bg(t), 2, time.Second)
	internal("Slot while holding a slot", err)
	_ = held.Release()

	_, err = p.Select(bg(t), 0, func(c *Claimer) (*Slot, error) {
		if _, err := c.TryClaim(3); err != nil {
			t.Fatal(err)
		}
		_, err := c.TryClaim(3)
		internal("duplicate TryClaim", err)
		return nil, errors.New("stop")
	})
	if err == nil || err.Error() != "stop" {
		t.Fatalf("choose's error must return: %v", err)
	}
	_, err = p.Select(bg(t), 0, func(c *Claimer) (*Slot, error) {
		s, err := c.TryClaim(3)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Release()
		return s, nil
	})
	internal("returning a released claim", err)
	if busy, _ := Open(common).Busy(3); busy {
		t.Fatal("slot 3 leaked")
	}
}

// TestLockReservationClosesCheckThenAcquireRace: while a Select of one Pool
// waits for pool.lock, the same Pool cannot take a slot lock (that would
// let Select enter choose holding a slot: slot -> pool order).
func TestLockReservationClosesCheckThenAcquireRace(t *testing.T) {
	common := t.TempDir()
	release := make(chan struct{})
	holding := make(chan struct{})
	go func() {
		_, _ = Open(common).Select(bg(t), 0, func(c *Claimer) (*Slot, error) {
			close(holding)
			<-release
			return nil, errors.New("done")
		})
	}()
	<-holding

	p := Open(common)
	selected := make(chan error, 1)
	go func() {
		s, err := p.Select(bg(t), 5*time.Second, func(c *Claimer) (*Slot, error) {
			p.mu.Lock()
			held := p.slotsHeld
			p.mu.Unlock()
			if held != 0 {
				return nil, fmt.Errorf("choose entered with %d slot locks held", held)
			}
			return c.TryClaim(2)
		})
		if s != nil {
			_ = s.Release()
		}
		selected <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		reserved := p.poolHeld
		p.mu.Unlock()
		if reserved || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	s, err := p.Slot(bg(t), 1, 0)
	if err == nil {
		_ = s.Release()
		close(release)
		<-selected
		t.Fatal("Slot succeeded while the same Pool's Select waited for pool.lock")
	}
	var e *envelope.Error
	if !errors.As(err, &e) || !strings.Contains(e.Message, "lock order") {
		t.Fatalf("want lock-order refusal, got %v", err)
	}
	close(release)
	if err := <-selected; err != nil {
		t.Fatalf("Select after the holder left: %v", err)
	}
	if s, err := p.Slot(bg(t), 1, 0); err != nil {
		t.Fatalf("reservation must unwind after Select: %v", err)
	} else {
		_ = s.Release()
	}
}

// TestLockFailedAcquireUnwindsReservation: a timed-out Select or Slot
// leaves no reservation behind.
func TestLockFailedAcquireUnwindsReservation(t *testing.T) {
	common := t.TempDir()
	held, err := Open(common).Slot(bg(t), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := Open(common)
	_, err = p.Slot(bg(t), 1, 50*time.Millisecond)
	wantLocked(t, err)
	_ = held.Release()
	if s, err := p.Slot(bg(t), 2, 0); err != nil {
		t.Fatalf("a failed Slot left a reservation: %v", err)
	} else {
		_ = s.Release()
	}
	if _, err := p.Select(bg(t), 0, func(c *Claimer) (*Slot, error) { return c.TryClaim(3) }); err != nil {
		t.Fatalf("Select after failed Slot: %v", err)
	}
}

func TestLockHeldListsOnlyHeldSlots(t *testing.T) {
	common := t.TempDir()
	p := Open(common)
	if held, err := p.Held(); err != nil || len(held) != 0 {
		t.Fatalf("Held with no lock dir = %v, %v", held, err)
	}
	s3, err := p.Slot(context.Background(), 3, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	other := Open(common)
	s12, err := other.Slot(context.Background(), 12, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s7, err := Open(common).Slot(context.Background(), 7, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = s7.Release()
	if err := os.WriteFile(filepath.Join(common, "git-slot", "locks", "slot-x.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	held, err := Open(common).Held()
	if err != nil || fmt.Sprint(held) != "[3 12]" {
		t.Fatalf("Held = %v, %v; want [3 12] (7 released, slot-x ignored)", held, err)
	}
	_ = s3.Release()
	_ = s12.Release()
}

// TestReadOnlyPoolCreatesNothingAndStillExcludes: a dry run's pool takes a
// lock without creating its file or directory, yet waits for a real holder
// of an existing lock like any other process.
func TestReadOnlyPoolCreatesNothingAndStillExcludes(t *testing.T) {
	common := t.TempDir()
	ro := OpenReadOnly(common)
	s, err := ro.Slot(context.Background(), 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Release(); err != nil {
		t.Fatal(err)
	}
	sel, err := ro.Select(context.Background(), 0, func(c *Claimer) (*Slot, error) { return c.TryClaim(4) })
	if err != nil {
		t.Fatal(err)
	}
	_ = sel.Release()
	if _, err := os.Stat(filepath.Join(common, "git-slot")); !os.IsNotExist(err) {
		t.Fatalf("a read-only pool created %v", err)
	}
	held, err := Open(common).Slot(context.Background(), 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if _, err := ro.Slot(context.Background(), 3, 30*time.Millisecond); err == nil {
		t.Fatal("a read-only pool took a lock another holder has")
	}
}
