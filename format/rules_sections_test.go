package format

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

// TestRejectsNonCanonicalBlob drives every rule decodeOneBlob applies to a
// section blob's shape: the palette count, the strict ascent of its
// references, and the width relation of §3.3.
//
// Every fixture names all the entries it declares, and every assertion names
// the message it expects. Both matter, and neither used to be true here: the
// old fixtures left an entry unnamed, so §3.3's used-entry rule refused them
// before the rule under test ran, and the assertions only asked whether an
// error happened. The test therefore stayed green with the ascent check and
// the width checks both deleted.
func TestRejectsNonCanonicalBlob(t *testing.T) {
	// fill spreads indices over pn entries so no entry goes unnamed, whatever
	// the rule under test does.
	fill := func(w *writer, width uint8, pn int) {
		switch width {
		case widthU8:
			idx := make([]byte, 4096)
			for i := range idx {
				idx[i] = uint8(min(i, pn-1))
			}
			w.raw(idx)
		case widthU16:
			idx := make([]byte, 8192)
			for i := range 4096 {
				v := min(i, pn-1)
				idx[i*2], idx[i*2+1] = uint8(v), uint8(v>>8)
			}
			w.raw(idx)
		}
	}
	blob := func(refs []uint64, width uint8) []byte {
		w := &writer{}
		w.uvarint(uint64(len(refs)))
		for _, r := range refs {
			w.uvarint(r)
		}
		w.u8(width)
		fill(w, width, len(refs))
		return w.bytes()
	}
	wide := make([]uint64, 257)
	for i := range wide {
		wide[i] = uint64(i)
	}
	for _, c := range []struct {
		name string
		in   []byte
		want string
	}{
		// §3.3: the reference list ascends strictly, so neither a descending
		// pair nor a repeated one is a second encoding of a section.
		{"descending references", blob([]uint64{5, 3}, widthU8), "not strictly ascending"},
		{"repeated reference", blob([]uint64{3, 3}, widthU8), "not strictly ascending"},
		// An empty local palette selects nothing at all.
		{"empty palette", blob(nil, widthUniform), "empty section palette"},
		// §3.3: width is 0 if and only if paletteN is 1, both directions.
		{"uniform width, two entries", blob([]uint64{0, 1}, widthUniform), "uniform blob with 2 palette entries"},
		{"byte indices, one entry", blob([]uint64{0}, widthU8), "must use the uniform width"},
		// §3.3: the narrowest sufficient width is the only valid one. The
		// single-entry case reaches the same condition, which is why widthU16
		// carries no separate test for it.
		{"u16 indices, two entries", blob([]uint64{0, 1}, widthU16), "non-minimal index width for 2"},
		{"u16 indices, one entry", blob([]uint64{0}, widthU16), "non-minimal index width for 1"},
		// A byte index cannot name entry 256, so the u8 upper bound and §3.3's
		// used-entry rule refuse the same inputs. The bound runs first; the
		// assertion is on it, so deleting it is visible here.
		{"byte indices, 257 entries", blob(wide, widthU8), "u8 indices with 257 palette entries"},
		{"undefined width code", blob([]uint64{0, 1}, 3), "unknown index width 3"},
	} {
		_, err := decodeOneBlob(&reader{b: c.in})
		if err == nil {
			t.Errorf("%s: accepted", c.name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: refused by %v, want a refusal naming %q", c.name, err, c.want)
		}
	}
	// The canonical spellings of the same shapes are accepted, so none of the
	// above is being refused by something every blob trips over.
	for _, c := range []struct {
		name string
		in   []byte
	}{
		{"uniform, one entry", blob([]uint64{7}, widthUniform)},
		{"byte indices, two entries", blob([]uint64{3, 5}, widthU8)},
		{"u16 indices, 257 entries", blob(wide, widthU16)},
	} {
		if _, err := decodeOneBlob(&reader{b: c.in}); err != nil {
			t.Errorf("%s: a canonical blob was rejected: %v", c.name, err)
		}
	}
}

// TestRejectsUnusedLocalPaletteEntry: §3.3 requires a section blob's local
// palette to hold only entries the indices actually use. The rule matters more
// than a wasted varint suggests, so this drives both halves: the blob decoder
// directly, and then a whole file, where a padded palette is the way an all-air
// section is smuggled past §4.3's requirement that it be absent.
func TestRejectsUnusedLocalPaletteEntry(t *testing.T) {
	narrow := func(fill func(idx []byte)) []byte {
		w := &writer{}
		w.uvarint(2)
		w.uvarint(0)
		w.uvarint(1)
		w.u8(widthU8)
		idx := make([]byte, 4096)
		fill(idx)
		w.raw(idx)
		return w.bytes()
	}
	if _, err := decodeOneBlob(&reader{b: narrow(func(idx []byte) { idx[7] = 1 })}); err != nil {
		t.Fatalf("a blob using both its entries was rejected: %v", err)
	}
	if _, err := decodeOneBlob(&reader{b: narrow(func([]byte) {})}); err == nil {
		t.Error("a u8 blob declaring an entry no index names was accepted")
	}

	// The wide half has its own stride, so a check written for one width says
	// nothing about the other.
	wide := func(fill func(idx []byte)) []byte {
		w := &writer{}
		w.uvarint(257)
		for i := range 257 {
			w.uvarint(uint64(i))
		}
		w.u8(widthU16)
		idx := make([]byte, 8192)
		fill(idx)
		w.raw(idx)
		return w.bytes()
	}
	if _, err := decodeOneBlob(&reader{b: wide(func(idx []byte) {
		for i := range 4096 {
			v := min(i, 256)
			idx[i*2], idx[i*2+1] = uint8(v), uint8(v>>8)
		}
	})}); err != nil {
		t.Fatalf("a u16 blob using all 257 entries was rejected: %v", err)
	}
	if _, err := decodeOneBlob(&reader{b: wide(func(idx []byte) {
		for i := range 4096 {
			v := min(i, 255) // 0..255: entry 256 is declared and never named
			idx[i*2], idx[i*2+1] = uint8(v), uint8(v>>8)
		}
	})}); err == nil {
		t.Error("a u16 blob declaring an entry no index names was accepted")
	}

	// What the rule is really protecting. A section holding nothing but air
	// must be absent (§4.3), and the reader decides uniformity from the local
	// palette's length. A palette padded with an entry no index names is
	// therefore an all-air section that reads as content: a second encoding of
	// a world that already has one, and the same trick omits nothing from
	// trailing air layers or default biomes either.
	reg := testRegistry(t)
	body := func(pad bool) []byte {
		w := &writer{}
		for range 2 {
			w.blob(nil)
		}
		w.uvarint(2) // global block palette
		w.str("minecraft:air")
		w.uvarint(0)
		w.str("minecraft:stone")
		w.uvarint(0)
		w.uvarint(0) // no version overrides
		w.uvarint(0) // no biome palette
		w.uvarint(1) // one blob
		if pad {
			w.uvarint(2) // local palette [air, stone]
			w.uvarint(0)
			w.uvarint(1)
			w.u8(widthU8)
			w.raw(make([]byte, 4096)) // every position is air
		} else {
			w.uvarint(1) // local palette [stone]
			w.uvarint(1)
			w.u8(widthUniform)
		}
		w.uvarint(1) // one record
		w.svarint(0)
		w.svarint(0)
		rec := &writer{}
		rec.svarint(0)
		rec.uvarint(1) // one section
		rec.u8(0x01)   // present
		rec.uvarint(1) // one layer
		rec.uvarint(0) // blob 0
		rec.u8(0)      // no biome sections
		rec.uvarint(0) // block entities
		rec.uvarint(0) // entities
		rec.svarint(0) // column tick
		rec.uvarint(0) // scheduled ticks
		rec.blob(nil)
		w.raw(rec.bytes())
		return w.bytes()
	}
	if _, err := ReadWorld(solidFile(body(false)), reg); err != nil {
		t.Fatalf("a section of solid stone was rejected: %v", err)
	}
	if _, err := ReadWorld(solidFile(body(true)), reg); err == nil {
		t.Fatal("a present all-air section wearing a padded palette was accepted")
	}
}

// TestRejectsOutOfRangePaletteIndex: an index selects a local palette entry,
// so one at or past paletteN names nothing. The blob decoder validates the
// palette and the width but never looks at the index bytes, so this rule is
// enforced where the section is applied and nothing else reaches it.
func TestRejectsOutOfRangePaletteIndex(t *testing.T) {
	reg := testRegistry(t)
	// The u8 half, driven through a whole file, because that is the only way
	// to show an out-of-range index survives every earlier check.
	body := func(idx byte) []byte {
		w := &writer{}
		w.blob(nil)
		w.blob(nil)
		w.uvarint(2) // block palette: stone, dirt, so no layer is all air
		w.str("minecraft:stone")
		w.uvarint(0)
		w.str("minecraft:dirt")
		w.uvarint(0)
		w.uvarint(0) // no version overrides
		w.uvarint(0) // no biome palette
		w.uvarint(1) // one blob: a two-entry local palette, u8 indices
		w.uvarint(2)
		w.uvarint(0)
		w.uvarint(1)
		w.u8(widthU8)
		cells := make([]byte, 4096)
		// Entry 1 is named by a position of its own, so the blob still uses
		// every entry it declares when the last index is pushed out of range.
		// Without that, the unused-entry rule (§3.3) refuses the fixture first
		// and this test would be watching the wrong check.
		cells[0] = 1
		cells[4095] = idx
		w.raw(cells)
		w.uvarint(1) // one record
		w.svarint(0)
		w.svarint(0)
		rec := &writer{}
		rec.svarint(0)
		rec.uvarint(1) // one section
		rec.u8(0x01)   // present
		rec.uvarint(1) // one layer
		rec.uvarint(0) // blob 0
		rec.u8(0)      // no biome sections
		rec.uvarint(0) // block entities
		rec.uvarint(0) // entities
		rec.svarint(0) // column tick
		rec.uvarint(0) // scheduled ticks
		rec.blob(nil)
		w.raw(rec.bytes())
		return w.bytes()
	}
	if _, err := ReadWorld(solidFile(body(1)), reg); err != nil {
		t.Fatalf("the last index naming the last palette entry was rejected: %v", err)
	}
	if _, err := ReadWorld(solidFile(body(2)), reg); err == nil {
		t.Fatal("a u8 index past the end of the local palette was accepted")
	}

	// The u16 half has its own loop and its own bound. A file reaching it
	// needs a 257-entry global palette, which says nothing more than this
	// does, so it is driven at the index decoder directly.
	wide := decBlob{refs: make([]uint32, 257), width: widthU16, idx: make([]byte, 8192)}
	for i := range wide.refs {
		wide.refs[i] = uint32(i)
	}
	var out [4096]uint16
	wide.idx[8190], wide.idx[8191] = 0x00, 0x01 // 256, the last entry
	if err := blobIndices(wide, len(wide.refs), &out); err != nil {
		t.Fatalf("a u16 index naming the last palette entry was rejected: %v", err)
	}
	wide.idx[8190], wide.idx[8191] = 0x01, 0x01 // 257, one past the end
	if err := blobIndices(wide, len(wide.refs), &out); err == nil {
		t.Fatal("a u16 index past the end of the local palette was accepted")
	}
}

// TestPaletteIndexWidthBoundary: 256 palette entries still address with one
// byte, 257 need two. The dense golden sits well past the boundary, so the
// transition itself needs its own check.
func TestPaletteIndexWidthBoundary(t *testing.T) {
	reg := testRegistry(t)
	size := func(states int) int {
		ch := chunk.New(reg, cube.Range{-64, 319})
		placeholder := placeholderRid(reg)
		c := Column{X: 0, Z: 0, Col: &chunk.Column{Chunk: ch}}
		for i := range states {
			x, z := uint8(i%16), uint8((i/16)%16)
			ch.SetBlock(x, -64, z, 0, placeholder)
			c.UnknownStates = append(c.UnknownStates, BlockState{
				Name: fmt.Sprintf("audit:w%04d", i), Version: 1,
			})
			c.Unknown = append(c.Unknown, UnknownBlock{
				Section: -4, Layer: 0,
				Index: uint16(x)<<8 | uint16(z)<<4, State: uint32(i),
			})
		}
		var buf bytes.Buffer
		if err := WriteWorld(&buf, &WorldData{Columns: []Column{c}}, reg, Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		return buf.Len()
	}
	// 255 preserved states plus air is 256 entries: one byte per index.
	// 256 plus air is 257: two bytes, so the section's index array doubles.
	small, large := size(255), size(256)
	if grew := large - small; grew < 4000 {
		t.Fatalf("crossing 256 palette entries grew the file by only %d bytes: "+
			"the two-byte index path may not have engaged", grew)
	}
}

// TestRejectsNonMinimalUniformWidth: the rule is "width is 0 if and only if
// paletteN is 1", and only the forward direction was checked. A uniform
// section could also be written with an index array of 4096 zeroes, which is a
// second encoding of the same section.
func TestRejectsNonMinimalUniformWidth(t *testing.T) {
	blob := func(width uint8, idx int) []byte {
		w := &writer{}
		w.uvarint(1) // one palette entry
		w.uvarint(0) // referencing global entry 0
		w.u8(width)
		w.b = append(w.b, make([]byte, idx)...)
		return w.bytes()
	}
	if _, err := decodeOneBlob(&reader{b: blob(widthUniform, 0)}); err != nil {
		t.Fatalf("a uniform single-entry blob was rejected: %v", err)
	}
	if _, err := decodeOneBlob(&reader{b: blob(widthU8, 4096)}); err == nil {
		t.Error("a single-entry palette with byte indices was accepted")
	}
	if _, err := decodeOneBlob(&reader{b: blob(widthU16, 8192)}); err == nil {
		t.Error("a single-entry palette with u16 indices was accepted")
	}
}

// TestRejectsBlobTableWaste: the table exists to store identical bytes once,
// so a repeat is a second encoding, and a blob nothing references is content
// no reader reads.
func TestRejectsBlobTableWaste(t *testing.T) {
	blob := func() []byte {
		w := &writer{}
		w.uvarint(1) // one palette entry
		w.uvarint(0) // referencing global entry 0
		w.u8(widthUniform)
		return w.bytes()
	}
	two := &writer{}
	two.uvarint(2)
	two.raw(blob())
	two.raw(blob())
	if _, err := decodeBlobTable(&reader{b: two.bytes()}); err == nil {
		t.Fatal("a repeated blob was accepted")
	}
	one := &writer{}
	one.uvarint(1)
	one.raw(blob())
	if _, err := decodeBlobTable(&reader{b: one.bytes()}); err != nil {
		t.Fatalf("a single blob was rejected: %v", err)
	}
}

// TestRejectsUnreferencedBlob: a table entry no record uses is dead weight two
// writers could differ on while encoding the same world.
func TestRejectsUnreferencedBlob(t *testing.T) {
	reg := testRegistry(t)
	body := func(blobs int) []byte {
		w := &writer{}
		w.blob(nil) // settings
		w.blob(nil) // user data
		w.uvarint(1)
		w.str("minecraft:stone")
		w.uvarint(0) // no properties
		w.uvarint(0) // no version overrides
		w.uvarint(0) // biome palette
		w.uvarint(uint64(blobs))
		for range blobs {
			w.uvarint(1) // one local entry
			w.uvarint(0) // global reference 0
			w.u8(widthUniform)
		}
		w.uvarint(0) // no chunk records
		return w.bytes()
	}
	if _, err := ReadWorld(solidFile(body(0)), reg); err != nil {
		t.Fatalf("a world with an empty blob table was rejected: %v", err)
	}
	if _, err := ReadWorld(solidFile(body(1)), reg); err == nil {
		t.Fatal("a blob no record references was accepted")
	}
}

// TestReaderEnforcesBlobFirstUseOrder: ids are assigned in first-use order,
// and that is visible on the wire. The body is assembled by hand so the
// reference sequence is the only thing wrong with it: the earlier version of
// this test patched bytes that landed inside the biome palette, so the file was
// rejected for a corrupt biome name and the check never ran.
func TestReaderEnforcesBlobFirstUseOrder(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	_ = stone
	// Two distinct uniform blobs, referenced by one record's two sections.
	body := func(first, second uint64) []byte {
		w := &writer{}
		w.blob(nil)
		w.blob(nil)
		w.uvarint(2) // block palette: stone, dirt, so neither blob is air
		w.str("minecraft:stone")
		w.uvarint(0)
		w.str("minecraft:dirt")
		w.uvarint(0)
		w.uvarint(0) // no version overrides
		w.uvarint(0) // no biome palette
		w.uvarint(2) // blob table: two distinct uniform blobs
		for _, ref := range []uint64{0, 1} {
			w.uvarint(1)
			w.uvarint(ref)
			w.u8(widthUniform)
		}
		w.uvarint(1) // one record
		w.svarint(0)
		w.svarint(0)
		rec := &writer{}
		rec.svarint(0)
		rec.uvarint(2) // two sections
		rec.u8(0x03)   // both present
		rec.uvarint(1) // section 0: one layer
		rec.uvarint(first)
		rec.uvarint(1) // section 1: one layer
		rec.uvarint(second)
		rec.u8(0)      // no biome sections
		rec.uvarint(0) // block entities
		rec.uvarint(0) // entities
		rec.svarint(0) // column tick
		rec.uvarint(0) // scheduled ticks
		rec.blob(nil)
		w.raw(rec.bytes())
		return w.bytes()
	}
	if _, err := ReadWorld(solidFile(body(0, 1)), reg); err != nil {
		t.Fatalf("blobs referenced in first-use order were rejected: %v", err)
	}
	if _, err := ReadWorld(solidFile(body(1, 0)), reg); err == nil {
		t.Fatal("blob ids referenced out of first-use order were accepted")
	}
}

// TestRejectsNonCanonicalSections: a section is present when it has content
// and absent when every layer is uniform air, so a present section holding
// only air is a second encoding of an absent one. A trailing all-air layer is
// the same rule one level down: a layer past the last stored one already reads
// as air.
func TestRejectsNonCanonicalSections(t *testing.T) {
	reg := testRegistry(t)
	air := reg.AirRuntimeID()
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	// Global palette: air at 0, stone at 1.
	rids := []uint32{air, stone}
	uniform := func(ref uint64) decBlob {
		return decBlob{refs: []uint32{uint32(ref)}, width: widthUniform}
	}
	for _, c := range []struct {
		name   string
		layers []decBlob
		ok     bool
	}{
		{"one stone layer", []decBlob{uniform(1)}, true},
		{"air under stone", []decBlob{uniform(0), uniform(1)}, true},
		// An all-air section has an all-air last layer, so one test covers
		// both rules and there is no input that separates them.
		{"only air", []decBlob{uniform(0)}, false},
		{"all layers air", []decBlob{uniform(0), uniform(0)}, false},
		{"trailing air", []decBlob{uniform(1), uniform(0)}, false},
	} {
		err := checkSectionCanonical(c.layers, rids, nil, air, 0)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok = %v", c.name, err, c.ok)
		}
	}
	// A preserved state stands in the palette as the placeholder, which may
	// itself be air, and is content regardless.
	if err := checkSectionCanonical([]decBlob{uniform(0)}, rids, []int32{0, -1}, air, 0); err != nil {
		t.Errorf("a layer holding a preserved state was called air: %v", err)
	}
}

// TestInternalAirLayerSurvives: layer numbers are semantic. Layer 1 is the
// waterlogging layer, so dropping an all-air layer 0 beneath it renumbers
// everything above and turns waterlogging into a solid liquid.
func TestInternalAirLayerSurvives(t *testing.T) {
	reg := testRegistry(t)
	water, _ := reg.StateToRuntimeID("minecraft:water", map[string]any{"liquid_depth": int32(0)})
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})

	ch := chunk.New(reg, cube.Range{-64, 319})
	ch.SetBlock(0, 100, 0, 0, stone) // a different section, so this one stays air
	ch.SetBlock(5, -60, 5, 1, water) // layer 1 only: layer 0 is uniformly air
	d := &WorldData{Columns: []Column{{X: 0, Z: 0, Col: &chunk.Column{Chunk: ch}}}}

	first := encode(t, d, reg, CompressionNone)
	got, err := ReadWorld(first, reg)
	if err != nil {
		t.Fatal(err)
	}
	gc := got.Columns[0].Col.Chunk
	if rid := gc.Block(5, -60, 5, 1); rid != water {
		t.Fatalf("water left layer 1 (found %d there): an internal air layer was dropped", rid)
	}
	if rid := gc.Block(5, -60, 5, 0); rid == water {
		t.Fatal("water arrived in layer 0: waterlogging became a liquid block")
	}
	if second := encode(t, got, reg, CompressionNone); !bytes.Equal(first, second) {
		t.Fatal("a chunk with an internal air layer does not survive encode, decode and encode")
	}
}

