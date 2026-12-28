package format

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/klauspost/compress/zstd"
)

func TestRejectsReservedFlags(t *testing.T) {
	reg := testRegistry(t)
	var buf bytes.Buffer
	if err := WriteWorld(&buf, &WorldData{}, reg, Options{Compression: CompressionNone}); err != nil {
		t.Fatal(err)
	}
	file := buf.Bytes()
	setFlags := func(b []byte, flags uint32) {
		binary.LittleEndian.PutUint32(b[8:12], flags)
		// Rehash, or the checksum rejects the file before the flag rule is reached.
		rehashSolid(b)
	}
	base := binary.LittleEndian.Uint32(file[8:12])

	// Bit 2, bits 5-7 and bits 8-15 are reserved. The high half is the default-biome
	// reference, meaningless without its flag.
	for _, bit := range []uint32{1 << 2, 1 << 5, 1 << 6, 1 << 7, 1 << 8, 1 << 15, 1 << 16} {
		bad := bytes.Clone(file)
		setFlags(bad, base|bit)
		if _, err := ReadWorld(bad, reg); err == nil {
			t.Errorf("reserved flag bit 0x%X accepted", bit)
		}
	}
	// An unknown version is refused before anything else is read.
	badVer := bytes.Clone(file)
	binary.LittleEndian.PutUint16(badVer[4:6], Version+1)
	rehashSolid(badVer)
	if _, err := ReadWorld(badVer, reg); !errors.Is(err, ErrUnsupportedVersion) {
		t.Errorf("unsupported version: err = %v, want ErrUnsupportedVersion", err)
	}
}

// TestRejectsRetiredDimensionBits: header flag bits 5-7 are reserved, and both readers
// must refuse all seven non-zero values. An ignored bit cannot be assigned later.
// Worlds and structures reach the flag check by different paths.
func TestRejectsRetiredDimensionBits(t *testing.T) {
	reg := testRegistry(t)

	worldFile := encode(t, testWorld(t, reg), reg, CompressionNone)
	data, err := NewStructureData([3]int32{16, 16, 16})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := WriteStructure(&buf, data, reg, Options{Compression: CompressionNone}); err != nil {
		t.Fatal(err)
	}
	structure := buf.Bytes()

	// A writer must leave them clear to begin with; otherwise the rejections
	// below would be testing a file this package cannot produce.
	for _, c := range []struct {
		name string
		file []byte
	}{{"world", worldFile}, {"structure", structure}} {
		if bits := (binary.LittleEndian.Uint32(c.file[8:12]) >> 5) & 0b111; bits != 0 {
			t.Errorf("%s: writer set reserved bits 5-7 to %03b", c.name, bits)
		}
	}

	for v := uint32(1); v <= 7; v++ {
		for _, c := range []struct {
			name string
			file []byte
			read func([]byte, world.BlockRegistry) error
		}{
			{"world", worldFile, func(b []byte, r world.BlockRegistry) error { _, err := ReadWorld(b, r); return err }},
			{"structure", structure, func(b []byte, r world.BlockRegistry) error { _, err := ReadStructure(b, r); return err }},
		} {
			bad := bytes.Clone(c.file)
			binary.LittleEndian.PutUint32(bad[8:12], binary.LittleEndian.Uint32(bad[8:12])|v<<5)
			// Rehash, or the checkpoint hash refuses the file first.
			rehashSolid(bad)
			if err := c.read(bad, reg); err == nil {
				t.Errorf("%s: retired dimension bits %03b were accepted", c.name, v)
			}
		}
	}
}

// TestRejectsUndefinedKind: only two kinds exist, and an unknown one must be refused.
func TestRejectsUndefinedKind(t *testing.T) {
	reg := testRegistry(t)
	file := encode(t, testWorld(t, reg), reg, CompressionNone)
	for _, kind := range []byte{2, 3, 255} {
		bad := bytes.Clone(file)
		bad[6] = kind
		rehashSolid(bad)
		if _, err := ReadMeta(bad); err == nil {
			t.Errorf("kind %d was accepted", kind)
		}
	}
}

// TestRejectsIndexedStructureKind: a structure is always solid, so an indexed structure
// has no layout and must be refused.
func TestRejectsIndexedStructureKind(t *testing.T) {
	reg := testRegistry(t)
	data, err := NewStructureData([3]int32{16, 16, 16})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := WriteStructure(&buf, data, reg, Options{Compression: CompressionNone}); err != nil {
		t.Fatal(err)
	}
	bad := buf.Bytes()
	bad[7] = ModeIndexed
	rehashSolid(bad)
	if _, err := ReadStructure(bad, reg); err == nil {
		t.Fatal("an indexed structure was accepted")
	}
	if _, err := ReadWorld(bad, reg); err == nil {
		t.Fatal("an indexed structure was accepted as a world")
	}
}

