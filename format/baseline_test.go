package format

// Performance baselines: testdata/benchmarks.txt holds `go test -bench` output for
// benchstat (scripts/bench.sh). Wall-clock gates are noisy, so tests here enforce only
// that every benchmark has a recorded baseline and that allocation shapes hold, as
// ratios measured in one process.

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/df-mc/dragonfly/server/world"
)

const baselineFile = "testdata/benchmarks.txt"

// benchmarkNames returns the benchmarks declared in files, read as text because a test
// binary cannot enumerate them.
func benchmarkNames(t *testing.T, files ...string) []string {
	t.Helper()
	re := regexp.MustCompile(`(?m)^func (Benchmark\w+)\(`)
	var out []string
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			out = append(out, m[1])
		}
	}
	return out
}

// baselineHas reports whether recorded holds a result for name or a sub-benchmark of it.
func baselineHas(recorded, name string) bool {
	for line := range strings.SplitSeq(recorded, "\n") {
		rest, ok := strings.CutPrefix(line, name)
		if !ok {
			continue
		}
		// "BenchmarkFoo-8", "BenchmarkFoo/100-8". Not "BenchmarkFooBar-8".
		if rest == "" || rest[0] == '-' || rest[0] == '/' {
			return true
		}
	}
	return false
}

// TestBenchmarkBaselinesRecorded: a benchmark added or renamed without re-recording fails.
func TestBenchmarkBaselinesRecorded(t *testing.T) {
	b, err := os.ReadFile(baselineFile)
	if err != nil {
		t.Fatalf("%v (record it with scripts/bench.sh record)", err)
	}
	recorded := string(b)
	for _, name := range benchmarkNames(t, "bench_test.go") {
		if !baselineHas(recorded, name) {
			t.Errorf("%s has no recorded baseline in %s; re-record with scripts/bench.sh record",
				name, filepath.ToSlash(baselineFile))
		}
	}
}

// TestIndexedStoreDoesNotScaleWithPalette: storing a column with no new palette entries
// must cost what it adds, not what the palette holds (Store must not copy the
// runtime-ID map). A ratio within one process is machine independent.
func TestIndexedStoreDoesNotScaleWithPalette(t *testing.T) {
	reg := testRegistry(t)
	col := buildTestColumn(t, reg, 0, 0)

	empty := storeAllocs(t, reg, col, nil)
	full := storeAllocs(t, reg, col, func(t *testing.T, w *IndexedWorld) {
		if err := w.Store(paletteFillColumn(t, reg)); err != nil {
			t.Fatal(err)
		}
		if len(w.rids) < 4096 {
			t.Fatalf("the palette only grew to %d entries; the fixture is not exercising the shape", len(w.rids))
		}
	})
	// Generous: a cost tracking the palette would be off by far more.
	if full > empty*2 {
		t.Fatalf("storing into a large palette allocated %d bytes against %d into an empty one; "+
			"the per-Store cost is tracking the palette size again", full, empty)
	}
}

// storeAllocs returns the bytes one Store allocates, after prep has run.
func storeAllocs(t *testing.T, reg world.BlockRegistry, col Column, prep func(*testing.T, *IndexedWorld)) uint64 {
	t.Helper()
	w, err := CreateIndexed(filepath.Join(t.TempDir(), "shape.pile"), reg, Options{Compression: CompressionDefault})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if prep != nil {
		prep(t, w)
	}
	// Warm Store first, so lazily built encoder and frame buffers are not charged.
	if err := w.Store(col); err != nil {
		t.Fatal(err)
	}
	const n = 8
	before := allocatedBytes()
	for range n {
		if err := w.Store(col); err != nil {
			t.Fatal(err)
		}
	}
	return (allocatedBytes() - before) / n
}

// allocatedBytes is the cumulative allocation counter behind -benchmem's B/op; unlike a
// duration it does not depend on machine load.
func allocatedBytes() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.TotalAlloc
}
