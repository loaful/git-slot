package slot

import (
	"sync"
	"sync/atomic"
)

// each runs f(0) to f(n-1), at most localJobs at once, and returns the
// error of the lowest index that failed. A slot's submodules are separate
// repositories, so git reads of them do not wait for each other; what f
// writes, it writes to index i. After a failure no further index starts.
// f does not call each itself, so localJobs bounds the whole read.
func each(n int, f func(i int) error) error {
	errs := make([]error, n)
	var next atomic.Int64
	var failed atomic.Bool
	var wg sync.WaitGroup
	for range min(n, localJobs) {
		wg.Go(func() {
			for !failed.Load() {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				if errs[i] = f(i); errs[i] != nil {
					failed.Store(true)
				}
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
