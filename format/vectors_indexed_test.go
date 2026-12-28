package format

// The positive indexed-mode conformance vector. §5 makes indexed bytes
// history-dependent, so they are never compared: the vector is a checked-in file
// plus order-free claims about content and shape that any reader must reach (a
// dictionary frame, several palette segments, dead frames).
//
// Only -mkindexedvector regenerates it. That is not -update and is not gated by the
// freeze lock, since nothing byte-compares the file.

import (
	"bytes"
	"flag"
	"os"
	"slices"
	"testing"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

// mkIndexedVector regenerates indexed_full.pile; see the file comment.
var mkIndexedVector = flag.Bool("mkindexedvector", false,
	"rewrite testdata/vectors/indexed_full.pile (for a format revision only)")

const indexedFullVector = vectorDir + "/indexed_full.pile"

// vecIndexedRange is one section, to keep the file small.
var vecIndexedRange = cube.Range{0, 15}

// indexedFullFacts is what a reader must conclude from indexed_full.pile: content
// and shapes only, no offsets or append order.
var indexedFullFacts = struct {
	generation uint64
	// content is ContentHash of the recovered world re-encoded uncompressed. It is the
	// main claim.
	content uint64
	// positions is the set of columns the directory names, sorted; order is not claimed.
	positions [][2]int32
	// probe is one block to check by hand before trusting a hash.
	probeX, probeY, probeZ int
	probeBlock             string
}{
	generation: 3,
	content:    0x138060de51114925,
	positions: [][2]int32{
		{0, 0}, {0, 1}, {0, 2}, {0, 3}, {0, 4},
		{1, 0}, {1, 1}, {1, 2}, {1, 3}, {1, 4},
		{2, 0}, {2, 1}, {2, 2}, {2, 3},
		{3, 0}, {3, 1}, {3, 2}, {3, 3},
		{4, 0}, {4, 1}, {4, 2}, {4, 3},
	},
	probeX: 0, probeY: 0, probeZ: 0,
	probeBlock: "minecraft:bedrock",
}

// ---------------------------------------------------------------------------
// The check
// ---------------------------------------------------------------------------

// TestConformanceVectorIndexed reads the vector through an in-memory indexedFile, so
// the suite cannot modify the artefact.
func TestConformanceVectorIndexed(t *testing.T) {
	reg := testRegistry(t)
	file, err := os.ReadFile(indexedFullVector)
	if err != nil {
		t.Fatalf("%v (the vector is checked in; regenerate only for a format revision, with -mkindexedvector)", err)
	}
	w, err := openIndexedOn(&memFile{b: slices.Clone(file)}, "indexed_full.pile", reg, true)
	if err != nil {
		t.Fatalf("the positive indexed vector must open: %v", err)
	}
	defer w.Close()

	// The newest checkpoint must be adopted, not recovered around.
	if w.Recovered() {
		t.Error("the file opened by falling back to an older checkpoint; its newest one is intact")
	}
	if got := w.Generation(); got != indexedFullFacts.generation {
		t.Errorf("Generation = %d, want %d", got, indexedFullFacts.generation)
	}

	// Compared as a set.
	got := slices.Clone(w.Positions())
	slices.SortFunc(got, func(a, b [2]int32) int {
		if a[0] != b[0] {
			return int(a[0] - b[0])
		}
		return int(a[1] - b[1])
	})
	if !slices.Equal(got, indexedFullFacts.positions) {
		t.Errorf("positions =\n%v\nwant\n%v", got, indexedFullFacts.positions)
	}
	if n := w.ChunkCount(); n != len(indexedFullFacts.positions) {
		t.Errorf("ChunkCount = %d, want %d", n, len(indexedFullFacts.positions))
	}

	// A dictionary frame must be loaded or no record decodes.
	// vector reaches.
	if !w.HasDict() {
		t.Error("the vector carries a shared dictionary and the reader did not find one")
	}

	// Palette segments are cumulative; more than one checks concatenation order.
	if n := len(w.blockSegs); n < 2 {
		t.Errorf("the vector holds %d block palette segment(s); it is built to hold more than one", n)
	}

	// Dead frames: a reader must follow the directory, not scan frames.
	if r := w.GarbageRatio(); r <= 0 {
		t.Errorf("GarbageRatio = %v; the vector is built with superseded records in it", r)
	}

	// Failure means the §3.1 version overrides were not applied.
	unresolved, err := w.UnresolvedStates()
	if err != nil {
		t.Fatalf("UnresolvedStates: %v", err)
	}
	if len(unresolved) != 0 {
		t.Errorf("unresolved states in a vector whose palette is all vanilla: %v", unresolved)
	}

	// §7 blobs live in a meta frame here, so ReadMeta does not report them.
	settings, userData := w.Meta()
	wantSettings, wantUserData := vecIndexedMeta(t)
	for _, c := range []struct {
		name      string
		got, want []byte
	}{
		{"settings", settings, wantSettings},
		{"userData", userData, wantUserData},
	} {
		if !bytes.Equal(c.got, c.want) {
			t.Errorf("meta %s = %x, want %x", c.name, c.got, c.want)
		}
	}

	// One concrete, hand-checkable fact before the hash.
	col, err := w.Column(0, 0)
	if err != nil {
		t.Fatalf("Column(0,0): %v", err)
	}
	f := indexedFullFacts
	runtimeID := col.Col.Chunk.Block(uint8(f.probeX), int16(f.probeY), uint8(f.probeZ), 0)
	b, ok := reg.BlockByRuntimeID(runtimeID)
	if !ok {
		t.Fatalf("block at (%d,%d,%d) has unregistered runtime id %d", f.probeX, f.probeY, f.probeZ, runtimeID)
	}
	if name, _ := b.EncodeBlock(); name != f.probeBlock {
		t.Errorf("block at (%d,%d,%d) is %s, want %s", f.probeX, f.probeY, f.probeZ, name, f.probeBlock)
	}

	// The identity of the content, which is what a second implementation
	// checks its whole reader against.
	if h := vecIndexedContentHash(t, w, reg); h != f.content {
		t.Errorf("content identity = %#016x, want %#016x", h, f.content)
	}
}

// vecIndexedContentHash hashes an open world's content as an uncompressed solid file.
func vecIndexedContentHash(t *testing.T, w *IndexedWorld, reg world.BlockRegistry) uint64 {
	t.Helper()
	settings, userData := w.Meta()
	d := &WorldData{
		Settings: settings, UserData: userData,
	}
	for _, k := range w.Positions() {
		c, err := w.Column(k[0], k[1])
		if err != nil {
			t.Fatal(err)
		}
		d.Columns = append(d.Columns, c)
	}
	var buf bytes.Buffer
	if err := WriteWorld(&buf, d, reg, vecPlain); err != nil {
		t.Fatal(err)
	}
	h, err := ContentHash(buf.Bytes(), reg)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// ---------------------------------------------------------------------------
// The generator
// ---------------------------------------------------------------------------

// vecIndexedMeta is the §7 metadata the vector carries in its meta frame.
func vecIndexedMeta(t *testing.T) (settings, userData []byte) {
	t.Helper()
	settings, err := marshalNBT(map[string]any{
		"name": "indexed vector", "time": int64(6000), "difficulty": int32(1),
	})
	if err != nil {
		t.Fatal(err)
	}
	return settings, []byte("indexed-world-user-data")
}

// vecIndexedColumn builds column i. Near-identical bodies give dictionary training
// material, and twenty clear the 64 KiB minimum the trainer needs.
func vecIndexedColumn(t *testing.T, reg world.BlockRegistry, i int32, extra ...uint32) Column {
	t.Helper()
	ch := chunk.New(reg, vecIndexedRange)
	pal := append([]uint32{rid(t, reg, block.Stone{}), rid(t, reg, block.Dirt{})}, extra...)
	seed := uint32(0x9e3779b9)
	for x := range uint8(16) {
		for z := range uint8(16) {
			for y := int16(0); y <= 15; y++ {
				seed = seed*1664525 + 1013904223
				ch.SetBlock(x, y, z, 0, pal[(seed>>16)%uint32(len(pal))])
			}
		}
	}
	// The per-column stamp, and the block the probe fact names for i == 0.
	ch.SetBlock(uint8(i%16), int16(i%16), uint8((i/16)%16), 0, rid(t, reg, block.Bedrock{}))
	return Column{X: i % 5, Z: i / 5, Col: &chunk.Column{Chunk: ch}}
}

// TestMakeIndexedVector writes indexed_full.pile only with -mkindexedvector.
func TestMakeIndexedVector(t *testing.T) {
	if !*mkIndexedVector {
		t.Skip("pass -mkindexedvector to rewrite the indexed vector (format revisions only)")
	}
	reg := testRegistry(t)
	path := indexedFullVector
	_ = os.Remove(path)

	w, err := CreateIndexed(path, reg, Options{Compression: CompressionDefault})
	if err != nil {
		t.Fatal(err)
	}
	settings, userData := vecIndexedMeta(t)
	if err := w.SetMeta(settings, userData); err != nil {
		t.Fatal(err)
	}
	// Twenty columns, then a checkpoint.
	for i := range int32(20) {
		if err := w.Store(vecIndexedColumn(t, reg, i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	// Rewrite five, leaving dead frames.
	still := rid(t, reg, block.Water{Depth: 8, Still: true})
	for i := range int32(5) {
		if err := w.Store(vecIndexedColumn(t, reg, i, still)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	// Compaction trains a dictionary and folds the palettes into one segment.
	if err := w.Compact(); err != nil {
		t.Fatal(err)
	}
	// New state after compaction gives a second block segment and a dead frame.
	flowing := rid(t, reg, block.Water{Depth: 4, Still: false})
	for _, i := range []int32{20, 21, 3} {
		if err := w.Store(vecIndexedColumn(t, reg, i, still, flowing)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// Log the facts to fill in the constants above.
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r, err := openIndexedOn(&memFile{b: slices.Clone(file)}, path, reg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	pos := slices.Clone(r.Positions())
	slices.SortFunc(pos, func(a, b [2]int32) int {
		if a[0] != b[0] {
			return int(a[0] - b[0])
		}
		return int(a[1] - b[1])
	})
	t.Logf("%s: %d bytes, generation %d, %d columns, dict=%v, segments=%d, garbage=%.3f",
		path, len(file), r.Generation(), r.ChunkCount(), r.HasDict(), len(r.blockSegs), r.GarbageRatio())
	t.Logf("content identity %#016x", vecIndexedContentHash(t, r, reg))
	t.Logf("positions %v", pos)
}
