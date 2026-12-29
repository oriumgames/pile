package format

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/cespare/xxhash/v2"
)

// errRecoveryBudget is returned when a checkpoint candidate's directory would
// take this open past maxRecoveryEntries. It is unexported because the limit is
// not the caller's to widen.
var errRecoveryBudget = errors.New("pile: checkpoint recovery exceeded its total work limit")

// load reads header, footer (with recovery) and all shared segments.
func (w *IndexedWorld) load() error {
	st, err := w.f.Stat()
	if err != nil {
		return err
	}
	w.end = st.Size()
	if w.end < headerSize+footerSize {
		return corruptf("indexed file too short (%d bytes)", w.end)
	}
	hdr := make([]byte, headerSize)
	if _, err := w.f.ReadAt(hdr, 0); err != nil {
		return err
	}
	if [4]byte(hdr[0:4]) != headerMagic {
		return corruptf("bad header magic")
	}
	if v := binary.LittleEndian.Uint16(hdr[4:6]); v != Version {
		return ErrUnsupportedVersion
	}
	// The remaining fields are checked against the directory prologue, which the
	// checkpoint hash authenticates and which survives damage to these 16 bytes.
	w.hdrBytes = append([]byte(nil), hdr...)
	w.headerFlags = binary.LittleEndian.Uint32(hdr[8:12])
	w.headerBlockVersion = int32(binary.LittleEndian.Uint32(hdr[12:16]))
	w.compressed = w.headerFlags&FlagUncompressed == 0

	if err := w.adoptCheckpoint(); err != nil {
		// Kind and mode may themselves be damaged, so they are consulted only once
		// recovery has failed. They then explain the failure better than corruption
		// does: a solid or structure file has no directory to find.
		if hdr[7] == ModeSolid {
			return ErrUnsupportedMode
		}
		if hdr[6] == KindStructure {
			return corruptf("file kind %d is not a world", hdr[6])
		}
		return err
	}
	// The directory prologue has been applied; record a header that disagrees.
	if img := headerImage(KindWorld, ModeIndexed, w.headerFlags, w.headerBlockVersion); !bytes.Equal(w.hdrBytes, img) {
		w.headerDamaged = true
		// New checkpoints must be hashed against the canonical image, never the
		// damaged bytes, or repairing the header would invalidate them (§5.5).
		w.hdrBytes = img
	}
	w.opts.StoreLight = w.headerFlags&FlagStoreLight != 0
	return nil
}

// headerImage builds the canonical 16-byte header for a set of semantic fields,
// which is the checkpoint hash's header preimage (§2.4).
func headerImage(kind, mode uint8, flags uint32, blockVersion int32) []byte {
	h := &writer{}
	h.raw(headerMagic[:])
	h.u16(Version)
	h.u8(kind)
	h.u8(mode)
	h.u32(flags)
	h.i32(blockVersion)
	return h.bytes()
}

// prologueSize is the length of the fields a directory frame repeats from the
// header (§5.5).
const prologueSize = 10

// prologueHeaderImage rebuilds a header image from a stored directory frame's
// prologue. It tries the frame raw and decompressed, because the header bit that
// says which may be the damaged part.
func prologueHeaderImage(stored []byte) ([]byte, bool) {
	parse := func(b []byte) ([]byte, bool) {
		r := &reader{b: b}
		kind, err := r.u8()
		if err != nil {
			return nil, false
		}
		mode, err := r.u8()
		if err != nil {
			return nil, false
		}
		flags, err := r.u32()
		if err != nil {
			return nil, false
		}
		version, err := r.u32()
		if err != nil {
			return nil, false
		}
		if kind != KindWorld || mode != ModeIndexed {
			return nil, false
		}
		return headerImage(kind, mode, flags, int32(version)), true
	}
	if img, ok := parse(stored); ok {
		return img, true
	}
	// The prologue alone is needed, and the checkpoint hash decides whether it is
	// right, so a directory of any size costs one window here.
	body, err := zstdPrefix(stored, prologueSize)
	if err != nil {
		return nil, false
	}
	return parse(body)
}

// verifyRecords checks the stored hash of every live record frame.
func (w *IndexedWorld) verifyRecords() error {
	// One buffer for the whole pass: every open reads every live record, so a
	// buffer per record would churn the world's whole live size.
	var buf []byte
	for k, e := range w.dir {
		if int(e.length) > cap(buf) {
			buf = make([]byte, e.length)
		}
		stored := buf[:e.length]
		if _, err := w.f.ReadAt(stored, e.off); err != nil {
			return fmt.Errorf("pile: read record (%d,%d): %w", k[0], k[1], err)
		}
		if xxhash.Sum64(stored) != e.hash {
			return fmt.Errorf("%w: record (%d,%d)", ErrChecksum, k[0], k[1])
		}
	}
	return nil
}