// TestTrailingAirLayersDropped: the flip side of the rule. A layer past the
// last stored one already reads as air, so trailing all-air layers must not
// reach the file, or one chunk would have an encoding per spare layer.
func TestTrailingAirLayersDropped(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	air := reg.AirRuntimeID()

	bare := chunk.New(reg, cube.Range{-64, 319})
	bare.SetBlock(0, -64, 0, 0, stone)

	padded := chunk.New(reg, cube.Range{-64, 319})
	padded.SetBlock(0, -64, 0, 0, stone)
	// Setting air on an unallocated layer is a no-op, so layers 1..3 are
	// brought into existence and then cleared.
	padded.SetBlock(0, -64, 0, 3, stone)
	padded.SetBlock(0, -64, 0, 3, air)

	a := encode(t, &WorldData{Columns: []Column{{X: 0, Z: 0, Col: &chunk.Column{Chunk: bare}}}}, reg, CompressionNone)
	b := encode(t, &WorldData{Columns: []Column{{X: 0, Z: 0, Col: &chunk.Column{Chunk: padded}}}}, reg, CompressionNone)
	if !bytes.Equal(a, b) {
		t.Fatalf("spare trailing air layers reached the file: %d vs %d bytes", len(a), len(b))
	}
}

// TestDroppedAirLayersDoNotCount: trailing all-air layers never reach the
// file, so their air references must not influence the palette order. A writer
// counting on the other side of the drop would order the palette differently.
func TestDroppedAirLayersDoNotCount(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	air := reg.AirRuntimeID()

	build := func(spare int) []byte {
		ch := chunk.New(reg, cube.Range{-64, 319})
		ch.SetBlock(0, -64, 0, 0, stone)
		for l := 1; l <= spare; l++ {
			// Setting air on an unallocated layer is a no-op, so the layer has
			// to be brought into existence and then cleared.
			ch.SetBlock(0, -64, 0, uint8(l), stone)
			ch.SetBlock(0, -64, 0, uint8(l), air)
		}
		return encode(t, &WorldData{Columns: []Column{{X: 0, Z: 0,
			Col: &chunk.Column{Chunk: ch}}}}, reg, CompressionNone)
	}
	// However many spare air layers the caller allocated, they are dropped and
	// contribute nothing, so the bytes are identical.
	a, b := build(0), build(3)
	if !bytes.Equal(a, b) {
		t.Fatalf("dropped air layers changed the file: %d vs %d bytes", len(a), len(b))
	}
}

