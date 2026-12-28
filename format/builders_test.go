package format

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

// aliasRegistry gives one block state two runtime IDs, which a custom registry
// is free to do. The palette holds one entry per unique state, so both IDs must
// collapse to a single entry and any section using both must come out uniform.
type aliasRegistry struct {
	world.BlockRegistry
	alias uint32 // the extra ID, a duplicate of alias-1's state
}

func (r *aliasRegistry) BlockCount() int { return r.BlockRegistry.BlockCount() + 1 }

func (r *aliasRegistry) RuntimeIDToState(rid uint32) (string, map[string]any, bool) {
	if rid == r.alias {
		rid = r.alias - 1
	}
	return r.BlockRegistry.RuntimeIDToState(rid)
}

func newAliasRegistry(base world.BlockRegistry) *aliasRegistry {
	return &aliasRegistry{BlockRegistry: base, alias: uint32(base.BlockCount())}
}

// patchDirectoryFlags rewrites the flags word in an uncompressed indexed
// file's directory prologue and refreshes the checkpoint hash, so the file
// makes the claim rather than merely having a damaged header.
func patchDirectoryFlags(t *testing.T, path string, set uint32) bool {
	t.Helper()
	return patchDirectory(t, path, func(_, dir []byte) bool {
		flags := binary.LittleEndian.Uint32(dir[2:6])
		binary.LittleEndian.PutUint32(dir[2:6], flags|set)
		return true
	})
}

// patchDirectoryDict points the directory's dictionary reference at a frame,
// keeping every varint one byte wide so no offset moves. The reference carries
// the frame's true hash: a wrong one is refused by the frame checksum, which
// runs before the rule this is built to reach, and left that rule with no
// input at all.
func patchDirectoryDict(t *testing.T, path string) bool {
	t.Helper()
	return patchDirectory(t, path, func(file, dir []byte) bool {
		// prologue: kind, mode, flags, blockVersion = 10 bytes, then the meta
		// reference. Both references are absent in a freshly written file, so
		// each is two zero varints and an eight-byte hash.
		const prologue, refLen = 10, 2 + 8
		dict := prologue + refLen
		if len(dir) < dict+refLen || dir[dict] != 0 || dir[dict+1] != 0 {
			return false
		}
		dir[dict] = headerSize // offset
		dir[dict+1] = 1        // length
		binary.LittleEndian.PutUint64(dir[dict+2:dict+10],
			xxhash.Sum64(file[headerSize:headerSize+1]))
		return true
	})
}

func patchDirectory(t *testing.T, path string, edit func(file, dir []byte) bool) bool {
	t.Helper()
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	footer := file[len(file)-footerSize:]
	off := binary.LittleEndian.Uint64(footer[8:16])
	length := binary.LittleEndian.Uint64(footer[16:24])
	if off == 0 || length == 0 || off+length > uint64(len(file)) {
		return false
	}
	dir := file[off : off+length]
	if !edit(file, dir) {
		return false
	}
	binary.LittleEndian.PutUint64(footer[0:8], checkpointHash(file[:headerSize], dir, footer[8:]))
	if err := os.WriteFile(path, file, 0o644); err != nil {
		t.Fatal(err)
	}
	return true
}

// metaBody lays out a meta block carrying the given settings blob.
func metaBody(t *testing.T, settings []byte) []byte {
	t.Helper()
	w := &writer{}
	w.blob(settings)
	w.blob(nil) // user data
	return w.bytes()
}

// recordBody lays out a one-section chunk record. Callers vary one field so a
// rule can be driven where a record actually carries it.
type recordFields struct {
	blockPresence, biomePresence, lightPresence byte
	haveLight                                   bool
	lightFlags                                  byte
	lightBody                                   []byte
}

func recordBody(f recordFields) []byte {
	w := &writer{}
	w.svarint(0) // minSection
	w.uvarint(1) // sectionN
	w.u8(f.blockPresence)
	w.u8(f.biomePresence)
	if f.haveLight {
		w.u8(f.lightPresence)
		if f.lightPresence&1 != 0 {
			w.u8(f.lightFlags)
			w.raw(f.lightBody)
		}
	}
	w.uvarint(0) // block entities
	w.uvarint(0) // entities
	w.svarint(0) // column tick
	w.uvarint(0) // scheduled ticks
	w.blob(nil)  // user data
	return w.bytes()
}

// solidFile wraps a body in a header and an authenticated footer.
func solidFile(body []byte) []byte { return solidFileFlags(body, FlagUncompressed) }

// solidFileFlags is solidFile with the header flags chosen by the caller, for
// tests that need the flags and the body to disagree.
func solidFileFlags(body []byte, flags uint32) []byte {
	hdr := &writer{}
	hdr.raw(headerMagic[:])
	hdr.u16(Version)
	hdr.u8(KindWorld)
	hdr.u8(ModeSolid)
	hdr.u32(flags)
	hdr.i32(writeBlockVersion)
	tail := &writer{}
	tail.u64(0)
	tail.u64(0)
	tail.u64(0)
	tail.u64(0)
	tail.raw(footerMagic[:])
	ftr := &writer{}
	ftr.u64(checkpointHash(hdr.bytes(), body, tail.bytes()))
	ftr.raw(tail.bytes())
	return append(append(hdr.bytes(), body...), ftr.bytes()...)
}

