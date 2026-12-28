package format

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/df-mc/dragonfly/server/world"
)

// indexedFile is the whole filesystem surface an indexed world uses. It is an
// interface rather than *os.File for one reason: the durability claim of §5.6
// — a torn write leaves either the old checkpoint or the new one — is only
// worth as much as the adversarial filesystem it has been run against, and
// there is no way to fail or truncate a chosen write of a real file. *os.File
// is the only implementation outside tests.
type indexedFile interface {
	io.ReaderAt
	io.WriterAt
	io.Writer
	io.Closer
	Sync() error
	Truncate(size int64) error
	Stat() (os.FileInfo, error)
}

// Dictionary training thresholds: below these, a shared dictionary is not
// worth its overhead.
const (
	dictMinSamples = 16
	dictMinBytes   = 64 << 10
	// dictMaxSamples and dictMaxSampleBytes bound what training holds at once.
	// Training used to read every live record's decompressed body and keep them
	// all until the trainer returned, which is around 0.19 GiB for a thousand
	// chunks and 192 GiB for a million; Provider.Close compacts automatically
	// once garbage passes half the file, so shutting a large world down was an
	// out-of-memory event. The dictionary itself can never exceed 16 KiB, so
	// nothing about the result justified the corpus.
	dictMaxSamples     = 256
	dictMaxSampleBytes = 8 << 20
	// dictSampleBytes caps a single record's contribution. Spending the budget
	// on whole records would exhaust it on whichever ones the sample visits
	// first; capping each one keeps the corpus spread across the world.
	dictSampleBytes = dictMaxSampleBytes / dictMaxSamples
)

// ErrNoColumn is returned by IndexedWorld.Column for positions that have no
// stored column.
var ErrNoColumn = errors.New("pile: no column at position")