// resetLoadedState clears everything loadDirectory populates so a failed
// checkpoint candidate leaves no partial state behind.
func (w *IndexedWorld) resetLoadedState() {
	w.dir = map[[2]int32]dirEntry{}
	w.liveBytes = 0
	w.blockSegs, w.biomeSegs = nil, nil
	w.blockIdx = map[uint32]uint32{}
	w.stateIdx = map[string]uint32{}
	w.biomeIdx = map[string]uint32{}
	// The journal names keys in the maps just replaced; keeping it would have a
	// later failed Store delete entries it never inserted.
	w.newBlockKeys, w.newStateKeys, w.newBiomeKeys = nil, nil, nil
	w.rids, w.identity = nil, nil
	w.unknown, w.unkStates = nil, nil
	w.biomeIDs, w.biomeNames, w.biomeIdent = nil, nil, nil
	// Indexed by palette reference, so a stale mapping would give the next
	// directory's references the wrong names.
	w.biomeUnknown, w.biomeUnkName = nil, nil
	w.metaRef, w.dirRef = frameRef{}, frameRef{}
	w.footerPending = false
	w.checkpointPending = false
	w.recovered = false
	w.paletteBytes = 0
	w.settings, w.userData = nil, nil
	// The codecs are shared process-wide, so only the reference is dropped:
	// closing them would break other handles using the same dictionary.
	w.dict, w.dictRef, w.dictCodec = nil, frameRef{}, nil
}

// maxCheckpointChain bounds how far recovery walks back (§8). Each link costs a
// read and a hash of a whole directory frame, so forged footers could otherwise
// turn a failed open into a hang.
const maxCheckpointChain = 256

// maxRecoveryEntries bounds the directory entries one open may parse during
// recovery, summed over every candidate tried. The chain and directory limits
// bound only the factors; §8 explains why the product needs its own bound.
//
// The first candidate is exempt: a healthy open parses exactly one directory, and
// charging it would make this a second, lower ceiling on world size than
// maxChunks. Its cost is bounded by the caller's decode budget instead.
const maxRecoveryEntries = 1 << 24

// adoptCheckpoint walks footer candidates newest-first and adopts the first
// whose directory (including palette segments, metadata and dictionary)
// validates completely, so a torn or rotten checkpoint falls back to the
// previous one instead of failing the open.
func (w *IndexedWorld) adoptCheckpoint() error {
	cands, err := w.footerCandidates()
	if err != nil {
		return err
	}
	// Follow each candidate's chain as well: when every recent checkpoint
	// references a damaged shared frame, an older link may still be intact.
	seen := map[int64]bool{}
	for _, c := range cands {
		seen[c.off] = true
	}
	// The walk needs a ceiling of its own: a hostile file can carry as many
	// forged footers as fit in it, and each costs a read and a hash.
	for i := 0; i < len(cands) && len(cands) < maxCheckpointChain; i++ {
		prev := cands[i].prev
		for prev != 0 && !seen[prev] && len(cands) < maxCheckpointChain {
			seen[prev] = true
			c, ok, _ := w.tryFooter(prev)
			if !ok {
				break
			}
			cands = append(cands, c)
			prev = c.prev
		}
	}
	// One budget for the whole pass, spent by finishDirectory.
	w.recoveryLeft, w.recoveryCharged = maxRecoveryEntries, false
	if w.recoveryBudget > 0 {
		w.recoveryLeft = w.recoveryBudget
	}
	err = corruptf("no valid checkpoint footer found")
	w.damage = nil
	var damage error
	for _, c := range cands {
		w.resetLoadedState()
		if lerr := w.loadDirectory(c.dirRef); lerr != nil {
			err = lerr
			if errors.Is(lerr, errRecoveryBudget) {
				// The budget is spent, so the remaining candidates cannot be
				// afforded either.
				break
			}
			if errors.Is(lerr, ErrDecodeBudget) {
				// Policy, not damage: the checkpoint is merely larger than the
				// caller allowed. Falling back would return an older world as a
				// successful open, which is data loss chosen by a resource limit.
				break
			}
			if !damagedContent(lerr) {
				break
			}
			if damage == nil {
				damage = lerr
			}
			continue
		}
		// Every record must be intact too, or a damaged newest checkpoint would
		// win over an older one whose copy of that record is still good.
		if lerr := w.verifyRecords(); lerr != nil {
			err = lerr
			if !damagedContent(lerr) {
				break
			}
			if damage == nil {
				damage = lerr
			}
			continue
		}
		w.generation = c.gen
		w.dirRef = c.dirRef
		w.prevFooterOff = c.off
		// Anything but the checkpoint at the end of the file counts as recovery,
		// whatever the reason it was passed over.
		w.recovered = c.off != w.end-footerSize
		w.damage = damage
		return nil
	}
	w.resetLoadedState()
	return err
}

