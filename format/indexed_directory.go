package format

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/cespare/xxhash/v2"
)

// frameRef locates a stored frame and carries the hash that authenticates it
// (§5.5).
type frameRef struct {
	off    int64
	length uint32
	hash   uint64
}

type dirEntry struct {
	off    int64
	length uint32
	hash   uint64
}

// loadDirectory decodes the directory frame and all referenced segments.
func (w *IndexedWorld) loadDirectory(ref frameRef) error {
	body, err := w.readDirFrame(ref)
	if err != nil {
		return fmt.Errorf("pile: read directory: %w", err)
	}
	r := &reader{b: body}
	kind, err := r.u8()
	if err != nil {
		return err
	}
	mode, err := r.u8()
	if err != nil {
		return err
	}
	dirFlags, err := r.u32()
	if err != nil {
		return err
	}
	dirVersion, err := r.u32()
	if err != nil {
		return err
	}
	if kind != KindWorld || mode != ModeIndexed {
		return corruptf("directory describes kind %d mode %d, want world/indexed", kind, mode)
	}
	if dirFlags&^knownFlags != 0 {
		return ErrUnknownFlags
	}
	if dirFlags&(FlagDefaultBiome|FlagStats) != 0 || dirFlags>>defaultBiomeShift != 0 {
		return corruptf("directory flags 0x%08X are not valid for an indexed file", dirFlags)
	}
	// The prologue is held to the header's constraints (§5.5). Zero is what a
	// palette override uses to mean "the palette's own version".
	if int32(dirVersion) == 0 {
		return corruptf("directory blockVersion is zero, which means \"the palette's own version\" and is not a version")
	}
	// The directory is the authority over the physical header (§5.5).
	w.headerFlags, w.headerBlockVersion = dirFlags, int32(dirVersion)
	w.compressed = dirFlags&FlagUncompressed == 0
	w.opts.StoreLight = dirFlags&FlagStoreLight != 0

	validRef := func(ref frameRef, what string) error {
		if ref.length == 0 {
			// An absent reference has one encoding (§5.7).
			if ref.off != 0 || ref.hash != 0 {
				return corruptf("absent %s reference must be all-zero, got off=%d hash=%d", what, ref.off, ref.hash)
			}
			return nil
		}
		if ref.off < headerSize || uint64(ref.length) > maxFrameLen || int64(ref.length) > w.end-ref.off {
			return corruptf("%s frame [%d,+%d) out of file bounds", what, ref.off, ref.length)
		}
		stored := make([]byte, ref.length)
		if _, err := w.f.ReadAt(stored, ref.off); err != nil {
			return fmt.Errorf("pile: read %s frame: %w", what, err)
		}
		if xxhash.Sum64(stored) != ref.hash {
			return fmt.Errorf("%w: %s frame at %d", ErrChecksum, what, ref.off)
		}
		return nil
	}

	readRef := func() (frameRef, error) { return parseFrameRef(r) }
	metaRef, err := readRef()
	if err != nil {
		return err
	}
	dictRef, err := readRef()
	if err != nil {
		return err
	}
	w.dictRef = dictRef
	if err := validRef(w.dictRef, "dictionary"); err != nil {
		return err
	}
	// A dictionary means nothing to a file whose frames are stored raw (§5.1).
	if !w.compressed && w.dictRef.length != 0 {
		return corruptf("uncompressed indexed file references a dictionary")
	}
	if w.dictRef.length > 0 {
		// The dictionary frame itself is compressed without the dictionary.
		dict, err := w.readFrame(w.dictRef)
		if err != nil {
			return fmt.Errorf("pile: read dictionary frame: %w", err)
		}
		// A dictionary is retained whole, outside the window ceiling, so it has a
		// ceiling of its own.
		if len(dict) > maxDictLen {
			return corruptf("dictionary is %d bytes, limit %d", len(dict), maxDictLen)
		}
		// Copied because the decoder pins the backing array of whatever it is
		// given, and this one is a window into the frame buffer.
		dict = cloneBytes(dict)
		if err := w.setDict(dict); err != nil {
			return err
		}
	}

	w.metaRef = metaRef
	if err := validRef(w.metaRef, "meta"); err != nil {
		return err
	}
	if w.metaRef.length > 0 {
		mb, err := w.readFrame(w.metaRef)
		if err != nil {
			return fmt.Errorf("pile: read meta frame: %w", err)
		}
		mr := &reader{b: mb}
		s, u, _, err := readMetaBlobs(mr, 0)
		if err != nil {
			return err
		}
		// Trailing bytes would be a second encoding of the same blobs (§5.1).
		if mr.remaining() != 0 {
			return corruptf("%d trailing bytes in the meta frame", mr.remaining())
		}
		w.settings, w.userData = cloneBytes(s), cloneBytes(u)
	}

	readSegs := func(what string) ([]frameRef, error) {
		return w.parseSegRefs(r, what, validRef)
	}
	if w.blockSegs, err = readSegs("block palette segment"); err != nil {
		return err
	}
	if w.biomeSegs, err = readSegs("biome palette segment"); err != nil {
		return err
	}
	return w.finishDirectory(r)
}

