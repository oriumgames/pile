package format

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

// must encode identically.
func TestCollectionTiesUseWrittenBytes(t *testing.T) {
	reg := testRegistry(t)
	build := func(x1, x2 int32, ents []chunk.Entity) []byte {
		ch := chunk.New(reg, cube.Range{-64, 319})
		stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
		ch.SetBlock(0, -64, 0, 0, stone)
		d := &WorldData{Columns: []Column{{X: 0, Z: 0, Col: &chunk.Column{
			Chunk: ch,
			// Same position, same effective content: only the stripped
			// coordinates differ.
			// Distinct positions, since two at one position are now invalid;
			// the stripped coordinates are still what must not decide the
			// order.
			BlockEntities: []chunk.BlockEntity{
				{Pos: cube.Pos{2, -60, 1}, Data: map[string]any{"id": "minecraft:chest", "x": x1}},
				{Pos: cube.Pos{1, -60, 1}, Data: map[string]any{"id": "minecraft:chest", "x": x2}},
			},
			Entities: ents,
		}}}}
		var buf bytes.Buffer
		if err := WriteWorld(&buf, d, reg, Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	// One ID, two different bodies. Entity IDs are not required to be unique --
	// only block entities and scheduled updates are -- so this is the
	// collection whose NBT tie-break has legal input to decide. Two entries
	// carrying identical NBT was the old shape here, and it left the tie-break
	// with nothing to order: the test passed with the comparison deleted.
	cow := func(u int64) chunk.Entity {
		return chunk.Entity{ID: 5, Data: map[string]any{"identifier": "minecraft:cow", "UniqueID": u}}
	}
	pig := func(u int64) chunk.Entity {
		return chunk.Entity{ID: 5, Data: map[string]any{"identifier": "minecraft:pig", "UniqueID": u}}
	}
	a := build(1, 2, []chunk.Entity{cow(11), pig(22)})
	if b := build(2, 1, []chunk.Entity{cow(22), pig(11)}); !bytes.Equal(a, b) {
		t.Fatalf("discarded NBT fields decided the record order: %d vs %d bytes", len(a), len(b))
	}
	// And the caller's slice order must not decide it, which the pair above
	// cannot show: both hand over the entities in the same order.
	if b := build(1, 2, []chunk.Entity{pig(22), cow(11)}); !bytes.Equal(a, b) {
		t.Fatalf("two entities sharing an ID kept the caller's order: %d vs %d bytes", len(a), len(b))
	}
}

// TestEntityIDZeroRoundTrips: zero is a legal UniqueID. Replacing it on read
// would make encode, decode and encode again produce different bytes.
func TestEntityIDZeroRoundTrips(t *testing.T) {
	reg := testRegistry(t)
	ch := chunk.New(reg, cube.Range{-64, 319})
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	ch.SetBlock(0, -64, 0, 0, stone)
	d := &WorldData{Columns: []Column{{X: 0, Z: 0, Col: &chunk.Column{
		Chunk:    ch,
		Entities: []chunk.Entity{{ID: 0, Data: map[string]any{"identifier": "minecraft:cow"}}},
	}}}}
	first := encode(t, d, reg, CompressionNone)
	back, err := ReadWorld(first, reg)
	if err != nil {
		t.Fatal(err)
	}
	if id := back.Columns[0].Col.Entities[0].ID; id != 0 {
		t.Fatalf("UniqueID 0 came back as %d: the reader rewrote a legal value", id)
	}
	if second := encode(t, back, reg, CompressionNone); !bytes.Equal(first, second) {
		t.Fatal("a zero UniqueID does not survive encode, decode and encode")
	}
}

// TestTiedTicksAndStructureCollections covers the collection orders the world
// block-entity test does not reach.
func TestTiedTicksAndStructureCollections(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	water, _ := reg.StateToRuntimeID("minecraft:water", map[string]any{"liquid_depth": int32(0)})

	// Scheduled updates tied on position and tick, differing only in block.
	world := func(first, second uint32) []byte {
		ch := chunk.New(reg, cube.Range{-64, 319})
		ch.SetBlock(0, -64, 0, 0, stone)
		return encode(t, &WorldData{Columns: []Column{{X: 0, Z: 0, Col: &chunk.Column{
			Chunk: ch,
			ScheduledBlocks: []chunk.ScheduledBlockUpdate{
				{Pos: cube.Pos{1, -60, 1}, Block: first, Tick: 9},
				{Pos: cube.Pos{1, -60, 1}, Block: second, Tick: 9},
			},
		}}}}, reg, CompressionNone)
	}
	if a, b := world(stone, water), world(water, stone); !bytes.Equal(a, b) {
		t.Fatalf("tied scheduled updates kept the caller's order: %d vs %d bytes", len(a), len(b))
	}

	// Structure block entities tied on position, and entities generally.
	structure := func(swap bool) []byte {
		data, err := NewStructureData([3]int32{16, 16, 16})
		if err != nil {
			t.Fatal(err)
		}
		sub := chunk.NewSubChunk(reg.AirRuntimeID())
		sub.SetBlock(0, 0, 0, 0, stone)
		data.Cells[0] = sub
		// Two positions, not one. §4.8 allows at most one block entity per
		// position, so the NBT tie-break it names for this collection has no
		// legal input that reaches it: what the caller's order must not decide
		// here is which of two distinct positions is written first.
		a := StructureBlockEntity{Pos: [3]int32{1, 2, 3}, Data: map[string]any{"id": "minecraft:chest", "n": int32(1)}}
		b := StructureBlockEntity{Pos: [3]int32{4, 2, 3}, Data: map[string]any{"id": "minecraft:chest", "n": int32(2)}}
		e1 := map[string]any{"identifier": "minecraft:cow", "UniqueID": int64(1)}
		e2 := map[string]any{"identifier": "minecraft:pig", "UniqueID": int64(2)}
		if swap {
			a, b = b, a
			e1, e2 = e2, e1
		}
		data.BlockEntities = []StructureBlockEntity{a, b}
		data.Entities = []map[string]any{e1, e2}
		var buf bytes.Buffer
		if err := WriteStructure(&buf, data, reg, Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	if a, b := structure(false), structure(true); !bytes.Equal(a, b) {
		t.Fatalf("structure collections kept the caller's order: %d vs %d bytes", len(a), len(b))
	}
}

// TestRejectsDuplicateCollectionEntries: the collection orders are total only
// because their keys are unique, so uniqueness is a rule. The writer and the
// reader both enforce it, or one produces files the other refuses.
func TestRejectsDuplicateCollectionEntries(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	col := func(build func(c *chunk.Column)) *WorldData {
		ch := chunk.New(reg, cube.Range{-64, 319})
		ch.SetBlock(0, -64, 0, 0, stone)
		c := &chunk.Column{Chunk: ch}
		build(c)
		return &WorldData{Columns: []Column{{X: 0, Z: 0, Col: c}}}
	}
	var buf bytes.Buffer
	if err := WriteWorld(&buf, col(func(c *chunk.Column) {
		c.BlockEntities = []chunk.BlockEntity{
			{Pos: cube.Pos{1, -60, 1}, Data: map[string]any{"id": "minecraft:chest"}},
			{Pos: cube.Pos{1, -60, 1}, Data: map[string]any{"id": "minecraft:furnace"}},
		}
	}), reg, Options{Compression: CompressionNone}); err == nil {
		t.Error("two block entities at one position were written")
	}
	buf.Reset()
	if err := WriteWorld(&buf, col(func(c *chunk.Column) {
		c.ScheduledBlocks = []chunk.ScheduledBlockUpdate{
			{Pos: cube.Pos{1, -60, 1}, Block: stone, Tick: 5},
			{Pos: cube.Pos{1, -60, 1}, Block: stone, Tick: 5},
		}
	}), reg, Options{Compression: CompressionNone}); err == nil {
		t.Error("a duplicate scheduled update was written")
	}

	// The reader half. A writer that refuses to emit a duplicate says nothing
	// about the files a reader accepts, and the rule is about files: two
	// entries a reader cannot tell apart leave their order decided by nothing.
	read := func(bes, ticks []func(*writer)) error {
		_, err := ReadWorld(solidFile(collectionBody(bes, ticks)), reg)
		return err
	}
	be := blockEntityAt(0x11, 5)
	if err := read([]func(*writer){be, be}, nil); err == nil {
		t.Error("two block entities at one position were read")
	}
	// The key is the position alone, so entries differing only in their NBT
	// are still one key and still refused.
	other := func(w *writer) {
		w.u8(0x11)
		w.svarint(5)
		nbt, err := marshalNBT(map[string]any{"id": "minecraft:chest"})
		if err != nil {
			t.Fatal(err)
		}
		w.blob(nbt)
	}
	if err := read([]func(*writer){be, other}, nil); err == nil {
		t.Error("two block entities at one position with different NBT were read")
	}
	// A scheduled update's key is its position, firing tick and block
	// reference together: identical in all three is a duplicate, and the
	// single-entry palette means the reference cannot differ here.
	tick := scheduledAt(0x11, 5, 0, 7)
	if err := read(nil, []func(*writer){tick, tick}); err == nil {
		t.Error("a duplicate scheduled update was read")
	}
	// Two updates at one position that differ in their firing tick are
	// distinct keys and must be accepted, or the rejections above would say
	// nothing more than "one update per position".
	if err := read(nil, []func(*writer){tick, scheduledAt(0x11, 5, 0, 9)}); err != nil {
		t.Errorf("two updates at one position firing at different ticks were refused: %v", err)
	}
}

// TestReaderEnforcesCollectionOrder: the order is on the wire, so a reader can
// check it, and a file whose collections are reordered is a second encoding of
// the same chunk. The writer-side test cannot see this half go. Block entities
// and scheduled updates sort on different keys through different comparisons,
// so each needs its own pair: an earlier version of this test drove only the
// block-entity half and left the tick comparison free to be deleted.
func TestReaderEnforcesCollectionOrder(t *testing.T) {
	reg := testRegistry(t)
	read := func(bes, ticks []func(*writer)) error {
		_, err := ReadWorld(solidFile(collectionBody(bes, ticks)), reg)
		return err
	}
	beLo, beHi := blockEntityAt(0x11, 5), blockEntityAt(0x22, 5)
	if err := read([]func(*writer){beLo, beHi}, nil); err != nil {
		t.Fatalf("ordered block entities were rejected: %v", err)
	}
	if err := read([]func(*writer){beHi, beLo}, nil); err == nil {
		t.Error("out-of-order block entities were accepted")
	}
	// Scheduled updates order on (y, z, x) and then on the firing tick and
	// the block reference, which no block-entity fixture can reach.
	for _, c := range []struct {
		name   string
		lo, hi func(*writer)
	}{
		{"position", scheduledAt(0x11, 5, 0, 7), scheduledAt(0x22, 5, 0, 7)},
		{"firing tick", scheduledAt(0x11, 5, 0, 7), scheduledAt(0x11, 5, 0, 9)},
	} {
		if err := read(nil, []func(*writer){c.lo, c.hi}); err != nil {
			t.Errorf("scheduled updates ordered by %s were rejected: %v", c.name, err)
		}
		if err := read(nil, []func(*writer){c.hi, c.lo}); err == nil {
			t.Errorf("scheduled updates out of order by %s were accepted", c.name)
		}
	}
}

// Security bounds. Each of these caps something the byte ceilings do not: the
// input is bounded, the result was not.

// TestRejectsOutOfSpanPositions: a record's span is validated, its contents
// were not. Block-entity Y is an unbounded svarint, and dragonfly indexes its
// sub chunk array with int16(y) and no bounds check, so an out-of-range value
// panics the server at world load rather than failing the decode.
func TestRejectsOutOfSpanPositions(t *testing.T) {
	rec := func(beY int64) []byte {
		w := &writer{}
		w.svarint(0) // minSection: span is 0..15
		w.uvarint(1)
		w.u8(0)
		w.u8(0)
		w.uvarint(1) // one block entity
		w.u8(0x11)
		w.svarint(beY)
		w.blob(emptyCompound())
		w.uvarint(0)
		w.svarint(0)
		w.uvarint(0)
		w.blob(nil)
		return w.bytes()
	}
	apply := func(beY int64) error {
		rr, err := parseRecordBody(&reader{b: rec(beY)}, tableBlobSource(nil, nil, nil), false, 0, 0)
		if err != nil {
			return err
		}
		_, err = applyRecord(&rr, testRegistry(t), nil, nil, 0, 0, 0, false, -1, nil, nil, nil, nil)
		return err
	}
	if err := apply(5); err != nil {
		t.Fatalf("an in-span block entity was rejected: %v", err)
	}
	for _, y := range []int64{-1, 16, 32768, -32769, 1 << 40} {
		if err := apply(y); err == nil {
			t.Errorf("a block entity at Y %d, outside the span 0..15, was accepted", y)
		}
	}

	// Scheduled updates carry an unbounded Y of their own and are checked in a
	// separate loop, so a block-entity fixture says nothing about them. This
	// half was missing and the tick check could be deleted unnoticed.
	tickRec := func(y int64) []byte {
		w := &writer{}
		w.svarint(0) // minSection: span is 0..15
		w.uvarint(1)
		w.u8(0)
		w.u8(0)
		w.uvarint(0) // block entities
		w.uvarint(0) // entities
		w.svarint(0) // column tick
		w.uvarint(1) // one scheduled update
		w.u8(0x11)
		w.svarint(y)
		w.uvarint(0) // block reference 0
		w.svarint(7) // firing tick
		w.blob(nil)
		return w.bytes()
	}
	applyTick := func(y int64) error {
		rr, err := parseRecordBody(&reader{b: tickRec(y)}, tableBlobSource(nil, nil, nil), false, 0, 0)
		if err != nil {
			return err
		}
		// One palette entry, so reference 0 is in range and the Y is what
		// decides the verdict.
		_, err = applyRecord(&rr, testRegistry(t), []uint32{0}, nil, 0, 0, 0, false, -1, nil, nil, nil, nil)
		return err
	}
	if err := applyTick(5); err != nil {
		t.Fatalf("an in-span scheduled update was rejected: %v", err)
	}
	for _, y := range []int64{-1, 16, 32768, -32769, 1 << 40} {
		err := applyTick(y)
		if err == nil {
			t.Errorf("a scheduled update at Y %d, outside the span 0..15, was accepted", y)
			continue
		}
		if !strings.Contains(err.Error(), "outside the chunk's span") {
			t.Errorf("a scheduled update at Y %d was refused by %v, not by the span", y, err)
		}
	}
}

// TestTickReferencePastInt64: the reference was compared as an int, so one past
// 2^63 passed the bound and indexed with a negative number, on a worker
// goroutine where no caller could recover.
func TestTickReferencePastInt64(t *testing.T) {
	w := &writer{}
	hostileMetaPrefix(w)
	hostileEmptyPalettes(w)
	w.uvarint(0) // blob table
	w.uvarint(2) // two columns, so the apply phase runs on workers
	for i := range 2 {
		w.svarint(int64(i)) // dx
		w.svarint(0)        // dz
		w.svarint(0)        // minSection
		w.uvarint(1)
		w.u8(0)
		w.u8(0)
		w.uvarint(0) // block entities
		w.uvarint(0) // entities
		w.svarint(0) // column tick
		w.uvarint(1) // one scheduled tick
		w.u8(0)
		w.svarint(0)
		w.uvarint(math.MaxUint64)
		w.svarint(0)
		w.blob(nil)
	}
	_, err := ReadWorld(hostileSeal(KindWorld, w.bytes(), true), testRegistry(t))
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("got %v, want ErrCorrupt", err)
	}
	src := tableBlobSource([]decBlob{{}}, nil, nil)
	ref := &writer{}
	ref.uvarint(math.MaxUint64)
	if _, err := src(&reader{b: ref.bytes()}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("blob reference: got %v, want ErrCorrupt", err)
	}
}