// IndexedWorld is an append-only, random-access pile world file for large
// worlds. Records are self-contained per-chunk zstd frames referencing global
// palette segments; a checkpoint appends pending palette segments, updated
// metadata, a directory and a footer. Until a checkpoint's footer is fully
// written, the previous checkpoint remains authoritative, so torn writes lose
// at most the work since the last checkpoint.
//
// Unlike solid mode, indexed files are not deterministic (they are
// history-dependent) and do not deduplicate sections across chunks: the
// trade for O(1) column access with directory-plus-palette memory. Compact
// rewrites the live set into a fresh, garbage-free file.
type IndexedWorld struct {
	mu   sync.Mutex
	f    indexedFile
	path string
	// reopen replaces the file handle after Compact has renamed a fresh file
	// over this one. nil means os.OpenFile; only tests set it, so a compaction
	// can be crashed the same way a checkpoint can.
	reopen func(path string) (indexedFile, error)
	reg    world.BlockRegistry
	opts   Options

	// hdrBytes is the file's 16-byte header, authenticated by every
	// checkpoint hash.
	hdrBytes []byte

	readOnly   bool
	closed     bool
	end        int64
	generation uint64
	compressed bool
	// headerDamaged records that the physical header disagreed with the
	// directory prologue, so the file was opened from the directory's copy.
	headerDamaged bool
	// headerFlags and headerBlockVersion mirror the file header. Each
	// checkpoint records them, so recovery can validate (and report) a
	// header that no longer matches the checkpoints it belongs to.
	headerFlags        uint32
	headerBlockVersion int32
	// prevFooterOff is the offset of the newest durable footer, chained into
	// the next footer for recovery sanity checks.
	prevFooterOff int64

	// Shared-dictionary state (built at Compact; nil = no dictionary). The
	// codecs are process-wide and keyed by the dictionary, so this handle
	// borrows them rather than owning them and must not close them.
	dict      []byte
	dictRef   frameRef
	dictCodec *dictCodec

	// Directory: live record frames by chunk position.
	dir       map[[2]int32]dirEntry
	liveBytes int64

	// dirRef is the current directory frame (live overhead, not garbage).
	dirRef frameRef

	// Metadata blobs, duplicated into a meta frame on checkpoint.
	metaRef            frameRef
	settings, userData []byte
	// paletteErr holds the first rejected palette entry seen while resolving
	// a column, since the palette callbacks cannot return an error.
	paletteErr error
	metaDirty  bool

	// Global block palette: segments on disk plus pending entries.
	blockSegs       []frameRef
	blockIdx        map[uint32]uint32
	stateIdx        map[string]uint32 // canonical state string → index (unknown states)
	rids            []uint32          // palette index → runtime ID
	unknown         []int32           // palette index → UnknownStates index or -1
	unkStates       []BlockState
	identity        []uint32 // identity remap for canonicalBlob
	pendingBlock    writer
	pendingBlkN     int
	pendingOverride []paletteOverride

	// Global biome palette.
	biomeSegs    []frameRef
	biomeIdx     map[string]uint32
	biomeIDs     []uint32
	biomeUnknown []int32
	biomeUnkName []string
	biomeNames   []string
	biomeIdent   []uint32
	pendingBiome writer
	pendingBioN  int

	// Journal of the palette map keys the Store in progress inserted, so a
	// failed one can delete exactly those. The slices are reset at the start of
	// every Store and are therefore as long as the column's contribution, not
	// as long as the palette.
	newBlockKeys []uint32
	newStateKeys []string
	newBiomeKeys []string

	recordsDirty bool
	// recovered records that the newest checkpoint did not validate and an
	// older one was adopted: content stored since then is gone, which a
	// caller should be able to see rather than infer.
	recovered bool
	// footerPending marks a footer that was written but whose durability
	// sync has not succeeded yet, so a retried checkpoint re-syncs instead of
	// reporting success. pendingFooterOff is that footer's offset.
	footerPending    bool
	pendingFooterOff int64
	// checkpointPending marks a checkpoint that began writing and did not
	// reach a durable footer. The dirty flags cannot carry that on their own:
	// each is cleared as its frame is appended, so a checkpoint that failed
	// after the last of them would look like a world with nothing to save.
	checkpointPending bool

	// recoveryCharged records that one directory has already been parsed, so
	// the budget below applies from the second candidate onward. See
	// maxRecoveryEntries.
	recoveryCharged bool
	// recoveryLeft is how many more directory entries this open may parse,
	// summed over every checkpoint candidate it tries. adoptCheckpoint sets it
	// and finishDirectory spends it; see maxRecoveryEntries.
	recoveryLeft int
	// recoveryBudget overrides maxRecoveryEntries. Zero means the format's
	// value; only tests set it, so the bound can be reached without building a
	// file that takes a quarter of a minute to parse.
	recoveryBudget int

	// decodedByteCeiling is the caller's MaxDecodedBytes ceiling, resolved once
	// at open and clamped to §8's.
	//
	// It is per handle rather than per call, and that is the whole point:
	// indexed mode decodes one record at a time, so a per-call ceiling would let
	// a file with four million directory entries spend the caller's whole budget
	// four million times over and the number would bound nothing. What the
	// handle's ceiling covers is the state the handle actually holds at once —
	// the directory, charged as it loads and retained for the handle's life —
	// plus whatever one record decode costs on top of it, which is released when
	// the Column is dropped. That is exactly indexed mode's memory contract:
	// directory, palettes, and one record at a time.
	decodedByteCeiling int64
	// measured mirrors storageBudget.measured: the caller set the ceiling, so
	// the palettes this handle retains count against it as well.
	measured bool
	// paletteBytes is what the retained palettes were charged at open.
	paletteBytes int64
	// damage is why a newer checkpoint was passed over at open; see Damage.
	damage error
}

// recordBudget is the budget for decoding one record: §8's storage ceiling, and
// whatever the caller's ceiling has left once the live directory is paid for.
//
// The directory's share is recomputed from the live map rather than remembered
// from load time, so a handle that has since stored columns charges for the
// ones it now holds. That is why this reads w.dir and why **the caller must
// hold w.mu**: a concurrent Store grows the map, and Column decodes outside the
// lock, so the budget is snapshotted alongside the palettes rather than taken
// off the struct once the lock is gone.
func (w *IndexedWorld) recordBudget() *storageBudget {
	left := max(w.decodedByteCeiling-int64(len(w.dir))*columnBytes-w.paletteBytes,
		// The directory alone has reached the ceiling. One column is charged
		// before a record is parsed, so any value below columnBytes refuses at
		// the first charge; zero would be read as "no ceiling resolved".
		1)
	return &storageBudget{
		limit: maxDecodedStorages, byteLimit: left, measured: w.measured,
		unknownBlocks: w.unknown, unknownBiomes: w.biomeUnknown,
	}
}

