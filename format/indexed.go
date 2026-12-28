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
// interface so tests can fail or tear a chosen write and check the durability
// claim of §5.6. *os.File is the only implementation outside tests.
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
	// Close can trigger compaction, so a corpus that grew with the world could
	// exhaust memory at shutdown, and the dictionary is capped at 16 KiB anyway.
	dictMaxSamples     = 256
	dictMaxSampleBytes = 8 << 20
	// dictSampleBytes caps one record's contribution, which keeps the corpus
	// spread across the world.
	dictSampleBytes = dictMaxSampleBytes / dictMaxSamples
)

// ErrNoColumn is returned by IndexedWorld.Column for positions that have no
// stored column.
var ErrNoColumn = errors.New("pile: no column at position")

// IndexedWorld is an append-only, random-access pile world file for large
// worlds, holding only the directory and palettes in memory (§5). A torn write
// loses at most the work since the last checkpoint. Unlike solid files, indexed
// files are not deterministic and do not deduplicate sections across chunks.
// Compact rewrites the live set into a fresh, garbage-free file.
//
// Its methods are safe for concurrent use.
type IndexedWorld struct {
	mu   sync.Mutex
	f    indexedFile
	path string
	// reopen replaces the file handle after Compact has renamed a fresh file
	// over this one. nil means os.OpenFile; only tests set it.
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
	// headerFlags and headerBlockVersion are the header's semantic fields,
	// which every checkpoint repeats in its directory (§5.5).
	headerFlags        uint32
	headerBlockVersion int32
	// prevFooterOff is the offset of the newest durable footer, chained into
	// the next footer for recovery sanity checks.
	prevFooterOff int64

	// Shared-dictionary state (built at Compact; nil = no dictionary). The
	// codecs are process-wide, so this handle must not close them.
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
	// failed one can delete exactly those. Reset at the start of every Store.
	newBlockKeys []uint32
	newStateKeys []string
	newBiomeKeys []string

	recordsDirty bool
	// recovered records that the newest checkpoint did not validate and an
	// older one was adopted, so content stored since then is gone.
	recovered bool
	// footerPending marks a footer that was written but whose durability
	// sync has not succeeded yet, so a retried checkpoint re-syncs instead of
	// reporting success. pendingFooterOff is that footer's offset.
	footerPending    bool
	pendingFooterOff int64
	// checkpointPending marks a checkpoint that began writing and did not
	// reach a durable footer. The dirty flags cannot carry that: each is
	// cleared as its frame is appended, before the footer is durable.
	checkpointPending bool

	// recoveryCharged records that one directory has already been parsed, so
	// the budget applies from the second candidate on. See maxRecoveryEntries.
	recoveryCharged bool
	// recoveryLeft is how many more directory entries this open may parse,
	// summed over every checkpoint candidate it tries.
	recoveryLeft int
	// recoveryBudget overrides maxRecoveryEntries when non-zero. Only tests set
	// it.
	recoveryBudget int

	// decodedByteCeiling is the caller's MaxDecodedBytes ceiling, resolved at
	// open and clamped to §8's. It is per handle: records decode one at a time,
	// so a per-call ceiling would never charge the retained directory. It covers
	// the directory, plus what one record decode costs on top of it.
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
// whatever the caller's ceiling leaves after the live directory and palettes.
// The caller must hold w.mu, because a concurrent Store grows the directory.
func (w *IndexedWorld) recordBudget() *storageBudget {
	left := max(w.decodedByteCeiling-int64(len(w.dir))*columnBytes-w.paletteBytes,
		// Zero would be read as "no ceiling resolved". Any value below
		// columnBytes refuses at the first charge.
		1)
	return &storageBudget{
		limit: maxDecodedStorages, byteLimit: left, measured: w.measured,
		unknownBlocks: w.unknown, unknownBiomes: w.biomeUnknown,
	}
}

// CreateIndexed creates a new indexed world file at path. The file is valid
// (empty, checkpointed) when CreateIndexed returns.
func CreateIndexed(path string, reg world.BlockRegistry, opts Options) (*IndexedWorld, error) {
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
	// This is a layout decision fixed for the file's life, not a statement about
	// content, so §2.3 scopes the "clear when nothing carries light" rule to
	// mode 0.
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
// A MaxDecodedBytes option is per handle, not per call: it covers the directory
// and palettes the handle retains, plus what one record decode costs on top.
// Exceeding it at open returns ErrDecodeBudget.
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
		// A full budget, for a directory loaded outside adoptCheckpoint.
		recoveryLeft: maxRecoveryEntries,
		// §8's own ceiling, for paths that take no ReadOptions.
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
// checkpoint, or nil if it did not. A torn write loses only work that was never
// durable. Damage means a durable checkpoint names a frame that no longer matches
// its hash, so the adopted state may be far older than the file, or empty. The
// columns it no longer names are mostly still intact but counted as garbage:
// compacting a world in this state destroys them.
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
	// The dictionary codecs belong to the process, not to this handle.
	return w.f.Close()
}

// ErrReadOnlyFile is returned when writing to a read-only indexed world.
var ErrReadOnlyFile = errors.New("pile: indexed world is read-only")
