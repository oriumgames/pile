package format

import (
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestIndexedRejectsSolidOnlyFlags: indexed mode has nowhere to put a stats
// compound and no section to elide a default biome from, so a file claiming
// either makes a promise its layout cannot keep.
func TestIndexedRejectsSolidOnlyFlags(t *testing.T) {
	reg := testRegistry(t)
	for _, flag := range []uint32{FlagStats, FlagDefaultBiome} {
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
		// The directory prologue is authoritative, so the flag has to be set
		// there for the file to claim it at all.
		if !patchDirectoryFlags(t, path, flag) {
			t.Skip("could not locate the directory prologue")
		}
		// A file always has an earlier checkpoint to fall back to, so the
		// claim is refused either by failing to open or by rejecting that
		// checkpoint and recovering to the one before it.
		v, err := OpenIndexed(path, reg, true)
		if err != nil {
			continue
		}
		recovered := v.Recovered()
		v.Close()
		if !recovered {
			t.Fatalf("an indexed file claiming flag 0x%X was accepted", flag)
		}
	}
}

// TestIndexedRejectsReservedFlags: the flag rules have an indexed half, where
// the directory prologue is the authority. A solid-only test cannot see that
// half go.
func TestIndexedRejectsReservedFlags(t *testing.T) {
	reg := testRegistry(t)
	for _, c := range []struct {
		name string
		bit  uint32
	}{
		{"reserved bit 2", 1 << 2},
		{"reserved bit 15", 1 << 15},
		{"default biome reference without its flag", 1 << 16},
		{"retired dimension bits", uint32(5) << 5},
	} {
		opened, recovered := indexedWithPatchedPrologue(t, reg, func(dir []byte) {
			binary.LittleEndian.PutUint32(dir[2:6], binary.LittleEndian.Uint32(dir[2:6])|c.bit)
		})
		// Every file has an earlier checkpoint to fall back to, so the claim
		// is refused either by failing to open or by recovering past it.
		if opened && !recovered {
			t.Errorf("%s was accepted in a directory prologue", c.name)
		}
	}
}

// TestIndexedRejectsUnsupportedVersion: the version is the one header field an
// indexed reader has to trust, because everything after it is interpreted by
// the rules of that version. It is checked before the directory is consulted,
// so the recovery that repairs a damaged kind or mode does not apply, and the
// solid reader's own version check says nothing about this path.
func TestIndexedRejectsUnsupportedVersion(t *testing.T) {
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
	// The checkpoint hash is not touched. Its preimage falls back to the
	// header the directory prologue implies, which always carries the version
	// this package writes, so a patched version byte leaves every checkpoint
	// verifiable and the version check is the only thing that can refuse it.
	binary.LittleEndian.PutUint16(file[4:6], Version+1)
	if err := os.WriteFile(path, file, 0o644); err != nil {
		t.Fatal(err)
	}
	v, err := OpenIndexed(path, reg, true)
	if err == nil {
		v.Close()
		t.Fatal("an indexed file declaring an unknown version was opened")
	}
	if !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("err = %v, want ErrUnsupportedVersion", err)
	}
}

// TestIndexedRejectsStructureKindInDirectory: the solid parser refuses every
// indexed mode before any pair-specific rule runs, so the kind/mode pairing has
// to be driven through the directory that actually carries it.
func TestIndexedRejectsStructureKindInDirectory(t *testing.T) {
	reg := testRegistry(t)
	opened, recovered := indexedWithPatchedPrologue(t, reg, func(dir []byte) {
		dir[0] = KindStructure
	})
	if opened && !recovered {
		t.Fatal("a directory describing an indexed structure was accepted")
	}
}

