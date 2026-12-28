package format

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

// TestIndexedDetectsFrameCorruption: a shared frame must be authenticated, so
// bit rot in a palette segment or the metadata cannot silently alter content.
func TestIndexedDetectsFrameCorruption(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "auth.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Store(buildTestColumn(t, reg, 0, 0)); err != nil {
		t.Fatal(err)
	}
	settings, _ := marshalNBT(map[string]any{"name": "abc"})
	if err := w.SetMeta(settings, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	idx := bytes.Index(raw, []byte("abc"))
	if idx < 0 {
		t.Fatal("metadata not found in the uncompressed file")
	}
	raw[idx] = 'z'
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	// The newest checkpoint references a frame that no longer matches its
	// hash. Serving the altered value would be the failure; falling back to
	// an older complete checkpoint (or refusing to open) is correct, and the
	// fallback must be visible to the caller.
	r, err := OpenIndexed(path, reg, true)
	if err != nil {
		return // refused outright: also acceptable
	}
	defer r.Close()
	_, ud := r.Meta()
	if string(ud) == "zbc" {
		t.Fatal("a corrupted metadata frame was served as valid")
	}
	if !r.Recovered() {
		t.Fatal("fell back to an older checkpoint without reporting it")
	}
}

// TestIndexedRejectsInvalidState: solid mode validates states when it
// finalizes its palette. Indexed mode appends as it goes and has no such
// moment, so the same rules apply at admission: without them a save succeeds
// and the reopen rejects the segment, rolling the world back.
func TestIndexedRejectsInvalidState(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	props := make(map[string]any, 65)
	for i := range 65 {
		props[fmt.Sprintf("p%02d", i)] = int32(i)
	}
	c := buildTestColumn(t, reg, 0, 0)
	c.Col.Chunk.SetBlock(0, -64, 0, 0, placeholderRid(reg))
	c.UnknownStates = []BlockState{{Name: "audit:toowide", Properties: props, Version: 1}}
	c.Unknown = []UnknownBlock{{Section: -4, Layer: 0, Index: 0, State: 0}}
	if err := w.Store(c); err == nil {
		t.Fatal("a state with 65 properties was admitted to an indexed palette")
	}
}

// TestIndexedSetMetaRejectsNonCanonical: a checkpoint that fails to reopen
// rolls the world back to an older one, losing every chunk stored since, so
// metadata has to be refused at the point it is handed over.
func TestIndexedSetMetaRejectsNonCanonical(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	// Keys out of order: structurally sound, but not canonical.
	bad := []byte{0x0a, 0, 0,
		0x01, 1, 0, 'b', 1,
		0x01, 1, 0, 'a', 1,
		0x00}
	if err := w.SetMeta(bad, nil); err == nil {
		t.Fatal("SetMeta accepted a settings blob the reader rejects")
	}
	// An empty compound is valid: §7 makes every metadata field optional and
	// fixes only the spelling of the ones that are present.
	if err := w.SetMeta([]byte{0x0a, 0, 0, 0x00}, nil); err != nil {
		t.Fatalf("SetMeta rejected an empty settings compound: %v", err)
	}
}

