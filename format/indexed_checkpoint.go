package format

import (
	"fmt"
	"slices"

	"github.com/cespare/xxhash/v2"
	"github.com/klauspost/compress/dict"
)

// frameRef locates a stored frame and authenticates it: every frame the
// directory references carries its own hash, so corruption in a palette
// segment, the metadata or the dictionary is detected rather than silently
// changing world content.
// buildDictionary trains a shared compression dictionary. The upstream
// builder panics rather than erroring on some sample sets (highly repetitive
// input, for instance), and compaction must never take a server down, so the
// panic is contained and treated as "no dictionary": the file is simply
// compacted without one.
func buildDictionary(samples [][]byte, level CompressionLevel) (d []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			d, err = nil, fmt.Errorf("pile: dictionary training failed: %v", r)
		}
	}()
	return dict.BuildZstdDict(samples, dict.Options{
		MaxDictSize: 16 << 10,
		HashBytes:   6,
		ZstdDictID:  0x504C4531, // fixed for reproducible compaction
		ZstdLevel:   zstdLevel(level),
	})
}

// dictSampleStride returns the step between the live records that train a
// shared dictionary. Compaction visits records in Morton order, so the first
// dictMaxSamples of them are one corner of the world; a stride spreads the
// sample over the whole of it instead, which is what makes the trained
// dictionary describe the records it will actually be used to compress.
func dictSampleStride(n int) int {
	if n <= dictMaxSamples {
		return 1
	}
	return (n + dictMaxSamples - 1) / dictMaxSamples
}

// appendFrame compresses and appends a frame at EOF, returning its location
// and the stored bytes.
func (w *IndexedWorld) appendFrame(body []byte) (frameRef, []byte, error) {
	return w.appendFrameWith(body, false, maxDecodedFrame)
}

// appendFrameWith appends a frame; plain forces compression without the
// shared dictionary (required for the directory frame, which is read before
// the dictionary it references can be loaded, and for the dictionary itself).
func (w *IndexedWorld) appendFrameWith(body []byte, plain bool, limit int) (frameRef, []byte, error) {
	// Every frame the reader decompresses is capped, and the stored length is
	// carried in a uint32. A writer that passes either ceiling produces a file
	// it cannot reopen, which in indexed mode means silently rolling back to
	// an older checkpoint.
	if len(body) > limit {
		return frameRef{}, nil, fmt.Errorf("pile: frame is %d bytes, limit %d", len(body), limit)
	}
	stored := body
	if w.compressed {
		if w.dictCodec != nil && !plain {
			stored = w.dictCodec.enc.encodeAll(body, make([]byte, 0, len(body)/2))
		} else {
			stored = sharedEncoder(w.opts.Compression, false).encodeAll(body, make([]byte, 0, len(body)/2))
		}
	}
	if uint64(len(stored)) > maxFrameLen {
		return frameRef{}, nil, fmt.Errorf("pile: stored frame is %d bytes, limit %d", len(stored), uint64(maxFrameLen))
	}
	ref := frameRef{off: w.end, length: uint32(len(stored)), hash: xxhash.Sum64(stored)}
	if _, err := w.f.WriteAt(stored, w.end); err != nil {
		// A partial write leaves the file longer than the logical end while
		// w.end stays put, so a later, shorter frame plus its footer would sit
		// inside the abandoned prefix and leave stale bytes past the footer.
		// A completed save must end at its own ELIP, or reopening it reports
		// recovery from an EOF nothing damaged.
		w.truncateToEnd()
		return frameRef{}, nil, fmt.Errorf("pile: append frame: %w", err)
	}
	w.end += int64(len(stored))
	return ref, stored, nil
}

// truncateToEnd discards anything written past the logical end of the file.
// It is best effort: if the truncation itself fails there is nothing further
// to be done here, and the recovery scan still bounds what a reader will
// believe.
func (w *IndexedWorld) truncateToEnd() {
	if st, err := w.f.Stat(); err == nil && st.Size() > w.end {
		_ = w.f.Truncate(w.end)
	}
}

// Checkpoint appends pending palette segments, metadata, a directory and a
// footer, making everything stored so far durable.
func (w *IndexedWorld) Checkpoint() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.readOnly {
		return ErrReadOnlyFile
	}
	return w.checkpointLocked()
}

