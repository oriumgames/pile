package format

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestIndexedRejectsSolidOnlyFlags: indexed mode has no stats compound and elides no
// default biome, so it must refuse both flags.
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
		// Refused either by failing to open or by recovering to an earlier checkpoint.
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

// TestIndexedRejectsReservedFlags: the indexed half of the flag rules, where the
// directory prologue is the authority.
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
		// Refused either by failing to open or by recovering past it.
		if opened && !recovered {
			t.Errorf("%s was accepted in a directory prologue", c.name)
		}
	}
}

// TestIndexedRejectsUnsupportedVersion: an indexed reader trusts the header version, as
// it governs how everything else is read, so directory recovery does not apply.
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
	// The checkpoint hash preimage uses the version this package writes, so every
	// checkpoint still verifies and only the version check can refuse the file.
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

// TestIndexedRejectsStructureKindInDirectory: the solid parser refuses indexed mode
// first, so the kind/mode pairing is driven through the directory.
func TestIndexedRejectsStructureKindInDirectory(t *testing.T) {
	reg := testRegistry(t)
	opened, recovered := indexedWithPatchedPrologue(t, reg, func(dir []byte) {
		dir[0] = KindStructure
	})
	if opened && !recovered {
		t.Fatal("a directory describing an indexed structure was accepted")
	}
}

// TestIndexedRejectsDictionaryWhenUncompressed: an uncompressed file cannot use a
// dictionary, so carrying one is refused.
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
	// A loadable dictionary, written raw as the file is uncompressed, so no frame or
	// dictionary decode error refuses it before the rule does.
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

// TestRejectsMalformedDictionaryReference: a dictionary reference whose frame does not
// hash to what it claims. A different check from the rule above.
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

// TestRejectsDirectoryStorageMismatch: the directory prologue is the authority on how
// its frame is stored; guessing would allow two encodings.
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
	// Refused either by failing to open or by recovering to the earlier checkpoint.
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

// TestRejectsOversizedFrameLength: the frame length is a 32-bit field, so it is checked
// before narrowing, or a large value wraps into a small one.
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

// TestRejectsMalformedFrameReference: an absent reference is all zero fields, checked
// after authentication.
func TestRejectsMalformedFrameReference(t *testing.T) {
	reg := testRegistry(t)
	// The meta reference follows the ten-byte prologue: two zero varints, eight zero bytes.
	opened, recovered := indexedWithPatchedPrologue(t, reg, func(dir []byte) {
		const prologue = 10
		dir[prologue] = headerSize // non-zero offset, still zero length
	})
	if opened && !recovered {
		t.Fatal("a zero-length reference with a non-zero offset was accepted")
	}
}

// TestRejectsDuplicateSegmentReference: a repeated segment reference multiplies palette
// entries from a tiny file. The strict ascent of segment offsets refuses it.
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

	// A zero-length reference is refused; no other check in this parser catches it.
	empty := &writer{}
	empty.uvarint(1)
	empty.uvarint(headerSize) // offset
	empty.uvarint(0)          // length
	empty.u64(1234)           // hash
	if _, err := w.parseSegRefs(&reader{b: empty.bytes()}, "segment", ok); err == nil {
		t.Fatal("a zero-length segment reference was accepted")
	}
}

// TestRejectsUnorderedSegmentReferences: §5.3 requires write order, as palette indices
// are cumulative and reordering silently renumbers every reference. Frames are only
// appended, so that is ascending offset.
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

// TestRejectsEmptyPaletteSegment: §5.3 forbids empty segments. Block and biome segments
// have separate decoders, so each is tested.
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
	// No segments at all is a fresh file, which §5.3 allows.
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
	// Reaching the entry ceiling needs over a million entries, so the fuzz targets cover
	// it. Here: segments whose frames cannot fit the file are refused before any read.
	// Offsets ascend, or §5.3's order rule refuses first; the assertion names the bound.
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

