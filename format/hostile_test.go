package format

// The hostile-input matrix for readers: no allocation sized from unvalidated input,
// no integer wrap before a bounds check, no unbounded loop. Every case asserts no
// panic, no hang, an error wrapping ErrCorrupt where one is due, and bounded allocation.
//
// A count check against the remaining bytes is not sufficient, since some declared
// values cost far more to decode than to write; TestHostileAllocationCeilings covers that.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

// ---------------------------------------------------------------------------
// File assembly
// ---------------------------------------------------------------------------

// hostileBlockVersion is a non-zero blockVersion, which §2.1 requires.
const hostileBlockVersion = 17959425

// hostileSeal wraps a body in a header and authenticated footer. compress stores
// the body as a zstd frame, so a large body can come from a small file.
func hostileSeal(kind uint8, body []byte, compress bool) []byte {
	flags := uint32(FlagUncompressed)
	stored := body
	if compress {
		flags = 0
		stored = compressBody(body, CompressionBest, false)
	}
	hdr := &writer{}
	hdr.raw(headerMagic[:])
	hdr.u16(Version)
	hdr.u8(kind)
	hdr.u8(ModeSolid)
	hdr.u32(flags)
	hdr.i32(hostileBlockVersion)
	tail := &writer{}
	tail.u64(0)
	tail.u64(0)
	tail.u64(0)
	tail.u64(0)
	tail.raw(footerMagic[:])
	ftr := &writer{}
	ftr.u64(checkpointHash(hdr.bytes(), stored, tail.bytes()))
	ftr.raw(tail.bytes())
	out := make([]byte, 0, headerSize+len(stored)+footerSize)
	out = append(out, hdr.bytes()...)
	out = append(out, stored...)
	return append(out, ftr.bytes()...)
}

// hostileWorldBody returns the uncompressed body of a small world carrying every
// field the format defines for a solid world.
func hostileWorldBody(t testing.TB, reg world.BlockRegistry) []byte {
	t.Helper()
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	water, _ := reg.StateToRuntimeID("minecraft:water", map[string]any{"liquid_depth": int32(0)})
	var cols []Column
	for _, pos := range [][2]int32{{0, 0}, {1, 0}} {
		ch := chunk.New(reg, cube.Range{0, 15})
		ch.SetBlock(0, 0, 0, 0, stone)
		ch.SetBlock(1, 0, 0, 0, water)
		ch.SetBlock(1, 0, 0, 1, water)
		ch.SetBiome(0, 0, 0, 1)
		col := &chunk.Column{Chunk: ch}
		col.BlockEntities = append(col.BlockEntities, chunk.BlockEntity{
			Pos:  cube.Pos{int(pos[0]) * 16, 0, int(pos[1]) * 16},
			Data: map[string]any{"id": "minecraft:chest"},
		})
		col.Entities = append(col.Entities, chunk.Entity{
			ID: 7, Data: map[string]any{"UniqueID": int64(7), "identifier": "minecraft:pig"},
		})
		col.ScheduledBlocks = append(col.ScheduledBlocks, chunk.ScheduledBlockUpdate{
			Pos: cube.Pos{int(pos[0]) * 16, 0, int(pos[1]) * 16}, Block: stone, Tick: 3,
		})
		cols = append(cols, Column{X: pos[0], Z: pos[1], Col: col, UserData: []byte{1, 2, 3}})
	}
	d := &WorldData{
		Columns:  cols,
		Settings: mustNBT(t, map[string]any{"name": "hostile"}),
		UserData: []byte{9},
	}
	var buf bytes.Buffer
	if err := WriteWorld(&buf, d, reg, Options{Compression: CompressionNone}); err != nil {
		t.Fatal(err)
	}
	f := buf.Bytes()
	return append([]byte(nil), f[headerSize:len(f)-footerSize]...)
}

// hostileStructureBody returns the uncompressed body of a small structure with
// a populated cell, a block entity and an entity.
func hostileStructureBody(t testing.TB, reg world.BlockRegistry) []byte {
	t.Helper()
	s, err := NewStructureData([3]int32{18, 18, 18})
	if err != nil {
		t.Fatal(err)
	}
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	cell := chunk.NewSubChunk(reg.AirRuntimeID())
	cell.SetBlock(1, 2, 3, 0, stone)
	s.Cells[0] = cell
	s.BlockEntities = append(s.BlockEntities, StructureBlockEntity{
		Pos: [3]int32{1, 2, 3}, Data: map[string]any{"id": "minecraft:chest"},
	})
	s.Entities = append(s.Entities, map[string]any{"identifier": "minecraft:pig"})
	s.UserData = []byte{4, 5}
	var buf bytes.Buffer
	if err := WriteStructure(&buf, s, reg, Options{Compression: CompressionNone}); err != nil {
		t.Fatal(err)
	}
	f := buf.Bytes()
	return append([]byte(nil), f[headerSize:len(f)-footerSize]...)
}

