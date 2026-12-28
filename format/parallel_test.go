package format

import (
	"testing"
)

// TestParallelForPanicReachesTheCaller: a worker's panic has to be one the
// caller can recover from.
func TestParallelForPanicReachesTheCaller(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("the panic was swallowed")
		}
	}()
	parallelFor(64, 4, func(i int) {
		if i == 3 {
			panic("boom")
		}
	})
}