func (w *IndexedWorld) checkpointLocked() error {
	if w.footerPending {
		// A previous checkpoint wrote its footer but failed to sync it.
		// Retry the sync, then fall through: the dirty flags stay set, so if
		// anything was stored after that footer a fresh checkpoint covering
		// it is written now (a redundant checkpoint when nothing changed is
		// harmless; silently dropping a later store would not be).
		if err := w.f.Sync(); err != nil {
			return fmt.Errorf("pile: sync footer: %w", err)
		}
		w.footerPending = false
		w.prevFooterOff = w.pendingFooterOff
	}
	// A checkpoint that fails part way through has already cleared the dirty
	// flag of whatever it did manage to write: metaDirty goes as the meta frame
	// is appended, which is several writes and an fsync before the footer that
	// would make it durable. Nothing else records that a checkpoint is owed, so
	// a metadata-only change whose sync failed found nothing to do on the next
	// call and returned success over a footer that was never written — the
	// change was reported saved and was gone at the next open. Records escaped
	// only because recordsDirty happens to be cleared last, which is not a
	// property to rest on.
	if !w.recordsDirty && !w.metaDirty && w.pendingBlkN == 0 && w.pendingBioN == 0 && !w.checkpointPending {
		return nil
	}
	// From here to the footer's sync a checkpoint is owed whatever the dirty
	// flags say.
	w.checkpointPending = true
	// Flush pending palette segments.
	if w.pendingBlkN > 0 {
		seg := &writer{}
		seg.u32(uint32(writeBlockVersion)) // states below are at this version
		seg.uvarint(uint64(w.pendingBlkN))
		seg.raw(w.pendingBlock.bytes())
		seg.uvarint(uint64(len(w.pendingOverride)))
		var prevIdx uint64
		for _, o := range w.pendingOverride {
			seg.uvarint(o.index - prevIdx)
			seg.i32(o.version)
			prevIdx = o.index
		}
		ref, _, err := w.appendFrame(seg.bytes())
		if err != nil {
			return err
		}
		w.blockSegs = append(w.blockSegs, ref)
		w.pendingBlock = writer{}
		w.pendingBlkN = 0
		w.pendingOverride = nil
	}
	if w.pendingBioN > 0 {
		seg := &writer{}
		seg.uvarint(uint64(w.pendingBioN))
		seg.raw(w.pendingBiome.bytes())
		ref, _, err := w.appendFrame(seg.bytes())
		if err != nil {
			return err
		}
		w.biomeSegs = append(w.biomeSegs, ref)
		w.pendingBiome = writer{}
		w.pendingBioN = 0
	}
	if w.metaDirty || (w.metaRef.length == 0 && (len(w.settings) > 0 || len(w.userData) > 0)) {
		mb := &writer{}
		mb.blob(w.settings)
		mb.blob(w.userData)
		ref, _, err := w.appendFrame(mb.bytes())
		if err != nil {
			return err
		}
		w.metaRef = ref
		w.metaDirty = false
	}

	// Directory: a self-describing prologue (the semantic header fields, so a
	// checkpoint does not depend on the physical header surviving), then
	// entries sorted by Morton key with positions and offsets delta-coded.
	d := &writer{}
	d.u8(KindWorld)
	d.u8(ModeIndexed)
	d.u32(w.headerFlags)
	d.i32(w.headerBlockVersion)
	writeRef := func(ref frameRef) {
		d.uvarint(uint64(ref.off))
		d.uvarint(uint64(ref.length))
		d.u64(ref.hash)
	}
	writeRef(w.metaRef)
	writeRef(w.dictRef)
	writeSegs := func(segs []frameRef) {
		d.uvarint(uint64(len(segs)))
		for _, s := range segs {
			writeRef(s)
		}
	}
	writeSegs(w.blockSegs)
	writeSegs(w.biomeSegs)

	keys := make([][2]int32, 0, len(w.dir))
	for k := range w.dir {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b [2]int32) int {
		ka, kb := mortonKey(a[0], a[1]), mortonKey(b[0], b[1])
		switch {
		case ka < kb:
			return -1
		case ka > kb:
			return 1
		default:
			return 0
		}
	})
	d.uvarint(uint64(len(keys)))
	var px, pz, poff int64
	for _, k := range keys {
		e := w.dir[k]
		d.svarint(int64(k[0]) - px)
		d.svarint(int64(k[1]) - pz)
		d.svarint(e.off - poff)
		d.uvarint(uint64(e.length))
		d.u64(e.hash)
		px, pz, poff = int64(k[0]), int64(k[1]), e.off
	}

	if len(d.bytes()) > maxDecodedDirectory {
		return fmt.Errorf("pile: directory is %d bytes, limit %d", len(d.bytes()), maxDecodedDirectory)
	}
	dirRef, stored, err := w.appendFrameWith(d.bytes(), true, maxDecodedDirectory)
	if err != nil {
		return err
	}
	w.dirRef = dirRef

	// Durability ordering: everything the footer references must be on disk
	// before the footer itself, or a crash could persist a footer whose
	// records are torn.
	if err := w.f.Sync(); err != nil {
		return fmt.Errorf("pile: sync frames: %w", err)
	}

	w.generation++
	tail := &writer{}
	tail.u64(uint64(dirRef.off))
	tail.u64(uint64(dirRef.length))
	tail.u64(w.generation)
	tail.u64(uint64(w.prevFooterOff))
	tail.raw(footerMagic[:])
	ftr := &writer{}
	ftr.u64(checkpointHash(w.hdrBytes, stored, tail.bytes()))
	ftr.raw(tail.bytes())
	footerPos := w.end
	if _, err := w.f.WriteAt(ftr.bytes(), w.end); err != nil {
		return fmt.Errorf("pile: write footer: %w", err)
	}
	w.end += footerSize
	// The checkpoint only counts as taken once its footer is durable: keep
	// the dirty state until then so a failed sync is retried rather than
	// reported as a successful save.
	w.footerPending, w.pendingFooterOff = true, footerPos
	if err := w.f.Sync(); err != nil {
		return fmt.Errorf("pile: sync footer: %w", err)
	}
	w.footerPending = false
	w.recordsDirty = false
	w.checkpointPending = false
	w.prevFooterOff = footerPos
	return nil
}