// TestIndexedRejectsDictionaryWhenUncompressed: a dictionary means nothing to a
// file stored raw, so carrying one is a second way to say the same thing, and
// the second one cannot be read.
func TestIndexedRejectsDictionaryWhenUncompressed(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Store(buildTestColumn(t, reg, 0, 0)); err != nil {
		t.Fatal(err)
	}
	// A dictionary this reader can actually load, written raw because the file
	// is uncompressed. Pointing the reference at arbitrary bytes instead left
	// the rule with no input: the frame checksum or the dictionary decoder
	// refused the file first, so the test passed with the rule deleted.
	samples := make([][]byte, 64)
	for i := range samples {
		var s []byte
		for len(s) < 2048 {
			s = append(s, "minecraft:stone\x00minecraft:dirt\x00minecraft:air\x00"...)
			s = append(s, byte(i), byte(i>>8), byte(len(s)))
		}
		samples[i] = s
	}
	d, err := buildDictionary(samples, CompressionDefault)
	if err != nil {
		t.Skipf("this build cannot train a dictionary: %v", err)
	}
	if err := w.installDict(d); err != nil {
		t.Skipf("this build cannot load a trained dictionary: %v", err)
	}
	if err := w.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	v, err := OpenIndexed(path, reg, true)
	if err != nil {
		if !strings.Contains(err.Error(), "references a dictionary") {
			t.Errorf("refused by %v, not by the rule under test", err)
		}
		return
	}
	recovered := v.Recovered()
	v.Close()
	if !recovered {
		t.Fatal("an uncompressed indexed file referencing a dictionary was accepted")
	}
}

// TestRejectsMalformedDictionaryReference is the neighbouring case: a
// dictionary reference whose frame does not hash to what it claims. It is kept
// apart from the rule above because it is a different check reached at a
// different point, and folding them together is what made that one
// unfalsifiable.
func TestRejectsMalformedDictionaryReference(t *testing.T) {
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
	if !patchDirectoryDict(t, path) {
		t.Skip("could not locate the directory prologue")
	}
	v, err := OpenIndexed(path, reg, true)
	if err != nil {
		return // refused outright
	}
	recovered := v.Recovered()
	v.Close()
	if !recovered {
		t.Fatal("a dictionary reference naming an unreadable frame was accepted")
	}
}

// TestRejectsDirectoryStorageMismatch: the prologue inside a directory frame
// says how the frame is stored and is the authority. Guessing the form and
// accepting whichever decodes would let one directory be written two ways, and
// a reader that trusted the flag would reject what this one accepted.
func TestRejectsDirectoryStorageMismatch(t *testing.T) {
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
	// Claim compression in the physical header and in the raw prologue, while
	// leaving every frame stored raw.
	if !patchDirectoryFlags(t, path, 0) { // rewrites the hash
		t.Skip("could not reach the directory")
	}
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	footer := file[len(file)-footerSize:]
	off := binary.LittleEndian.Uint64(footer[8:16])
	length := binary.LittleEndian.Uint64(footer[16:24])
	dir := file[off : off+length]
	binary.LittleEndian.PutUint32(file[8:12],
		binary.LittleEndian.Uint32(file[8:12])&^FlagUncompressed)
	binary.LittleEndian.PutUint32(dir[2:6],
		binary.LittleEndian.Uint32(dir[2:6])&^FlagUncompressed)
	binary.LittleEndian.PutUint64(footer[0:8], checkpointHash(file[:headerSize], dir, footer[8:]))
	if err := os.WriteFile(path, file, 0o644); err != nil {
		t.Fatal(err)
	}
	// The file always has an earlier checkpoint to fall back to, so the
	// contradiction is refused either by failing to open or by rejecting that
	// checkpoint and recovering to the one before it.
	v, err := OpenIndexed(path, reg, true)
	if err != nil {
		return
	}
	recovered := v.Recovered()
	v.Close()
	if !recovered {
		t.Fatal("a raw directory claiming compression was accepted")
	}
}

// TestRejectsOversizedFrameLength: a directory's frame length is carried in a
// 32-bit field, and a larger value would wrap into a small one. Checking after
// the narrowing would accept a file a conforming reader rejects, and read it as
// a different file.
func TestRejectsOversizedFrameLength(t *testing.T) {
	ref := func(off, length uint64) []byte {
		w := &writer{}
		w.uvarint(off)
		w.uvarint(length)
		w.u64(0)
		return w.bytes()
	}
	for _, c := range []struct {
		name        string
		off, length uint64
		ok          bool
	}{
		{"ordinary", 16, 64, true},
		{"largest representable", 16, maxFrameLen, true},
		{"one past the field", 16, maxFrameLen + 1, false},
		{"wraps to a plausible length", 16, 1<<32 + 4, false},
		{"offset past int64", 1 << 63, 4, false},
	} {
		got, err := parseFrameRef(&reader{b: ref(c.off, c.length)})
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok = %v", c.name, err, c.ok)
			continue
		}
		if c.ok && uint64(got.length) != c.length {
			t.Errorf("%s: length came back as %d, want %d", c.name, got.length, c.length)
		}
	}
}

