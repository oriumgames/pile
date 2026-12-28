package format

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

// TestUnknownDefaultBiomePreserved: the default biome can itself be a name no
// registry resolves, and its sections are elided from the file. Without a
// sidecar entry for them the name survives in the bytes but not through a read
// and rewrite.
func TestUnknownDefaultBiomePreserved(t *testing.T) {
	reg := testRegistry(t)
	ch := chunk.New(reg, cube.Range{-64, 319})
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	ch.SetBlock(0, -64, 0, 0, stone)
	// The sidecar only re-substitutes where the reader's fallback biome is
	// still in place, so every section has to hold that fallback. Marking all
	// of them makes the unresolved name the most common one, which is what
	// puts it in the header as the default and elides every section.
	plains := uint32(1)
	if b, ok := world.BiomeByName(plainsBiomeName()); ok {
		plains = uint32(b.EncodeBiome())
	}
	r := ch.Range()
	for x := range uint8(16) {
		for z := range uint8(16) {
			for y := int16(r[0]); y <= int16(r[1]); y++ {
				ch.SetBiome(x, y, z, plains)
			}
		}
	}
	var unknownBiomes []UnknownBlock
	for sec := int32(r[0] >> 4); sec <= int32(r[1]>>4); sec++ {
		unknownBiomes = append(unknownBiomes, UnknownBlock{
			Section: sec, Index: WholeStorage, State: 0,
		})
	}
	d := &WorldData{Columns: []Column{{
		X: 0, Z: 0, Col: &chunk.Column{Chunk: ch},
		UnknownBiomeNames: []string{"audit:unknown"},
		UnknownBiomes:     unknownBiomes,
	}}}
	first := encode(t, d, reg, CompressionNone)
	back, err := ReadWorld(first, reg)
	if err != nil {
		t.Fatal(err)
	}
	if len(back.Columns[0].UnknownBiomes) == 0 {
		t.Fatal("the unresolved default biome was not reported: a rewrite renames it")
	}
	if second := encode(t, back, reg, CompressionNone); !bytes.Equal(first, second) {
		t.Fatal("an unresolved default biome does not survive encode, decode and encode")
	}
}

// TestBiomeNamesAreNamespaced: biome names are fully qualified on the wire.
// Dragonfly names vanilla biomes bare, but a bare name is not a stable
// identifier outside its own registry, and accepting both spellings would give
// one biome two encodings.
func TestBiomeNamesAreNamespaced(t *testing.T) {
	reg := testRegistry(t)
	file := encode(t, testWorld(t, reg), reg, CompressionNone)
	body := file[headerSize : len(file)-footerSize]
	if !bytes.Contains(body, []byte("minecraft:ocean")) {
		t.Fatal("the biome palette does not carry a namespaced name")
	}
	if bytes.Contains(body, []byte("\x05ocean")) {
		t.Fatal("the biome palette still carries a bare name")
	}

	// A bare name is not a second spelling of the same biome; it is invalid.
	// The palette is built here rather than patched in place: overwriting a
	// name with a shorter one desynchronises the stream, and the file is then
	// rejected for corruption without the namespace rule ever running.
	palette := func(name string) []byte {
		w := &writer{}
		w.uvarint(1)
		w.str(name)
		return w.bytes()
	}
	if _, _, _, err := decodeBiomePalette(&reader{b: palette("minecraft:ocean")}); err != nil {
		t.Fatalf("a namespaced name was rejected: %v", err)
	}
	_, _, _, err := decodeBiomePalette(&reader{b: palette("ocean")})
	if err == nil {
		t.Fatal("a bare biome name was accepted")
	}
	if !strings.Contains(err.Error(), "namespaced") {
		t.Errorf("rejected by %v, not by the namespace rule", err)
	}

	// The writer half. A bare name reaches the palette builder from a caller
	// that supplies its own biome registry, and the builder has to refuse it:
	// nothing above drives that, so without this the writer's check could be
	// deleted and the suite stayed green.
	b := newBiomePaletteBuilder()
	b.addName("ocean")
	if _, _, err := b.finalize(); err == nil {
		t.Fatal("the writer emitted a bare biome name")
	} else if !strings.Contains(err.Error(), "namespaced") {
		t.Errorf("the writer refused by %v, not by the namespace rule", err)
	}
	b = newBiomePaletteBuilder()
	b.addName("minecraft:ocean")
	if _, _, err := b.finalize(); err != nil {
		t.Errorf("the writer refused a namespaced name: %v", err)
	}
}