// TestVersionZeroRoundTrips: a preserved state at the writer's own block version means
// the same as version zero and must not become an override.
func TestVersionZeroRoundTrips(t *testing.T) {
	reg := testRegistry(t)
	ch := chunk.New(reg, cube.Range{-64, 319})
	ch.SetBlock(0, -64, 0, 0, placeholderRid(reg))
	d := &WorldData{Columns: []Column{{
		X: 0, Z: 0, Col: &chunk.Column{Chunk: ch},
		UnknownStates: []BlockState{{Name: "audit:missing", Version: 0}},
		Unknown:       []UnknownBlock{{Section: -4, Layer: 0, Index: 0, State: 0}},
	}}}
	first := encode(t, d, reg, CompressionNone)
	back, err := ReadWorld(first, reg)
	if err != nil {
		t.Fatal(err)
	}
	if second := encode(t, back, reg, CompressionNone); !bytes.Equal(first, second) {
		t.Fatalf("a version-zero preserved state does not survive a round trip: %d then %d bytes",
			len(first), len(second))
	}
}

// TestRejectsZeroBlockVersion: §2.1 requires a non-zero blockVersion, since zero means
// "the palette's own version" in an override. Both the header and the authoritative
// directory prologue carry the field.
func TestRejectsZeroBlockVersion(t *testing.T) {
	reg := testRegistry(t)
	// No chunks, so only the header field decides acceptance.
	empty := func() []byte {
		w := &writer{}
		for range 2 {
			w.blob(nil)
		}
		w.uvarint(0) // block palette
		w.uvarint(0) // version overrides
		w.uvarint(0) // biome palette
		w.uvarint(0) // blob table
		w.uvarint(0) // chunks
		return w.bytes()
	}
	solid := func(blockVersion int32) []byte {
		hdr := &writer{}
		hdr.raw(headerMagic[:])
		hdr.u16(Version)
		hdr.u8(KindWorld)
		hdr.u8(ModeSolid)
		hdr.u32(FlagUncompressed)
		hdr.i32(blockVersion)
		tail := &writer{}
		for range 4 {
			tail.u64(0)
		}
		tail.raw(footerMagic[:])
		body := empty()
		ftr := &writer{}
		ftr.u64(checkpointHash(hdr.bytes(), body, tail.bytes()))
		ftr.raw(tail.bytes())
		return append(append(hdr.bytes(), body...), ftr.bytes()...)
	}
	if _, err := ReadWorld(solid(writeBlockVersion), reg); err != nil {
		t.Fatalf("a file declaring a real block version was rejected: %v", err)
	}
	if _, err := ReadWorld(solid(0), reg); err == nil {
		t.Error("a solid file declaring block version zero was accepted")
	}

	// The indexed half: the prologue is the authority, so it is held to the same rule.
	opened, recovered := indexedWithPatchedPrologue(t, reg, func(dir []byte) {
		binary.LittleEndian.PutUint32(dir[6:10], 0)
	})
	if opened && !recovered {
		t.Error("a directory prologue declaring block version zero was accepted")
	}
}

// TestHashSeedIsZero: the xxHash64 seed is part of the format, so it is pinned to
// published seed-0 vectors rather than the library's default.
func TestHashSeedIsZero(t *testing.T) {
	for _, c := range []struct {
		in   string
		want uint64
	}{
		{"", 0xEF46DB3751D8E999},
		{"a", 0xD24EC4F1A98C6E5B},
		{"as", 0x1C330FB2D66BE179},
		{"asd", 0x631C37CE72A97393},
		{"asdf", 0x415872F599CEA71E},
	} {
		if got := xxhash.Sum64String(c.in); got != c.want {
			t.Errorf("xxhash64(%q) = %016x, want %016x: the seed is not 0", c.in, got, c.want)
		}
	}
}

// TestHashSeedIsUsedInProduction: checks the seed on the path that authenticates a
// file, which testing the dependency does not.
func TestHashSeedIsUsedInProduction(t *testing.T) {
	reg := testRegistry(t)
	file := encode(t, testWorld(t, reg), reg, CompressionNone)
	if _, err := ReadWorld(file, reg); err != nil {
		t.Fatalf("a clean file was rejected: %v", err)
	}
	// Rehash the footer with a non-zero seed; this must be refused.
	header := file[:headerSize]
	payload := file[headerSize : len(file)-footerSize]
	footer := file[len(file)-footerSize:]
	d := xxhash.NewWithSeed(1)
	_, _ = d.Write(header)
	_, _ = d.Write(payload)
	_, _ = d.Write(footer[8:])
	seeded := bytes.Clone(file)
	binary.LittleEndian.PutUint64(seeded[len(seeded)-footerSize:], d.Sum64())
	if _, err := ReadWorld(seeded, reg); err == nil {
		t.Fatal("a footer hashed with seed 1 was accepted: production is not using seed 0")
	}
}