// indexedWithPatchedPrologue builds a valid indexed world, rewrites its
// directory prologue and refreshes the checkpoint hash, then reports whether
// the result still opens. Round 21 showed that mutating an authenticated
// structure without rehashing tests the checksum rather than the rule.
func indexedWithPatchedPrologue(t *testing.T, reg world.BlockRegistry, edit func(dir []byte)) (opened, recovered bool) {
	t.Helper()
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
	if !patchDirectory(t, path, func(_, dir []byte) bool { edit(dir); return true }) {
		t.Fatal("could not reach the directory")
	}
	v, err := OpenIndexed(path, reg, true)
	if err != nil {
		return false, false
	}
	defer v.Close()
	return true, v.Recovered()
}

// structureFile wraps a structure body in a header and an authenticated
// footer, the way solidFile does for a world.
func structureFile(flags uint32, body []byte) []byte {
	hdr := &writer{}
	hdr.raw(headerMagic[:])
	hdr.u16(Version)
	hdr.u8(KindStructure)
	hdr.u8(ModeSolid)
	hdr.u32(flags)
	hdr.i32(writeBlockVersion)
	tail := &writer{}
	tail.u64(0)
	tail.u64(0)
	tail.u64(0)
	tail.u64(0)
	tail.raw(footerMagic[:])
	ftr := &writer{}
	ftr.u64(checkpointHash(hdr.bytes(), body, tail.bytes()))
	ftr.raw(tail.bytes())
	return append(append(hdr.bytes(), body...), ftr.bytes()...)
}

// structBody prefixes what the caller writes with the part of a structure body
// that precedes the biome palette: the metadata blobs, an empty block palette
// and no version overrides. meta supplies the blobs, so a test that needs one
// non-empty can say so.
func structBody(meta [2][]byte, rest func(*writer)) []byte {
	w := &writer{}
	for _, b := range meta {
		w.blob(b)
	}
	w.uvarint(0) // block palette
	w.uvarint(0) // version overrides
	rest(w)
	return w.bytes()
}

// oneRecordBody wraps a record body in the smallest solid world body that can
// carry it: four empty metadata blobs, empty palettes and blob table, and one
// record at chunk (0,0).
func oneRecordBody(rec []byte) []byte {
	w := &writer{}
	w.blob(nil)  // settings
	w.blob(nil)  // user data
	w.uvarint(0) // block palette
	w.uvarint(0) // version overrides
	w.uvarint(0) // biome palette
	w.uvarint(0) // blob table
	w.uvarint(1) // one record
	w.svarint(0) // dx
	w.svarint(0) // dz
	w.raw(rec)
	return w.bytes()
}

// collectionBody assembles a solid world body whose one record carries the
// given block entities and scheduled updates and nothing else. The block
// palette holds one entry so a scheduled update has a reference to name.
func collectionBody(bes, ticks []func(*writer)) []byte {
	w := &writer{}
	w.blob(nil) // settings
	w.blob(nil) // user data
	w.uvarint(1)
	w.str("minecraft:stone")
	w.uvarint(0)
	w.uvarint(0) // overrides
	w.uvarint(0) // biome palette
	w.uvarint(0) // blob table
	w.uvarint(1) // one record
	w.svarint(0)
	w.svarint(0)
	rec := &writer{}
	rec.svarint(0) // minSection
	rec.uvarint(1) // sectionN
	rec.u8(0)      // no block sections
	rec.u8(0)      // no biome sections
	rec.uvarint(uint64(len(bes)))
	for _, f := range bes {
		f(rec)
	}
	rec.uvarint(0) // entities
	rec.svarint(0) // column tick
	rec.uvarint(uint64(len(ticks)))
	for _, f := range ticks {
		f(rec)
	}
	rec.blob(nil)
	w.raw(rec.bytes())
	return w.bytes()
}

// blockEntityAt and scheduledAt write one collection entry in the record
// layout of §4. Callers keep Y inside the record's declared span of 0..15.
func blockEntityAt(packedXZ uint8, y int64) func(*writer) {
	return func(w *writer) { w.u8(packedXZ); w.svarint(y); w.blob(emptyCompound()) }
}

func scheduledAt(packedXZ uint8, y int64, ref uint64, at int64) func(*writer) {
	return func(w *writer) { w.u8(packedXZ); w.svarint(y); w.uvarint(ref); w.svarint(at) }
}

// emptyCompound is a canonical unnamed empty NBT compound.
func emptyCompound() []byte { return []byte{0x0a, 0, 0, 0x00} }

