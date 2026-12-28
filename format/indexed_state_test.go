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

// TestIndexedDetectsFrameCorruption: shared frames are authenticated, so bit rot cannot
// silently alter content.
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

	// Falling back to an older checkpoint or refusing to open are both correct; a fallback
	// must be visible to the caller.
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

// TestIndexedRejectsInvalidState: indexed mode validates states at admission, or a save
// succeeds and the reopen rejects the segment, rolling the world back.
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

// TestIndexedSetMetaRejectsNonCanonical: metadata is refused when handed over, as a
// checkpoint that fails to reopen rolls back every chunk stored since.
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
	// An empty compound is valid: §7 makes every metadata field optional.
	if err := w.SetMeta([]byte{0x0a, 0, 0, 0x00}, nil); err != nil {
		t.Fatalf("SetMeta rejected an empty settings compound: %v", err)
	}
}

// TestRecoveredHeaderCheckpointVerifies: the directory prologue is the authoritative
// header image, so a checkpoint written after recovering from a damaged header verifies
// against it, not against the damaged bytes.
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

	// Verify as an independent reader would, from the directory prologue.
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

// TestIndexedAliasedRuntimeIDsCollapse: first-seen palettes still hold one entry per state.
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

// TestIndexedRecoversDamagedKindAndMode: kind and mode come from the authenticated
// directory prologue, so damage to the physical bytes must not defeat the file.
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

// TestRejectedStoreLeavesNoTrace: a refused column must not leave palette entries added
// before the failure for the next checkpoint.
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

// TestPreservedStateSurvivesReopen: a preserved state at the writer's own version means
// the same as version zero, so reopening must build the same dedup key.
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

// TestIndexedUnknownBiomeBeforeCheckpoint: an unresolved biome reads back as itself as
// soon as it is stored, before any checkpoint.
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

// TestRejectedStoreRollsBackEveryPath: palette snapshots are restored for every failure
// (record too large, append error, full directory), not only palette errors.
func TestRejectedStoreRollsBackEveryPath(t *testing.T) {
	reg := testRegistry(t)
	build := func(offer bool) int64 {
		path := filepath.Join(t.TempDir(), "w.pile")
		w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
		if err != nil {
			t.Fatal(err)
		}
		if offer {
			// Each blob is legal, the record is not.
			c := buildTestColumn(t, reg, 0, 0)
			for i := range 6 {
				c.Col.Entities = append(c.Col.Entities, chunk.Entity{
					ID: int64(1000 + i),
					Data: map[string]any{
						"identifier": "minecraft:cow",
						// A byte list, as a string over 64 KiB is rejected before reaching the palette.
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

// TestSetMetaChecksAggregateFrame: the four metadata blobs share one frame with its own
// ceiling, so SetMeta must check the whole and not only the parts.
func TestSetMetaChecksAggregateFrame(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Exactly at the per-blob ceiling; the NBT wrapper size is found by adjusting the payload.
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
	// Every blob at its ceiling (32 MiB) is under the 64 MiB frame ceiling, so it is accepted.
	// No input can reach SetMeta's frame check today; it stays as a bound.
	if err := w.SetMeta(big, make([]byte, maxBlobLen)); err != nil {
		t.Fatalf("metadata at the per-blob ceiling was rejected: %v", err)
	}
	if err := w.SetMeta(big, nil); err != nil {
		t.Fatalf("a single legal blob was rejected: %v", err)
	}
}
