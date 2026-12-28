package format

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

// parallelFor runs fn(i) for i in [0, n) across at most `workers` goroutines
// (0 = GOMAXPROCS). Small inputs and workers == 1 run inline.
//
// A panic in fn is re-raised on the calling goroutine once every worker has
// stopped. Left in the worker it would end the process whatever the caller
// deferred, so one bad file could take down a server that recovers around its
// loads.
func parallelFor(n, workers int, fn func(i int)) {
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	if workers > n {
		workers = n
	}
	if n <= 1 || workers <= 1 {
		for i := range n {
			fn(i)
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	var panicOnce sync.Once
	var panicked any
	for range workers {
		wg.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					panicOnce.Do(func() { panicked = fmt.Sprintf("%v\n\nworker stack:\n%s", r, debug.Stack()) })
					next.Store(int64(n)) // hand out no more work
				}
			}()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				fn(i)
			}
		})
	}
	wg.Wait()
	if panicked != nil {
		panic(panicked)
	}
}