// TestAbsentBiomeFallbackIsVersionStable: a file that names no default biome
// still has to decode the same way on every game version, so the fallback for
// an absent section is a name resolved at run time, not a numeric id. Id 0 is
// a registry index whose meaning is a version property; today it is ocean.
func TestAbsentBiomeFallbackIsVersionStable(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	ch := chunk.New(reg, cube.Range{-64, 319})
	ch.SetBlock(0, -64, 0, 0, stone)

	// Biomes skipped: every section is absent and no default is named, which
	// is the case the fallback exists for.
	var buf bytes.Buffer
	if err := WriteWorld(&buf, &WorldData{Columns: []Column{{X: 0, Z: 0,
		Col: &chunk.Column{Chunk: ch}}}}, reg, Options{
		Compression: CompressionNone, SkipBiomes: true,
	}); err != nil {
		t.Fatal(err)
	}
	h, _, err := parseFrame(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if h.flags&FlagDefaultBiome != 0 {
		t.Fatal("the fixture names a default biome, so it does not reach the fallback")
	}
	got, err := ReadWorld(buf.Bytes(), reg)
	if err != nil {
		t.Fatal(err)
	}
	// The expectation is resolved from the name, independently of the function
	// under test. Taking it from fallbackBiomeID made the assertion move with
	// whatever that function returned, and biomeName was no help either: it
	// answers "minecraft:plains" for any id no biome has, so a fallback that
	// resolved to nothing at all still looked like plains.
	plains, ok := world.BiomeByName(strings.TrimPrefix(plainsBiomeName(), "minecraft:"))
	if !ok {
		t.Fatalf("this runtime does not know %s", plainsBiomeName())
	}
	want := uint32(plains.EncodeBiome())
	id := got.Columns[0].Col.Chunk.Biome(0, 0, 0)
	if id != want {
		t.Fatalf("absent biome decoded as id %d, want %d, the id this runtime gives %s",
			id, want, plainsBiomeName())
	}
	// And that id names a biome this runtime actually has, resolved through
	// the registry rather than through the helper that falls back to plains.
	back, ok := world.BiomeByID(int(id))
	if !ok {
		t.Fatalf("the absent-biome fallback decoded to id %d, which names no biome", id)
	}
	if name := qualifyBiome(back.String()); name != plainsBiomeName() {
		t.Fatalf("the fallback resolves to %q, want %q", name, plainsBiomeName())
	}
}

// TestPositionalUnknownBiomes: a preserved biome names a position, not a
// palette slot. Renaming the slot gives one name to every position sharing it,
// and a uniform section has no indices to consult at all.
func TestPositionalUnknownBiomes(t *testing.T) {
	reg := testRegistry(t)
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
	d := &WorldData{Columns: []Column{{
		X: 0, Z: 0, Col: &chunk.Column{Chunk: ch},
		UnknownBiomeNames: []string{"audit:a", "audit:b"},
		UnknownBiomes: []UnknownBlock{
			{Section: -4, Index: 0, State: 0},
			{Section: -4, Index: 1, State: 1},
		},
	}}}
	file := encode(t, d, reg, CompressionNone)
	body := file[headerSize : len(file)-footerSize]
	for _, name := range []string{"audit:a", "audit:b", "minecraft:plains"} {
		if !bytes.Contains(body, []byte(name)) {
			t.Fatalf("the biome palette lost %q: a uniform section cannot carry positional names", name)
		}
	}
	back, err := ReadWorld(file, reg)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(back.Columns[0].UnknownBiomes); n != 2 {
		t.Fatalf("recovered %d positional biomes, want 2", n)
	}
	if second := encode(t, back, reg, CompressionNone); !bytes.Equal(file, second) {
		t.Fatal("positional preserved biomes do not survive a round trip")
	}
}

// TestMalformedBiomeSidecarErrors: a sidecar naming a state the column does
// not carry is malformed input. Writers report it; they do not panic.
func TestMalformedBiomeSidecarErrors(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	plains := fallbackBiomeID()
	for _, idx := range []uint16{WholeStorage, 0} {
		ch := chunk.New(reg, cube.Range{-64, 319})
		ch.SetBlock(0, -64, 0, 0, stone)
		for x := range uint8(16) {
			for z := range uint8(16) {
				for y := int16(-64); y < -48; y++ {
					ch.SetBiome(x, y, z, plains)
				}
			}
		}
		d := &WorldData{Columns: []Column{{
			X: 0, Z: 0, Col: &chunk.Column{Chunk: ch},
			UnknownBiomes: []UnknownBlock{{Section: -4, Index: idx, State: 0}},
		}}}
		var buf bytes.Buffer
		if err := WriteWorld(&buf, d, reg, Options{Compression: CompressionNone}); err == nil {
			t.Errorf("index %d: a sidecar with no names was accepted", idx)
		}
	}
}

// TestBiomeAliasCountsOneAppearance: a registry may number one biome twice.
// Counting slots rather than appearances lets the choice of alias reorder the
// biome palette and change which biome the header names as the default.
func TestBiomeAliasCountsOneAppearance(t *testing.T) {
	reg := testRegistry(t)
	// Two ids that resolve to the same name: an id the registry does not know
	// falls back to plains, so any two unknown ids are aliases of each other.
	unknownA, unknownB := uint32(60000), uint32(60001)
	if biomeName(unknownA) != biomeName(unknownB) {
		t.Skip("the registry resolves these ids differently")
	}
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})

	build := func(second uint32) []byte {
		ch := chunk.New(reg, cube.Range{-64, 319})
		ch.SetBlock(0, -64, 0, 0, stone)
		for x := range uint8(16) {
			for z := range uint8(16) {
				for y := int16(-64); y < -48; y++ {
					id := unknownA
					if (x+z)%2 == 0 {
						id = second
					}
					ch.SetBiome(x, y, z, id)
				}
			}
		}
		var buf bytes.Buffer
		if err := WriteWorld(&buf, &WorldData{Columns: []Column{{X: 0, Z: 0,
			Col: &chunk.Column{Chunk: ch}}}}, reg, Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	if a, b := build(unknownB), build(unknownA); !bytes.Equal(a, b) {
		t.Fatalf("the choice of biome alias changed the file: %d vs %d bytes", len(a), len(b))
	}
}

// TestBiomeAdmissionIgnoresBlockCapacity: the block and biome palettes have
// separate limits and separate references, so a biome must not be refused
// because the block palette is full.
func TestBiomeAdmissionIgnoresBlockCapacity(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	// Pretend the block palette is full. The biome palette is untouched.
	w.rids = make([]uint32, maxPalette)
	if idx := w.addBiome("minecraft:ocean"); w.paletteErr != nil {
		t.Fatalf("a biome was refused because the block palette is full: %v", w.paletteErr)
	} else if idx != 0 {
		t.Fatalf("first biome got index %d, want 0", idx)
	}
}

// TestDefaultBiomeFlagIsSet: setting the flag is required, not an
// optimisation. A round-trip assertion cannot see a writer that stores every
// uniform section explicitly instead.
func TestDefaultBiomeFlagIsSet(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	plains := fallbackBiomeID()
	ch := chunk.New(reg, cube.Range{-64, 319})
	ch.SetBlock(0, -64, 0, 0, stone)
	r := ch.Range()
	for x := range uint8(16) {
		for z := range uint8(16) {
			for y := int16(r[0]); y <= int16(r[1]); y++ {
				ch.SetBiome(x, y, z, plains)
			}
		}
	}
	file := encode(t, &WorldData{Columns: []Column{{X: 0, Z: 0,
		Col: &chunk.Column{Chunk: ch}}}}, reg, CompressionNone)
	h, _, err := parseFrame(file)
	if err != nil {
		t.Fatal(err)
	}
	if h.flags&FlagDefaultBiome == 0 {
		t.Fatal("a world of uniform biome sections did not set the default biome flag")
	}
	// And the sections it covers are elided rather than stored.
	back, err := ReadWorld(file, reg)
	if err != nil {
		t.Fatal(err)
	}
	if got := back.Columns[0].Col.Chunk.Biome(0, 0, 0); got != plains {
		t.Fatalf("elided section decoded as biome %d, want %d", got, plains)
	}
}

// TestBiomeCountsPrecedeElision: counts are taken over every section before
// elision removes any, which is what stops the two being circular. A fixture
// with one biome name cannot tell the orders apart.
func TestBiomeCountsPrecedeElision(t *testing.T) {
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	plains := fallbackBiomeID()
	ocean := uint32(0)
	if b, ok := lookupBiome("minecraft:ocean"); ok {
		ocean = uint32(b.EncodeBiome())
	}
	if ocean == plains {
		t.Skip("this registry does not distinguish ocean from plains")
	}
	ch := chunk.New(reg, cube.Range{-64, 319})
	ch.SetBlock(0, -64, 0, 0, stone)
	set := func(sec int, id uint32) {
		base := int16(-64 + sec*16)
		for x := range uint8(16) {
			for z := range uint8(16) {
				for y := base; y < base+16; y++ {
					ch.SetBiome(x, y, z, id)
				}
			}
		}
	}
	set(0, plains) // uniform
	set(1, plains) // uniform
	set(2, ocean)  // uniform
	// A mixed section, so ocean appears in more local palettes than a
	// post-elision count would show.
	set(3, ocean)
	ch.SetBiome(0, -16, 0, plains)

	file := encode(t, &WorldData{Columns: []Column{{X: 0, Z: 0,
		Col: &chunk.Column{Chunk: ch}}}}, reg, CompressionNone)
	back, err := ReadWorld(file, reg)
	if err != nil {
		t.Fatal(err)
	}
	// Whatever the default is, every section has to come back as it went in:
	// counting after elision would pick a different default and elide a
	// different set.
	for _, sec := range []int{0, 1, 2, 3} {
		y := int16(-64 + sec*16)
		if got, want := back.Columns[0].Col.Chunk.Biome(15, y, 15), ch.Biome(15, y, 15); got != want {
			t.Fatalf("section %d biome = %d, want %d", sec, got, want)
		}
	}
	if second := encode(t, back, reg, CompressionNone); !bytes.Equal(file, second) {
		t.Fatal("a world with competing uniform biomes does not survive a round trip")
	}
}

// TestBiomePaletteOrder: the biome palette is sorted by descending reference
// count then ascending name, compared bytewise. Nothing else in the format
// pins the direction or the comparison.
func TestBiomePaletteOrder(t *testing.T) {
	b := newBiomePaletteBuilder()
	// "b" appears twice, "a" and "c" once each: count orders b first, and the
	// tie between a and c is broken by name.
	b.add("minecraft:b", 2)
	b.add("minecraft:c", 1)
	b.add("minecraft:a", 1)
	enc, _, err := b.finalize()
	if err != nil {
		t.Fatal(err)
	}
	bi, ai, ci := bytes.Index(enc, []byte("minecraft:b")), bytes.Index(enc, []byte("minecraft:a")), bytes.Index(enc, []byte("minecraft:c"))
	if bi < 0 || ai < 0 || ci < 0 {
		t.Fatalf("palette lost an entry: %q", enc)
	}
	if !(bi < ai && ai < ci) {
		t.Fatalf("biome order is b@%d a@%d c@%d, want descending count then ascending name", bi, ai, ci)
	}
}

// TestRejectsStoredDefaultBiomeSection: §4.7 requires a section whose biomes
// are uniformly the file's default to be omitted from biomePresence, and the
// rule was filed as a writer's obligation on the strength of an argument that
// covers the neighbouring rule instead. Whether a writer should have set the
// flag is indeed unknowable from a file that did not; whether a file that did
// set it then stored a section it promised to omit is plain on the wire. A
// stored one is a second encoding of a chunk that already has one.
func TestRejectsStoredDefaultBiomeSection(t *testing.T) {
	reg := testRegistry(t)
	// Two biomes, so a present section can be uniformly the one that is not
	// the default and stay legal.
	body := func(secRef uint64) []byte {
		w := &writer{}
		for range 2 {
			w.blob(nil)
		}
		w.uvarint(0) // block palette
		w.uvarint(0) // version overrides
		w.uvarint(2) // biome palette
		w.str("minecraft:plains")
		w.str("minecraft:desert")
		w.uvarint(1) // blob table: one uniform biome blob
		w.uvarint(1)
		w.uvarint(secRef)
		w.u8(widthUniform)
		w.uvarint(1) // one record
		w.svarint(0)
		w.svarint(0)
		rec := &writer{}
		rec.svarint(0) // minSection
		rec.uvarint(1) // sectionN
		rec.u8(0)      // no block sections
		rec.u8(0x01)   // the one biome section is present
		rec.uvarint(0)
		rec.uvarint(0) // block entities
		rec.uvarint(0) // entities
		rec.svarint(0) // column tick
		rec.uvarint(0) // scheduled updates
		rec.blob(nil)
		w.raw(rec.bytes())
		return w.bytes()
	}
	// Biome reference 0 is the declared default.
	flags := FlagUncompressed | FlagDefaultBiome
	if _, err := ReadWorld(solidFileFlags(body(1), flags), reg); err != nil {
		t.Fatalf("a section uniformly a non-default biome was rejected: %v", err)
	}
	if _, err := ReadWorld(solidFileFlags(body(0), flags), reg); err == nil {
		t.Fatal("a section stored uniformly the file's own default biome was accepted")
	}
}
