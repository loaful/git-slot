package slot

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestEachIsBoundedAndReportsTheFirstError(t *testing.T) {
	var now, most atomic.Int64
	seen := make([]bool, 50)
	if err := each(len(seen), func(i int) error {
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(time.Millisecond)
		seen[i] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i, ok := range seen {
		if !ok {
			t.Errorf("index %d did not run", i)
		}
	}
	if m := most.Load(); m > localJobs || m < 2 {
		t.Errorf("%d ran at once, want 2 to %d", m, localJobs)
	}

	var ran atomic.Int64
	first := errors.New("3")
	err := each(1000, func(i int) error {
		ran.Add(1)
		switch {
		case i == 3:
			time.Sleep(5 * time.Millisecond)
			return first
		case i > 3:
			return fmt.Errorf("%d", i)
		}
		return nil
	})
	if err != first {
		t.Errorf("error %v, want the one of the lowest index", err)
	}
	if n := ran.Load(); n > 4+localJobs {
		t.Errorf("%d started, want none after a failure", n)
	}
	if err := each(0, func(int) error { return first }); err != nil {
		t.Error(err)
	}
}
