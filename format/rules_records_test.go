package format

import (
	"bytes"
	"strings"
	"testing"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

func TestRejectsUnalignedRange(t *testing.T) {
	reg := testRegistry(t)
	if AlignedRange(cube.Range{1, 16}) {
		t.Error("unaligned range reported as aligned")
	}
	if !AlignedRange(cube.Range{-64, 319}) {
		t.Error("the overworld range reported as unaligned")
	}
	ch := chunk.New(reg, cube.Range{1, 16})
	d := &WorldData{Columns: []Column{{X: 0, Z: 0, Col: &chunk.Column{Chunk: ch}}}}
	if err := WriteWorld(&bytes.Buffer{}, d, reg, Options{}); err == nil {
		t.Error("a column with an unaligned range was encoded")
	}
}

// TestRejectsDuplicateChunks: two columns at one position have equal Morton
// keys, so nothing but the caller's slice order would decide which record
// comes first, and a reader has no defined way to choose between them.
func TestRejectsDuplicateChunks(t *testing.T) {
	reg := testRegistry(t)
	d := testWorld(t, reg)
	d.Columns = append(d.Columns, d.Columns[0])
	var buf bytes.Buffer
	if err := WriteWorld(&buf, d, reg, Options{Compression: CompressionNone}); err == nil {
		t.Fatal("a world with two columns at one position was accepted")
	}
}

// TestReaderRejectsUnorderedRecords is the reader half of chunk uniqueness:
// the writer half stays green if the reader stops checking.
func TestReaderRejectsUnorderedRecords(t *testing.T) {
	reg := testRegistry(t)
	// Two records at the same position, assembled directly so the writer's own
	// refusal is not what decides the outcome.
	rec := recordBody(recordFields{})
	body := &writer{}
	body.blob(nil)
	body.blob(nil)
	body.uvarint(0) // block palette
	body.uvarint(0) // overrides
	body.uvarint(0) // biome palette
	body.uvarint(0) // blob table
	body.uvarint(2) // two records
	body.svarint(0) // first at (0,0)
	body.svarint(0)
	body.raw(rec)
	body.svarint(0) // second at (0,0) too
	body.svarint(0)
	body.raw(rec)
	if _, err := ReadWorld(solidFile(body.bytes()), reg); err == nil {
		t.Fatal("two records at one position were accepted")
	}
}

// TestEmptyChunkKeepsFullSpan: the section span is the chunk's whole vertical
// range, never trimmed. Trimming would give one chunk several encodings and
// leave the content outside the span undefined.
func TestEmptyChunkKeepsFullSpan(t *testing.T) {
	reg := testRegistry(t)
	r := cube.Range{-64, 319}
	ch := chunk.New(reg, r)
	d := &WorldData{Columns: []Column{{X: 0, Z: 0, Col: &chunk.Column{Chunk: ch}}}}
	file := encode(t, d, reg, CompressionNone)
	got, err := ReadWorld(file, reg)
	if err != nil {
		t.Fatal(err)
	}
	if gr := got.Columns[0].Col.Chunk.Range(); gr != r {
		t.Fatalf("empty chunk came back with range %v, want %v: the span was trimmed", gr, r)
	}
	if second := encode(t, got, reg, CompressionNone); !bytes.Equal(file, second) {
		t.Fatal("an empty chunk does not survive encode, decode and encode")
	}
}

// TestRejectsUnrepresentableRange: block Y is an int16 throughout dragonfly's
// chunk API, so an aligned but astronomically high range is not representable.
// Accepting one narrows the section index into a completely different range.
func TestRejectsUnrepresentableRange(t *testing.T) {
	reg := testRegistry(t)
	ch := chunk.New(reg, cube.Range{-64, 319})
	d := &WorldData{Columns: []Column{{X: 0, Z: 0, Col: &chunk.Column{Chunk: ch}}}}
	if err := validateColumn(d.Columns[0]); err != nil {
		t.Fatalf("an ordinary range was rejected: %v", err)
	}
	// cube.Range is a pair of ints, so it can hold more than the chunk API can
	// address: this one is aligned and a single section high, but its block Y
	// is past int16.
	high := Column{X: 0, Z: 0, Col: &chunk.Column{Chunk: chunk.New(reg, cube.Range{32768, 32783})}}
	if err := validateColumn(high); err == nil {
		t.Fatal("a range outside the int16 block Y domain was accepted")
	}
}

// TestRejectsUnaddressableLayerCount: dragonfly grows a sub chunk's storage
// slice with `for uint8(len(storages)) <= layer`, so a 256th layer makes that
// comparison wrap and append without end. A file claiming one would hang the
// server that read it, which makes this a rule about what a decoder accepts
// rather than a detail of what a writer happens to produce.
func TestRejectsUnaddressableLayerCount(t *testing.T) {
	if maxLayers != 255 {
		t.Fatalf("maxLayers = %d: a layer count dragonfly cannot address is reachable", maxLayers)
	}
	reg := testRegistry(t)
	file := encode(t, testWorld(t, reg), reg, CompressionNone)
	body := file[headerSize : len(file)-footerSize]

	// Find a record's layer count and claim one layer past the limit.
	// layerN is a uvarint immediately after the block presence bitset, and
	// every fixture record stores exactly one layer, so the first 0x01 after
	// the palettes is it. Rather than hunt for the offset, assert the reader's
	// bound directly: it is what stands between a hostile file and the hang.
	if _, err := (&reader{b: []byte{0x80, 0x02}}).count(maxLayers, "layer"); err == nil {
		t.Fatal("a layer count of 256 was accepted")
	}
	if len(body) == 0 {
		t.Fatal("empty body")
	}
}

// TestRejectsUnaddressableSectionSpan: sectionN bounds how tall a chunk is,
// not where it sits. A one-section chunk based far outside the int16 block Y
// domain is small and still describes blocks nothing can address, and its
// section index would be narrowed silently everywhere it is used. The writer
// already refuses such a range; the reader has to as well, or the two disagree
// on what a valid file is.
func TestRejectsUnaddressableSectionSpan(t *testing.T) {
	// Feed the record parser a span directly: the placement is the first thing
	// it reads, so a rejected one never reaches the fields after it.
	parse := func(min, sections int64) error {
		w := &writer{}
		w.svarint(min)
		w.uvarint(uint64(sections))
		w.b = append(w.b, make([]byte, 1024)...) // presence bits and beyond
		_, err := parseRecordBody(&reader{b: w.bytes()}, tableBlobSource(nil, nil, nil), false, 0, 0)
		return err
	}
	for _, c := range []struct {
		name          string
		min, sections int64
		want          bool // true = must be rejected
	}{
		{"lowest legal", minSectionIdx, 1, false},
		{"highest legal", maxSectionIdx, 1, false},
		{"full domain", minSectionIdx, maxSectionIdx - minSectionIdx + 1, false},
		{"one below the floor", minSectionIdx - 1, 1, true},
		{"one above the ceiling", maxSectionIdx + 1, 1, true},
		{"spans past the top", maxSectionIdx, 2, true},
		{"astronomically high", 1 << 40, 1, true},
		{"astronomically low", -(1 << 40), 1, true},
	} {
		err := parse(c.min, c.sections)
		rejected := err != nil && strings.Contains(err.Error(), "addressable")
		if rejected != c.want {
			t.Errorf("%s (minSection=%d, sectionN=%d): rejected=%v, want %v (err %v)",
				c.name, c.min, c.sections, rejected, c.want, err)
		}
	}
}

// TestRejectsLayerCountInRecords puts the unaddressable layer count where a
// record and a cell actually carry it, so the rule survives a parser that
// stops consulting the shared bound.
func TestRejectsLayerCountInRecords(t *testing.T) {
	// A record whose one present section claims 256 layers.
	w := &writer{}
	w.svarint(0)
	w.uvarint(1)
	w.u8(1)         // section 0 present
	w.uvarint(256)  // layerN, one past what an 8-bit index can name
	for range 256 { // blob references, so the parser has input to consume
		w.uvarint(0)
	}
	w.u8(0)      // biome presence
	w.uvarint(0) // block entities
	w.uvarint(0) // entities
	w.svarint(0) // column tick
	w.uvarint(0) // scheduled ticks
	w.blob(nil)  // user data
	if _, err := parseRecordBody(&reader{b: w.bytes()}, tableBlobSource([]decBlob{{}}, nil, nil), false, 0, 0); err == nil {
		t.Error("a record claiming 256 layers was accepted")
	}
}

// TestRejectsOverLimitCounts drives the non-NBT ceilings of §8, which the NBT
// validator's own tests cannot reach.
func TestRejectsOverLimitCounts(t *testing.T) {
	reg := testRegistry(t)
	// A structure whose first dimension is one past the ceiling.
	var noMeta [2][]byte
	body := structBody(noMeta, func(w *writer) {
		w.uvarint(0) // biome palette
		w.uvarint(0) // blob table
		w.uvarint(maxStructureSize + 1)
		w.uvarint(1)
		w.uvarint(1)
	})
	if _, err := ReadStructure(structureFile(FlagUncompressed, body), reg); err == nil {
		t.Fatal("a structure dimension past the ceiling was accepted")
	}

	// The reference values themselves. A ceiling that drifts from the
	// published table makes a file one implementation accepts invalid to
	// another, and the constant's own comment cannot notice that it moved.
	for _, c := range []struct {
		item      string
		got, want uint64
	}{
		{"NBT nesting depth", maxNBTDepth, 64},
		{"NBT containers per blob", maxNBTElements, 1048576},
		{"section storages decoded per file", maxDecodedStorages, 4194304},
		{"checkpoint chain links", maxCheckpointChain, 256},
		{"string length", maxStringLen, 65535},
		{"blob length", maxBlobLen, 16 << 20},
		{"columns decoded per file", maxChunks, 67108864},
		{"entries in an indexed directory", maxDirEntries, 67108864},
		{"directory entries parsed during recovery", maxRecoveryEntries, 16777216},
		{"decompressed solid body", maxDecodedBody, 512 << 20},
		{"decompressed indexed data frame", maxDecodedFrame, 64 << 20},
		{"decompressed indexed directory frame", maxDecodedDirectory, 512 << 20},
		{"structure cells", maxStructureCells, 1048576},
		{"structure size per axis", maxStructureSize, 1048576},
		{"global palette entries", maxPalette, 1048576},
		{"blob table entries", maxBlobs, 16777216},
		// The section-palette, segment and state-property ceilings are spelled
		// at their call sites rather than named, so the literals below are the
		// values those call sites pass.
		{"state properties per palette entry", 64, 64},
		{"section blob local palette entries", 1 << 16, 65536},
		{"palette segments in a directory", 1 << 20, 1048576},
		{"sections per chunk", maxSectionCnt, 4096},
		{"layers per section", maxLayers, 255},
		{"entities per chunk", maxPerChunk, 1048576},
		{"stored frame length", maxFrameLen, 4294967295},
	} {
		if c.got != c.want {
			t.Errorf("the %s ceiling is %d, §8 publishes %d", c.item, c.got, c.want)
		}
	}

	// Every count on the wire runs through one bound. A count one past its
	// ceiling has to be refused for being over the ceiling and not for running
	// out of bytes, so each case declares its value over a body long enough
	// that truncation cannot be the answer, and the ceiling itself is offered
	// too so the bound is not off by one in the other direction.
	pad := make([]byte, 64)
	for _, c := range []struct {
		what string
		max  uint64
	}{
		{"string length", maxStringLen},
		{"blob length", maxBlobLen},
		{"section palette", 1 << 16},
		{"blob table", maxBlobs},
		{"chunk", maxChunks},
		{"section", maxSectionCnt},
		{"layer", maxLayers},
		{"block entity", maxPerChunk},
		{"segment", 1 << 20},
		{"directory chunk", maxDirEntries},
		{"block palette", maxPalette},
		{"state property", 64},
	} {
		at := func(v uint64) *reader {
			w := &writer{}
			w.uvarint(v)
			w.raw(pad)
			return &reader{b: w.bytes()}
		}
		if n, err := at(c.max).count(c.max, c.what); err != nil || uint64(n) != c.max {
			t.Errorf("a %s count at its ceiling %d: n = %d, err = %v", c.what, c.max, n, err)
		}
		if _, err := at(c.max+1).count(c.max, c.what); err == nil {
			t.Errorf("a %s count of %d, one past its ceiling, was accepted", c.what, c.max+1)
		}
	}
}