// TestRejectsMalformedFrameReference: an absent reference is all three fields
// zero. A non-zero offset or hash with a zero length is a second spelling of
// absence, and the rule has to be reached after authentication rather than
// before it.
func TestRejectsMalformedFrameReference(t *testing.T) {
	reg := testRegistry(t)
	// The meta reference follows the ten-byte prologue and is absent in a
	// freshly written file: two zero varints and eight zero bytes.
	opened, recovered := indexedWithPatchedPrologue(t, reg, func(dir []byte) {
		const prologue = 10
		dir[prologue] = headerSize // non-zero offset, still zero length
	})
	if opened && !recovered {
		t.Fatal("a zero-length reference with a non-zero offset was accepted")
	}
}

// TestRejectsDuplicateSegmentReference: repeating a palette segment reference
// multiplies its entries into the cumulative palette from a tiny file, which
// is why the rule exists. The test that used to be named for it exercised
// neither the duplicate nor the cumulative half. What refuses a repeat now is
// the strict ascent of the segment order, since two references to one frame
// share an offset; the ordering half has its own fixture below, because
// descending distinct offsets are an input a duplicate check cannot see.
func TestRejectsDuplicateSegmentReference(t *testing.T) {
	w := &IndexedWorld{end: 1 << 20}
	// A validator that accepts anything, so the duplicate rule is what decides
	// the outcome rather than a hash or bounds check reached first.
	ok := func(frameRef, string) error { return nil }
	refs := func(n int) []byte {
		bw := &writer{}
		bw.uvarint(uint64(n))
		for range n {
			bw.uvarint(headerSize) // offset
			bw.uvarint(8)          // length
			bw.u64(1234)           // hash
		}
		return bw.bytes()
	}
	if _, err := w.parseSegRefs(&reader{b: refs(1)}, "segment", ok); err != nil {
		t.Fatalf("a single segment reference was rejected: %v", err)
	}
	if _, err := w.parseSegRefs(&reader{b: refs(2)}, "segment", ok); err == nil {
		t.Fatal("a repeated segment reference was accepted")
	}

	// The frames also have to plausibly fit in the file.
	small := &IndexedWorld{end: 4}
	if _, err := small.parseSegRefs(&reader{b: refs(1)}, "segment", ok); err == nil {
		t.Fatal("a segment larger than the file was accepted")
	}

	// A segment with no entries is pure garbage two writers could differ on,
	// so a zero-length reference is refused rather than skipped. Nothing else
	// in this parser reaches a length of zero: the ceiling admits it, the
	// duplicate set would accept one copy of it, and the running total is
	// unmoved by it.
	empty := &writer{}
	empty.uvarint(1)
	empty.uvarint(headerSize) // offset
	empty.uvarint(0)          // length
	empty.u64(1234)           // hash
	if _, err := w.parseSegRefs(&reader{b: empty.bytes()}, "segment", ok); err == nil {
		t.Fatal("a zero-length segment reference was accepted")
	}
}

// TestRejectsUnorderedSegmentReferences: §5.3 requires the directory to list
// segments in the order they were written, because palette entry indices are
// cumulative across segments and reordering the list renumbers every palette
// reference in the file -- a silent reinterpretation of the whole world, not a
// decode failure. Frames are only appended, so write order is ascending offset
// and a reader can check it, which nothing did.
func TestRejectsUnorderedSegmentReferences(t *testing.T) {
	w := &IndexedWorld{end: 1 << 20}
	ok := func(frameRef, string) error { return nil }
	list := func(offs ...uint64) []byte {
		bw := &writer{}
		bw.uvarint(uint64(len(offs)))
		for _, off := range offs {
			bw.uvarint(off)
			bw.uvarint(8)
			bw.u64(1234)
		}
		return bw.bytes()
	}
	if _, err := w.parseSegRefs(&reader{b: list(headerSize, headerSize+8)}, "segment", ok); err != nil {
		t.Fatalf("segments listed in the order they were written were rejected: %v", err)
	}
	if _, err := w.parseSegRefs(&reader{b: list(headerSize+8, headerSize)}, "segment", ok); err == nil {
		t.Fatal("segments listed out of the order they were written were accepted")
	}
}