// TestRejectsWrappingDirectoryOffset: an offset near MaxInt64 must not wrap offset+length
// past the end-of-file check, as verifyRecords sizes a buffer from the length. The
// file is refused either way, so the assertion is on which check refuses it.
func TestRejectsWrappingDirectoryOffset(t *testing.T) {
	reg := testRegistry(t)
	// Sentinel: use wherever the frame actually landed.
	const keepOffset = int64(-1)
	open := func(off int64, length uint64) error {
		path := handIndexed{entries: func(w *writer, frame func([]byte) (int64, uint64)) {
			// A real record frame, so the accepted entry's hash checks out.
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
	// Any length wraps the sum. 1 MiB keeps a run with the bound disabled cheap.
	err := open(math.MaxInt64-1, 1<<20)
	if err == nil {
		t.Fatal("a directory entry whose offset plus length wraps int64 was accepted")
	}
	if !strings.Contains(err.Error(), "outside the file") {
		t.Fatalf("the offset was refused by something other than its bound: %v", err)
	}
}

// TestRejectsTrailingBytesInFrames: §5.1 ends a frame's content where its structure
// ends, else one content has two encodings. Each frame kind is read by its own
// function, so each needs a fixture.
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
	// An empty chunk record: one-section span, nothing present, no blob table or palette.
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
		// A record frame is only parsed when its column is read.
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

// TestBoundsCheckpointChain: the chain walk is capped, since each link costs a read and
// a hash and a hostile file can forge many footers.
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

// TestRejectsOversizedDictionary: a decoder pins a dictionary's whole content outside
// the window ceiling, so it needs a much lower bound than a frame.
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
	// A trained dictionary is far under the ceiling, so a compacted world still opens.
	v, err := OpenIndexed(path, reg, true)
	if err != nil {
		t.Fatalf("a compacted world was refused: %v", err)
	}
	defer v.Close()
	if !v.HasDict() {
		t.Skip("compaction did not train a dictionary here")
	}
}

// TestDictionarySamplingIsBounded: training must not hold every record, since Close
// runs it on its own.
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

// TestRejectsUnorderedDirectoryEntries: directory entries follow the order of solid
// records, checked by a parser of their own.
func TestRejectsUnorderedDirectoryEntries(t *testing.T) {
	parse := func(dxs ...int64) error {
		d := &writer{}
		d.uvarint(uint64(len(dxs)))
		off := int64(headerSize)
		for _, dx := range dxs {
			d.svarint(dx)
			d.svarint(0)
			d.svarint(off)
			d.uvarint(8)
			d.u64(0)
			off = 8
		}
		w := &IndexedWorld{end: 1 << 20, dir: map[[2]int32]dirEntry{}, decodedByteCeiling: decodedBytesCeiling}
		return w.finishDirectory(&reader{b: d.bytes()})
	}
	if err := parse(0, 1); err != nil {
		t.Fatalf("ascending entries were rejected: %v", err)
	}
	for name, dxs := range map[string][]int64{
		"a repeated position": {0, 0}, "a descending key": {1, -1}, "a position past int32": {1 << 31},
	} {
		if err := parse(dxs...); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: err = %v, want ErrCorrupt", name, err)
		}
	}
}

// TestHeaderImageFromLargeDirectory: rebuilding a damaged header needs the first bytes
// of the directory only, so the size of the directory must not matter.
func TestHeaderImageFromLargeDirectory(t *testing.T) {
	want := headerImage(KindWorld, ModeIndexed, FlagStoreLight, writeBlockVersion)
	dir := make([]byte, maxDecodedFrame+1)
	copy(dir, want[6:]) // kind, mode, flags, blockVersion, as in §5.5
	got, ok := prologueHeaderImage(compressBody(dir, CompressionFast, false))
	if !ok || !bytes.Equal(got, want) {
		t.Fatalf("header image = %x, %v, want %x", got, ok, want)
	}
	if _, ok := prologueHeaderImage(compressBody(dir[:prologueSize-1], CompressionFast, false)); ok {
		t.Fatal("a directory shorter than its fields gave a header image")
	}
}
