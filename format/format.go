// Package format implements the Pile v2 world file format: a compact,
// deterministic, single-file world container designed around dragonfly's
// chunk types.
package format

import (
	"errors"
	"fmt"

	"github.com/cespare/xxhash/v2"
)

// File magics. Stored as raw byte sequences, not integers, so the bytes "PILE"
// and "ELIP" appear literally at the start and end of every file.
var (
	headerMagic = [4]byte{'P', 'I', 'L', 'E'}
	footerMagic = [4]byte{'E', 'L', 'I', 'P'}
)

const (
	// Version is the pile format version written by this package.
	Version = 2

	// FrozenVersion is the format version whose bytes are frozen. While Version
	// equals it, the golden and conformance suites refuse to regenerate their
	// fixtures, even with -format-change. To move the bytes:
	//
	//  1. set Version to the next number, leaving FrozenVersion as it is;
	//  2. make the change and re-run the fixture suites with -update, adding
	//     -format-change if fixtures at that version already exist;
	//  3. set FrozenVersion to the new version.
	//
	// Readers refuse every version but their own (format.md §2.1).
	FrozenVersion = 2

	headerSize = 16
	footerSize = 44
)

// File kinds.
const (
	KindWorld     = 0
	KindStructure = 1
)

// Body modes.
const (
	ModeSolid   = 0
	ModeIndexed = 1
)

// Header feature flags.
const (
	// FlagStoreLight indicates chunk records include baked light nibbles.
	// Light is never required for correctness; dragonfly recalculates light on
	// load.
	FlagStoreLight uint32 = 1 << 0
	// FlagStats indicates the meta block includes a stats compound.
	FlagStats uint32 = 1 << 1
	// FlagDefaultBiome indicates bits 16-31 of the flags field hold a global
	// biome palette reference used as the world default. Sections whose biomes
	// are uniformly the default are not stored.
	FlagDefaultBiome uint32 = 1 << 3
	// FlagUncompressed indicates the body is stored without zstd compression.
	FlagUncompressed uint32 = 1 << 4

	// Bits 2 and 5-7 are reserved and MUST be zero (§2.3). A file's dimension is
	// its file name; the header does not record it.

	// knownFlags is the set of flags this version understands. Unknown flag
	// bits cause decoding to fail: they may change the meaning of the payload.
	knownFlags = FlagStoreLight | FlagStats | FlagDefaultBiome |
		FlagUncompressed | 0xFFFF0000 // high 16 bits: default biome reference

	defaultBiomeShift = 16
)

// CompressionLevel selects the zstd effort used when writing a file.
type CompressionLevel int

const (
	// CompressionNone stores the body uncompressed.
	CompressionNone CompressionLevel = iota
	// CompressionFast uses zstd's fastest level.
	CompressionFast
	// CompressionDefault uses zstd's default level.
	CompressionDefault
	// CompressionBest uses zstd's best-ratio level. Solid saves are rare and
	// small; this is the recommended default for authored maps.
	CompressionBest
)

// Options configures WriteWorld.
type Options struct {
	// Compression selects the zstd level. The zero value is CompressionNone;
	// callers typically want CompressionBest.
	Compression CompressionLevel
	// SkipBiomes omits all biome data. Decoders yield minecraft:plains everywhere
	// (§4.7).
	SkipBiomes bool
	// StoreLight stores baked light nibbles per present section. It is never
	// needed for correctness: dragonfly recalculates light on chunk load.
	StoreLight bool
	// Stats embeds a stats NBT compound in the meta block, readable via
	// ReadMeta without decoding chunk data.
	Stats bool
	// FastCompression compresses with multiple threads. Faster saves, but the
	// output is no longer byte-deterministic across runs.
	FastCompression bool
	// Workers bounds the number of goroutines used for parallel column
	// encode/decode. 0 uses GOMAXPROCS; 1 forces serial operation.
	Workers int
}