// TestMaxLayerCellPadding: a cell at the layer limit still has its out-of-box
// padding cleared. Counting the layers in a uint8 wrapped the limit to zero and
// skipped the padding, so two structures differing only outside their own
// bounds encoded differently.
func TestMaxLayerCellPadding(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	dirt, _ := reg.StateToRuntimeID("minecraft:dirt", map[string]any{})
	air := reg.AirRuntimeID()

	build := func(pad uint32) []byte {
		data, err := NewStructureData([3]int32{1, 1, 1})
		if err != nil {
			t.Fatal(err)
		}
		sub := chunk.NewSubChunk(air)
		// Force 256 layers into existence, then place blocks in the last one.
		sub.SetBlock(0, 0, 0, maxLayers-1, stone)
		sub.SetBlock(15, 15, 15, maxLayers-1, pad) // outside the 1x1x1 box
		data.Cells[0] = sub
		var buf bytes.Buffer
		if err := WriteStructure(&buf, data, reg, Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	if a, b := build(stone), build(dirt); !bytes.Equal(a, b) {
		t.Fatalf("content outside the structure box reached the file: %d vs %d bytes", len(a), len(b))
	}
}

// TestUnknownStateInEmptySection: on a registry whose placeholder resolves to
// air, a section holding nothing but unresolved blocks has no storages at all.
// Skipping empty sections would drop the only record that they were there.
//
// The sidecar only speaks for positions where the placeholder is still in
// place, so this is specific to a registry that has none: with a real
// placeholder, air at that position means the entry is stale and ignoring it
// is correct.
func TestUnknownStateInEmptySection(t *testing.T) {
	reg := newNoPlaceholderRegistry(testRegistry(t))
	ch := chunk.New(reg, cube.Range{-64, 319})
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	ch.SetBlock(0, 100, 0, 0, stone) // content in a different section entirely

	d := &WorldData{Columns: []Column{{
		X: 0, Z: 0, Col: &chunk.Column{Chunk: ch},
		UnknownStates: []BlockState{{Name: "audit:lonely", Version: 1}},
		Unknown: []UnknownBlock{{
			Section: -4, Layer: 0,
			Index: uint16(3)<<8 | uint16(3)<<4, State: 0,
		}},
	}}}
	file := encode(t, d, reg, CompressionNone)
	if !bytes.Contains(file[headerSize:len(file)-footerSize], []byte("audit:lonely")) {
		t.Fatal("a preserved state in a section with no storages was dropped")
	}
	back, err := ReadWorld(file, reg)
	if err != nil {
		t.Fatal(err)
	}
	if len(back.Columns[0].Unknown) != 1 {
		t.Fatalf("recovered %d entries, want 1", len(back.Columns[0].Unknown))
	}
	if second := encode(t, back, reg, CompressionNone); !bytes.Equal(file, second) {
		t.Fatal("a preserved state in an empty section does not survive a round trip")
	}
}

// TestUnknownStateAboveAllocatedLayers: a preserved state can name a layer the
// runtime never allocated. On a registry whose placeholder resolves to air, a
// layer holding only unresolved blocks has no storage, and neither does the
// section beneath it, so a writer that walks only allocated layers drops
// exactly the entries the sidecar exists for. An all-air object and one
// carrying an unresolved layer-1 state would then encode identically.
func TestUnknownStateAboveAllocatedLayers(t *testing.T) {
	reg := newNoPlaceholderRegistry(testRegistry(t))
	build := func(withState bool) []byte {
		ch := chunk.New(reg, cube.Range{-64, 319})
		c := Column{X: 0, Z: 0, Col: &chunk.Column{Chunk: ch}}
		if withState {
			c.UnknownStates = []BlockState{{Name: "audit:layer1", Version: 1}}
			c.Unknown = []UnknownBlock{{
				Section: -4, Layer: 1, Index: WholeStorage, State: 0,
			}}
		}
		var buf bytes.Buffer
		if err := WriteWorld(&buf, &WorldData{Columns: []Column{c}}, reg,
			Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	with, without := build(true), build(false)
	if bytes.Equal(with, without) {
		t.Fatal("an unresolved state in an unallocated layer encodes like an empty world")
	}
	if !bytes.Contains(with, []byte("audit:layer1")) {
		t.Fatal("the state is not in the palette")
	}
	back, err := ReadWorld(with, reg)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(back.Columns[0].Unknown); n != 1 || back.Columns[0].Unknown[0].Layer != 1 {
		t.Fatalf("recovered %d entries at %v, want one in layer 1", n, back.Columns[0].Unknown)
	}
	// Layer 0 has to survive as an internal all-air layer, or layer 1 would
	// have been renumbered on the way out.
	if second := encode(t, back, reg, CompressionNone); !bytes.Equal(with, second) {
		t.Fatal("a state above the allocated layers does not survive a round trip")
	}
}

// TestRejectsLightBitsetPadding: light has its own presence bitset and its own
// read path, so the padding rule has to be driven there too.
func TestRejectsLightBitsetPadding(t *testing.T) {
	clean := recordFields{haveLight: true, lightPresence: 0}
	if _, err := parseRecordBody(&reader{b: recordBody(clean)}, tableBlobSource(nil, nil, nil), true, 0, 0); err != nil {
		t.Fatalf("a clean light bitset was rejected: %v", err)
	}
	padded := clean
	padded.lightPresence = 1 << 7 // section 0 absent, padding bit set
	if _, err := parseRecordBody(&reader{b: recordBody(padded)}, tableBlobSource(nil, nil, nil), true, 0, 0); err == nil {
		t.Fatal("light presence padding was accepted")
	}
}

// TestRejectsLightEntryFlags: a present light entry names which arrays follow.
// Zero is a second encoding of an absent entry, and the bits above the two
// defined ones are reserved. The test supplies full arrays so truncation
// cannot be what decides the outcome.
func TestRejectsLightEntryFlags(t *testing.T) {
	body := make([]byte, 2*lightArrayLen)
	for _, c := range []struct {
		name  string
		flags byte
		ok    bool
	}{
		{"block only", 1, true},
		{"sky only", 2, true},
		{"both", 3, true},
		{"neither", 0, false},
		{"reserved bit", 0x04, false},
		{"reserved high bit", 0x80, false},
	} {
		f := recordFields{haveLight: true, lightPresence: 1, lightFlags: c.flags, lightBody: body}
		_, err := parseRecordBody(&reader{b: recordBody(f)}, tableBlobSource(nil, nil, nil), true, 0, 0)
		if (err == nil) != c.ok {
			t.Errorf("light flags %s (0x%02X): err = %v, want ok = %v", c.name, c.flags, err, c.ok)
		}
	}
}

// TestRejectsStoreLightWithoutLight: the flag claims the records carry light.
// Over a world with none it is a second encoding of the same world with the
// flag clear, and content identity covers the whole body.
func TestRejectsStoreLightWithoutLight(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	ch := chunk.New(reg, cube.Range{-64, 319})
	ch.SetBlock(0, -64, 0, 0, stone)
	d := &WorldData{Columns: []Column{{X: 0, Z: 0, Col: &chunk.Column{Chunk: ch}}}}

	// A writer asked for light over a world that has none clears the flag
	// rather than writing an empty light section.
	var buf bytes.Buffer
	if err := WriteWorld(&buf, d, reg, Options{Compression: CompressionNone, StoreLight: true}); err != nil {
		t.Fatal(err)
	}
	h, _, err := parseFrame(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if h.flags&FlagStoreLight != 0 {
		t.Fatal("StoreLight was set over a world carrying no light")
	}
	// The same world with light baked in does set it.
	chunk.LightArea([]*chunk.Chunk{ch}, 0, 0).Fill()
	var lit bytes.Buffer
	if err := WriteWorld(&lit, d, reg, Options{Compression: CompressionNone, StoreLight: true}); err != nil {
		t.Fatal(err)
	}
	h, _, err = parseFrame(lit.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if h.flags&FlagStoreLight == 0 {
		t.Fatal("StoreLight was clear over a world carrying light")
	}

	// The reader half. A writer that never emits the combination says nothing
	// about what a reader accepts, and this rule is about files, not writers:
	// the flag set over records that carry no light nibble is exactly the
	// second encoding the rule forbids, and only a reader can refuse it.
	const flags = FlagUncompressed | FlagStoreLight
	dark := oneRecordBody(recordBody(recordFields{haveLight: true, lightPresence: 0}))
	if _, err := ReadWorld(solidFileFlags(dark, flags), reg); err == nil {
		t.Fatal("StoreLight over records carrying no light was accepted")
	}
	// The same file with one light entry present is accepted, so the rejection
	// above is the flag-versus-content rule and not the record layout.
	arrays := make([]byte, 2*lightArrayLen)
	bright := oneRecordBody(recordBody(recordFields{
		haveLight: true, lightPresence: 1, lightFlags: 3, lightBody: arrays,
	}))
	if _, err := ReadWorld(solidFileFlags(bright, flags), reg); err != nil {
		t.Fatalf("StoreLight over a record carrying light was rejected: %v", err)
	}
}

// TestBoundsDecodedStorages: a stored layer is one blob reference on the wire
// and a live paletted storage in memory, so a few hundred kilobytes of
// repeated references can materialise tens of gigabytes. The byte ceilings
// bound the input and not the result.
func TestBoundsDecodedStorages(t *testing.T) {
	b := &storageBudget{limit: maxDecodedStorages}
	if err := b.charge(maxDecodedStorages); err != nil {
		t.Fatalf("the budget refused its own limit: %v", err)
	}
	if err := b.charge(1); err == nil {
		t.Fatal("the budget did not stop at its limit")
	}
	// And it accumulates across records rather than resetting per record,
	// which is what makes it a file-wide ceiling.
	c := &storageBudget{limit: 10}
	if err := c.charge(6); err != nil {
		t.Fatal(err)
	}
	if err := c.charge(6); err == nil {
		t.Fatal("the budget reset between charges")
	}
}

// parityShape describes one unit of stored content in terms both decoders
// understand: a blob table of uniform blobs naming global palette references, a
// single present unit whose layers name blob ids, and a block-entity list. A
// world's chunk record and a structure's cell are the same shape read by two
// separate implementations, which is the whole reason this file needs the test
// below.
type parityShape struct {
	blobs  []uint64    // one uniform blob per entry, naming that global reference
	layers []uint64    // the present unit's layers, in order, as blob ids
	bes    [][3]uint64 // block entity positions as (x, y, z)
}

// palette is the three-entry global block palette both bodies share: air so a
// blob can be uniform air, and two solid blocks so a layer need not be.
func (p parityShape) palette(w *writer) {
	w.uvarint(3)
	for _, name := range []string{"minecraft:air", "minecraft:dirt", "minecraft:stone"} {
		w.str(name)
		w.uvarint(0)
	}
	w.uvarint(0) // no version overrides
}

func (p parityShape) table(w *writer) {
	w.uvarint(uint64(len(p.blobs)))
	for _, ref := range p.blobs {
		w.uvarint(1)
		w.uvarint(ref)
		w.u8(widthUniform)
	}
}

// worldBody renders the shape as a solid world body: one chunk record spanning
// sections 0..0, so a block entity's Y lies in 0..15 as it does in the cell.
func (p parityShape) worldBody() []byte {
	w := &writer{}
	for range 2 {
		w.blob(nil)
	}
	p.palette(w)
	w.uvarint(0) // biome palette
	p.table(w)
	w.uvarint(1) // one record
	w.svarint(0)
	w.svarint(0)
	rec := &writer{}
	rec.svarint(0) // minSection
	rec.uvarint(1) // sectionN
	rec.u8(0x01)   // the one section is present
	rec.uvarint(uint64(len(p.layers)))
	for _, id := range p.layers {
		rec.uvarint(id)
	}
	rec.u8(0) // no biome sections
	rec.uvarint(uint64(len(p.bes)))
	for _, pos := range p.bes {
		rec.u8(uint8(pos[2]<<4 | pos[0]))
		rec.svarint(int64(pos[1]))
		rec.blob(emptyCompound())
	}
	rec.uvarint(0) // entities
	rec.svarint(0) // column tick
	rec.uvarint(0) // scheduled updates
	rec.blob(nil)
	w.raw(rec.bytes())
	return w.bytes()
}

// structureBody renders the same shape as a 16x16x16 structure: one cell,
// holding the same layers and the same block entities.
func (p parityShape) structureBody() []byte {
	w := &writer{}
	for range 2 {
		w.blob(nil)
	}
	p.palette(w)
	w.uvarint(0) // biome palette: structures store none
	p.table(w)
	for range 3 {
		w.uvarint(16) // size: exactly one cell
	}
	for range 3 {
		w.svarint(0) // origin
	}
	w.u8(0x01) // the one cell is present
	w.uvarint(uint64(len(p.layers)))
	for _, id := range p.layers {
		w.uvarint(id)
	}
	w.uvarint(uint64(len(p.bes)))
	for _, pos := range p.bes {
		for i := range 3 {
			w.uvarint(pos[i])
		}
		w.blob(emptyCompound())
	}
	w.uvarint(0) // entities
	return w.bytes()
}

// TestDecodersAgreeOnValidity: ReadStructure is a second implementation of
// ReadWorld's record loop, and it has drifted every time either was touched --
// four of the six gaps the freeze triage found were exactly that, rules the
// world reader enforced and the structure reader had never learned. A test that
// exercises one decoder cannot see the other lose a check, and a rule stated
// once and enforced once is how a strict reader and a lenient one end up
// disagreeing about which files are valid.
//
// So the shapes below are rendered into both containers and the two decoders
// are required to reach the same verdict. It fails when either side gains or
// loses a rule the other does not have, which is the event worth catching:
// what it says about a shared check is only that the check is shared.
func TestDecodersAgreeOnValidity(t *testing.T) {
	reg := testRegistry(t)
	const (
		air   = 0
		dirt  = 1
		stone = 2
	)
	clean := parityShape{
		blobs:  []uint64{dirt, stone},
		layers: []uint64{0, 1},
		bes:    [][3]uint64{{1, 1, 1}, {2, 1, 1}},
	}
	for _, c := range []struct {
		rule  string
		shape parityShape
		valid bool
	}{
		{"a well-formed unit", clean, true},
		{"a blob the table carries and nothing references (§3.4)",
			parityShape{blobs: []uint64{dirt, stone}, layers: []uint64{0}}, false},
		{"blob ids named out of first-use order (§3.4)",
			parityShape{blobs: []uint64{dirt, stone}, layers: []uint64{1, 0}}, false},
		{"a blob reference past the end of the table",
			parityShape{blobs: []uint64{dirt}, layers: []uint64{0, 1}}, false},
		{"a table repeating a blob (§3.4)",
			parityShape{blobs: []uint64{dirt, dirt}, layers: []uint64{0, 1}}, false},
		{"a present unit declaring no layers",
			parityShape{}, false},
		{"a unit ending in an all-air layer (§4.3)",
			parityShape{blobs: []uint64{dirt, air}, layers: []uint64{0, 1}}, false},
		{"block entities out of order (§4.8)",
			parityShape{blobs: []uint64{dirt}, layers: []uint64{0}, bes: [][3]uint64{{2, 1, 1}, {1, 1, 1}}}, false},
		{"two block entities at one position (§4.8)",
			parityShape{blobs: []uint64{dirt}, layers: []uint64{0}, bes: [][3]uint64{{1, 1, 1}, {1, 1, 1}}}, false},
	} {
		_, wErr := ReadWorld(solidFile(c.shape.worldBody()), reg)
		_, sErr := ReadStructure(structureFile(FlagUncompressed, c.shape.structureBody()), reg)
		if c.valid {
			if wErr != nil {
				t.Errorf("%s: the world decoder rejected it: %v", c.rule, wErr)
			}
			if sErr != nil {
				t.Errorf("%s: the structure decoder rejected it: %v", c.rule, sErr)
			}
			continue
		}
		if wErr == nil {
			t.Errorf("%s: the world decoder accepted it", c.rule)
		}
		if sErr == nil {
			t.Errorf("%s: the structure decoder accepted it", c.rule)
		}
	}
}
