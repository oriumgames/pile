package format

import (
	"bytes"
	"testing"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

// TestPaletteOrderFollowsEncodedBytes: canonical palette order is defined on an entry's
// encoded bytes, so any language reproduces it and preserved and registry states share
// one key space.
func TestPaletteOrderFollowsEncodedBytes(t *testing.T) {
	b := newBlockPaletteBuilder(testRegistry(t))
	b.addState(BlockState{Name: "audit:zzz", Version: 1})
	b.addState(BlockState{Name: "audit:a", Version: 2})
	enc, remap, err := b.finalize()
	if err != nil {
		t.Fatal(err)
	}
	// Equal counts, so the encoded bytes decide. The length prefix leads, so
	// the shorter name comes first.
	short, long := bytes.Index(enc, []byte("audit:a")), bytes.Index(enc, []byte("audit:zzz"))
	if short < 0 || long < 0 {
		t.Fatalf("palette lost an entry: %x", enc)
	}
	if short > long {
		t.Fatalf("palette order ignores the encoded bytes: audit:a at %d, audit:zzz at %d", short, long)
	}
	if remap[0] == remap[1] {
		t.Fatal("two distinct states collapsed to one palette index")
	}

	// Same state at two versions: distinct entries, ordered by version.
	b2 := newBlockPaletteBuilder(testRegistry(t))
	i1 := b2.addState(BlockState{Name: "audit:x", Version: 7})
	i2 := b2.addState(BlockState{Name: "audit:x", Version: 3})
	_, remap2, err := b2.finalize()
	if err != nil {
		t.Fatal(err)
	}
	if remap2[i1] < remap2[i2] {
		t.Fatal("equal states are not ordered by ascending version")
	}
}

// TestPaletteMergesIdenticalEntries: entries that encode identically at one version are
// one state, with nothing to order two copies by.
func TestPaletteMergesIdenticalEntries(t *testing.T) {
	b := newBlockPaletteBuilder(testRegistry(t))
	i1 := b.addState(BlockState{Name: "audit:same", Properties: map[string]any{"k": int32(1)}})
	b.ent = append(b.ent, blockPaletteEntry{
		name: "audit:same", props: map[string]any{"k": int32(1)}, count: 1,
	})
	i2 := uint32(len(b.ent) - 1)
	_, remap, err := b.finalize()
	if err != nil {
		t.Fatal(err)
	}
	if remap[i1] != remap[i2] {
		t.Fatalf("identical states kept separate palette indices %d and %d", remap[i1], remap[i2])
	}
}

// TestAliasedRuntimeIDsCollapse: two runtime IDs for one state give one palette entry,
// and a section holding only those is uniform. The reader requires strictly ascending
// references.
func TestAliasedRuntimeIDsCollapse(t *testing.T) {
	reg := newAliasRegistry(testRegistry(t))
	twin := reg.alias - 1

	// Fill a whole section, so a correct merge leaves it genuinely uniform.
	ch := chunk.New(reg, cube.Range{-64, 319})
	for x := range uint8(16) {
		for z := range uint8(16) {
			for y := int16(-64); y < -48; y++ {
				rid := twin
				if (x+z+uint8(y&15))%2 == 0 {
					rid = reg.alias
				}
				ch.SetBlock(x, y, z, 0, rid)
			}
		}
	}
	d := &WorldData{Columns: []Column{{X: 0, Z: 0, Col: &chunk.Column{Chunk: ch}}}}
	var buf bytes.Buffer
	if err := WriteWorld(&buf, d, reg, Options{Compression: CompressionNone}); err != nil {
		t.Fatal(err)
	}
	// The reader rejects a section palette whose references repeat, so a
	// failure to merge shows up here first.
	got, err := ReadWorld(buf.Bytes(), reg)
	if err != nil {
		t.Fatalf("aliased runtime IDs produced a file the reader rejects: %v", err)
	}
	sub := got.Columns[0].Col.Chunk.Sub()[0]
	if n := sub.Layers()[0].Palette().Len(); n != 1 {
		t.Fatalf("section palette has %d entries, want 1: aliased states did not merge", n)
	}

	// The same content addressed through a single runtime ID must give the
	// same bytes: which ID a registry happened to hand out is not content.
	plain := chunk.New(reg, cube.Range{-64, 319})
	for x := range uint8(16) {
		for z := range uint8(16) {
			for y := int16(-64); y < -48; y++ {
				plain.SetBlock(x, y, z, 0, twin)
			}
		}
	}
	var single bytes.Buffer
	if err := WriteWorld(&single, &WorldData{Columns: []Column{{X: 0, Z: 0,
		Col: &chunk.Column{Chunk: plain}}}}, reg, Options{Compression: CompressionNone}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), single.Bytes()) {
		t.Fatalf("aliased and single-ID encodings differ: %d vs %d bytes", buf.Len(), single.Len())
	}
}