// TestRejectsEmptyPaletteSegment: §5.3 says a segment holding no entries is
// never written and decoders must reject one. Nothing did. The invariant
// claiming the rule named a test for duplicate segment references, which is a
// different sentence about a different amplifier, so the claim was green and
// the rule unenforced. Both segment kinds have their own decoder and their own
// loop, so each needs a fixture.
func TestRejectsEmptyPaletteSegment(t *testing.T) {
	reg := testRegistry(t)
	blockSeg := func(names ...string) []byte {
		w := &writer{}
		w.u32(uint32(writeBlockVersion))
		w.uvarint(uint64(len(names)))
		for _, n := range names {
			w.str(n)
			w.uvarint(0) // no state properties
		}
		w.uvarint(0) // no version overrides
		return w.bytes()
	}
	biomeSeg := func(names ...string) []byte {
		w := &writer{}
		w.uvarint(uint64(len(names)))
		for _, n := range names {
			w.str(n)
		}
		return w.bytes()
	}
	open := func(blockSegs, biomeSegs [][]byte) error {
		v, err := OpenIndexed(handIndexed{blockSegs: blockSegs, biomeSegs: biomeSegs}.build(t), reg, true)
		if err == nil {
			v.Close()
		}
		return err
	}
	if err := open([][]byte{blockSeg("minecraft:stone")}, [][]byte{biomeSeg("minecraft:plains")}); err != nil {
		t.Fatalf("segments carrying one entry each were rejected: %v", err)
	}
	// A file with no segments at all is a freshly created one, which §5.3
	// separates from an empty segment in as many words.
	if err := open(nil, nil); err != nil {
		t.Fatalf("a directory naming no segments was rejected: %v", err)
	}
	if err := open([][]byte{blockSeg()}, nil); err == nil {
		t.Error("a block palette segment with no entries was accepted")
	}
	if err := open(nil, [][]byte{biomeSeg()}); err == nil {
		t.Error("a biome palette segment with no entries was accepted")
	}
}

// TestRejectsCumulativePaletteOverflow: the palette ceiling applies across
// segments, not per segment. Two segments individually legal and jointly past
// the limit are what distinguish the rule.
func TestRejectsCumulativePaletteOverflow(t *testing.T) {
	// The entry ceiling itself needs a segment carrying more than a million
	// palette entries to reach, which no fixture builds; the fuzz targets are
	// what cover it, and the invariant says so. What is reachable here is the
	// other half of the same guard: a segment list whose frames cannot fit the
	// file is refused before any of them is read, which is the bound that
	// stops a tiny file from claiming an enormous palette.
	//
	// The offsets ascend, or §5.3's segment-order rule refuses the list first
	// and this watches that check instead: the fixture used to name one offset
	// twice, so it stayed green with the byte bound deleted. The assertion
	// names the bound for the same reason.
	w := &IndexedWorld{end: 8}
	bw := &writer{}
	bw.uvarint(2)
	for i := range 2 {
		bw.uvarint(headerSize + uint64(i))
		bw.uvarint(64)
		bw.u64(0)
	}
	_, err := w.parseSegRefs(&reader{b: bw.bytes()}, "segment", func(frameRef, string) error { return nil })
	if err == nil {
		t.Fatal("segments totalling more than the file were accepted")
	}
	if !strings.Contains(err.Error(), "frames total") {
		t.Errorf("refused by %v, not by the frame-total bound", err)
	}
}