// CreateIndexed creates a new indexed world file at path. The file is valid
// (empty, checkpointed) when CreateIndexed returns.
func CreateIndexed(path string, reg world.BlockRegistry, opts Options) (*IndexedWorld, error) {
	// Validate before touching the filesystem: a rejected option must not
	// leave a file behind, least of all an empty one that the next call
	// cannot create over.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, fmt.Errorf("pile: create indexed world: %w", err)
	}
	return createIndexedOn(f, path, reg, opts)
}

// createIndexedOn is CreateIndexed with the file already open, so a test can
// supply one that fails or tears at a chosen write.
func createIndexedOn(f indexedFile, path string, reg world.BlockRegistry, opts Options) (*IndexedWorld, error) {
	w, err := newIndexedWorld(f, path, reg, opts, false)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	w.compressed = opts.Compression != CompressionNone

	hdr := &writer{}
	hdr.raw(headerMagic[:])
	hdr.u16(Version)
	hdr.u8(KindWorld)
	hdr.u8(ModeIndexed)
	flags := uint32(0)
	if !w.compressed {
		flags |= FlagUncompressed
	}
	// Unlike a solid write, this is a layout decision rather than a statement
	// about content: it is fixed here and every record obeys it, because
	// changing it later would mean rewriting every record's light bitset.
	// §2.3 scopes the "clear when nothing carries light" rule to mode 0 for
	// exactly this reason.
	if opts.StoreLight {
		flags |= FlagStoreLight
	}
	hdr.u32(flags)
	hdr.i32(writeBlockVersion)
	if _, err := f.Write(hdr.bytes()); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("pile: write header: %w", err)
	}
	w.hdrBytes = append([]byte(nil), hdr.bytes()...)
	w.headerFlags, w.headerBlockVersion = flags, writeBlockVersion
	w.end = headerSize
	w.recordsDirty = true // force the initial checkpoint
	if err := w.checkpointLocked(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return w, nil
}

// OpenIndexed opens an existing indexed world file, recovering to the last
// valid checkpoint if the file ends in a torn write.
//
// A MaxDecodedBytes option is **per handle**, not per call: it covers the
// directory this open loads and retains, plus whatever one record decode costs
// on top of it. See IndexedWorld.decodedByteCeiling for why per call would
// bound nothing.
func OpenIndexed(path string, reg world.BlockRegistry, readOnly bool, opts ...ReadOption) (*IndexedWorld, error) {
	mode := os.O_RDWR
	if readOnly {
		mode = os.O_RDONLY
	}
	f, err := os.OpenFile(path, mode, 0)
	if err != nil {
		return nil, err
	}
	return openIndexedOn(f, path, reg, readOnly, opts...)
}

// openIndexedOn is OpenIndexed with the file already open, so a test can
// supply one that fails or tears at a chosen write.
func openIndexedOn(f indexedFile, path string, reg world.BlockRegistry, readOnly bool, opts ...ReadOption) (*IndexedWorld, error) {
	w, err := newIndexedWorld(f, path, reg, Options{Compression: CompressionDefault}, readOnly)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	cfg := newReadConfig(opts)
	w.decodedByteCeiling, w.measured = cfg.decodedByteCeiling(), cfg.explicit()
	if err := w.load(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return w, nil
}

func newIndexedWorld(f indexedFile, path string, reg world.BlockRegistry, opts Options, readOnly bool) (*IndexedWorld, error) {
	reg.Finalize()
	return &IndexedWorld{
		f: f, path: path, reg: reg, opts: opts, readOnly: readOnly,
		dir:      map[[2]int32]dirEntry{},
		blockIdx: map[uint32]uint32{},
		stateIdx: map[string]uint32{},
		biomeIdx: map[string]uint32{},
		// A full budget from the start, so a directory loaded outside
		// adoptCheckpoint is not charged against a budget nobody set.
		recoveryLeft: maxRecoveryEntries,
		// Likewise §8's own decode ceiling, so a handle built by a path that
		// takes no ReadOptions (CreateIndexed, the durability suite's
		// openIndexedOn callers) is held to exactly what §8 permits rather than
		// to zero.
		decodedByteCeiling: decodedBytesCeiling,
	}, nil
}

// setDict installs a shared compression dictionary: all frames appended from
// now on are compressed against it, and frames referencing it decode through
// a dictionary-aware decoder.
func (w *IndexedWorld) setDict(dict []byte) error {
	c, err := sharedDictCodec(dict, w.opts.Compression)
	if err != nil {
		return err
	}
	w.dict, w.dictCodec = dict, c
	return nil
}

// installDict writes a freshly trained dictionary as a frame (compressed
// without itself) and activates it for all subsequent frames.
func (w *IndexedWorld) installDict(d []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	ref, _, err := w.appendFrame(d) // no dictionary yet: plain compression
	if err != nil {
		return err
	}
	w.dictRef = ref
	if err := w.setDict(d); err != nil {
		return err
	}
	w.recordsDirty = true
	return nil
}

// HasDict reports whether the file uses a shared compression dictionary.
func (w *IndexedWorld) HasDict() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.dict != nil
}