// parseSegRefs reads a palette segment reference list, checking every reference
// with validRef. It is a method so tests can exercise its rules directly.
func (w *IndexedWorld) parseSegRefs(r *reader, what string, validRef func(frameRef, string) error) ([]frameRef, error) {
	{
		n, err := r.count(1<<20, "segment")
		if err != nil {
			return nil, err
		}
		if n > r.remaining()/2+1 {
			return nil, corruptf("segment count %d exceeds input", n)
		}
		// Two bytes of input would buy a 24-byte frameRef, so the capacity hint is
		// capped separately from the count.
		segs := make([]frameRef, 0, min(n, maxPrealloc))
		var total uint64
		for range n {
			off, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			length, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			if length > maxFrameLen {
				return nil, corruptf("%s frame length %d exceeds limit %d", what, length, uint64(maxFrameLen))
			}
			if length == 0 {
				return nil, corruptf("%s frame has zero length", what)
			}
			hb, err := r.take(8)
			if err != nil {
				return nil, err
			}
			ref := frameRef{off: int64(off), length: uint32(length), hash: binary.LittleEndian.Uint64(hb)}
			if err := validRef(ref, what); err != nil {
				return nil, err
			}
			// Entry indices are cumulative, so the list must be in write order (§5.3).
			// Frames are only appended, so write order is ascending offset. The strict
			// ascent also rejects duplicate references, which would multiply a
			// segment's entries into the palette from a tiny file.
			if len(segs) > 0 && ref.off <= segs[len(segs)-1].off {
				return nil, corruptf("%s reference at offset %d is out of order or repeats an earlier one", what, ref.off)
			}
			// The stored frames must plausibly fit in the file.
			total += uint64(ref.length)
			if total > uint64(w.end) {
				return nil, corruptf("%s frames total %d bytes, file is %d", what, total, w.end)
			}
			segs = append(segs, ref)
		}
		return segs, nil
	}
}