func mustNBT(t testing.TB, m map[string]any) []byte {
	t.Helper()
	b, err := marshalNBT(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ---------------------------------------------------------------------------
// Truncation
// ---------------------------------------------------------------------------

// TestHostileTruncation cuts a complete body at every byte offset, re-seals it so
// the hash does not mask the cut, and drives every solid entry point over it: each
// must return without panic or hang, and refuse every proper prefix.
func TestHostileTruncation(t *testing.T) {
	reg := testRegistry(t)
	// whole means the reader consumes the entire body, so every proper prefix must be
	// refused. ReadMeta and UnresolvedStates stop early by design (§9).
	cases := []struct {
		name  string
		kind  uint8
		whole bool
		body  []byte
		read  func(file []byte) error
	}{
		{"world/ReadWorld", KindWorld, true, hostileWorldBody(t, reg), func(f []byte) error {
			_, err := ReadWorld(f, reg)
			return err
		}},
		{"world/ReadMeta", KindWorld, false, hostileWorldBody(t, reg), func(f []byte) error {
			_, err := ReadMeta(f)
			return err
		}},
		{"world/UnresolvedStates", KindWorld, false, hostileWorldBody(t, reg), func(f []byte) error {
			_, err := UnresolvedStates(f, reg)
			return err
		}},
		{"structure/ReadStructure", KindStructure, true, hostileStructureBody(t, reg), func(f []byte) error {
			_, err := ReadStructure(f, reg)
			return err
		}},
		{"structure/ReadMeta", KindStructure, false, hostileStructureBody(t, reg), func(f []byte) error {
			_, err := ReadMeta(f)
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := c.read(hostileSeal(c.kind, c.body, false)); err != nil {
				t.Fatalf("the complete body was rejected: %v", err)
			}
			shortest := -1
			for cut := range len(c.body) {
				err := c.read(hostileSeal(c.kind, c.body[:cut], false))
				if err == nil {
					if c.whole {
						t.Fatalf("a body truncated to %d of %d bytes was accepted", cut, len(c.body))
					}
					if shortest < 0 {
						shortest = cut
					}
					continue
				}
				if shortest >= 0 {
					t.Fatalf("a body truncated to %d bytes was refused although %d bytes sufficed", cut, shortest)
				}
				requireCleanRejection(t, fmt.Sprintf("cut at %d", cut), err)
			}
			if !c.whole && shortest < 0 {
				t.Fatal("a partial reader refused every prefix, so nothing was exercised past the cut")
			}
		})
	}
}

// requireCleanRejection asserts that a rejection is a decode error and not
// something that escaped from a runtime bounds check or an allocator.
func requireCleanRejection(t *testing.T, what string, err error) {
	t.Helper()
	if errors.Is(err, ErrCorrupt) || errors.Is(err, ErrChecksum) ||
		errors.Is(err, ErrUnknownFlags) || errors.Is(err, ErrUnsupportedMode) ||
		errors.Is(err, ErrUnsupportedVersion) {
		return
	}
	// NBT decoder and block upgrader errors are still clean returns; a runtime error
	// (bad index, wrapped size) is not.
	if strings.HasPrefix(err.Error(), "runtime error") {
		t.Fatalf("%s: rejected by the runtime, not by the decoder: %v", what, err)
	}
}

// TestHostileIndexedTruncation truncates an indexed file at every byte offset. §5.6
// recovery lets most prefixes open, so OpenIndexed only has to return and whatever
// opens must read to the end without panicking.
func TestHostileIndexedTruncation(t *testing.T) {
	reg := testRegistry(t)
	full := hostileIndexedFile(t, reg)
	p := filepath.Join(t.TempDir(), "trunc.pile")
	for cut := range len(full) + 1 {
		if err := os.WriteFile(p, full[:cut], 0o644); err != nil {
			t.Fatal(err)
		}
		hostileOpenAndDrain(t, p, reg)
	}
}

// hostileOpenAndDrain opens a file as an indexed world and reads everything it
// exposes. Errors are expected; returning at all is the assertion.
func hostileOpenAndDrain(t *testing.T, path string, reg world.BlockRegistry) {
	t.Helper()
	w, err := OpenIndexed(path, reg, true)
	if err != nil {
		return
	}
	defer func() { _ = w.Close() }()
	for _, k := range w.Positions() {
		_, _ = w.Column(k[0], k[1])
	}
	_, _ = w.UnresolvedStates()
	w.Meta()
}

// hostileIndexedFile writes a small indexed world with two checkpoints, so
// truncating it exercises the recovery path as well as the parse.
func hostileIndexedFile(t testing.TB, reg world.BlockRegistry) []byte {
	t.Helper()
	p := filepath.Join(t.TempDir(), "src.pile")
	w, err := CreateIndexed(p, reg, Options{Compression: CompressionDefault})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Store(buildTestColumn(t, reg, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := w.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := w.Store(buildTestColumn(t, reg, 1, 0)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ---------------------------------------------------------------------------
// Counts at 0, 1, max and max+1
// ---------------------------------------------------------------------------

// hostileCount is one count field driven at its boundaries. The decoder must return
// cleanly for every value and reject max+1 for the limit, not for running out of input.
type hostileCount struct {
	name string
	max  uint64
	// body returns a complete body with the count set to v.
	body func(v uint64) []byte
	kind uint8
	read func(file []byte, reg world.BlockRegistry) error
}

// hostileMetaPrefix writes the four meta blobs a solid body opens with.
func hostileMetaPrefix(w *writer) {
	w.blob(nil)
	w.blob(nil)
}

// hostileEmptyPalettes writes an empty block palette (entries and overrides)
// and an empty biome palette.
func hostileEmptyPalettes(w *writer) {
	w.uvarint(0)
	w.uvarint(0)
	w.uvarint(0)
}

func hostileReadWorld(f []byte, reg world.BlockRegistry) error {
	_, err := ReadWorld(f, reg)
	return err
}

func hostileReadStructure(f []byte, reg world.BlockRegistry) error {
	_, err := ReadStructure(f, reg)
	return err
}

func hostileReadMeta(f []byte, _ world.BlockRegistry) error {
	_, err := ReadMeta(f)
	return err
}

func hostileCounts() []hostileCount {
	return []hostileCount{
		{
			name: "solid/chunk records", max: maxChunks, kind: KindWorld, read: hostileReadWorld,
			body: func(v uint64) []byte {
				w := &writer{}
				hostileMetaPrefix(w)
				hostileEmptyPalettes(w)
				w.uvarint(0) // blob table
				w.uvarint(v)
				return w.bytes()
			},
		},
		{
			name: "solid/blob table", max: maxBlobs, kind: KindWorld, read: hostileReadWorld,
			body: func(v uint64) []byte {
				w := &writer{}
				hostileMetaPrefix(w)
				hostileEmptyPalettes(w)
				w.uvarint(v)
				return w.bytes()
			},
		},
		{
			name: "solid/block palette", max: maxPalette, kind: KindWorld, read: hostileReadWorld,
			body: func(v uint64) []byte {
				w := &writer{}
				hostileMetaPrefix(w)
				w.uvarint(v)
				return w.bytes()
			},
		},
		{
			name: "solid/biome palette", max: maxPalette, kind: KindWorld, read: hostileReadWorld,
			body: func(v uint64) []byte {
				w := &writer{}
				hostileMetaPrefix(w)
				w.uvarint(0)
				w.uvarint(0)
				w.uvarint(v)
				return w.bytes()
			},
		},
		{
			name: "solid/string length", max: maxStringLen, kind: KindWorld, read: hostileReadWorld,
			body: func(v uint64) []byte {
				w := &writer{}
				hostileMetaPrefix(w)
				w.uvarint(1) // one palette entry
				w.uvarint(v) // its name's length
				return w.bytes()
			},
		},
		{
			name: "solid/blob length", max: maxBlobLen, kind: KindWorld, read: hostileReadMeta,
			body: func(v uint64) []byte {
				w := &writer{}
				w.uvarint(v) // the settings blob's length
				return w.bytes()
			},
		},
		{
			name: "solid/state properties", max: 64, kind: KindWorld, read: hostileReadWorld,
			body: func(v uint64) []byte {
				w := &writer{}
				hostileMetaPrefix(w)
				w.uvarint(1)
				w.str("minecraft:stone")
				w.uvarint(v)
				return w.bytes()
			},
		},
		{
			name: "solid/sections per chunk", max: maxSectionCnt, kind: KindWorld, read: hostileReadWorld,
			body: func(v uint64) []byte {
				w := &writer{}
				hostileMetaPrefix(w)
				hostileEmptyPalettes(w)
				w.uvarint(0) // blob table
				w.uvarint(1) // one record
				w.svarint(0)
				w.svarint(0)
				w.svarint(0) // minSection
				w.uvarint(v)
				return w.bytes()
			},
		},
		{
			name: "solid/layers per section", max: maxLayers, kind: KindWorld, read: hostileReadWorld,
			body: func(v uint64) []byte {
				w := &writer{}
				hostileMetaPrefix(w)
				hostileEmptyPalettes(w)
				w.uvarint(0)
				w.uvarint(1)
				w.svarint(0)
				w.svarint(0)
				w.svarint(0)
				w.uvarint(1) // one section
				w.u8(1)      // present
				w.uvarint(v) // its layer count
				return w.bytes()
			},
		},
		{
			name: "solid/block entities", max: maxPerChunk, kind: KindWorld, read: hostileReadWorld,
			body: hostilePerChunkBody(0),
		},
		{
			name: "solid/entities", max: maxPerChunk, kind: KindWorld, read: hostileReadWorld,
			body: hostilePerChunkBody(1),
		},
		{
			name: "solid/scheduled ticks", max: maxPerChunk, kind: KindWorld, read: hostileReadWorld,
			body: hostilePerChunkBody(2),
		},
		{
			name: "solid/section palette", max: 1 << 16, kind: KindWorld, read: hostileReadWorld,
			body: func(v uint64) []byte {
				w := &writer{}
				hostileMetaPrefix(w)
				hostileEmptyPalettes(w)
				w.uvarint(1) // one blob in the table
				w.uvarint(v) // its local palette count
				return w.bytes()
			},
		},
		{
			name: "structure/size per axis", max: maxStructureSize, kind: KindStructure, read: hostileReadStructure,
			body: func(v uint64) []byte {
				w := &writer{}
				hostileMetaPrefix(w)
				hostileEmptyPalettes(w)
				w.uvarint(0) // blob table
				w.uvarint(v)
				w.uvarint(1)
				w.uvarint(1)
				return w.bytes()
			},
		},
		{
			name: "structure/block entities", max: maxPerChunk, kind: KindStructure, read: hostileReadStructure,
			body: func(v uint64) []byte {
				w := &writer{}
				hostileMetaPrefix(w)
				hostileEmptyPalettes(w)
				w.uvarint(0) // blob table
				w.uvarint(1) // size
				w.uvarint(1)
				w.uvarint(1)
				w.svarint(0) // origin
				w.svarint(0)
				w.svarint(0)
				w.u8(0)      // cell presence: the one cell is absent
				w.uvarint(v) // block entity count
				return w.bytes()
			},
		},
		{
			name: "structure/entities", max: maxPerChunk, kind: KindStructure, read: hostileReadStructure,
			body: func(v uint64) []byte {
				w := &writer{}
				hostileMetaPrefix(w)
				hostileEmptyPalettes(w)
				w.uvarint(0)
				w.uvarint(1)
				w.uvarint(1)
				w.uvarint(1)
				w.svarint(0)
				w.svarint(0)
				w.svarint(0)
				w.u8(0)
				w.uvarint(0) // no block entities
				w.uvarint(v)
				return w.bytes()
			},
		},
	}
}

// hostilePerChunkBody returns a builder for one of the three per-chunk
// collection counts (0 = block entities, 1 = entities, 2 = scheduled ticks),
// each of which follows the section data of a single empty record.
func hostilePerChunkBody(which int) func(uint64) []byte {
	return func(v uint64) []byte {
		w := &writer{}
		hostileMetaPrefix(w)
		hostileEmptyPalettes(w)
		w.uvarint(0) // blob table
		w.uvarint(1) // one record
		w.svarint(0)
		w.svarint(0)
		w.svarint(0)
		w.uvarint(1) // one section
		w.u8(0)      // no block sections present
		w.u8(0)      // no biome sections present
		for i := range 3 {
			switch {
			case i == which:
				w.uvarint(v)
				return w.bytes()
			case i == 2:
				// The chunk tick precedes the scheduled update count.
				w.svarint(0)
				w.uvarint(0)
			default:
				w.uvarint(0)
			}
		}
		return w.bytes()
	}
}

// hostileIndexedCounts covers the counts inside a directory frame, which carries its
// own prologue and is authenticated by the footer.
type hostileIndexedCount struct {
	name string
	max  uint64
	// complete says a zero count makes a whole valid directory (an empty world), which must open.
	complete bool
	body     func(v uint64) []byte
}

func hostileIndexedCounts() []hostileIndexedCount {
	prologue := func(w *writer) {
		w.u8(KindWorld)
		w.u8(ModeIndexed)
		w.u32(0)
		w.u32(hostileBlockVersion)
		for range 2 { // meta and dictionary references, both absent
			w.uvarint(0)
			w.uvarint(0)
			w.u64(0)
		}
	}
	return []hostileIndexedCount{
		{
			name: "indexed/palette segments", max: 1 << 20,
			body: func(v uint64) []byte {
				w := &writer{}
				prologue(w)
				w.uvarint(v)
				return w.bytes()
			},
		},
		{
			name: "indexed/directory entries", max: maxDirEntries, complete: true,
			body: func(v uint64) []byte {
				w := &writer{}
				prologue(w)
				w.uvarint(0) // block palette segments
				w.uvarint(0) // biome palette segments
				w.uvarint(v)
				return w.bytes()
			},
		},
	}
}

// TestHostileIndexedCountBoundaries drives OpenIndexed over the same boundaries. A
// directory that does not parse leaves no checkpoint, so each must fail by returning.
func TestHostileIndexedCountBoundaries(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	for _, c := range hostileIndexedCounts() {
		t.Run(c.name, func(t *testing.T) {
			for _, v := range []uint64{0, 1, c.max, c.max + 1} {
				p := filepath.Join(dir, "c.pile")
				if err := os.WriteFile(p, hostileSealDirectory(c.body(v)), 0o644); err != nil {
					t.Fatal(err)
				}
				w, err := OpenIndexed(p, reg, true)
				if err == nil {
					_ = w.Close()
					if c.complete && v == 0 {
						continue // an empty directory is a fresh world
					}
					t.Fatalf("a directory truncated after a count of %d opened", v)
				}
				requireCleanRejection(t, fmt.Sprintf("count=%d", v), err)
			}
		})
	}
}

// hostileSealDirectory wraps a directory frame body in an indexed file with a
// single authenticated checkpoint footer naming it.
func hostileSealDirectory(dirBody []byte) []byte {
	h := &writer{}
	h.raw(headerMagic[:])
	h.u16(Version)
	h.u8(KindWorld)
	h.u8(ModeIndexed)
	h.u32(0)
	h.i32(hostileBlockVersion)
	buf := h.bytes()
	hdr := append([]byte(nil), buf...)

	stored := compressBody(dirBody, CompressionBest, false)
	off := int64(len(buf))
	buf = append(buf, stored...)

	tail := &writer{}
	tail.u64(uint64(off))
	tail.u64(uint64(len(stored)))
	tail.u64(1)
	tail.u64(0)
	tail.raw(footerMagic[:])
	f := &writer{}
	f.u64(checkpointHash(hdr, stored, tail.bytes()))
	f.raw(tail.bytes())
	return append(buf, f.bytes()...)
}

// TestHostileCountBoundaries drives every count at 0, 1, max and max+1. Bodies are
// cut right after the count, exposing allocation sized before the bytes exist.
func TestHostileCountBoundaries(t *testing.T) {
	reg := testRegistry(t)
	for _, c := range hostileCounts() {
		t.Run(c.name, func(t *testing.T) {
			for _, v := range []uint64{0, 1, c.max, c.max + 1} {
				for _, compressed := range []bool{false, true} {
					body := c.body(v)
					err := c.read(hostileSeal(c.kind, body, compressed), reg)
					if err != nil {
						requireCleanRejection(t, fmt.Sprintf("count=%d", v), err)
					}
					if v == c.max+1 && err == nil {
						t.Fatalf("count %d, one past the limit %d, was accepted", v, c.max)
					}
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Allocation ceilings
// ---------------------------------------------------------------------------

// hostileAlloc runs fn and returns the bytes it allocated. Cumulative allocation is
// deterministic and is what a count-sized allocation inflates.
func hostileAlloc(fn func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestHostileAllocationCeilings catches values within their limit and the remaining
// bytes that still cost far more to decode than to write. Ceilings are generous: the
// failure guarded against is orders of magnitude.
func TestHostileAllocationCeilings(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates tens of megabytes")
	}
	reg := testRegistry(t)
	dir := t.TempDir()
	cases := []struct {
		name    string
		file    []byte
		ceiling uint64
		before  string
		run     func(file []byte)
	}{
		{
			// Three containers are sized from the blob-table count.
			name:    "solid/blob table count",
			file:    hostileBlobTableFile(1 << 22),
			ceiling: 48 << 20,
			before:  "4,194,304 blobs from a 482-byte file allocated 635 MiB; the whole limit, 16,777,216, allocated 2.42 GiB from 1,634 bytes",
			run:     func(f []byte) { _, _ = ReadWorld(f, reg) },
		},
		{
			// Each parsed palette entry carries a property map.
			name:    "solid/block palette count",
			file:    hostileBlockPaletteFile(1 << 20),
			ceiling: 16 << 20,
			before:  "1,048,576 entries from a 157-byte file allocated 84 MiB",
			run:     func(f []byte) { _, _ = ReadWorld(f, reg) },
		},
		{
			// The biome palette sizes two slices and a map from its count.
			name:    "solid/biome palette count",
			file:    hostileBiomePaletteFile(1 << 20),
			ceiling: 16 << 20,
			before:  "1,048,576 entries from a 159-byte file allocated 65 MiB",
			run:     func(f []byte) { _, _ = ReadWorld(f, reg) },
		},
		{
			// The cell grid must not be allocated before the presence bitset is read.
			name:    "structure/cell grid",
			file:    hostileStructureCellFile(1<<20, 256, 16),
			ceiling: 1 << 20,
			before:  "1,048,576 cells from an 88-byte file allocated 8 MiB",
			run:     func(f []byte) { _, _ = ReadStructure(f, reg) },
		},
		{
			// The segment list must not be sized before any reference is read.
			name:    "indexed/palette segment count",
			file:    hostileSegmentCountFile(1 << 20),
			ceiling: 8 << 20,
			before:  "1,048,576 segments from a 165-byte file allocated 27 MiB",
			run: func(f []byte) {
				p := filepath.Join(dir, "segs.pile")
				if err := os.WriteFile(p, f, 0o644); err != nil {
					t.Fatal(err)
				}
				w, err := OpenIndexed(p, reg, true)
				if err == nil {
					_ = w.Close()
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := hostileAlloc(func() { c.run(c.file) })
			t.Logf("file %d bytes, decode allocated %d bytes (before the guard: %s)",
				len(c.file), got, c.before)
			if got > c.ceiling {
				t.Fatalf("decoding %d bytes allocated %d, over the ceiling of %d: an allocation is being sized from the input's declared counts rather than from the input",
					len(c.file), got, c.ceiling)
			}
		})
	}
}

// hostileBlobTableFile declares n blob-table entries with the three zero bytes each
// needs, so the count passes its input bound and the first blob is refused.
func hostileBlobTableFile(n int) []byte {
	w := &writer{}
	hostileMetaPrefix(w)
	hostileEmptyPalettes(w)
	w.uvarint(uint64(n))
	w.raw(make([]byte, n*3))
	return hostileSeal(KindWorld, w.bytes(), true)
}

// hostileBlockPaletteFile declares n block palette entries with the two bytes
// each needs, and makes the first one unreadable so the parse stops there.
func hostileBlockPaletteFile(n int) []byte {
	w := &writer{}
	hostileMetaPrefix(w)
	w.uvarint(uint64(n))
	pad := make([]byte, n*2)
	pad[0] = 0xFF // an unterminated uvarint: the first name's length
	w.raw(pad)
	return hostileSeal(KindWorld, w.bytes(), true)
}

// hostileBiomePaletteFile is the same for the biome palette. A zero-length
// name is refused for not being namespaced, at the first entry.
func hostileBiomePaletteFile(n int) []byte {
	w := &writer{}
	hostileMetaPrefix(w)
	w.uvarint(0)
	w.uvarint(0)
	w.uvarint(uint64(n))
	w.raw(make([]byte, n*2))
	return hostileSeal(KindWorld, w.bytes(), true)
}

// hostileStructureCellFile declares a structure whose cell grid is at the
// ceiling and supplies nothing after it.
func hostileStructureCellFile(x, y, z uint64) []byte {
	w := &writer{}
	hostileMetaPrefix(w)
	hostileEmptyPalettes(w)
	w.uvarint(0) // blob table
	w.uvarint(x)
	w.uvarint(y)
	w.uvarint(z)
	return hostileSeal(KindStructure, w.bytes(), true)
}

// hostileSegmentCountFile declares n palette segments with two bytes each, enough to
// pass the input bound, and no real reference.
func hostileSegmentCountFile(n int) []byte {
	d := &writer{}
	d.u8(KindWorld)
	d.u8(ModeIndexed)
	d.u32(0)
	d.u32(hostileBlockVersion)
	for range 2 { // meta and dictionary references, both absent
		d.uvarint(0)
		d.uvarint(0)
		d.u64(0)
	}
	d.uvarint(uint64(n))
	d.raw(make([]byte, n*2))
	return hostileSealDirectory(d.bytes())
}

// ---------------------------------------------------------------------------
// Concurrency
// ---------------------------------------------------------------------------

// TestUnresolvedStatesHoldsTheLock races UnresolvedStates against Compact, which
// replaces the file handle and codec; offsets from the old directory must never be
// decoded against the new file. Run with -race.
func TestUnresolvedStatesHoldsTheLock(t *testing.T) {
	reg := testRegistry(t)
	p := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(p, reg, Options{Compression: CompressionDefault})
	if err != nil {
		t.Fatal(err)
	}
	for i := range int32(8) {
		if err := w.Store(buildTestColumn(t, reg, i, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 40 {
			if _, err := w.UnresolvedStates(); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 5 {
			if err := w.Compact(); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// After Close it reports the handle closed.
	if _, err := w.UnresolvedStates(); err == nil {
		t.Fatal("UnresolvedStates succeeded on a closed world")
	}
}

// ---------------------------------------------------------------------------
// Recovery work
// ---------------------------------------------------------------------------

// TestHostileCheckpointReplay holds that recovery over a small file forging many
// candidates terminates and is linear in the candidate count. The product with the
// directory size is bounded by TestRecoveryWorkIsBounded.
func TestHostileCheckpointReplay(t *testing.T) {
	reg := testRegistry(t)
	const entries = 1 << 14
	for _, footers := range []int{1, 8} {
		file := hostileReplayFile(entries, footers)
		p := filepath.Join(t.TempDir(), "replay.pile")
		if err := os.WriteFile(p, file, 0o644); err != nil {
			t.Fatal(err)
		}
		var err error
		got := hostileAlloc(func() { _, err = OpenIndexed(p, reg, true) })
		if err == nil {
			t.Fatal("a file whose every record fails its hash was opened")
		}
		if !errors.Is(err, ErrChecksum) {
			t.Fatalf("footers=%d: %v", footers, err)
		}
		t.Logf("%d footers over a %d-entry directory: %d-byte file, open allocated %d bytes",
			footers, entries, len(file), got)
		// Per candidate the cost is the directory; verifyRecords stops at the first bad hash.
		if ceiling := uint64(footers) * 32 << 20; got > ceiling {
			t.Fatalf("opening %d bytes allocated %d, over %d", len(file), got, ceiling)
		}
	}
}

// TestRecoveryWorkIsBounded enforces the §8 total recovery work limit, spent across
// candidates since forging them is free. The shipped budget is too large to reach
// here, so it opens at a lowered one; TestRejectsOverLimitCounts pins the value.
func TestRecoveryWorkIsBounded(t *testing.T) {
	reg := testRegistry(t)
	const entries = 1 << 14
	const footers = 8
	p := filepath.Join(t.TempDir(), "replay.pile")
	if err := os.WriteFile(p, hostileReplayFile(entries, footers), 0o644); err != nil {
		t.Fatal(err)
	}
	// Three candidates' worth, so the fourth cannot be paid for. All name one directory:
	// memoising by reference would not bound an attacker who makes distinct frames.
	err := hostileOpenWithBudget(p, reg, 3*entries+1)
	if err == nil {
		t.Fatal("a file whose every record fails its hash was opened")
	}
	if !errors.Is(err, errRecoveryBudget) {
		t.Fatalf("recovery ran past its work limit: %v", err)
	}
	// Control: a budget covering four candidates reaches the record check instead.
	err = hostileOpenWithBudget(p, reg, footers*entries)
	if err == nil {
		t.Fatal("a file whose every record fails its hash was opened")
	}
	if !errors.Is(err, ErrChecksum) {
		t.Fatalf("a chain that fits its budget was cut short anyway: %v", err)
	}
	// At the shipped budget this file is refused for its records, not its cost.
	if _, err := OpenIndexed(p, reg, true); !errors.Is(err, ErrChecksum) {
		t.Fatalf("the shipped budget bound a %d-entry world over %d candidates: %v", entries, footers, err)
	}
}

// TestHealthyOpenIsExemptFromTheRecoveryBudget holds that the budget pays for the
// fallback walk and never for the newest checkpoint, else it would cap world size.
// At a budget of one entry an intact file opens and a forged one is refused.
func TestHealthyOpenIsExemptFromTheRecoveryBudget(t *testing.T) {
	reg := testRegistry(t)
	const entries = 1 << 10

	healthy := filepath.Join(t.TempDir(), "healthy.pile")
	if err := os.WriteFile(healthy, hostileReplayFile(entries, 1), 0o644); err != nil {
		t.Fatal(err)
	}
	// Far below this directory, so charging the first candidate would fail.
	err := hostileOpenWithBudget(healthy, reg, 1)
	if errors.Is(err, errRecoveryBudget) {
		t.Fatalf("a file with an intact checkpoint was refused for the recovery budget: %v", err)
	}

	// Every candidate is forged, so the walk must fall back and hit the budget.
	forged := filepath.Join(t.TempDir(), "forged.pile")
	if err := os.WriteFile(forged, hostileReplayFile(entries, 8), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := hostileOpenWithBudget(forged, reg, entries+1); !errors.Is(err, errRecoveryBudget) {
		t.Fatalf("a forged chain past the budget: err = %v, want errRecoveryBudget", err)
	}
}

// hostileOpenWithBudget is OpenIndexed with the recovery budget lowered; the budget
// must be set between construction and load.
func hostileOpenWithBudget(path string, reg world.BlockRegistry, budget int) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	w, err := newIndexedWorld(f, path, reg, Options{Compression: CompressionDefault}, true)
	if err != nil {
		return err
	}
	w.recoveryBudget = budget
	return w.load()
}

// ---------------------------------------------------------------------------
// Decoded columns
// ---------------------------------------------------------------------------

// TestHostileDecodedColumnCeiling enforces the §8 ceiling on decoded columns, which
// is checked before any record bytes are read.
func TestHostileDecodedColumnCeiling(t *testing.T) {
	reg := testRegistry(t)
	body := func(n uint64) []byte {
		w := &writer{}
		hostileMetaPrefix(w)
		hostileEmptyPalettes(w)
		w.uvarint(0) // blob table
		w.uvarint(n)
		w.raw(make([]byte, 64)) // long enough that truncation is not the answer
		return hostileSeal(KindWorld, w.bytes(), true)
	}
	over := body(maxChunks + 1)
	var err error
	got := hostileAlloc(func() { _, err = ReadWorld(over, reg) })
	if err == nil {
		t.Fatalf("a solid body declaring %d columns was accepted", maxChunks+1)
	}
	if !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("rejected for the wrong reason: %v", err)
	}
	t.Logf("%d-byte file declaring %d columns: refused, %d bytes allocated", len(over), maxChunks+1, got)
	if got > 1<<20 {
		t.Fatalf("refusing %d columns allocated %d bytes; the count is being spent before it is checked", maxChunks+1, got)
	}
	// Control: one column fewer is refused for running out of records instead.
	if _, err := ReadWorld(body(maxChunks), reg); err == nil {
		t.Fatal("a truncated body was accepted")
	} else if strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("a column count at the ceiling was refused for exceeding it: %v", err)
	}
}

// TestIndexedVerifyReusesOneBuffer requires verifyRecords to reuse its buffer across
// records, so opening does not cost the whole live size in garbage.
func TestIndexedVerifyReusesOneBuffer(t *testing.T) {
	reg := testRegistry(t)
	const entries = 1 << 14
	file := hostileVerifyFile(entries)
	p := filepath.Join(t.TempDir(), "verify.pile")
	if err := os.WriteFile(p, file, 0o644); err != nil {
		t.Fatal(err)
	}
	var w *IndexedWorld
	var err error
	got := hostileAlloc(func() { w, err = OpenIndexed(p, reg, true) })
	if err != nil {
		t.Fatalf("a directory of %d intact records did not open: %v", entries, err)
	}
	defer func() { _ = w.Close() }()
	if w.ChunkCount() != entries {
		t.Fatalf("opened %d entries, want %d", w.ChunkCount(), entries)
	}
	t.Logf("%d entries of %d bytes: %d-byte file, open allocated %d bytes",
		entries, hostileReplayRecordLen, len(file), got)
	// Directory and map are tens of bytes an entry; a buffer per record adds 4 KiB each.
	if ceiling := uint64(entries) * 512; got > ceiling {
		t.Fatalf("opening %d bytes allocated %d, over %d: verifyRecords is allocating per record rather than reusing one buffer",
			len(file), got, ceiling)
	}
}

// hostileVerifyFile builds an indexed file whose directory names `entries`
// records that all share one intact span, so every hash matches and
// verifyRecords walks the whole directory.
func hostileVerifyFile(entries int) []byte {
	return hostileIndexedDirFile(entries, true, 1)
}

// hostileReplayRecordLen is large enough to make a per-record allocation visible.
const hostileReplayRecordLen = 4096

// hostileReplayFile has one directory of entries with wrong hashes and `footers`
// chained footers naming it, so recovery tries every one.
func hostileReplayFile(entries, footers int) []byte {
	return hostileIndexedDirFile(entries, false, footers)
}

// hostileIndexedDirFile hand-builds an indexed file: one shared record span, one
// directory of `entries` over it, `footers` chained footers. intact uses the real hash.
func hostileIndexedDirFile(entries int, intact bool, footers int) []byte {
	h := &writer{}
	h.raw(headerMagic[:])
	h.u16(Version)
	h.u8(KindWorld)
	h.u8(ModeIndexed)
	h.u32(0)
	h.i32(hostileBlockVersion)
	buf := h.bytes()
	hdr := append([]byte(nil), buf...)

	// Entries may legally share one span, so a small run backs any number of them.
	recOff := int64(len(buf))
	rec := make([]byte, hostileReplayRecordLen)
	buf = append(buf, rec...)
	recHash := uint64(0xDEADBEEF)
	if intact {
		recHash = xxhash.Sum64(rec)
	}

	d := &writer{}
	d.u8(KindWorld)
	d.u8(ModeIndexed)
	d.u32(0)
	d.u32(hostileBlockVersion)
	for range 2 { // meta and dictionary references, both absent
		d.uvarint(0)
		d.uvarint(0)
		d.u64(0)
	}
	d.uvarint(0) // block palette segments
	d.uvarint(0) // biome palette segments
	d.uvarint(uint64(entries))
	for i := range entries {
		if i == 0 {
			d.svarint(0)
			d.svarint(0)
			d.svarint(recOff)
		} else {
			d.svarint(1)
			d.svarint(0)
			d.svarint(0)
		}
		d.uvarint(hostileReplayRecordLen)
		d.u64(recHash)
	}
	dirStored := compressBody(d.bytes(), CompressionBest, false)
	dirOff := int64(len(buf))
	buf = append(buf, dirStored...)

	var prev int64
	for i := range footers {
		off := int64(len(buf))
		tail := &writer{}
		tail.u64(uint64(dirOff))
		tail.u64(uint64(len(dirStored)))
		tail.u64(uint64(i + 1))
		tail.u64(uint64(prev))
		tail.raw(footerMagic[:])
		f := &writer{}
		f.u64(checkpointHash(hdr, dirStored, tail.bytes()))
		f.raw(tail.bytes())
		buf = append(buf, f.bytes()...)
		prev = off
	}
	return buf
}

// ---------------------------------------------------------------------------
// NBT
// ---------------------------------------------------------------------------

// TestHostileNBTContainerBudget enforces the §8 container budget: every nested list
// element or compound field that is a container counts, siblings included. The root
// compound is not charged, so a top-level list of n compounds costs n+1.
func TestHostileNBTContainerBudget(t *testing.T) {
	// A list is itself a container, so a list of n compounds is n+1.
	atLimit := hostileNBTListOfCompounds(maxNBTElements - 1)
	if err := validateNBT(atLimit); err != nil {
		t.Fatalf("a blob of exactly %d containers was refused: %v", maxNBTElements, err)
	}
	overLimit := hostileNBTListOfCompounds(maxNBTElements)
	if err := validateNBT(overLimit); err == nil {
		t.Fatalf("a blob of %d containers was accepted", maxNBTElements+1)
	}
	// Sibling compounds, one per field of the root.
	if err := validateNBT(hostileNBTSiblingCompounds(maxNBTElements)); err != nil {
		t.Fatalf("a blob of exactly %d sibling compounds was refused: %v", maxNBTElements, err)
	}
	err := validateNBT(hostileNBTSiblingCompounds(maxNBTElements + 1))
	if err == nil {
		t.Fatalf("a blob of %d sibling compounds was accepted", maxNBTElements+1)
	}
	if !strings.Contains(err.Error(), "values") {
		t.Fatalf("rejected for the wrong reason: %v", err)
	}
	// Twice the ceiling, still inside the blob limit.
	over := hostileNBTSiblingCompounds(2 * maxNBTElements)
	if len(over) > maxBlobLen {
		t.Fatalf("the sibling-compound case is %d bytes, past the %d-byte blob limit, so it is not a legal blob", len(over), maxBlobLen)
	}
	if err := validateNBT(over); err == nil {
		t.Fatalf("a %d-byte blob of %d sibling compounds was accepted", len(over), 2*maxNBTElements)
	}
}

// TestNBTWriterHoldsTheContainerBudget: §8 requires a writer to refuse what its own
// reader would, including block entity and entity NBT.
func TestNBTWriterHoldsTheContainerBudget(t *testing.T) {
	// One list field of the root, holding n compounds: n+1 containers.
	build := func(n int) map[string]any {
		l := make([]map[string]any, n)
		for i := range l {
			l[i] = map[string]any{}
		}
		return map[string]any{"a": l}
	}
	b, err := marshalNBT(build(maxNBTElements - 1))
	if err != nil {
		t.Fatalf("a value of exactly %d containers was refused: %v", maxNBTElements, err)
	}
	if err := validateNBT(b); err != nil {
		t.Fatalf("the writer emitted a blob its own reader refuses: %v", err)
	}
	if _, err := marshalNBT(build(maxNBTElements)); err == nil {
		t.Fatalf("the writer emitted a value of %d containers, which its reader refuses", maxNBTElements+1)
	}
	// Sibling compounds.
	sib := make(map[string]any, maxNBTElements+1)
	for i := range maxNBTElements + 1 {
		sib[fmt.Sprintf("%06d", i)] = map[string]any{}
	}
	if _, err := marshalNBT(sib); err == nil {
		t.Fatalf("the writer emitted %d sibling compounds, which its reader refuses", maxNBTElements+1)
	}
}

// TestHostileOverrideDeltaWraps enforces §3.1's ascent rule against uvarint deltas
// that wrap the uint64 index sum: 2^64-2 after index 5 lands on 3, which is in range
// but a descent, and so a second encoding of one palette.
func TestHostileOverrideDeltaWraps(t *testing.T) {
	reg := testRegistry(t)
	build := func(delta uint64) []byte {
		w := &writer{}
		hostileMetaPrefix(w)
		const entries = 8
		w.uvarint(entries)
		for i := range entries {
			w.str(fmt.Sprintf("minecraft:x%d", i))
			w.uvarint(0) // no properties
		}
		w.uvarint(2) // two overrides
		w.uvarint(5) // the first names index 5
		w.u32(1)     // at some other version
		w.uvarint(delta)
		w.u32(2)
		w.uvarint(0) // biome palette
		w.uvarint(0) // blob table
		w.uvarint(0) // chunk records
		return hostileSeal(KindWorld, w.bytes(), false)
	}
	// 2^64-2, so 5 + delta == 3 (mod 2^64): a descent onto a legal index.
	_, err := ReadWorld(build(^uint64(0)-1), reg)
	if err == nil {
		t.Fatal("a version-override chain whose running index wraps was accepted; it is a second encoding of one palette")
	}
	if !strings.Contains(err.Error(), "wraps") {
		t.Fatalf("rejected for the wrong reason: %v", err)
	}
	// Control: an ascending chain over the same bytes still opens.
	if _, err := ReadWorld(build(1), reg); err != nil {
		t.Fatalf("an ascending override chain was refused: %v", err)
	}
}

func hostileNBTListOfCompounds(n int) []byte {
	w := &writer{}
	w.u8(tagCompound)
	w.u16(0)
	w.u8(tagList)
	w.u16(1)
	w.raw([]byte("a"))
	w.u8(tagCompound)
	w.u32(uint32(n))
	for range n {
		w.u8(tagEnd)
	}
	w.u8(tagEnd)
	return w.bytes()
}

func hostileNBTSiblingCompounds(n int) []byte {
	w := &writer{}
	w.u8(tagCompound)
	w.u16(0)
	for i := range n {
		w.u8(tagCompound)
		k := [3]byte{byte(i >> 16), byte(i >> 8), byte(i)}
		w.u16(3)
		w.raw(k[:])
		w.u8(tagEnd)
	}
	w.u8(tagEnd)
	return w.bytes()
}