// TestRejectsOversizedZstdWindow: the decoded-size ceilings do not bound decoder
// memory, so the window is bounded too.
func TestRejectsOversizedZstdWindow(t *testing.T) {
	// A frame encoded with a window larger than the ceiling.
	enc, err := zstd.NewWriter(nil, zstd.WithWindowSize(32<<20))
	if err != nil {
		t.Skipf("this build cannot request a %d byte window: %v", 32<<20, err)
	}
	payload := make([]byte, 40<<20)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	frame := enc.EncodeAll(payload, nil)
	enc.Close()
	if _, err := sharedDecoder().decodeAll(frame, nil); err == nil {
		t.Fatal("a frame demanding a window past the ceiling was decoded")
	}
	// A frame within the ceiling still decodes.
	small, err := zstd.NewWriter(nil, zstd.WithWindowSize(1<<20))
	if err != nil {
		t.Fatal(err)
	}
	ok := small.EncodeAll(payload, nil)
	defer small.Close()
	if _, err := sharedDecoder().decodeAll(ok, nil); err != nil {
		t.Fatalf("a frame within the window ceiling was refused: %v", err)
	}

	// The other half: a frame well inside the window can still decompress past the
	// decoded-size ceiling. Zeroes keep the frame at a few hundred bytes.
	zeros := make([]byte, maxDecodedFrame+1)
	frame = small.EncodeAll(zeros, nil)
	if len(frame) > 1<<16 {
		t.Fatalf("the over-ceiling fixture is %d bytes, which is not the shape being tested", len(frame))
	}
	if _, err := sharedFrameDecoder().decodeAll(frame, nil); err == nil {
		t.Fatalf("a frame decoding to %d bytes passed the %d byte ceiling", len(zeros), maxDecodedFrame)
	}
	if _, err := sharedFrameDecoder().decodeAll(small.EncodeAll(zeros[:maxDecodedFrame], nil), nil); err != nil {
		t.Fatalf("a frame decoding to exactly the ceiling was refused: %v", err)
	}
}

// TestRejectsTrailingBytesAfterBody: §4 allows nothing after the last record, else one
// world has two encodings. World and structure readers check this separately.
func TestRejectsTrailingBytesAfterBody(t *testing.T) {
	reg := testRegistry(t)

	worldBody := &writer{}
	worldBody.blob(nil)  // settings
	worldBody.blob(nil)  // userData
	worldBody.uvarint(0) // block palette
	worldBody.uvarint(0) // version overrides
	worldBody.uvarint(0) // biome palette
	worldBody.uvarint(0) // blob table
	worldBody.uvarint(1) // one record
	worldBody.svarint(0) // at (0, 0)
	worldBody.svarint(0)
	worldBody.raw(recordBody(recordFields{}))

	var noMeta [2][]byte
	structureBody := structBody(noMeta, func(w *writer) {
		w.uvarint(0) // biome palette
		w.uvarint(0) // blob table
		w.uvarint(1) // sizeX
		w.uvarint(1) // sizeY
		w.uvarint(1) // sizeZ
		w.svarint(0) // originX
		w.svarint(0) // originY
		w.svarint(0) // originZ
		w.u8(0)      // cell presence: the one cell is absent
		w.uvarint(0) // block entities
		w.uvarint(0) // entities
	})

	for _, c := range []struct {
		name string
		body []byte
		read func([]byte) error
		want string
	}{
		{
			name: "world", body: worldBody.bytes(),
			read: func(b []byte) error { _, err := ReadWorld(solidFile(b), reg); return err },
			want: "trailing bytes after last chunk",
		},
		{
			name: "structure", body: structureBody,
			read: func(b []byte) error {
				_, err := ReadStructure(structureFile(FlagUncompressed, b), reg)
				return err
			},
			want: "trailing bytes after structure record",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The unpadded body must pass, or the padded one could fail for any reason.
			if err := c.read(c.body); err != nil {
				t.Fatalf("a clean body was rejected: %v", err)
			}
			err := c.read(append(append([]byte{}, c.body...), 0))
			if err == nil {
				t.Fatal("a body with a byte after the last record was accepted")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("rejected for the wrong reason: %v", err)
			}
		})
	}
}