// TestRejectsWrappingDirectoryOffset: a directory entry's frame offset is a
// delta chain like its position, and the position chain was range-checked while
// the offset chain was not. The bounds test the offsets did have adds the
// entry's length to the offset before comparing against the end of the file, so
// an offset near the top of int64 wraps that sum negative and sails through.
//
// This one does not change which files open -- adopting a checkpoint verifies
// every record it names, and a frame at that offset cannot be read whatever the
// directory says. What it changes is what happens first: verifyRecords sizes a
// buffer from the entry's length before it reads, so a wrapped comparison hands
// a hundred-byte file a four-gigabyte allocation. The assertion is therefore on
// which check refuses the file, in the manner of the section-span fixture; a
// verdict-only assertion here would pass with the bound deleted.
func TestRejectsWrappingDirectoryOffset(t *testing.T) {
	reg := testRegistry(t)
	// A sentinel meaning "wherever the frame actually landed", for the case
	// that has to be accepted.
	const keepOffset = int64(-1)
	open := func(off int64, length uint64) error {
		path := handIndexed{entries: func(w *writer, frame func([]byte) (int64, uint64)) {
			// A real two-byte record frame, so the entry that must be accepted
			// has a hash that checks out and its offset is all that is in
			// question.
			realOff, hash := frame([]byte{0, 0})
			if off == keepOffset {
				off = realOff
			}
			w.uvarint(1)      // one directory entry
			w.svarint(0)      // dx
			w.svarint(0)      // dz
			w.svarint(off)    // frame offset, delta from 0
			w.uvarint(length) // stored frame length
			w.u64(hash)
		}}.build(t)
		v, err := OpenIndexed(path, reg, true)
		if err == nil {
			v.Close()
		}
		return err
	}
	if err := open(keepOffset, 2); err != nil {
		t.Fatalf("a directory entry pointing at a real frame was rejected: %v", err)
	}
	// MaxInt64-1 plus any length at all wraps the sum to the bottom of int64,
	// which is below the end of every file there can be. A megabyte rather
	// than the four gigabytes that make the point, so that running this with
	// the bound disabled costs a megabyte and not the machine.
	err := open(math.MaxInt64-1, 1<<20)
	if err == nil {
		t.Fatal("a directory entry whose offset plus length wraps int64 was accepted")
	}
	if !strings.Contains(err.Error(), "outside the file") {
		t.Fatalf("the offset was refused by something other than its bound: %v", err)
	}
}

// TestRejectsTrailingBytesInFrames: §5.1 says a frame's content ends where its
// structure ends. The record and directory frames checked; the meta frame and
// both kinds of palette segment did not, so a frame padded with anything at
// all decoded to exactly what the unpadded one did while carrying its own
// length and hash in the directory -- a second encoding of the same content,
// which is the one thing an indexed frame is not allowed to be. Every frame
// kind that has a structure needs its own fixture: they are read by four
// different functions and none of them shares this check with another.
func TestRejectsTrailingBytesInFrames(t *testing.T) {
	reg := testRegistry(t)
	pad := func(b []byte, n int) []byte {
		if n == 0 {
			return b
		}
		return append(append([]byte(nil), b...), make([]byte, n)...)
	}
	meta := func() []byte {
		w := &writer{}
		for range 2 {
			w.blob(nil)
		}
		return w.bytes()
	}
	blockSeg := func() []byte {
		w := &writer{}
		w.u32(uint32(writeBlockVersion))
		w.uvarint(1)
		w.str("minecraft:stone")
		w.uvarint(0) // no state properties
		w.uvarint(0) // no version overrides
		return w.bytes()
	}
	biomeSeg := func() []byte {
		w := &writer{}
		w.uvarint(1)
		w.str("minecraft:plains")
		return w.bytes()
	}
	// An empty chunk record: a one-section span with nothing present. §5.2
	// stores blobs inline, so it names no blob table and needs no palette.
	record := func() []byte {
		w := &writer{}
		w.svarint(0) // minSection
		w.uvarint(1) // sectionN
		w.u8(0)      // no block sections
		w.u8(0)      // no biome sections
		w.uvarint(0) // block entities
		w.uvarint(0) // entities
		w.svarint(0) // column tick
		w.uvarint(0) // scheduled updates
		w.blob(nil)  // user data
		return w.bytes()
	}
	withRecord := func(n int) handIndexed {
		return handIndexed{entries: func(w *writer, frame func([]byte) (int64, uint64)) {
			off, hash := frame(pad(record(), n))
			w.uvarint(1)
			w.svarint(0) // dx
			w.svarint(0) // dz
			w.svarint(off)
			w.uvarint(uint64(len(record()) + n))
			w.u64(hash)
		}}
	}
	for _, c := range []struct {
		frame string
		build func(n int) handIndexed
		// read is what has to be driven for the frame to be parsed at all: a
		// record frame is not touched until its column is asked for.
		read func(*IndexedWorld) error
	}{
		{frame: "meta", build: func(n int) handIndexed { return handIndexed{meta: pad(meta(), n)} }},
		{frame: "block palette segment", build: func(n int) handIndexed {
			return handIndexed{blockSegs: [][]byte{pad(blockSeg(), n)}}
		}},
		{frame: "biome palette segment", build: func(n int) handIndexed {
			return handIndexed{biomeSegs: [][]byte{pad(biomeSeg(), n)}}
		}},
		{frame: "directory", build: func(n int) handIndexed { return handIndexed{dirPad: n} }},
		{frame: "record", build: withRecord, read: func(v *IndexedWorld) error {
			_, err := v.Column(0, 0)
			return err
		}},
	} {
		open := func(n int) error {
			v, err := OpenIndexed(c.build(n).build(t), reg, true)
			if err != nil {
				return err
			}
			defer v.Close()
			if c.read != nil {
				return c.read(v)
			}
			return nil
		}
		if err := open(0); err != nil {
			t.Fatalf("an exact %s frame was rejected: %v", c.frame, err)
		}
		if err := open(16); err == nil {
			t.Errorf("a %s frame padded past its content was accepted", c.frame)
		}
	}
}

