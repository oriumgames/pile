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
// take this open past maxRecoveryEntries. It is not exported: to a caller it is
// one more reason a file did not open, and naming it in the API would invite
// code that retries with a larger budget, which is the thing being bounded.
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
	// Magic and version identify the file; the remaining header fields are
	// validated against the directory prologue, which the checkpoint hash
	// authenticates and which therefore survives damage to these 16 bytes.
	w.hdrBytes = append([]byte(nil), hdr...)
	w.headerFlags = binary.LittleEndian.Uint32(hdr[8:12])
	w.headerBlockVersion = int32(binary.LittleEndian.Uint32(hdr[12:16]))
	w.compressed = w.headerFlags&FlagUncompressed == 0

	if err := w.adoptCheckpoint(); err != nil {
		// Only the magic and version have to survive in the physical header,
		// so kind and mode are not consulted until the directory has had its
		// chance. Once recovery has failed they are the best explanation
		// available: a solid or structure file opened as an indexed world has
		// no directory to find, and that is a clearer answer than corruption.
		if hdr[7] == ModeSolid {
			return ErrUnsupportedMode
		}
		if hdr[6] == KindStructure {
			return corruptf("file kind %d is not a world", hdr[6])
		}
		return err
	}
	// The directory prologue is authoritative and has now been applied; make
	// sure the physical header agrees, and record it when it does not.
	if img := headerImage(KindWorld, ModeIndexed, w.headerFlags, w.headerBlockVersion); !bytes.Equal(w.hdrBytes, img) {
		w.headerDamaged = true
		// Adopt the canonical image as the preimage for everything written
		// from here on. The directory prologue is authoritative, so a
		// checkpoint written after recovery must be verifiable from it;
		// hashing against the damaged bytes instead would tie the world to
		// its own corruption and make repairing the header invalidate the
		// newest data.
		w.hdrBytes = img
	}
	w.opts.StoreLight = w.headerFlags&FlagStoreLight != 0
	return nil
}

// headerImage builds the canonical 16-byte header for a set of semantic
// fields. It is the checkpoint hash's header preimage, so a checkpoint can be
// verified from the directory alone.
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

// prologueHeaderImage rebuilds a header image from a stored directory frame's
// prologue, trying the frame both raw and decompressed because the physical
// header (which records whether frames are compressed) may be the damaged
// part.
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
	body, err := sharedFrameDecoder().decodeAll(stored, nil)
	if err != nil {
		return nil, false
	}
	return parse(body)
}

// verifyRecords checks the stored hash of every live record frame.
func (w *IndexedWorld) verifyRecords() error {
	// One buffer for the whole pass rather than one per record. Every open
	// runs this over the whole directory, which §8 lets reach four million
	// entries, so a buffer per record made opening a world cost its own live
	// size in garbage. The pass stops at the first record that fails, so a
	// damaged file is cheap; an intact one is the expensive case, and it is
	// the ordinary one.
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
	// The journal names keys in the maps just replaced; carrying it across
	// would have a later failed Store delete entries it never inserted.
	w.newBlockKeys, w.newStateKeys, w.newBiomeKeys = nil, nil, nil
	w.rids, w.identity = nil, nil
	w.unknown, w.unkStates = nil, nil
	w.biomeIDs, w.biomeNames, w.biomeIdent = nil, nil, nil
	// The unknown-biome mapping is indexed by palette reference, so leaving it
	// behind would reinterpret the next directory's references through the
	// previous one's names.
	w.biomeUnknown, w.biomeUnkName = nil, nil
	w.metaRef, w.dirRef = frameRef{}, frameRef{}
	w.footerPending = false
	w.checkpointPending = false
	w.recovered = false
	w.paletteBytes = 0
	w.settings, w.userData = nil, nil
	// The codecs are shared process-wide and keyed by the dictionary, so this
	// handle only drops its reference: closing them would break every other
	// handle that borrowed the same dictionary.
	w.dict, w.dictRef, w.dictCodec = nil, frameRef{}, nil
}

// maxCheckpointChain bounds how far recovery walks back. Each link costs a
// read and a hash of a whole directory frame, so an unbounded walk over forged
// footers is a hang rather than a failed open.
const maxCheckpointChain = 256