// TestAliasCountsOneAppearance: the reference count is the number of local palettes
// holding a state, so two aliases in one palette count once.
func TestAliasCountsOneAppearance(t *testing.T) {
	reg := newAliasRegistry(testRegistry(t))
	twin := reg.alias - 1
	other, _ := reg.StateToRuntimeID("minecraft:dirt", map[string]any{})

	build := func(second uint32) []byte {
		ch := chunk.New(reg, cube.Range{-64, 319})
		ch.SetBlock(0, -64, 0, 0, twin)
		ch.SetBlock(1, -64, 0, 0, second)
		ch.SetBlock(2, -64, 0, 0, other)
		var buf bytes.Buffer
		if err := WriteWorld(&buf, &WorldData{Columns: []Column{{X: 0, Z: 0,
			Col: &chunk.Column{Chunk: ch}}}}, reg, Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	// Replacing one alias with the other leaves the block states unchanged.
	if a, b := build(reg.alias), build(twin); !bytes.Equal(a, b) {
		t.Fatalf("the choice of alias changed the file: %d vs %d bytes", len(a), len(b))
	}
}

// TestPaletteCountsOccurrencesNotBlobs: references are counted before blob
// deduplication, so a blob shared by many sections counts once per section.
func TestPaletteCountsOccurrencesNotBlobs(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	dirt, _ := reg.StateToRuntimeID("minecraft:dirt", map[string]any{})

	// Dirt is in one section and two distinct blobs, stone in four sections sharing one
	// blob. Counting blobs would put dirt first, counting occurrences puts stone first.
	ch := chunk.New(reg, cube.Range{-64, 319})
	for sec := range int16(4) {
		y := -64 + sec*16
		for x := range uint8(16) {
			for z := range uint8(16) {
				ch.SetBlock(x, y, z, 0, stone)
			}
		}
	}
	ch.SetBlock(0, 100, 0, 0, dirt)
	ch.SetBlock(1, 116, 1, 0, dirt)

	file := encode(t, &WorldData{Columns: []Column{{X: 0, Z: 0,
		Col: &chunk.Column{Chunk: ch}}}}, reg, CompressionNone)
	body := file[headerSize : len(file)-footerSize]
	si, di := bytes.Index(body, []byte("minecraft:stone")), bytes.Index(body, []byte("minecraft:dirt"))
	if si < 0 || di < 0 {
		t.Fatal("palette lost an entry")
	}
	if si > di {
		t.Fatal("the palette is ordered by distinct blobs rather than by occurrences")
	}
}

// Rules the writer and the reader must both enforce.

// TestRejectsUnorderedStateProperties: writers sort property keys, so the reader must
// too. A repeated key would silently let the later value win.
func TestRejectsUnorderedStateProperties(t *testing.T) {
	reg := testRegistry(t)
	// A palette with one entry carrying two properties, written by hand so
	// the order can be chosen.
	build := func(k1, k2 string) []byte {
		w := &writer{}
		w.uvarint(1) // one entry
		w.str("audit:props")
		w.uvarint(2)
		for _, k := range []string{k1, k2} {
			w.str(k)
			w.u8(propInt)
			w.u32(1)
		}
		w.uvarint(0) // no version overrides
		return w.bytes()
	}
	if _, _, _, err := decodeBlockPalette(&reader{b: build("a", "b")}, reg, writeBlockVersion); err != nil {
		t.Fatalf("ascending keys were rejected: %v", err)
	}
	if _, _, _, err := decodeBlockPalette(&reader{b: build("b", "a")}, reg, writeBlockVersion); err == nil {
		t.Fatal("out-of-order property keys were accepted")
	}
	if _, _, _, err := decodeBlockPalette(&reader{b: build("a", "a")}, reg, writeBlockVersion); err == nil {
		t.Fatal("a repeated property key was accepted")
	}
}

// TestWriterSortsStateProperties is the writer half of the property ordering rule.
func TestWriterSortsStateProperties(t *testing.T) {
	b := newBlockPaletteBuilder(testRegistry(t))
	b.addState(BlockState{Name: "audit:p", Properties: map[string]any{
		"zeta": int32(1), "alpha": int32(2), "mu": int32(3),
	}, Version: 1})
	enc, _, err := b.finalize()
	if err != nil {
		t.Fatal(err)
	}
	// Parsing enforces ascending keys, so an unsorted palette fails here.
	if _, _, _, err := decodeBlockPalette(&reader{b: enc}, testRegistry(t), writeBlockVersion); err != nil {
		t.Fatalf("the writer emitted properties its own reader rejects: %v", err)
	}
	ai, mi, zi := bytes.Index(enc, []byte("alpha")), bytes.Index(enc, []byte("mu")), bytes.Index(enc, []byte("zeta"))
	if ai < 0 || mi < 0 || zi < 0 || !(ai < mi && mi < zi) {
		t.Fatalf("properties are not in ascending order: alpha@%d mu@%d zeta@%d", ai, mi, zi)
	}
}

// TestRejectsDuplicatePaletteEntries: the writer merges identical entries, so a file
// carrying both is a second encoding.
func TestRejectsDuplicatePaletteEntries(t *testing.T) {
	reg := testRegistry(t)
	blocks := func(n int) []byte {
		w := &writer{}
		w.uvarint(uint64(n))
		for range n {
			w.str("minecraft:stone")
			w.uvarint(0)
		}
		w.uvarint(0)
		return w.bytes()
	}
	if _, _, _, err := decodeBlockPalette(&reader{b: blocks(1)}, reg, writeBlockVersion); err != nil {
		t.Fatalf("a single entry was rejected: %v", err)
	}
	if _, _, _, err := decodeBlockPalette(&reader{b: blocks(2)}, reg, writeBlockVersion); err == nil {
		t.Fatal("a duplicate block palette entry was accepted")
	}

	biomes := func(names ...string) []byte {
		w := &writer{}
		w.uvarint(uint64(len(names)))
		for _, n := range names {
			w.str(n)
		}
		return w.bytes()
	}
	if _, _, _, err := decodeBiomePalette(&reader{b: biomes("minecraft:plains", "minecraft:ocean")}); err != nil {
		t.Fatalf("distinct biomes were rejected: %v", err)
	}
	if _, _, _, err := decodeBiomePalette(&reader{b: biomes("minecraft:plains", "minecraft:plains")}); err == nil {
		t.Fatal("a duplicate biome palette entry was accepted")
	}
}

// TestRejectsRedundantVersionOverride: an override equal to the palette's own
// version says nothing, so it is a second encoding of the same entry.
func TestRejectsRedundantVersionOverride(t *testing.T) {
	reg := testRegistry(t)
	build := func(version int32) []byte {
		w := &writer{}
		w.uvarint(1)
		w.str("audit:v")
		w.uvarint(0)
		w.uvarint(1) // one override
		w.uvarint(0) // index 0
		w.i32(version)
		return w.bytes()
	}
	if _, _, _, err := decodeBlockPalette(&reader{b: build(17825806)}, reg, writeBlockVersion); err != nil {
		t.Fatalf("a genuine override was rejected: %v", err)
	}
	if _, _, _, err := decodeBlockPalette(&reader{b: build(0)}, reg, writeBlockVersion); err == nil {
		t.Fatal("a zero override was accepted")
	}
	// An override repeating the palette's own version is a second encoding of no override.
	if _, _, _, err := decodeBlockPalette(&reader{b: build(writeBlockVersion)}, reg, writeBlockVersion); err == nil {
		t.Fatal("an override equal to the palette's own version was accepted")
	}
}

// TestDuplicateCheckIgnoresOwnVersion: one state at the palette's version and again at
// the version this program writes is two entries. Validity must not depend on the
// version of the program that reads the file.
func TestDuplicateCheckIgnoresOwnVersion(t *testing.T) {
	reg := testRegistry(t)
	older := writeBlockVersion - 1
	for _, name := range []string{"minecraft:stone", "audit:unknown"} {
		w := &writer{}
		w.uvarint(2)
		for range 2 {
			w.str(name)
			w.uvarint(0)
		}
		w.uvarint(1) // one override, on entry 1
		w.uvarint(1)
		w.i32(writeBlockVersion)
		rids, _, states, err := decodeBlockPalette(&reader{b: w.bytes()}, reg, older)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(rids) != 2 {
			t.Fatalf("%s: %d entries, want 2", name, len(rids))
		}
		if name == "minecraft:stone" {
			continue
		}
		// Unresolved states keep their versions, so a rewrite keeps both entries.
		b := newBlockPaletteBuilder(reg)
		for _, st := range states {
			b.addState(st)
		}
		enc, _, err := b.finalize()
		if err != nil {
			t.Fatal(err)
		}
		_, _, again, err := decodeBlockPalette(&reader{b: enc}, reg, writeBlockVersion)
		if err != nil {
			t.Fatalf("the rewritten palette was rejected: %v", err)
		}
		if len(again) != 2 || again[0].Version == again[1].Version {
			t.Fatalf("rewritten states = %v, want one at each version", again)
		}
	}
}
