package format

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/cespare/xxhash/v2"
)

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
	// The prologue repeats the header's semantic fields and is the authority
	// over them, so every constraint the header is held to applies here and to
	// this copy in particular. Zero is what a palette override uses to mean
	// "the palette's own version" and cannot also be a version.
	if int32(dirVersion) == 0 {
		return corruptf("directory blockVersion is zero, which means \"the palette's own version\" and is not a version")
	}
	// The directory is authoritative: it is covered by the checkpoint hash,
	// so it survives damage to the 16 physical header bytes.
	w.headerFlags, w.headerBlockVersion = dirFlags, int32(dirVersion)
	w.compressed = dirFlags&FlagUncompressed == 0
	w.opts.StoreLight = dirFlags&FlagStoreLight != 0

	validRef := func(ref frameRef, what string) error {
		if ref.length == 0 {
			// Absent references are canonical: all three fields zero, so
			// equivalent directories cannot differ in bytes or hash.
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
			return corruptf("read %s frame: %v", what, err)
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
	// A dictionary only means anything to a compressed file, so an
	// uncompressed one carrying a reference has two ways to say the same
	// thing, and the second one is unreadable.
	if !w.compressed && w.dictRef.length != 0 {
		return corruptf("uncompressed indexed file references a dictionary")
	}
	if w.dictRef.length > 0 {
		// The dictionary frame itself is compressed without the dictionary.
		dict, err := w.readFrame(w.dictRef)
		if err != nil {
			return fmt.Errorf("pile: read dictionary frame: %w", err)
		}
		// A dictionary is retained whole and outside the window ceiling, so it
		// needs one of its own rather than inheriting the frame limit.
		if len(dict) > maxDictLen {
			return corruptf("dictionary is %d bytes, limit %d", len(dict), maxDictLen)
		}
		// Hand the decoder a slice of its own: it pins the backing array of
		// whatever it is given, and this one is a window into the frame buffer.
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
		// §5.1: a frame ends where its structure ends. The record and directory
		// frames were the only two that checked; a meta frame padded with
		// anything at all decoded to the same blobs and was a second encoding
		// of them, with its own length and hash in the directory.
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

// parseSegRefs reads a palette segment reference list. It is a method rather
// than a closure so the rules it enforces can be exercised directly: repeating
// a reference multiplies its entries into the cumulative palette from a tiny
// file, and the frames have to plausibly fit.
func (w *IndexedWorld) parseSegRefs(r *reader, what string, validRef func(frameRef, string) error) ([]frameRef, error) {
	{
		n, err := r.count(1<<20, "segment")
		if err != nil {
			return nil, err
		}
		if n > r.remaining()/2+1 {
			return nil, corruptf("segment count %d exceeds input", n)
		}
		// Two bytes of input buy a 24-byte frameRef, so sizing the slice from
		// the count let a 165-byte file ask for 27 MiB before the first
		// reference had been read, let alone found in the file. The count
		// still bounds what the directory may declare.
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
			// §5.3: the directory lists segments in the order they were
			// written, because entry indices are cumulative across segments and
			// reordering the list renumbers every palette reference in the
			// file. Frames are only ever appended, so write order is ascending
			// offset and the rule is visible on the wire rather than a claim
			// about the writer's history.
			//
			// The ascent is strict, which is how the sentence's other half --
			// no duplicate references, which would multiply a segment's entries
			// into the cumulative palette from a tiny file -- is enforced too:
			// a sequence whose offsets all ascend cannot repeat one. A seen-set
			// beside this could not fail, so there is not one.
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
	// Charge the whole table against the recovery budget before parsing any of
	// it, so a candidate that cannot be afforded costs nothing rather than the
	// remainder of the budget.
	//
	// The first candidate is exempt. A healthy open parses exactly one
	// directory, and that one must succeed at any legal world size or this
	// bound becomes a second, lower ceiling on how large a world may be --
	// which is the thing maxChunks moving to 2^26 was meant to remove. What
	// the budget is for is the fallback walk, where a forged chain makes
	// candidate after candidate cost a full parse. The first candidate's own
	// cost is bounded instead by the caller's decode budget, charged just
	// below.
	if w.recoveryCharged {
		if w.recoveryLeft -= chunkN; w.recoveryLeft < 0 {
			return fmt.Errorf("%w: directory of %d entries", errRecoveryBudget, chunkN)
		}
	}
	w.recoveryCharged = true
	// And against the caller's ceiling, for the same reason and in the same
	// place: a directory this handle cannot afford should cost nothing to
	// refuse. This is what makes the ceiling bite at open rather than at the
	// first Column read, which is the only point at which a caller can still
	// decline the file.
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
		// Accumulate in 64 bits and range-check: narrowing a wrapped sum would
		// let two different byte sequences denote the same chunk position.
		if px < math.MinInt32 || px > math.MaxInt32 || pz < math.MinInt32 || pz > math.MaxInt32 {
			return corruptf("directory entry position (%d,%d) out of int32 range", px, pz)
		}
		// The offset chain gets the same treatment, which it did not have. Two
		// things came of that. A running sum was only bounded once, at the end,
		// so a chain that ran the long way round int64 and landed back on a
		// legal offset was a second encoding of the same directory; and the
		// bounds test below adds the entry's length to the offset before
		// comparing, which a wrapped offset could have slipped past. Bounding
		// each step to the file settles both. It also makes a separate overflow
		// test pointless: with the previous value inside the file the only
		// possible wrap is a positive one, and it lands next to the bottom of
		// int64, nowhere near a legal offset.
		if poff < headerSize || poff > w.end {
			return corruptf("directory entry (%d,%d) offset %d is outside the file", px, pz, poff)
		}
		// Entries are Morton-ordered and positions are unique, so keys
		// strictly ascend. Anything else is either a duplicate (no defined
		// meaning) or a reordering (a second encoding of one directory).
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

	// Load palette segments. Each segment records the Minecraft block version
	// its states were written at, so states written before a game upgrade are
	// still upgraded correctly after one.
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
		// §5.3: a segment holds the entries new since the last checkpoint, and
		// one with none is pure garbage -- a frame, a hash and a directory
		// entry that change no palette. Two writers could differ on whether to
		// emit it while storing the same world, and the checkpoint hash covers
		// the difference, so it is a second encoding rather than a harmless
		// one. A directory naming no segments at all is another matter and
		// stays legal: that is what a fresh file has.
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
				// The same key builder the writer uses: a state stored at the
				// writer's own version and one stored at no version in
				// particular are one entry, and keying them apart here would
				// duplicate it on the next store after a reopen.
				w.stateIdx[preservedStateKey(st.Name, st.Properties, st.Version)] = idx
			} else {
				w.unknown = append(w.unknown, -1)
				if _, ok := w.blockIdx[rid]; !ok {
					w.blockIdx[rid] = idx
				}
				// Index the entry by its state as well as by the runtime ID
				// that produced it. A registry may number one state twice, and
				// after a reopen the other alias would otherwise look new and
				// be appended a second time.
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
		// The biome list has its own decoder and its own loop, so the empty
		// segment §5.3 forbids has to be refused here as well.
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
// built. The handle keeps every segment for as long as it is open, so they are
// paid for next to the directory and come out of what a record may use.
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

// parseFrameRef reads one frame reference from a directory.
//
// The length is checked before it is narrowed to the 32-bit field that carries
// it. A value past that field would otherwise wrap into a small one and be
// accepted, so a file a conforming reader rejects would read here as a
// different file, which is the one failure a bounds check exists to prevent.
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
	// The compression bit lives in the physical header, which may itself be
	// damaged; the directory carries the authoritative header fields, so it
	// has to be readable without trusting that bit. Try the form the header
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
		// The prologue inside the frame says how the frame is stored, and it
		// is the authority. Accepting a form it contradicts would let one
		// directory be written two ways, and a reader that trusted the flag
		// instead of guessing would reject what this one accepted.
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
		// A raw directory starts with the prologue's kind byte, which is the
		// only value a valid uncompressed directory can begin with.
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
		// Same ceiling as the compressed path: the limit is a validity rule
		// about the frame, so one encoding of it cannot be legal while the
		// other is not.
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
