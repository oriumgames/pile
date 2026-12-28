package format

import (
	"bytes"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/df-mc/dragonfly/server/world/chunk"
)

// TestStructureOriginExtremes: the paste anchor round trips across the whole int32 domain.
func TestStructureOriginExtremes(t *testing.T) {
	reg := testRegistry(t)
	data, err := NewStructureData([3]int32{16, 16, 16})
	if err != nil {
		t.Fatal(err)
	}
	data.Origin = [3]int32{math.MinInt32, 0, math.MaxInt32}
	var buf bytes.Buffer
	if err := WriteStructure(&buf, data, reg, Options{Compression: CompressionNone}); err != nil {
		t.Fatal(err)
	}
	got, err := ReadStructure(buf.Bytes(), reg)
	if err != nil {
		t.Fatal(err)
	}
	if got.Origin != data.Origin {
		t.Fatalf("origin = %v, want %v", got.Origin, data.Origin)
	}
}

// TestStructureInternalAirLayerSurvives is the same rule for structure cells.
func TestStructureInternalAirLayerSurvives(t *testing.T) {
	reg := testRegistry(t)
	water, _ := reg.StateToRuntimeID("minecraft:water", map[string]any{"liquid_depth": int32(0)})
	air := reg.AirRuntimeID()

	data, err := NewStructureData([3]int32{16, 16, 16})
	if err != nil {
		t.Fatal(err)
	}
	sub := chunk.NewSubChunk(air)
	sub.SetBlock(1, 2, 3, 1, water) // layer 1 only
	data.Cells[0] = sub

	var buf bytes.Buffer
	if err := WriteStructure(&buf, data, reg, Options{Compression: CompressionNone}); err != nil {
		t.Fatal(err)
	}
	got, err := ReadStructure(buf.Bytes(), reg)
	if err != nil {
		t.Fatal(err)
	}
	cell := got.Cells[0]
	if cell == nil {
		t.Fatal("the cell holding only a waterlogging layer was dropped")
	}
	if rid := cell.Block(1, 2, 3, 1); rid != water {
		t.Fatalf("water left layer 1 (found %d there)", rid)
	}

	// For cells as for sections, a trailing all-air layer must not reach the file.
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	cellFile := func(pad bool) []byte {
		s, err := NewStructureData([3]int32{16, 16, 16})
		if err != nil {
			t.Fatal(err)
		}
		c := chunk.NewSubChunk(air)
		c.SetBlock(0, 0, 0, 0, stone)
		if pad {
			// Setting air on an unallocated layer is a no-op, so allocate layers 1..2 then clear.
			c.SetBlock(0, 0, 0, 2, stone)
			c.SetBlock(0, 0, 0, 2, air)
		}
		s.Cells[0] = c
		var b bytes.Buffer
		if err := WriteStructure(&b, s, reg, Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	if a, b := cellFile(false), cellFile(true); !bytes.Equal(a, b) {
		t.Fatalf("spare trailing air layers reached a structure cell: %d vs %d bytes", len(a), len(b))
	}
}

// TestStructurePaddingSidecarDropped: preserved-state entries outside the declared box
// must be dropped by position, or they are reinjected after clearing. With an
// air-resolving placeholder the two cannot be told apart otherwise.
func TestStructurePaddingSidecarDropped(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	air := reg.AirRuntimeID()

	build := func(withSidecar bool) []byte {
		data, err := NewStructureData([3]int32{1, 1, 1})
		if err != nil {
			t.Fatal(err)
		}
		sub := chunk.NewSubChunk(air)
		sub.SetBlock(0, 0, 0, 0, stone)
		data.Cells[0] = sub
		if withSidecar {
			data.UnknownStates = []BlockState{{Name: "audit:padding", Version: 1}}
			// (15,15,15) is inside the cell and outside the 1x1x1 box.
			data.Unknown = []UnknownBlock{{
				Section: 0, Layer: 0,
				Index: uint16(15)<<8 | uint16(15)<<4 | 15, State: 0,
			}}
		}
		var buf bytes.Buffer
		if err := WriteStructure(&buf, data, reg, Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	with, without := build(true), build(false)
	if !bytes.Equal(with, without) {
		t.Fatalf("a preserved state outside the box reached the file: %d vs %d bytes",
			len(with), len(without))
	}
	if bytes.Contains(with, []byte("audit:padding")) {
		t.Fatal("the out-of-box state is in the palette")
	}
}

// TestStructureUnknownStateInEmptyCell: a nil cell and an empty sub chunk must preserve
// states alike.
func TestStructureUnknownStateInEmptyCell(t *testing.T) {
	reg := newNoPlaceholderRegistry(testRegistry(t))
	build := func(explicit bool) []byte {
		data, err := NewStructureData([3]int32{16, 16, 16})
		if err != nil {
			t.Fatal(err)
		}
		if explicit {
			data.Cells[0] = chunk.NewSubChunk(reg.AirRuntimeID())
			data.Cells[0].SetBlock(0, 0, 0, 0, reg.AirRuntimeID())
		}
		data.UnknownStates = []BlockState{{Name: "audit:lost", Version: 1}}
		data.Unknown = []UnknownBlock{{Section: 0, Layer: 0, Index: 0, State: 0}}
		var buf bytes.Buffer
		if err := WriteStructure(&buf, data, reg, Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	nilForm, explicitForm := build(false), build(true)
	if !bytes.Contains(nilForm, []byte("audit:lost")) {
		t.Fatal("a preserved state in a nil cell was dropped")
	}
	if !bytes.Equal(nilForm, explicitForm) {
		t.Fatalf("a nil cell and an empty one encode differently: %d vs %d bytes",
			len(nilForm), len(explicitForm))
	}
}

// TestStructureUnknownStateAboveAllocatedLayers is the same rule for cells.
func TestStructureUnknownStateAboveAllocatedLayers(t *testing.T) {
	reg := newNoPlaceholderRegistry(testRegistry(t))
	build := func(withState bool) []byte {
		data, err := NewStructureData([3]int32{16, 16, 16})
		if err != nil {
			t.Fatal(err)
		}
		if withState {
			data.UnknownStates = []BlockState{{Name: "audit:layer1", Version: 1}}
			data.Unknown = []UnknownBlock{{
				Section: 0, Layer: 1, Index: WholeStorage, State: 0,
			}}
		}
		var buf bytes.Buffer
		if err := WriteStructure(&buf, data, reg, Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	with, without := build(true), build(false)
	if bytes.Equal(with, without) {
		t.Fatal("an unresolved state in an unallocated cell layer encodes like an empty structure")
	}
	got, err := ReadStructure(with, reg)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(got.Unknown); n != 1 || got.Unknown[0].Layer != 1 {
		t.Fatalf("recovered %d entries at %v, want one in layer 1", n, got.Unknown)
	}
}

// TestRejectsLayerCountInCells is the structure half of the layer ceiling.
func TestRejectsLayerCountInCells(t *testing.T) {
	reg := testRegistry(t)
	// Every declared layer has a reference behind it, or the read would run out of bytes
	// before the ceiling was consulted.
	file := func(layerN uint64) []byte {
		var noMeta [2][]byte
		body := &writer{}
		for _, b := range noMeta {
			body.blob(b)
		}
		body.uvarint(1) // block palette: stone, so no layer is air
		body.str("minecraft:stone")
		body.uvarint(0)
		body.uvarint(0) // version overrides
		body.uvarint(0) // biome palette
		body.uvarint(1) // blob table: one uniform stone blob
		body.uvarint(1)
		body.uvarint(0)
		body.u8(widthUniform)
		body.uvarint(1) // size: a single cell
		body.uvarint(1)
		body.uvarint(1)
		body.svarint(0) // origin
		body.svarint(0)
		body.svarint(0)
		body.u8(1) // cell presence: the one cell is present
		body.uvarint(layerN)
		for range layerN {
			body.uvarint(0)
		}
		body.uvarint(0) // block entities
		body.uvarint(0) // entities
		return structureFile(FlagUncompressed, body.bytes())
	}
	// A cell may hold 255 layers, addressed 0 to 254.
	if _, err := ReadStructure(file(maxLayers), reg); err != nil {
		t.Fatalf("a cell of %d layers was rejected: %v", maxLayers, err)
	}
	if _, err := ReadStructure(file(maxLayers+1), reg); err == nil {
		t.Fatal("a cell claiming 256 layers was accepted")
	}
}

// TestRejectsStructureCellOverflow: ceil(size/16) per axis and their product must be
// computed in 64 bits and checked before allocating. A 32-bit product can truncate to
// a tiny or zero cell count.
func TestRejectsStructureCellOverflow(t *testing.T) {
	reg := testRegistry(t)
	file := func(size [3]uint64, presence int) []byte {
		var noMeta [2][]byte
		return structureFile(FlagUncompressed, structBody(noMeta, func(w *writer) {
			w.uvarint(0) // biome palette
			w.uvarint(0) // blob table
			for _, v := range size {
				w.uvarint(v)
			}
			w.svarint(0) // origin
			w.svarint(0)
			w.svarint(0)
			w.raw(make([]byte, presence)) // cell presence, every cell absent
			w.uvarint(0)                  // block entities
			w.uvarint(0)                  // entities
		}))
	}
	// 128 x 128 x 64 cells is exactly the ceiling, so the bound is on the product.
	if _, err := ReadStructure(file([3]uint64{2048, 2048, 1024}, maxStructureCells/8), reg); err != nil {
		t.Fatalf("a structure with exactly %d cells was rejected: %v", maxStructureCells, err)
	}
	for _, c := range []struct {
		name string
		size [3]uint64
	}{
		{"one cell past the ceiling", [3]uint64{2064, 2048, 1024}},
		// 65536 x 65536 x 1 cells is 2^32, which a 32-bit product truncates to zero.
		{"a product that truncates to zero", [3]uint64{maxStructureSize, maxStructureSize, 16}},
		// Every axis legal, product 2^48.
		{"a cube at the per-axis ceiling", [3]uint64{maxStructureSize, maxStructureSize, maxStructureSize}},
	} {
		if _, err := ReadStructure(file(c.size, 0), reg); err == nil {
			t.Errorf("%s (size %v) was accepted", c.name, c.size)
		}
	}
}

// TestRejectsStructureEnvelopeViolations: a structure has exactly one valid envelope.
func TestRejectsStructureEnvelopeViolations(t *testing.T) {
	reg := testRegistry(t)
	var noMeta [2][]byte
	// tail writes everything from the blob table to the end of the body, with
	// the size and origin the caller chooses.
	tail := func(size [3]uint64, origin [3]int64) func(*writer) {
		return func(w *writer) {
			w.uvarint(0) // blob table
			for _, v := range size {
				w.uvarint(v)
			}
			for _, v := range origin {
				w.svarint(v)
			}
			w.u8(0)      // cell presence: the one cell is absent
			w.uvarint(0) // block entities
			w.uvarint(0) // entities
		}
	}
	unit := [3]uint64{1, 1, 1}
	rest := func(w *writer) {
		w.uvarint(0) // biome palette
		tail(unit, [3]int64{0, 0, 0})(w)
	}
	build := func(flags uint32, rest func(*writer)) []byte {
		return structureFile(flags, structBody(noMeta, rest))
	}
	if _, err := ReadStructure(build(FlagUncompressed, rest), reg); err != nil {
		t.Fatalf("a legal envelope was rejected: %v", err)
	}
	// A flag a structure cannot carry.
	if _, err := ReadStructure(build(FlagUncompressed|FlagStoreLight, rest), reg); err == nil {
		t.Error("a structure claiming StoreLight was accepted")
	}
	// A non-empty biome palette.
	if _, err := ReadStructure(build(FlagUncompressed, func(w *writer) {
		w.uvarint(1)
		w.str("minecraft:plains")
		tail(unit, [3]int64{0, 0, 0})(w)
	}), reg); err == nil {
		t.Error("a structure with a biome palette was accepted")
	}
	// Non-empty settings: a structure's settings blob must be empty.
	settings, err := marshalNBT(map[string]any{"name": "x"})
	if err != nil {
		t.Fatal(err)
	}
	withSettings := structBody([2][]byte{settings, nil}, rest)
	if _, err := ReadStructure(structureFile(FlagUncompressed, withSettings), reg); err == nil {
		t.Error("a structure carrying settings was accepted")
	}

	// Size components: zero and past the ceiling are refused, the ceiling is legal.
	for _, c := range []struct {
		name string
		size [3]uint64
		ok   bool
	}{
		{"one block", [3]uint64{1, 1, 1}, true},
		{"the ceiling on one axis", [3]uint64{maxStructureSize, 1, 1}, true},
		{"zero on X", [3]uint64{0, 1, 1}, false},
		{"zero on Y", [3]uint64{1, 0, 1}, false},
		{"zero on Z", [3]uint64{1, 1, 0}, false},
		{"one past the ceiling", [3]uint64{maxStructureSize + 1, 1, 1}, false},
	} {
		// 1048576 on one axis is 65536 cells, so the presence bitset is 8192 bytes.
		cells := int(((c.size[0]+15)/16)*((c.size[1]+15)/16)*((c.size[2]+15)/16)) + 7
		if c.size[0] == 0 || c.size[1] == 0 || c.size[2] == 0 {
			cells = 8
		}
		file := build(FlagUncompressed, func(w *writer) {
			w.uvarint(0) // biome palette
			w.uvarint(0) // blob table
			for _, v := range c.size {
				w.uvarint(v)
			}
			w.svarint(0)
			w.svarint(0)
			w.svarint(0)
			w.raw(make([]byte, cells/8)) // cell presence, every cell absent
			w.uvarint(0)                 // block entities
			w.uvarint(0)                 // entities
		})
		_, err := ReadStructure(file, reg)
		if (err == nil) != c.ok {
			t.Errorf("size %s %v: err = %v, want ok = %v", c.name, c.size, err, c.ok)
		}
	}

	// The origin is int32; a wider svarint would narrow silently, giving two encodings.
	for _, c := range []struct {
		name   string
		origin [3]int64
		ok     bool
	}{
		{"zero", [3]int64{0, 0, 0}, true},
		{"the int32 extremes", [3]int64{math.MinInt32, 0, math.MaxInt32}, true},
		{"one past the top", [3]int64{math.MaxInt32 + 1, 0, 0}, false},
		{"one below the bottom", [3]int64{0, math.MinInt32 - 1, 0}, false},
		{"far past the top on Z", [3]int64{0, 0, 1 << 40}, false},
	} {
		file := build(FlagUncompressed, func(w *writer) {
			w.uvarint(0) // biome palette
			tail(unit, c.origin)(w)
		})
		_, err := ReadStructure(file, reg)
		if (err == nil) != c.ok {
			t.Errorf("origin %s %v: err = %v, want ok = %v", c.name, c.origin, err, c.ok)
		}
	}
}

// TestStructureRejectsBlockEntityOutsideBox: §4.8's block entities must also lie inside
// the declared box. A coordinate past it could also wrap in the int32 conversion.
func TestStructureRejectsBlockEntityOutsideBox(t *testing.T) {
	reg := testRegistry(t)
	// A 2x2x2 box: coordinate 1 is the last legal one.
	file := func(pos [3]uint64) []byte {
		var noMeta [2][]byte
		return structureFile(FlagUncompressed, structBody(noMeta, func(w *writer) {
			w.uvarint(0) // biome palette
			w.uvarint(0) // blob table
			w.uvarint(2) // size: one cell, two blocks on a side
			w.uvarint(2)
			w.uvarint(2)
			w.svarint(0) // origin
			w.svarint(0)
			w.svarint(0)
			w.u8(0)      // cell presence: the one cell is absent
			w.uvarint(1) // one block entity
			w.uvarint(pos[0])
			w.uvarint(pos[1])
			w.uvarint(pos[2])
			w.blob(emptyCompound())
			w.uvarint(0) // entities
		}))
	}
	if _, err := ReadStructure(file([3]uint64{1, 1, 1}), reg); err != nil {
		t.Fatalf("a block entity in the far corner of the box was rejected: %v", err)
	}
	for axis := range 3 {
		pos := [3]uint64{1, 1, 1}
		pos[axis] = 2
		if _, err := ReadStructure(file(pos), reg); err == nil {
			t.Errorf("a block entity outside the box on axis %d was accepted", axis)
		}
	}

	// The writer half: §4.8 binds writers too.
	write := func(pos [3]int32) error {
		s, err := NewStructureData([3]int32{2, 2, 2})
		if err != nil {
			t.Fatal(err)
		}
		s.BlockEntities = []StructureBlockEntity{{Pos: pos, Data: map[string]any{"id": "minecraft:chest"}}}
		return WriteStructure(io.Discard, s, reg, Options{Compression: CompressionNone})
	}
	if err := write([3]int32{1, 1, 1}); err != nil {
		t.Fatalf("the writer refused a block entity in the far corner: %v", err)
	}
	for axis := range 3 {
		for _, v := range []int32{-1, 2} {
			pos := [3]int32{1, 1, 1}
			pos[axis] = v
			if err := write(pos); err == nil {
				t.Errorf("the writer accepted a block entity at %v, outside the box", pos)
			}
		}
	}
}

// TestStructureWriterRefusesDuplicateBlockEntities is the writer half of §4.8's
// uniqueness rule; the reader half is in TestDecodersAgreeOnValidity.
func TestStructureWriterRefusesDuplicateBlockEntities(t *testing.T) {
	reg := testRegistry(t)
	write := func(second [3]int32) error {
		data, err := NewStructureData([3]int32{16, 16, 16})
		if err != nil {
			t.Fatal(err)
		}
		sub := chunk.NewSubChunk(reg.AirRuntimeID())
		stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
		sub.SetBlock(0, 0, 0, 0, stone)
		data.Cells[0] = sub
		data.BlockEntities = []StructureBlockEntity{
			{Pos: [3]int32{1, 2, 3}, Data: map[string]any{"id": "minecraft:chest"}},
			{Pos: second, Data: map[string]any{"id": "minecraft:barrel"}},
		}
		return WriteStructure(io.Discard, data, reg, Options{Compression: CompressionNone})
	}
	if err := write([3]int32{4, 2, 3}); err != nil {
		t.Fatalf("two block entities at distinct positions were refused: %v", err)
	}
	if err := write([3]int32{1, 2, 3}); err == nil {
		t.Fatal("two block entities at one position were written")
	}
}

// TestRejectsStructureOriginOutsideInt32 drives §6's origin range rule. The origin
// svarints can express values the int32 fields cannot; truncating gives one anchor two
// encodings. TestStructureOriginExtremes covers that the extremes stay legal.
func TestRejectsStructureOriginOutsideInt32(t *testing.T) {
	reg := testRegistry(t)
	file := func(origin [3]int64) []byte {
		var noMeta [2][]byte
		return structureFile(FlagUncompressed, structBody(noMeta, func(w *writer) {
			w.uvarint(0) // biome palette
			w.uvarint(0) // blob table
			w.uvarint(1) // sizeX
			w.uvarint(1) // sizeY
			w.uvarint(1) // sizeZ
			for _, v := range origin {
				w.svarint(v)
			}
			w.raw(make([]byte, 1)) // cellPresence: the one cell is absent
			w.uvarint(0)           // block entities
			w.uvarint(0)           // entities
		}))
	}
	for _, c := range []struct {
		name   string
		origin [3]int64
	}{
		{"x one past the top", [3]int64{math.MaxInt32 + 1, 0, 0}},
		{"y one below the bottom", [3]int64{0, math.MinInt32 - 1, 0}},
		{"z far outside", [3]int64{0, 0, math.MaxInt64}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := ReadStructure(file(c.origin), reg)
			if err == nil {
				t.Fatal("an origin outside int32 was accepted")
			}
			if !strings.Contains(err.Error(), "outside int32") {
				t.Fatalf("rejected for the wrong reason: %v", err)
			}
		})
	}
	// The boundary itself stays legal, so the check is a range and not a ban.
	if _, err := ReadStructure(file([3]int64{math.MinInt32, 0, math.MaxInt32}), reg); err != nil {
		t.Fatalf("a legal extreme origin was rejected: %v", err)
	}
}