// Sentinel errors. Decoding errors wrap ErrCorrupt unless stated otherwise.
var (
	ErrCorrupt            = errors.New("pile: corrupt file")
	ErrUnsupportedVersion = errors.New("pile: unsupported format version")
	ErrUnsupportedMode    = errors.New("pile: unsupported body mode")
	ErrUnknownFlags       = errors.New("pile: unknown required feature flags")
	ErrChecksum           = errors.New("pile: body checksum mismatch")

	// ErrDecodeBudget reports that a decode was stopped because it would have
	// passed the ceiling set with MaxDecodedBytes, or the default one.
	//
	// It does not wrap ErrCorrupt: the file may be perfectly conforming and
	// decode under a wider ceiling. Callers that quarantine or delete files on
	// ErrCorrupt must not do so on this.
	ErrDecodeBudget = errors.New("pile: decode exceeds the caller's budget")
)

// ReadOption configures a decode. Options are caller policy, not part of the
// format.
type ReadOption func(*readConfig)

type readConfig struct {
	// maxDecodedBytes is the caller's ceiling in decoded bytes. Zero means
	// defaultDecodedBytes.
	maxDecodedBytes int64
}

// MaxDecodedBytes bounds the live decoded state one decode may produce, in bytes.
// A small file can legally decode into gigabytes, so the ceiling is the caller's
// to choose. A decode it stops fails with ErrDecodeBudget, not ErrCorrupt.
//
//   - n <= 0 selects the default of 5 GiB, which is below what §8 permits.
//   - Any other value is used as given, clamped to what §8 permits.
//
// It charges everything a decode builds, and the decompressed body of a solid
// file or structure. It does not charge the frames of an indexed file, which are
// inflated one at a time under §8's frame ceilings, or ReadMeta, which decodes no
// columns. The costs are estimates of live memory, so leave headroom.
func MaxDecodedBytes(n int64) ReadOption {
	return func(c *readConfig) { c.maxDecodedBytes = n }
}

func newReadConfig(opts []ReadOption) readConfig {
	var c readConfig
	for _, o := range opts {
		if o != nil {
			o(&c)
		}
	}
	return c
}

// explicit reports whether the caller set a limit of its own.
func (c readConfig) explicit() bool { return c.maxDecodedBytes > 0 }

// decodedByteCeiling resolves the caller's ceiling: defaultDecodedBytes when none
// was set, otherwise the given value clamped to decodedBytesCeiling.
func (c readConfig) decodedByteCeiling() int64 {
	switch {
	case c.maxDecodedBytes <= 0:
		return defaultDecodedBytes
	case c.maxDecodedBytes > decodedBytesCeiling:
		return decodedBytesCeiling
	}
	return c.maxDecodedBytes
}

// checkpointHash authenticates a file's semantic header and footer control words
// alongside its stored payload (§2.4).
//
//	preimage = header (16 bytes) || stored payload || footer bytes 8..end
func checkpointHash(header, payload, footerTail []byte) uint64 {
	h := xxhash.New()
	_, _ = h.Write(header)
	_, _ = h.Write(payload)
	_, _ = h.Write(footerTail)
	return h.Sum64()
}

// CheckpointHash computes §2.4's file authentication hash from the 16-byte
// header, the stored (still compressed) payload, and the footer from byte 8
// onward, which is everything but the hash field itself. Anything that rewrites a
// file in place has to recompute it.
func CheckpointHash(header, payload, footerTail []byte) uint64 {
	return checkpointHash(header, payload, footerTail)
}

// corruptf returns an error wrapping ErrCorrupt with a formatted description.
func corruptf(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrCorrupt}, args...)...)
}