// TestRecoveredHeaderCheckpointVerifies: the directory prologue is the
// authoritative header image, so a checkpoint written after recovering from a
// damaged physical header must verify against that image. Hashing the damaged
// bytes instead would tie the world to its own corruption: repairing the
// header, or opening it with a reader that trusts the prologue, would
// invalidate the newest checkpoint and roll back everything stored since.
func TestRecoveredHeaderCheckpointVerifies(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Store(buildTestColumn(t, reg, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// Damage the header's block version, which the directory also records.
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	file[12] ^= 0xff
	if err := os.WriteFile(path, file, 0o644); err != nil {
		t.Fatal(err)
	}

	w, err = OpenIndexed(path, reg, false)
	if err != nil {
		t.Fatalf("a world with a damaged header must still open: %v", err)
	}
	if err := w.Store(buildTestColumn(t, reg, 1, 0)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// Verify the newest checkpoint the way an independent reader would: from
	// the directory prologue, not from the bytes on disk at offset 0.
	file, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	footer := file[len(file)-footerSize:]
	want := binary.LittleEndian.Uint64(footer[0:8])
	dirOff := binary.LittleEndian.Uint64(footer[8:16])
	dirLen := binary.LittleEndian.Uint64(footer[16:24])
	frame := file[dirOff : dirOff+dirLen]
	img, ok := prologueHeaderImage(frame)
	if !ok {
		t.Fatal("the directory prologue is unreadable")
	}
	if got := checkpointHash(img, frame, footer[8:]); got != want {
		t.Fatalf("checkpoint written after recovery does not verify against the "+
			"directory prologue: got %016x, want %016x", got, want)
	}
}

// TestIndexedAliasedRuntimeIDsCollapse: indexed palettes are first-seen order,
// but "one entry per unique state" is not waived by that.
func TestIndexedAliasedRuntimeIDsCollapse(t *testing.T) {
	reg := newAliasRegistry(testRegistry(t))
	twin := reg.alias - 1
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	ch := chunk.New(reg, cube.Range{-64, 319})
	ch.SetBlock(0, -64, 0, 0, twin)
	ch.SetBlock(1, -64, 0, 0, reg.alias)
	if err := w.Store(Column{X: 0, Z: 0, Col: &chunk.Column{Chunk: ch}}); err != nil {
		t.Fatal(err)
	}
	got, err := w.Column(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := got.Col.Chunk.Block(0, -64, 0, 0), got.Col.Chunk.Block(1, -64, 0, 0); a != b {
		t.Fatalf("aliased states resolved to different blocks %d and %d", a, b)
	}
	if n := got.Col.Chunk.Sub()[0].Layers()[0].Palette().Len(); n != 2 {
		// air plus the one merged state
		t.Fatalf("section palette has %d entries, want 2: the aliases did not merge", n)
	}
}

// TestIndexedRecoversDamagedKindAndMode: only the magic and version have to
// survive in the physical header. Kind and mode are carried by the directory
// prologue, which the checkpoint hash authenticates, so damage to the physical
// bytes must not defeat a file that is otherwise intact.
func TestIndexedRecoversDamagedKindAndMode(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Store(buildTestColumn(t, reg, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	file[6] = KindStructure // kind
	file[7] = ModeSolid     // mode
	if err := os.WriteFile(path, file, 0o644); err != nil {
		t.Fatal(err)
	}

	w, err = OpenIndexed(path, reg, true)
	if err != nil {
		t.Fatalf("a damaged physical kind and mode defeated recovery: %v", err)
	}
	defer w.Close()
	if !w.HeaderDamaged() {
		t.Fatal("the damaged physical header was not reported")
	}
	if w.ChunkCount() != 1 {
		t.Fatalf("recovered chunks = %d, want 1", w.ChunkCount())
	}
}

// TestRejectedStoreLeavesNoTrace: resolving a column appends to the palettes
// as it goes, and the first entry that cannot be admitted is only reported
// afterwards. Entries added before it are valid but unreferenced, and would
// still reach the next checkpoint, so a world that refused a column would not
// encode like a world that never saw one.
func TestRejectedStoreLeavesNoTrace(t *testing.T) {
	reg := testRegistry(t)
	build := func(offer bool) int64 {
		path := filepath.Join(t.TempDir(), "w.pile")
		w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
		if err != nil {
			t.Fatal(err)
		}
		if offer {
			props := make(map[string]any, 65)
			for i := range 65 {
				props[fmt.Sprintf("p%02d", i)] = int32(i)
			}
			c := buildTestColumn(t, reg, 0, 0)
			c.Col.Chunk.SetBlock(0, -64, 0, 0, placeholderRid(reg))
			c.UnknownStates = []BlockState{{Name: "audit:toowide", Properties: props, Version: 1}}
			c.Unknown = []UnknownBlock{{Section: -4, Layer: 0, Index: 0, State: 0}}
			if err := w.Store(c); err == nil {
				t.Fatal("the invalid column was accepted")
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return st.Size()
	}
	if refused, untouched := build(true), build(false); refused != untouched {
		t.Fatalf("a refused Store left %d bytes behind: %d vs %d for an untouched world",
			refused-untouched, refused, untouched)
	}
}

// TestPreservedStateSurvivesReopen: a preserved state expressed at the
// writer's own version means the same as one expressed at no version in
// particular. Loading a segment and admitting a new entry must therefore build
// the same dedup key, or reopening a file and storing an unchanged column
// appends a second copy of a state the palette already holds.
func TestPreservedStateSurvivesReopen(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	col := func() Column {
		c := buildTestColumn(t, reg, 0, 0)
		c.Col.Chunk.SetBlock(0, -64, 0, 0, placeholderRid(reg))
		c.UnknownStates = []BlockState{{Name: "audit:current", Version: writeBlockVersion}}
		c.Unknown = []UnknownBlock{{Section: -4, Layer: 0, Index: 0, State: 0}}
		return c
	}
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Store(col()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	w, err = OpenIndexed(path, reg, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := w.Column(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Store(got); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	v, err := OpenIndexed(path, reg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	states, err := v.UnresolvedStates()
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 {
		t.Fatalf("palette holds %d unresolved states after a reopen and store, want 1: %v",
			len(states), states)
	}
}

// TestIndexedUnknownBiomeBeforeCheckpoint: an unresolved biome has to be
// readable as itself the moment it is stored. Establishing the mapping only
// once the segment had been written and loaded back meant a read and rewrite
// in between replaced it with the fallback.
func TestIndexedUnknownBiomeBeforeCheckpoint(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	ch := chunk.New(reg, cube.Range{-64, 319})
	ch.SetBlock(0, -64, 0, 0, stone)
	plains := fallbackBiomeID()
	for x := range uint8(16) {
		for z := range uint8(16) {
			for y := int16(-64); y < -48; y++ {
				ch.SetBiome(x, y, z, plains)
			}
		}
	}
	if err := w.Store(Column{X: 0, Z: 0, Col: &chunk.Column{Chunk: ch},
		UnknownBiomeNames: []string{"audit:unknown"},
		UnknownBiomes:     []UnknownBlock{{Section: -4, Index: WholeStorage, State: 0}},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := w.Column(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.UnknownBiomes) == 0 {
		t.Fatal("a preserved biome read back before checkpointing lost its sidecar")
	}
	if len(got.UnknownBiomeNames) == 0 || got.UnknownBiomeNames[got.UnknownBiomes[0].State] != "audit:unknown" {
		t.Fatalf("the preserved name did not come back: %v", got.UnknownBiomeNames)
	}
}

// TestRejectedStoreRollsBackEveryPath: the palette snapshot was restored only
// when the palette itself reported the error. A record too large to write, a
// frame that will not append and a full directory all leave the same
// unreferenced entries behind, and they would still reach the next checkpoint.
func TestRejectedStoreRollsBackEveryPath(t *testing.T) {
	reg := testRegistry(t)
	build := func(offer bool) int64 {
		path := filepath.Join(t.TempDir(), "w.pile")
		w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
		if err != nil {
			t.Fatal(err)
		}
		if offer {
			// Six blobs just under the per-blob ceiling: each is legal, the
			// record they make is not.
			c := buildTestColumn(t, reg, 0, 0)
			for i := range 6 {
				c.Col.Entities = append(c.Col.Entities, chunk.Entity{
					ID: int64(1000 + i),
					Data: map[string]any{
						"identifier": "minecraft:cow",
						// A byte list, not a string: strings are capped at
						// 64 KiB, so a string payload is rejected during
						// extraction and never reaches the palette at all.
						"pad": make([]byte, 12<<20),
					},
				})
			}
			if err := w.Store(c); err == nil {
				t.Fatal("an oversized record was accepted")
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return st.Size()
	}
	if refused, untouched := build(true), build(false); refused != untouched {
		t.Fatalf("a Store rejected past the palette left %d bytes behind: %d vs %d",
			refused-untouched, refused, untouched)
	}
}

// TestSetMetaChecksAggregateFrame: the four metadata blobs share one frame,
// and the frame has its own ceiling. Checking only the parts leaves SetMeta
// reporting success and every later checkpoint failing, which is the rollback
// this call exists to prevent.
func TestSetMetaChecksAggregateFrame(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Four blobs, each just inside the per-blob ceiling, together past the
	// frame ceiling. Only the opaque one can be arbitrary bytes; the rest are
	// canonical compounds padded with an unlisted byte array.
	// Exactly at the per-blob ceiling. The NBT wrapper's size is not worth
	// predicting, so the payload is adjusted until the blob lands.
	pad := func() []byte {
		payload := maxBlobLen - 32
		for range 4 {
			b, err := marshalNBT(map[string]any{"pad": make([]byte, payload)})
			if err != nil {
				t.Fatal(err)
			}
			if len(b) == maxBlobLen {
				return b
			}
			payload += maxBlobLen - len(b)
		}
		t.Fatal("could not size a blob to the ceiling")
		return nil
	}
	big := pad()
	// Every blob at its ceiling, which is the largest metadata a caller can
	// hand SetMeta at all: twice 16 MiB is 32, under the 64 MiB frame ceiling,
	// so it has to be accepted.
	//
	// This used to be the case that proved the frame ceiling rejects what the
	// per-blob rules let through -- with four blobs, 64 MiB was reachable.
	// Removing the border took the maximum to 48 MiB and removing the markers
	// took it to 32, leaving the frame check in SetMeta with no input that can
	// reach it. It is kept as a bound rather than deleted as enforcement,
	// because metaFrameLen also counts the length prefixes and a later field
	// would make it live again; what is gone is any way to test it from here.
	if err := w.SetMeta(big, make([]byte, maxBlobLen)); err != nil {
		t.Fatalf("metadata at the per-blob ceiling was rejected: %v", err)
	}
	if err := w.SetMeta(big, nil); err != nil {
		t.Fatalf("a single legal blob was rejected: %v", err)
	}
}