// maxRecoveryEntries bounds the total work one open may spend on recovery:
// directory entries parsed, summed over every checkpoint candidate tried.
//
// §8 used to bound the two factors and not the product. A candidate costs a
// directory frame decompressed and every entry it names parsed into the map,
// and a directory may name 4,194,304 entries, and the chain may run to 256
// candidates; 256 x 4,194,304 is a billion entries, which measured at roughly
// fourteen minutes and 186 GB of churn from a file of about 20 KB. Forging the
// candidates is free — the footer hash is xxHash64 over bytes the attacker
// wrote — so the candidate count is not a factor anyone else controls.
//
// Memoising by directory reference was considered first and does not bound
// anything: it collapses the case where every footer names one directory, and
// an attacker pays about 200 bytes per distinct frame to evade it. That buys a
// number, not a bound.
//
// 2^24 was four directories at the entry ceiling when that ceiling was 2^22.
// maxChunks is 2^26 now, so 2^24 is a *quarter* of one directory, and a budget
// spent before the newest checkpoint finished parsing would refuse to open any
// world above 16.7 million columns -- turning a limit on hostile work into a
// second, lower world-size ceiling, which is exactly what raising maxChunks
// was meant to remove.
//
// The fix is not a bigger number. It is that the budget bounds the *fallback*
// walk and not the first candidate: opening a file costs one directory,
// always, however large that directory is, and everything after the newest
// checkpoint is what this budget pays for. That keeps the attack bounded --
// the forged-chain case is precisely the one where candidate after candidate
// must be parsed -- while leaving a healthy open, which parses exactly one
// directory, unable to reach the limit at any world size. The first
// candidate's own cost is bounded instead by the caller's decode budget,
// which charges the directory at open.
//
// What follows is the reasoning for the number itself, which stands:
// 2^24 is four directories at the old entry ceiling, which is where a
// legitimate recovery lives: a torn checkpoint's directory frame usually fails its hash
// and costs nothing, and the crash model the torn-write suite proves leaves either the
// old checkpoint or the new one, so one fallback is the ordinary case and four
// full parses is generous for the stacked-crash case. Measured on one machine,
// 16 forged footers over a directory at the ceiling went from 17.5 s to 4.2 s
// and stopped growing with the candidate count, which is the part that matters:
// the cost no longer multiplies. The other half of the choice is what it does
// *not* restrict: 256 x 65,536 is exactly 2^24, so any world of 65,536 chunks
// or fewer keeps every one of its 256 candidates and this limit can never be
// what refuses it -- and with the first candidate exempt, no world of any size
// is refused for a checkpoint that is intact.
const maxRecoveryEntries = 1 << 24

