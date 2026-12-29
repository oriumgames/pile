// Package pile stores dragonfly worlds, and structures cut out of them, in small
// single files.
//
// Open gives a Provider, which dragonfly uses as the storage of a world.
// OpenTemplate serves any number of temporary copies of one map.
package pile

import (
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/google/uuid"
	"github.com/oriumgames/pile/format"
	"time"
)

// CompressionLevel selects how hard Compression compresses.
type CompressionLevel = format.Compression

// Compression levels. All of them load equally fast.
const (
	// CompressionBest makes the smallest files. It is the default.
	CompressionBest = format.CompressionBest
	// CompressionDefault saves several times faster.
	CompressionDefault = format.CompressionDefault
	// CompressionFast saves fastest.
	CompressionFast = format.CompressionFast
	// CompressionNone does not compress.
	CompressionNone = format.CompressionNone
)

// SkipMask selects kinds of data to leave out.
type SkipMask uint32

const (
	// SkipEntities leaves out all entities.
	SkipEntities SkipMask = 1 << iota
	// SkipBlockEntities leaves out all block entities, such as what is in chests.
	SkipBlockEntities
	// SkipScheduledTicks leaves out all scheduled block updates.
	SkipScheduledTicks
	// SkipBiomes leaves out biomes. The world then loads as plains everywhere.
	SkipBiomes
	// SkipChunkUserData leaves out the user data of chunks.
	SkipChunkUserData
)

// SpawnStore keeps the spawn positions of players. Pile files hold no player
// data, so without a SpawnStore no player has a spawn position of their own.
type SpawnStore interface {
	LoadPlayerSpawn(id uuid.UUID) (pos cube.Pos, exists bool, err error)
	SavePlayerSpawn(id uuid.UUID, pos cube.Pos) error
}

// Option configures a Provider.
type Option func(*config)

type config struct {
	readOnly    bool
	compression CompressionLevel
	blocks      world.BlockRegistry
	spawns      SpawnStore
	memoryLimit int64
	manualSave  bool
	limits      format.Limits
	saveError   func(error)

	snapshotEvery time.Duration
	snapshotKeep  int
	now           func() time.Time

	skip      SkipMask
	loadSkip  SkipMask
	filterEnt func(chunk.Entity) bool
	filterBE  func(chunk.BlockEntity) bool
	filterCol func(world.ChunkPos, world.Dimension) bool
}

const defaultMemoryLimit = 64 << 20

func newConfig(opts []Option) config {
	c := config{blocks: world.DefaultBlockRegistry, memoryLimit: defaultMemoryLimit, now: time.Now}
	for _, o := range opts {
		o(&c)
	}
	return c
}

// ReadOnly opens the world without ever writing its file. Methods that change
// the world return ErrReadOnly or do nothing; see ErrReadOnly.
func ReadOnly() Option { return func(c *config) { c.readOnly = true } }

// Compression sets how hard saves are compressed. The default is
// CompressionBest.
func Compression(level CompressionLevel) Option { return func(c *config) { c.compression = level } }

// Registry sets the block registry to use. It is finalized when the world is
// opened. The default is world.DefaultBlockRegistry.
func Registry(reg world.BlockRegistry) Option {
	return func(c *config) {
		if reg != nil {
			c.blocks = reg
		}
	}
}

// MemoryLimit sets how many bytes of chunks the provider keeps in memory to load
// them faster. The default is 64 MiB. After half a minute without use it keeps none,
// so worlds that are open but idle take little. Chunks that dragonfly has loaded are not
// counted: it keeps copies of its own.
//
// Chunks waiting to be saved have to stay in memory. If they grow past the
// limit, the provider starts a save in the background, as SaveAsync does. Past
// twice the limit, StoreColumn waits for a save.
func MemoryLimit(bytes int64) Option { return func(c *config) { c.memoryLimit = max(0, bytes) } }

// OnSaveError calls f when a save fails that no caller waits for, such as those of
// AutoSave. Without it, the error only comes back from the next Save or Close, and
// nobody may know for hours that nothing is saved. The changes stay in memory, and
// the next save tries again. f must not use the provider, which may be locked.
func OnSaveError(f func(error)) Option { return func(c *config) { c.saveError = f } }

// KeepSnapshots makes a snapshot whenever the world is saved and the last one is
// older than a time, and keeps that many of them. It protects from what a save
// cannot: mistakes, bugs, and damage to the file. Its snapshots are named by their
// time, such as auto-20060102-150405, and Rollback brings one back.
//
// Every snapshot is checked. If the world has damage, it gets no new ones, so the
// older ones stay. That is reported to OnSaveError, as all that goes wrong with
// them; the world is saved anyway.
func KeepSnapshots(every time.Duration, keep int) Option {
	return func(c *config) { c.snapshotEvery, c.snapshotKeep = every, max(0, keep) }
}

// ManualSave makes the provider write its file only when a method that saves is
// called, such as Save or Close. Without it, it also saves on its own when many
// changed chunks wait; see MemoryLimit. With it, they take as much memory as
// they need.
func ManualSave() Option { return func(c *config) { c.manualSave = true } }

// MaxDecodedBytes refuses data that would take more than n bytes of memory once
// it is read. Set it to open files from people you do not trust: a file of a few
// kilobytes can be made to fill gigabytes. The limit applies to each group of
// chunks and to the world data; loading more than that fails with
// ErrDecodeBudget. It is an estimate, so leave headroom. 0 means no limit but
// those of the format.
func MaxDecodedBytes(n int64) Option { return func(c *config) { c.limits.MaxBytes = max(0, n) } }

// WithSpawnStore sets where spawn positions of players are kept.
func WithSpawnStore(s SpawnStore) Option { return func(c *config) { c.spawns = s } }

// Skip leaves out kinds of data when chunks are stored, so they are never saved.
func Skip(m SkipMask) Option { return func(c *config) { c.skip |= m } }

// LoadSkip leaves out kinds of data when chunks are loaded, even though the file
// has them. It is useful for maps whose entities are spawned by code. They stay
// in the file when the chunk is stored again.
func LoadSkip(m SkipMask) Option { return func(c *config) { c.loadSkip |= m } }

// FilterEntity stores only entities for which f returns true.
func FilterEntity(f func(chunk.Entity) bool) Option { return func(c *config) { c.filterEnt = f } }

// FilterBlockEntity stores only block entities for which f returns true.
func FilterBlockEntity(f func(chunk.BlockEntity) bool) Option {
	return func(c *config) { c.filterBE = f }
}

// FilterColumn stores only chunks for which f returns true. Others keep the
// content they were last saved with.
func FilterColumn(f func(world.ChunkPos, world.Dimension) bool) Option {
	return func(c *config) { c.filterCol = f }
}