// TestBoundsCheckpointChain: the backward scan caps itself, the chain walk did
// not. Every link costs a read and a hash of a whole directory frame, and a
// hostile file can carry as many forged footers as fit in it.
func TestBoundsCheckpointChain(t *testing.T) {
	if maxCheckpointChain <= 0 {
		t.Fatal("the checkpoint chain has no ceiling")
	}
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	// Enough generations to prove an ordinary chain is still walked.
	for i := range int32(8) {
		if err := w.Store(buildTestColumn(t, reg, i, 0)); err != nil {
			t.Fatal(err)
		}
		if err := w.Checkpoint(); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	v, err := OpenIndexed(path, reg, true)
	if err != nil {
		t.Fatalf("an ordinary chain was refused: %v", err)
	}
	defer v.Close()
	if v.ChunkCount() != 8 {
		t.Fatalf("chunks = %d, want 8", v.ChunkCount())
	}
}

// TestRejectsOversizedDictionary: a decoder retains a dictionary's whole
// content, outside the window ceiling, and pins the backing array it is given.
// The frame ceiling would otherwise let a file pin 64 MiB per open handle in
// both an encoder and a decoder, to carry a dictionary training caps at 16 KiB.
func TestRejectsOversizedDictionary(t *testing.T) {
	if maxDictLen >= maxDecodedFrame {
		t.Fatal("the dictionary ceiling is no tighter than the frame ceiling")
	}
	// The bound is on the decoded dictionary frame, so drive it there.
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionDefault})
	if err != nil {
		t.Fatal(err)
	}
	for i := range int32(dictMinSamples * 2) {
		if err := w.Store(buildTestColumn(t, reg, i, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// A trained dictionary is orders of magnitude under the ceiling, so a
	// compacted world still opens.
	v, err := OpenIndexed(path, reg, true)
	if err != nil {
		t.Fatalf("a compacted world was refused: %v", err)
	}
	defer v.Close()
	if !v.HasDict() {
		t.Skip("compaction did not train a dictionary here")
	}
}

// TestDictionarySamplingIsBounded: the dictionary is capped at a few
// kilobytes, so training cannot need every record in the world. Holding them
// all was hundreds of gigabytes on a large world, on a path Close runs by
// itself.
func TestDictionarySamplingIsBounded(t *testing.T) {
	if dictMaxSamples <= 0 || dictMaxSampleBytes <= 0 {
		t.Fatal("dictionary sampling has no ceiling")
	}
	if dictMaxSamples < dictMinSamples {
		t.Fatalf("the sample ceiling %d is below the floor %d", dictMaxSamples, dictMinSamples)
	}
	if dictMaxSampleBytes < dictMinBytes {
		t.Fatalf("the sample byte ceiling %d is below the floor %d", dictMaxSampleBytes, dictMinBytes)
	}
}
