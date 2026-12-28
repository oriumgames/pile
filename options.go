// Package pile provides a compact single-file world provider for dragonfly
// built on the pile v2 format.
package pile

import (
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/google/uuid"
	"github.com/oriumgames/pile/format"
)

// Compression levels, re-exported from the format package.
const (
	CompressionNone    = format.CompressionNone
	CompressionFast    = format.CompressionFast
	CompressionDefault = format.CompressionDefault
	CompressionBest    = format.CompressionBest
)

// SkipMask selects data categories to drop when storing columns.
type SkipMask uint32

const (
	// SkipEntities drops all entities.
	SkipEntities SkipMask = 1 << iota
	// SkipBlockEntities drops all block entities.
	SkipBlockEntities
	// SkipScheduledTicks drops all scheduled block updates.
	SkipScheduledTicks
	// SkipBiomes stores no biome data; loading yields plains everywhere (§4.7).
	SkipBiomes
	// SkipChunkUserData drops per-chunk user data.
	SkipChunkUserData
)

// SpawnStore is an optional external store for player spawn positions. Pile
// keeps no player data in its files; without a SpawnStore the provider
// reports no spawn for every player.
type SpawnStore interface {
	LoadPlayerSpawn(id uuid.UUID) (pos cube.Pos, exists bool, err error)
	SavePlayerSpawn(id uuid.UUID, pos cube.Pos) error
}

// Option configures a Provider.
type Option func(*config)

type config struct {
	readOnly     bool
	appendMode   bool
	storeLight   bool
	fastSave     bool
	cacheColumns int
	compression  format.CompressionLevel
	registry     world.BlockRegistry
	spawns       SpawnStore

	maxDecoded int64
	// recoverDamaged accepts an older state of a damaged append-mode world.
	recoverDamaged bool

	skip      SkipMask
	loadSkip  SkipMask
	filterEnt func(chunk.Entity) bool
	filterBE  func(chunk.BlockEntity) bool
	filterCol func(world.ChunkPos, world.Dimension) bool
}

func defaultConfig() config {
	return config{compression: format.CompressionBest, registry: world.DefaultBlockRegistry}
}

// readOpts translates the provider's decode policy into format ReadOptions, or
// nil when no limit is set.
func (c config) readOpts() []format.ReadOption {
	if c.maxDecoded <= 0 {
		return nil
	}
	return []format.ReadOption{format.MaxDecodedBytes(c.maxDecoded)}
}

// ReadOnly opens the provider in read-only mode: the files are never written.
// Mutating methods return ErrReadOnly or do nothing; see ErrReadOnly.
func ReadOnly() Option { return func(c *config) { c.readOnly = true } }

// StoreLight stores baked light data in saved files. It is only useful to
// consumers that skip the light recalculation dragonfly does on chunk load.
func StoreLight() Option { return func(c *config) { c.storeLight = true } }

// FastSaves compresses saves with multiple threads. Solid files are then no
// longer byte-identical for identical content.
func FastSaves() Option { return func(c *config) { c.fastSave = true } }

// CacheColumns keeps up to n decoded columns per dimension in an LRU cache
// (append mode only) and reads ahead the four neighbours of a loaded column.
// 0 disables caching.
func CacheColumns(n int) Option { return func(c *config) { c.cacheColumns = n } }

// AppendMode opens the world as indexed files: stores append immediately, saves
// are cheap checkpoints, and columns are decoded on demand instead of all being
// held in memory. Use it for large or frequently saved worlds.
//
// Garbage accumulates until Close compacts a file past a threshold. Solid files
// cannot be opened in append mode, or indexed ones without it; convert them with
// `pile mode`.
func AppendMode() Option { return func(c *config) { c.appendMode = true } }

// RecoverDamaged opens an append-mode world whose newest checkpoint is damaged
// by falling back to the newest one that still verifies. Without it such an open
// fails with ErrDamaged, because the older state can be missing any number of
// columns and a server would generate new terrain in their place.
//
// Unless the provider is read-only, the damaged file is first copied beside
// itself with a .damaged suffix; the missing columns are mostly still in it.
func RecoverDamaged() Option { return func(c *config) { c.recoverDamaged = true } }

// Compression sets the zstd level used for saves. Default: CompressionBest.
func Compression(level format.CompressionLevel) Option {
	return func(c *config) { c.compression = level }
}

// Registry sets the block registry used for encoding and decoding. It is
// finalized on open. Default: world.DefaultBlockRegistry.
func Registry(reg world.BlockRegistry) Option {
	return func(c *config) {
		if reg != nil {
			c.registry = reg
		}
	}
}

// MaxDecodedBytes bounds the live decoded state a world file may produce, in
// bytes. Set it when opening worlds you did not write: a legal file of about a
// kilobyte can decode into more than a gigabyte. 0 (the default) is the format's
// own ceiling (§8), and higher values are clamped to it.
//
// A file over the limit fails with ErrDecodeBudget, not ErrCorrupt. In append
// mode the limit covers the resident directory plus one decoded column.
//
// Costs are estimates of live memory, NBT included, so leave headroom. In append
// mode one compressed frame at a time is inflated under the format's own limits
// instead. CPU time is not bounded.
func MaxDecodedBytes(n int64) Option { return func(c *config) { c.maxDecoded = n } }

// WithSpawnStore plugs an external player spawn store into the provider.
func WithSpawnStore(s SpawnStore) Option { return func(c *config) { c.spawns = s } }

// Skip drops whole data categories when columns are stored, so they never reach
// the file.
func Skip(m SkipMask) Option { return func(c *config) { c.skip |= m } }

// LoadSkip drops data categories when columns are loaded, even if present in
// the file. Useful for template worlds whose entities are spawned by code.
//
// It does not limit memory: the file is decoded in full first, and in solid mode
// the provider keeps holding the dropped data. Use MaxDecodedBytes for that.
func LoadSkip(m SkipMask) Option { return func(c *config) { c.loadSkip |= m } }

// FilterEntity keeps only entities for which f returns true when storing.
func FilterEntity(f func(chunk.Entity) bool) Option {
	return func(c *config) { c.filterEnt = f }
}

// FilterBlockEntity keeps only block entities for which f returns true when
// storing.
func FilterBlockEntity(f func(chunk.BlockEntity) bool) Option {
	return func(c *config) { c.filterBE = f }
}

// FilterColumn silently does not store columns for which f returns false.
func FilterColumn(f func(world.ChunkPos, world.Dimension) bool) Option {
	return func(c *config) { c.filterCol = f }
}