// Decoder limits. These are validity rules (§8), so only a format revision can
// raise them, and they are set at what the models can represent. Allocation safety
// comes from bounding every count by the input bytes that remain, not from these.
const (
	// maxStringLen bounds the container's string primitive (§1).
	maxStringLen = 1<<16 - 1
	maxBlobLen   = 16 << 20
	// maxChunks bounds the columns one file decodes into: chunk records in a
	// solid body, entries in an indexed directory (§8). It is 8192x8192 chunks.
	// What an unconfigured reader spends is defaultDecodedBytes, not this.
	maxChunks  = 1 << 26
	maxPalette = 1 << 20
	maxBlobs   = 1 << 24
	// maxPerChunk bounds entities, block entities and scheduled ticks per
	// chunk independently.
	maxPerChunk = 1 << 20
	// maxSectionCnt covers the full int16 block-Y domain dragonfly can
	// address (-32768..32767), which is 4096 sections.
	maxSectionCnt = 4096
	// minSectionIdx and maxSectionIdx bound a chunk's vertical placement: block Y
	// is an int16 in the chunk API. The count limit alone would not catch a
	// one-section chunk based at 2^40.
	minSectionIdx = -2048
	maxSectionIdx = 2047
	// maxDictLen bounds a stored dictionary. A decoder retains it whole, outside
	// the window ceiling of §2.5, so the 64 MiB frame ceiling would let a file
	// pin that much per open handle. Compaction trains at most 16 KiB.
	maxDictLen = 1 << 20
	// maxDecodedStorages bounds how many paletted storages one file may decode
	// into. A layer costs one blob reference on the wire and about a hundred
	// bytes of live objects, so byte ceilings do not bound the result (§8).
	maxDecodedStorages = 1 << 22
	// maxNBTElements bounds how many containers one NBT blob may decode into. An
	// empty compound costs one byte and allocates a map, so bounding lengths by
	// the remaining bytes is not enough (§8).
	maxNBTElements = 1 << 20
	// maxPrealloc caps any capacity hint taken from input. A decoded element can
	// be much larger than the bytes that produce it, so bounding the count does
	// not bound the allocation.
	maxPrealloc = 4096
	// maxLayers is one below Bedrock's byte-encoded storage count. Dragonfly
	// grows its storage slice with `for uint8(len(storages)) <= layer`, which
	// wraps at 256 layers and appends without end, so accepting a 256th layer
	// would let a hostile world hang the server.
	maxLayers = 255
	// MaxLayers is maxLayers for callers outside this package: code that walks
	// layers has to walk all of them or it silently drops some.
	MaxLayers = maxLayers
	// maxDirEntries bounds an indexed directory: maxChunks under the name the
	// directory code reads it by.
	maxDirEntries = maxChunks
	// maxStructureSize bounds one dimension of a structure in blocks, for reader
	// and writer alike.
	maxStructureSize = 1 << 20
	// maxStructureCells bounds a structure's 16-cube cell grid. A structure is a
	// single in-memory object, so this is also an allocation bound.
	maxStructureCells = 1 << 20
	// maxFrameLen is the largest stored frame an indexed file can reference.
	// Lengths are held in a uint32, so 2^32-1 is the representable maximum.
	maxFrameLen = 1<<32 - 1
	// lightArrayLen is the byte length of one 16-cube light nibble array.
	lightArrayLen = 2048
)

// The cost model behind MaxDecodedBytes. These are neither validity rules nor wire
// constants: they convert the counts §8 bounds into estimated live bytes, rounded.
const (
	// columnBytes is what one decoded column costs in live objects: a recRaw, a
	// chunk.Chunk and a Column.
	columnBytes = 1024
	// storageBytes is what one decoded section storage costs.
	storageBytes = 128
	// entryBytes is what one block entity, entity or scheduled tick costs. It is
	// at the low end, because an over-charge would refuse ordinary worlds. §8
	// bounds these per chunk only, so leaving them uncharged would let a tiny
	// file retain hundreds of megabytes.
	entryBytes = 256
	// maxEntriesCharged is the per-chunk collection total the ceiling is
	// computed against. An entry costs at least a byte on the wire, so the body
	// limit bounds the count; maxPerChunk times maxChunks is unreachable.
	maxEntriesCharged = maxDecodedBody

	// decodedBytesCeiling is the most a decode can cost under this model while
	// obeying §8, and what a caller's ceiling is clamped to. The trailing
	// columnBytes is load-bearing: an indexed handle charges its directory first
	// (see IndexedWorld.recordBudget), and a directory at the entry ceiling must
	// still leave room for the largest record §8 permits.
	decodedBytesCeiling = int64(maxChunks)*columnBytes + int64(maxDecodedStorages)*storageBytes +
		int64(maxEntriesCharged)*entryBytes + columnBytes

	// defaultDecodedBytes is the budget a caller gets by passing no option. It is
	// far below decodedBytesCeiling, so the default can refuse a conforming file
	// with ErrDecodeBudget: §8 recommends that, since what the format can
	// represent and what a reader spends on a stranger's file are different
	// questions. It is a judgement of what an ordinary world costs, and fits a
	// world of four million columns.
	defaultDecodedBytes = int64(5) << 30
)