// finishDirectory reads the chunk entry table that follows the segment lists.
func (w *IndexedWorld) finishDirectory(r *reader) error {

	chunkN, err := r.count(maxDirEntries, "directory chunk")
	if err != nil {
		return err
	}
	// Charge the whole table before parsing any of it, so a candidate that
	// cannot be afforded costs nothing. The first candidate is exempt; see
	// maxRecoveryEntries.
	if w.recoveryCharged {
		if w.recoveryLeft -= chunkN; w.recoveryLeft < 0 {
			return fmt.Errorf("%w: directory of %d entries", errRecoveryBudget, chunkN)
		}
	}
	w.recoveryCharged = true
	// Charge the caller's ceiling here too, so an unaffordable file is refused at
	// open rather than at the first Column read.
	if n := int64(chunkN) * columnBytes; n > w.decodedByteCeiling {
		return fmt.Errorf("%w: directory of %d entries needs %d bytes, the caller's limit is %d",
			ErrDecodeBudget, chunkN, n, w.decodedByteCeiling)
	}
	var px, pz, poff int64
	var prevKey uint64
	for i := range chunkN {
		dx, err := r.svarint()
		if err != nil {
			return err
		}
		dz, err := r.svarint()
		if err != nil {
			return err
		}
		doff, err := r.svarint()
		if err != nil {
			return err
		}
		length, err := r.uvarint()
		if err != nil {
			return err
		}
		hb, err := r.take(8)
		if err != nil {
			return err
		}
		px, pz, poff = px+dx, pz+dz, poff+doff
		// Range-check the 64-bit sum: narrowing a wrapped one would let two byte
		// sequences denote the same position.
		if px < math.MinInt32 || px > math.MaxInt32 || pz < math.MinInt32 || pz > math.MaxInt32 {
			return corruptf("directory entry position (%d,%d) out of int32 range", px, pz)
		}
		// Bound every step of the offset chain, not just the end: a chain that
		// wrapped int64 and landed back on a legal offset would be a second
		// encoding, and a wrapped offset could slip past the off+length test below.
		// With the previous offset inside the file, a wrap lands far outside it, so
		// no separate overflow test is needed.
		if poff < headerSize || poff > w.end {
			return corruptf("directory entry (%d,%d) offset %d is outside the file", px, pz, poff)
		}
		// Entries are Morton-ordered with unique positions, so keys strictly ascend
		// (§5.5).
		if key := mortonKey(int32(px), int32(pz)); i > 0 && key <= prevKey {
			return corruptf("directory entry (%d,%d) is out of order or duplicated", px, pz)
		} else {
			prevKey = key
		}
		if length > maxFrameLen {
			return corruptf("directory entry (%d,%d) length %d exceeds limit %d", px, pz, length, uint64(maxFrameLen))
		}
		e := dirEntry{off: poff, length: uint32(length), hash: binary.LittleEndian.Uint64(hb)}
		if e.off < headerSize || e.off+int64(e.length) > w.end {
			return corruptf("directory entry (%d,%d) out of file bounds", px, pz)
		}
		w.dir[[2]int32{int32(px), int32(pz)}] = e
		w.liveBytes += int64(e.length)
	}
	if r.remaining() != 0 {
		return corruptf("%d trailing bytes in directory", r.remaining())
	}

	// Each segment records the block version its states were written at, so older
	// states are still upgraded correctly after a game upgrade (§5.3).
	for _, seg := range w.blockSegs {
		body, err := w.readFrame(seg)
		if err != nil {
			return fmt.Errorf("pile: read block palette segment: %w", err)
		}
		sr := &reader{b: body}
		segVersion, err := sr.u32()
		if err != nil {
			return err
		}
		if err := w.chargePalette(sr); err != nil {
			return err
		}
		segRids, segUnknown, segStates, err := decodeBlockPalette(sr, w.reg, int32(segVersion))
		if err != nil {
			return err
		}
		// §5.3: an empty segment is never written and must be rejected. A directory
		// naming no segments at all is legal.
		if len(segRids) == 0 {
			return corruptf("block palette segment at %d has no entries", seg.off)
		}
		if sr.remaining() != 0 {
			return corruptf("%d trailing bytes in the block palette segment at %d", sr.remaining(), seg.off)
		}
		if len(w.rids)+len(segRids) > maxPalette {
			return corruptf("cumulative block palette exceeds %d entries", maxPalette)
		}
		for i, rid := range segRids {
			idx := uint32(len(w.rids))
			w.rids = append(w.rids, rid)
			w.identity = append(w.identity, idx)
			if segUnknown[i] >= 0 {
				st := segStates[segUnknown[i]]
				if st.Version == 0 {
					st.Version = int32(segVersion)
				}
				w.unknown = append(w.unknown, int32(len(w.unkStates)))
				w.unkStates = append(w.unkStates, st)
				// Use the writer's key builder: it treats the writer's own version and
				// no version as one entry, which other keys would duplicate on the next
				// store after a reopen.
				w.stateIdx[preservedStateKey(st.Name, st.Properties, st.Version)] = idx
			} else {
				w.unknown = append(w.unknown, -1)
				if _, ok := w.blockIdx[rid]; !ok {
					w.blockIdx[rid] = idx
				}
				// Index the entry by its state as well. A registry may number one state
				// twice, and the other alias would otherwise be appended again after a
				// reopen.
				if name, props, ok := w.reg.RuntimeIDToState(rid); ok {
					key := preservedStateKey(name, props, 0)
					if _, seen := w.stateIdx[key]; !seen {
						w.stateIdx[key] = idx
					}
				}
			}
		}
	}
	for _, seg := range w.biomeSegs {
		body, err := w.readFrame(seg)
		if err != nil {
			return fmt.Errorf("pile: read biome palette segment: %w", err)
		}
		sr := &reader{b: body}
		if err := w.chargePalette(sr); err != nil {
			return err
		}
		segIDs, segUnknown, segNames, err := decodeBiomePalette(sr)
		if err != nil {
			return err
		}
		// §5.3 forbids an empty biome segment as well.
		if len(segIDs) == 0 {
			return corruptf("biome palette segment at %d has no entries", seg.off)
		}
		if sr.remaining() != 0 {
			return corruptf("%d trailing bytes in the biome palette segment at %d", sr.remaining(), seg.off)
		}
		if len(w.biomeIDs)+len(segIDs) > maxPalette {
			return corruptf("cumulative biome palette exceeds %d entries", maxPalette)
		}
		sr2 := &reader{b: body}
		n, err := sr2.count(maxPalette, "biome palette")
		if err != nil {
			return err
		}
		for i := range n {
			name, err := sr2.str()
			if err != nil {
				return err
			}
			idx := uint32(len(w.biomeNames))
			w.biomeNames = append(w.biomeNames, name)
			w.biomeIdent = append(w.biomeIdent, idx)
			w.biomeIDs = append(w.biomeIDs, segIDs[i])
			if segUnknown[i] >= 0 {
				w.biomeUnknown = append(w.biomeUnknown, int32(len(w.biomeUnkName)))
				w.biomeUnkName = append(w.biomeUnkName, segNames[segUnknown[i]])
			} else {
				w.biomeUnknown = append(w.biomeUnknown, -1)
			}
			if _, ok := w.biomeIdx[name]; !ok {
				w.biomeIdx[name] = idx
			}
		}
	}
	return nil
}