// handIndexed assembles an indexed file by hand: a header, the frames named
// below stored uncompressed, a directory naming them, and an authenticated
// footer. Building one rather than patching a written file is what makes some
// of these shapes reachable at all -- the writer never emits an empty palette
// segment or a padded frame, so there is nothing to patch.
type handIndexed struct {
	meta      []byte   // meta frame body, nil for a directory that names none
	blockSegs [][]byte // one frame each
	biomeSegs [][]byte
	// entries writes the chunk entry table, count included, so a test can put
	// an entry on the wire that no writer would produce. It is handed an
	// appender for record frames, because adopting a checkpoint validates the
	// hash of every frame the directory names: an entry pointing at nothing
	// fails on that long before it reaches whatever the test is about. nil
	// means no chunks, which §5.3 says is legal.
	entries func(w *writer, frame func(body []byte) (off int64, hash uint64))
	// dirPad appends bytes to the directory frame past its own content.
	dirPad int
}

func (h handIndexed) build(t *testing.T) string {
	t.Helper()
	hdr := &writer{}
	hdr.raw(headerMagic[:])
	hdr.u16(Version)
	hdr.u8(KindWorld)
	hdr.u8(ModeIndexed)
	hdr.u32(FlagUncompressed)
	hdr.i32(writeBlockVersion)

	frames := &writer{}
	frame := func(body []byte) (int64, uint64) {
		off := int64(headerSize) + int64(frames.len())
		frames.raw(body)
		return off, xxhash.Sum64(body)
	}
	ref := func(body []byte) func(*writer) {
		if body == nil {
			return func(w *writer) { w.uvarint(0); w.uvarint(0); w.u64(0) }
		}
		off, hash := frame(body)
		return func(w *writer) {
			w.uvarint(uint64(off))
			w.uvarint(uint64(len(body)))
			w.u64(hash)
		}
	}
	metaRef := ref(h.meta)
	var blockRefs, biomeRefs []func(*writer)
	for _, b := range h.blockSegs {
		blockRefs = append(blockRefs, ref(b))
	}
	for _, b := range h.biomeSegs {
		biomeRefs = append(biomeRefs, ref(b))
	}

	dir := &writer{}
	dir.u8(KindWorld)
	dir.u8(ModeIndexed)
	dir.u32(FlagUncompressed)
	dir.i32(writeBlockVersion)
	metaRef(dir)
	ref(nil)(dir) // dictionary: absent
	for _, refs := range [][]func(*writer){blockRefs, biomeRefs} {
		dir.uvarint(uint64(len(refs)))
		for _, f := range refs {
			f(dir)
		}
	}
	if h.entries != nil {
		h.entries(dir, frame)
	} else {
		dir.uvarint(0)
	}
	dir.b = append(dir.b, make([]byte, h.dirPad)...)
	dirOff := int64(headerSize) + int64(frames.len())
	dirBytes := dir.bytes()
	frames.raw(dirBytes)

	tail := &writer{}
	tail.u64(uint64(dirOff))
	tail.u64(uint64(len(dirBytes)))
	tail.u64(1) // generation
	tail.u64(0) // no previous footer
	tail.raw(footerMagic[:])
	ftr := &writer{}
	ftr.u64(checkpointHash(hdr.bytes(), dirBytes, tail.bytes()))
	ftr.raw(tail.bytes())

	path := filepath.Join(t.TempDir(), "w.pile")
	file := append(append(hdr.bytes(), frames.bytes()...), ftr.bytes()...)
	if err := os.WriteFile(path, file, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// oneBlobWorld is a single column of sections sections that all share one
// two-entry blob. With unknown set the entries resolve to nothing.
func oneBlobWorld(t *testing.T, sections int, unknown bool) []byte {
	t.Helper()
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", nil)
	dirt, _ := reg.StateToRuntimeID("minecraft:dirt", nil)
	r := [2]int{0, sections*16 - 1}
	ch := chunk.New(reg, r)
	col := Column{Col: &chunk.Column{Chunk: ch}}
	for i := range ch.Sub() {
		idx := [4096]uint16{0: 1}
		subSetLayer(ch.Sub()[i], 0, makeStorage([]uint32{stone, dirt}, &idx))
	}
	if unknown {
		ph := placeholderRid(reg)
		col.UnknownStates = []BlockState{{Name: "x:a", Properties: map[string]any{}, Version: writeBlockVersion}}
		for i := range ch.Sub() {
			idx := [4096]uint16{0: 1}
			subSetLayer(ch.Sub()[i], 0, makeStorage([]uint32{ph, stone}, &idx))
			for p := 1; p < 4096; p++ {
				col.Unknown = append(col.Unknown, UnknownBlock{Section: int32(i), Index: uint16(p)})
			}
		}
	}
	var buf bytes.Buffer
	if err := WriteWorld(&buf, &WorldData{Columns: []Column{col}}, reg, Options{Compression: CompressionBest}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