// HeaderDamaged reports that the file's physical header did not match the
// semantic fields the directory carries, so the world was opened from the
// directory's authoritative copy. Rewriting the file (Compact) repairs it.
func (w *IndexedWorld) HeaderDamaged() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.headerDamaged
}

// RecordID returns an opaque identity for the record currently stored at a
// position, changing whenever the record is replaced. Callers that decode a
// column outside the lock can re-check it before publishing the result.
func (w *IndexedWorld) RecordID(x, z int32) (uint64, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e, ok := w.dir[[2]int32{x, z}]
	if !ok {
		return 0, false
	}
	return uint64(e.off) ^ e.hash, true
}

// Positions returns all stored column positions.
func (w *IndexedWorld) Positions() [][2]int32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([][2]int32, 0, len(w.dir))
	for k := range w.dir {
		out = append(out, k)
	}
	return out
}

// ChunkCount returns the number of stored columns.
func (w *IndexedWorld) ChunkCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.dir)
}

// Meta returns the metadata blobs.
func (w *IndexedWorld) Meta() (settings, userData []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return cloneBytes(w.settings), cloneBytes(w.userData)
}

// Damage reports why opening the file passed over a newer, completely written
// checkpoint, or nil if it did not.
//
// It separates the two things Recovered covers. A torn write leaves an
// incomplete checkpoint at the end of the file, and stepping back past it loses
// only work that was never durable. Damage means a checkpoint that was durable
// names a frame that no longer matches its hash. The adopted state may then be
// far older than the file, or empty, while the columns it no longer names are
// mostly still intact in the file, counted as garbage. Compacting a world in
// this state destroys them.
func (w *IndexedWorld) Damage() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.damage
}

// Recovered reports whether opening the file had to fall back to an older
// checkpoint because the newest one did not validate. When true, everything
// stored after that checkpoint is gone: worth surfacing to an operator.
func (w *IndexedWorld) Recovered() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.recovered
}

// Generation returns the checkpoint generation.
func (w *IndexedWorld) Generation() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.generation
}

// GarbageRatio reports the fraction of file bytes that are dead (overwritten
// records, superseded directories and torn tails).
func (w *IndexedWorld) GarbageRatio() float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	total := w.end - headerSize
	if total <= 0 {
		return 0
	}
	live := w.liveBytes
	for _, s := range w.blockSegs {
		live += int64(s.length)
	}
	for _, s := range w.biomeSegs {
		live += int64(s.length)
	}
	live += int64(w.metaRef.length)
	live += int64(w.dictRef.length)
	live += int64(w.dirRef.length) + footerSize // current checkpoint overhead
	if live > total {
		return 0
	}
	return float64(total-live) / float64(total)
}

// Close checkpoints pending state and closes the file.
func (w *IndexedWorld) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if !w.readOnly {
		if err := w.checkpointLocked(); err != nil {
			_ = w.f.Close()
			return err
		}
	}
	return w.closeFileLocked()
}

func (w *IndexedWorld) closeFile() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	return w.closeFileLocked()
}

func (w *IndexedWorld) closeFileLocked() error {
	// Nothing to release: the dictionary codecs belong to the process, not to
	// this handle.
	return w.f.Close()
}

// ErrReadOnlyFile is returned when writing to a read-only indexed world.
var ErrReadOnlyFile = errors.New("pile: indexed world is read-only")