// chargePalette holds a palette segment to the caller's ceiling before it is
// built. The handle keeps every segment while it is open, so palettes are paid
// for next to the directory and come out of what a record may use.
func (w *IndexedWorld) chargePalette(r *reader) error {
	if !w.measured {
		return nil
	}
	w.paletteBytes += paletteCost(r)
	if n := int64(len(w.dir))*columnBytes + w.paletteBytes; n > w.decodedByteCeiling {
		return fmt.Errorf("%w: directory and palettes need %d bytes, the caller's limit is %d",
			ErrDecodeBudget, n, w.decodedByteCeiling)
	}
	return nil
}

// parseFrameRef reads one frame reference from a directory. The length is checked
// before it is narrowed to 32 bits: a wrapped value would be accepted as a
// different, smaller frame.
func parseFrameRef(r *reader) (frameRef, error) {
	off, err := r.uvarint()
	if err != nil {
		return frameRef{}, err
	}
	length, err := r.uvarint()
	if err != nil {
		return frameRef{}, err
	}
	hb, err := r.take(8)
	if err != nil {
		return frameRef{}, err
	}
	if length > maxFrameLen {
		return frameRef{}, corruptf("frame length %d exceeds limit %d", length, uint64(maxFrameLen))
	}
	if off > uint64(math.MaxInt64) {
		return frameRef{}, corruptf("frame offset %d is out of range", off)
	}
	return frameRef{off: int64(off), length: uint32(length), hash: binary.LittleEndian.Uint64(hb)}, nil
}

// readDirFrame reads the directory frame, which is bounded separately from
// record frames because it describes the whole file.
func (w *IndexedWorld) readDirFrame(ref frameRef) ([]byte, error) {
	buf := make([]byte, ref.length)
	if _, err := w.f.ReadAt(buf, ref.off); err != nil {
		return nil, err
	}
	// The header's compression bit may itself be damaged, so try the form it
	// claims, then the other.
	first, second := true, false
	if w.compressed {
		first, second = false, true
	}
	for _, compressed := range [2]bool{first, second} {
		body, ok := decodeDirBody(buf, compressed)
		if !ok {
			continue
		}
		// The prologue is the authority on how the frame is stored. Accepting a
		// form it contradicts would let one directory be written two ways.
		flags, ok := prologueFlags(body)
		if !ok {
			continue
		}
		if (flags&FlagUncompressed == 0) != compressed {
			return nil, corruptf("directory frame is stored %s but its prologue says %s",
				storageWord(compressed), storageWord(flags&FlagUncompressed == 0))
		}
		return body, nil
	}
	return nil, corruptf("directory frame is neither valid raw nor valid compressed data")
}

func storageWord(compressed bool) string {
	if compressed {
		return "compressed"
	}
	return "raw"
}

// prologueFlags reads the flags word out of a decoded directory frame.
func prologueFlags(body []byte) (uint32, bool) {
	if len(body) < 10 {
		return 0, false
	}
	return binary.LittleEndian.Uint32(body[2:6]), true
}

// decodeDirBody returns a directory frame body interpreted as raw or
// compressed data, reporting whether that interpretation is plausible.
func decodeDirBody(buf []byte, compressed bool) ([]byte, bool) {
	if !compressed {
		// A raw directory starts with the prologue's kind byte.
		if len(buf) == 0 || (buf[0] != KindWorld && buf[0] != KindStructure) {
			return nil, false
		}
		if len(buf) > maxDecodedDirectory {
			return nil, false
		}
		return buf, true
	}
	out, err := sharedDirectoryDecoder().decodeAll(buf, nil)
	if err != nil {
		return nil, false
	}
	return out, true
}

// readFrame reads and decompresses a frame.
func (w *IndexedWorld) readFrame(ref frameRef) ([]byte, error) {
	buf := make([]byte, ref.length)
	if _, err := w.f.ReadAt(buf, ref.off); err != nil {
		return nil, err
	}
	if !w.compressed {
		// Same ceiling as the compressed path: it is a validity rule about the
		// frame, whichever way it is stored.
		if len(buf) > maxDecodedFrame {
			return nil, corruptf("frame is %d bytes, limit %d", len(buf), maxDecodedFrame)
		}
		return buf, nil
	}
	dec := sharedFrameDecoder()
	if w.dictCodec != nil {
		dec = w.dictCodec.dec
	}
	out, err := dec.decodeAll(buf, nil)
	if err != nil {
		return nil, corruptf("decompress frame: %v", err)
	}
	return out, nil
}
