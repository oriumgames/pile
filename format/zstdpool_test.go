package format

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/klauspost/compress/dict"
	"github.com/klauspost/compress/zstd"
)

// hostileDict builds a distinct dictionary of exactly maxDictLen bytes, the largest a
// file can make a process parse and cache.
func hostileDict(t *testing.T, seed int) []byte {
	t.Helper()
	words := []string{"minecraft:stone", "minecraft:dirt", "minecraft:air", "minecraft:grass_block",
		"minecraft:water", "minecraft:sand", "minecraft:oak_log", "minecraft:cobblestone"}
	samples := make([][]byte, 64)
	for i := range samples {
		var s []byte
		x := uint32(seed*1000003 + i*7919)
		for len(s) < 2048 {
			x = x*1664525 + 1013904223
			s = append(s, words[int(x>>28)%len(words)]...)
			s = append(s, 0, byte(seed), byte(seed>>8), byte(x>>16))
		}
		samples[i] = s
	}
	d, err := dict.BuildZstdDict(samples, dict.Options{
		MaxDictSize: 64 << 10, HashBytes: 6, ZstdDictID: uint32(0x50000000 + seed),
		ZstdLevel: zstd.SpeedDefault,
	})
	if err != nil {
		t.Skipf("this build cannot train a dictionary: %v", err)
	}
	// Grow the content to the ceiling; the dictionary still parses.
	out := make([]byte, maxDictLen)
	copy(out, d)
	for i := len(d); i < len(out); i++ {
		out[i] = byte(i * 31)
	}
	return out
}

// TestDictCodecCacheIsBounded: the codec cache is keyed by file-supplied bytes, so
// distinct dictionaries must not pin a codec each forever.
func TestDictCodecCacheIsBounded(t *testing.T) {
	const n = 64
	for i := range n {
		if _, err := sharedDictCodec(hostileDict(t, 10_000+i), CompressionDefault); err != nil {
			t.Fatal(err)
		}
	}
	dictMu.Lock()
	held, weight := dictCodecs.Len(), dictCodecs.Weight()
	dictMu.Unlock()
	// Absolute figures: a bound asserted against its own constant cannot fail.
	if held > 16 {
		t.Fatalf("%d codecs held after %d distinct dictionaries, bound is 16", held, n)
	}
	if weight > 16<<20 {
		t.Fatalf("cached dictionaries weigh %d bytes, budget is %d", weight, 16<<20)
	}
	if held == 0 {
		t.Fatal("the cache holds nothing at all: it is not a cache, and every open re-parses")
	}
	// Changing these constants means re-measuring.
	if dictCacheEntries != 16 || dictCacheBytes != 16<<20 {
		t.Fatalf("the dictionary bounds moved to %d entries / %d bytes; re-measure before trusting the old figures",
			dictCacheEntries, dictCacheBytes)
	}
}

// TestEvictedDictCodecStaysUsable: eviction unlinks a codec but must not close it, as a
// handle may still be decoding through it. Run with -race.
func TestEvictedDictCodecStaysUsable(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "overworld.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionDefault})
	if err != nil {
		t.Fatal(err)
	}
	for i := range int32(40) {
		if err := w.Store(buildTestColumn(t, reg, i, i%5)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Compact(); err != nil {
		t.Fatal(err)
	}
	if !w.HasDict() {
		t.Skip("this build cannot train a dictionary")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	h, err := OpenIndexed(path, reg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if h.dictCodec == nil {
		t.Fatal("the reopened handle holds no dictionary codec: nothing here is under test")
	}
	codec := h.dictCodec

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	// Four readers decoding through the codec the handle is holding.
	for r := range 4 {
		wg.Go(func() {
			for i := range int32(50) {
				x := (i * int32(r+1)) % 40
				got, err := h.Column(x, x%5)
				if err != nil {
					errs <- fmt.Errorf("read (%d,%d) after eviction: %w", x, x%5, err)
					return
				}
				if len(got.Col.Chunk.Sub()) == 0 {
					errs <- fmt.Errorf("read (%d,%d) decoded to nothing", x, x%5)
					return
				}
			}
		})
	}
	// Meanwhile evict the live dictionary many times over, by an absolute count.
	wg.Go(func() {
		for i := range 64 {
			if _, err := sharedDictCodec(hostileDict(t, 20_000+i), CompressionDefault); err != nil {
				errs <- err
				return
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// The live codec must really have been evicted, or nothing was tested.
	dictMu.Lock()
	evicted := true
	for _, c := range dictCodecs.Values() {
		if c == codec {
			evicted = false
		}
	}
	dictMu.Unlock()
	if !evicted {
		t.Fatal("the codec under test was never evicted; the fixture does not reach the case")
	}
	// And it still decodes, after the cache has forgotten it entirely.
	if _, err := h.Column(3, 3); err != nil {
		t.Fatalf("read through an evicted codec: %v", err)
	}
}

// TestDictionaryCacheComparesBytes: the cache key is a keyless hash of bytes a
// file supplies.
func TestDictionaryCacheComparesBytes(t *testing.T) {
	samples := make([][]byte, 64)
	for i := range samples {
		samples[i] = []byte(fmt.Sprintf("record %d with some shared content and a tail %d", i, i*i*7919))
	}
	d, err := buildDictionary(samples, CompressionDefault)
	if err != nil {
		t.Skipf("no dictionary: %v", err)
	}
	c, err := sharedDictCodec(d, CompressionDefault)
	if err != nil {
		t.Fatal(err)
	}
	// Stand in for a collision: same key, different bytes behind it.
	forged := append([]byte(nil), d...)
	forged[len(forged)-1] ^= 1
	saved := c.dec.dict
	c.dec.dict = forged
	defer func() { c.dec.dict = saved }()
	got, err := sharedDictCodec(d, CompressionDefault)
	if err != nil {
		t.Fatal(err)
	}
	if got == c {
		t.Fatal("a colliding entry was returned for different bytes")
	}
}