// damagedContent reports whether an error says the file's bytes are wrong, as
// opposed to the read itself having failed. Recovery must not step back past a
// failed read: one disk error would cost every column stored since an older
// checkpoint. A read past the end of the file is missing content, so damage.
func damagedContent(err error) bool {
	return errors.Is(err, ErrCorrupt) || errors.Is(err, ErrChecksum) || errors.Is(err, ErrUnsupportedVersion) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// footerCand is a structurally valid footer candidate.
type footerCand struct {
	off    int64
	dirRef frameRef
	gen    uint64
	prev   int64
}

// footerCandidates returns candidates newest-first: the footer at EOF, then
// candidates found scanning backwards (bounded), for torn-write recovery.
//
// A failed read before the first valid footer is an error: the newest checkpoint
// may be the one that could not be read, and skipping it would silently open an
// older world. Later failures only cost fallback candidates.
func (w *IndexedWorld) footerCandidates() ([]footerCand, error) {
	var out []footerCand
	var readErr error
	seen := map[int64]bool{}
	add := func(off int64) {
		if seen[off] {
			return
		}
		seen[off] = true
		c, ok, err := w.tryFooter(off)
		if ok {
			out = append(out, c)
		} else if err != nil && !damagedContent(err) && len(out) == 0 && readErr == nil {
			readErr = err
		}
	}
	add(w.end - footerSize)
	if readErr != nil {
		return nil, readErr
	}

	const window = 64 << 10
	const maxCandidates = 64
	for hi := w.end; hi > headerSize && len(out) < maxCandidates; {
		lo := max(hi-window, headerSize)
		buf := make([]byte, hi-lo)
		if _, err := w.f.ReadAt(buf, lo); err != nil {
			if len(out) == 0 && !damagedContent(err) {
				return nil, fmt.Errorf("pile: scan for a checkpoint: %w", err)
			}
			break
		}
		for i := len(buf) - 4; i >= 0 && len(out) < maxCandidates; i-- {
			if [4]byte(buf[i:i+4]) != footerMagic {
				continue
			}
			// Magic sits at the end of the footer.
			add(lo + int64(i) - (footerSize - 4))
			if readErr != nil {
				return nil, readErr
			}
		}
		// Overlap windows by the footer size so a footer spanning the
		// boundary is still found.
		hi = lo + footerSize
		if lo == headerSize {
			break
		}
	}
	return out, nil
}

// tryFooter validates a footer candidate at off: magic, directory bounds and
// hash, and the previous-footer chain field. The error is set
// only when a read failed.
func (w *IndexedWorld) tryFooter(off int64) (footerCand, bool, error) {
	if off < headerSize || off+footerSize > w.end {
		return footerCand{}, false, nil
	}
	buf := make([]byte, footerSize)
	if _, err := w.f.ReadAt(buf, off); err != nil {
		return footerCand{}, false, fmt.Errorf("pile: read checkpoint: %w", err)
	}
	if [4]byte(buf[footerSize-4:]) != footerMagic {
		return footerCand{}, false, nil
	}
	wantHash := binary.LittleEndian.Uint64(buf[0:8])
	dirOffU := binary.LittleEndian.Uint64(buf[8:16])
	dirLenU := binary.LittleEndian.Uint64(buf[16:24])
	gen := binary.LittleEndian.Uint64(buf[24:32])
	prevU := binary.LittleEndian.Uint64(buf[32:40])
	// Bounds without overflow: compare by subtraction against the footer's
	// own offset, and cap the frame size explicitly before any allocation.
	if dirOffU > uint64(off) || dirLenU > maxFrameLen || dirLenU == 0 || dirLenU > uint64(off)-dirOffU {
		return footerCand{}, false, nil
	}
	dirOff, dirLen, prev := int64(dirOffU), int64(dirLenU), int64(prevU)
	if dirOff < headerSize {
		return footerCand{}, false, nil
	}
	// Chain sanity: the previous footer must be older than this one (or 0
	// for the first checkpoint).
	if prev != 0 && (prev < headerSize || prev >= off) {
		return footerCand{}, false, nil
	}
	frame := make([]byte, dirLen)
	if _, err := w.f.ReadAt(frame, dirOff); err != nil {
		return footerCand{}, false, fmt.Errorf("pile: read checkpoint: %w", err)
	}
	if checkpointHash(w.hdrBytes, frame, buf[8:]) != wantHash {
		// The physical header may be the damaged part, so retry with the image
		// rebuilt from the directory's own copy of the fields.
		img, ok := prologueHeaderImage(frame)
		if !ok || checkpointHash(img, frame, buf[8:]) != wantHash {
			return footerCand{}, false, nil
		}
	}
	return footerCand{
		off:    off,
		dirRef: frameRef{off: dirOff, length: uint32(dirLen), hash: wantHash},
		gen:    gen,
		prev:   prev,
	}, true, nil
}