// adoptCheckpoint walks footer candidates newest-first and adopts the first
// whose directory (including palette segments, metadata and dictionary)
// validates completely, so a torn or rotten checkpoint falls back to the
// previous one instead of failing the open.
func (w *IndexedWorld) adoptCheckpoint() error {
	cands := w.footerCandidates()
	// Follow each candidate's chain as well: a file whose recent checkpoints
	// all reference a damaged shared frame is still recoverable from an
	// older link, which a bounded scan of the tail would never reach.
	seen := map[int64]bool{}
	for _, c := range cands {
		seen[c.off] = true
	}
	// The backward scan caps itself; the chain walk did not. Every link costs a
	// read and a hash of a directory frame, and a hostile file can carry as
	// many forged footers as fit in it, so the walk needs the same ceiling.
	for i := 0; i < len(cands) && len(cands) < maxCheckpointChain; i++ {
		prev := cands[i].prev
		for prev != 0 && !seen[prev] && len(cands) < maxCheckpointChain {
			seen[prev] = true
			c, ok := w.tryFooter(prev)
			if !ok {
				break
			}
			cands = append(cands, c)
			prev = c.prev
		}
	}
	// One budget for the whole pass, spent by finishDirectory. Bounding the
	// candidates or the directory alone leaves their product unbounded, which
	// is where the cost actually is.
	w.recoveryLeft, w.recoveryCharged = maxRecoveryEntries, false
	if w.recoveryBudget > 0 {
		w.recoveryLeft = w.recoveryBudget
	}
	err := error(corruptf("no valid checkpoint footer found"))
	w.damage = nil
	var damage error
	for _, c := range cands {
		w.resetLoadedState()
		if lerr := w.loadDirectory(c.dirRef); lerr != nil {
			err = lerr
			if errors.Is(lerr, errRecoveryBudget) {
				// The budget is spent, so every remaining candidate would cost
				// what this one could not afford. Stop rather than walk the
				// rest of the chain refusing each in turn.
				break
			}
			if errors.Is(lerr, ErrDecodeBudget) {
				// Policy, not damage. Recovery exists to step back past a
				// checkpoint that is broken, and this one is not: it is merely
				// larger than the caller allowed. Falling back would hand the
				// caller an older world and call it a successful open, which is
				// data loss chosen by a resource limit. Report it instead, and
				// let the caller widen the ceiling or decline the file.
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
		// A checkpoint is only adopted if every record it references is
		// intact: otherwise a damaged newest checkpoint would be preferred
		// over an older one whose copy of that record is still good.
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
		// Recovery means the checkpoint at the end of the file was not the
		// one adopted, whatever the reason: a torn tail, a footer that fails
		// its hash, or a checkpoint whose frames are damaged. Anything else
		// under-reports the loss to the caller.
		w.recovered = c.off != w.end-footerSize
		w.damage = damage
		return nil
	}
	w.resetLoadedState()
	return err
}

// damagedContent reports whether an error says the file's bytes are wrong, as
// opposed to the read itself having failed. Recovery steps back past the first
// and must not step back past the second: a disk that errors once would
// otherwise cost the caller every column stored since an older checkpoint, on
// a file with nothing wrong with it. A read past the end of the file is
// missing content, which is damage.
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
func (w *IndexedWorld) footerCandidates() []footerCand {
	var out []footerCand
	seen := map[int64]bool{}
	add := func(off int64) {
		if seen[off] {
			return
		}
		seen[off] = true
		if c, ok := w.tryFooter(off); ok {
			out = append(out, c)
		}
	}
	add(w.end - footerSize)

	const window = 64 << 10
	const maxCandidates = 64
	for hi := w.end; hi > headerSize && len(out) < maxCandidates; {
		lo := max(hi-window, headerSize)
		buf := make([]byte, hi-lo)
		if _, err := w.f.ReadAt(buf, lo); err != nil {
			break
		}
		for i := len(buf) - 4; i >= 0 && len(out) < maxCandidates; i-- {
			if [4]byte(buf[i:i+4]) != footerMagic {
				continue
			}
			// Magic sits at the end of the footer.
			add(lo + int64(i) - (footerSize - 4))
		}
		// Overlap windows by the footer size so a footer spanning the
		// boundary is still found.
		hi = lo + footerSize
		if lo == headerSize {
			break
		}
	}
	return out
}

// tryFooter validates a footer candidate at off: magic, directory bounds and
// hash, and the previous-footer chain field.
func (w *IndexedWorld) tryFooter(off int64) (footerCand, bool) {
	if off < headerSize || off+footerSize > w.end {
		return footerCand{}, false
	}
	buf := make([]byte, footerSize)
	if _, err := w.f.ReadAt(buf, off); err != nil {
		return footerCand{}, false
	}
	if [4]byte(buf[footerSize-4:]) != footerMagic {
		return footerCand{}, false
	}
	wantHash := binary.LittleEndian.Uint64(buf[0:8])
	dirOffU := binary.LittleEndian.Uint64(buf[8:16])
	dirLenU := binary.LittleEndian.Uint64(buf[16:24])
	gen := binary.LittleEndian.Uint64(buf[24:32])
	prevU := binary.LittleEndian.Uint64(buf[32:40])
	// Bounds without overflow: compare by subtraction against the footer's
	// own offset, and cap the frame size explicitly before any allocation.
	if dirOffU > uint64(off) || dirLenU > maxFrameLen || dirLenU == 0 || dirLenU > uint64(off)-dirOffU {
		return footerCand{}, false
	}
	dirOff, dirLen, prev := int64(dirOffU), int64(dirLenU), int64(prevU)
	if dirOff < headerSize {
		return footerCand{}, false
	}
	// Chain sanity: the previous footer must be older than this one (or 0
	// for the first checkpoint).
	if prev != 0 && (prev < headerSize || prev >= off) {
		return footerCand{}, false
	}
	frame := make([]byte, dirLen)
	if _, err := w.f.ReadAt(frame, dirOff); err != nil {
		return footerCand{}, false
	}
	if checkpointHash(w.hdrBytes, frame, buf[8:]) != wantHash {
		// The physical header may be the damaged part: the directory carries
		// its own copy of the semantic fields, so rebuild the preimage from
		// there and retry before rejecting the checkpoint.
		img, ok := prologueHeaderImage(frame)
		if !ok || checkpointHash(img, frame, buf[8:]) != wantHash {
			return footerCand{}, false
		}
	}
	return footerCand{
		off:    off,
		dirRef: frameRef{off: dirOff, length: uint32(dirLen), hash: wantHash},
		gen:    gen,
		prev:   prev,
	}, true
}
