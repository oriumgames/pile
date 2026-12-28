package pile

import (
	"errors"
	"fmt"
	"iter"
	"os"
	"sync"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/df-mc/goleveldb/leveldb"
	"github.com/google/uuid"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/staging"
)

// ErrReadOnly is returned by Save, SetChunkUserData, Snapshot, DeleteSnapshot
// and Rollback on a provider opened with ReadOnly, and by ImportMCDB when given
// that option. StoreColumn, SaveSettings and SetUserData silently do nothing
// instead; use IsReadOnly to check first.
var ErrReadOnly = errors.New("pile: provider is read-only")

// The errors a caller branches on, some re-exported from the format and leveldb
// packages. Those are the same values, so errors.Is works against either name.
var (
	// ErrNotFound reports that no column is stored at a position. It is
	// dragonfly's leveldb.ErrNotFound, which world.Provider requires of
	// LoadColumn whatever the storage.
	ErrNotFound = leveldb.ErrNotFound
	// ErrCorrupt reports that a file is not a valid pile file. Every decode
	// failure wraps it except ErrDecodeBudget.
	ErrCorrupt = format.ErrCorrupt
	// ErrDecodeBudget reports that a decode exceeded the MaxDecodedBytes
	// ceiling. It does not wrap ErrCorrupt: the file is larger than allowed,
	// not broken, and must not be quarantined as corrupt.
	ErrDecodeBudget = format.ErrDecodeBudget
	// ErrDamaged reports an append-mode world whose newest checkpoint was
	// written completely and no longer verifies. RecoverDamaged accepts an
	// older state, possibly an empty one. A torn write from a crash is not
	// damage and recovers by itself.
	ErrDamaged = errors.New("pile: world file is damaged")
	// ErrClosed is returned when a closed provider can no longer write a store
	// or, in append mode, serve a load. It does not match ErrNotFound, which
	// dragonfly answers by generating the chunk anew.
	ErrClosed = errors.New("pile: provider is closed")
)

// Provider implements world.Provider backed by pile files, one per dimension.
// By default the whole world is held in memory and saves atomically rewrite
// each changed file in full; AppendMode reads and appends columns on demand.
// It is safe for concurrent use.
type Provider struct {
	conf config
	dir  string
	// base is the read-only template an instance was created from, or nil.
	// Columns not stored locally are served from it.
	base *Provider

	mu sync.Mutex
	// saveMu serializes save work (encoding and file I/O), which runs outside
	// p.mu so a save never stalls loads and stores. It is taken before p.mu.
	saveMu   sync.Mutex
	settings *world.Settings
	// settingsExtra holds settings keys this build does not know, so an older
	// server cannot erase a newer one's fields.
	settingsExtra map[string]any
	userData      []byte
	dims          map[int]*dimState

	metaDirty bool
	closed    bool
	// closing marks a Close in progress: background saves stop, but the
	// provider stays usable if the close fails.
	closing bool
	// refusing is set for the last save of a Close that stores kept outrunning.
	refusing bool
	// settingsGen counts SaveSettings calls; see lockWithSettings.
	settingsGen uint64
	savePending bool
	saveRunning bool
	// lastSaveErr holds a failed background save's error until the next Save or
	// Snapshot returns it. A successful Close clears it.
	lastSaveErr error
	// iterErr holds the first error of a Columns iteration; see IterError.
	iterErr error
}

// dimState holds one dimension's columns: an in-memory map in solid mode, an
// IndexedWorld handle in append mode.
type dimState struct {
	dim   world.Dimension
	cols  map[[2]int32]format.Column
	dirty bool
	// onDisk is true when a file for this dimension exists.
	onDisk bool

	// iw is the open indexed file (append mode), nil until one exists.
	iw *format.IndexedWorld
	// meta holds the user data and sidecars overwrites carry across.
	meta *metaCache
	// cache is the optional decoded-column LRU (append mode).
	cache *columnCache
}

// sidecar bundles a column's preserved unknown-state data (§9).
type sidecar struct {
	unknown    []format.UnknownBlock
	ticks      []format.UnknownTick
	states     []format.BlockState
	bioUnknown []format.UnknownBlock
	bioNames   []string
}

var _ world.Provider = (*Provider)(nil)

// Open creates a provider for the world directory dir, loading any existing
// pile files in it. The directory is created on first save when absent.
func Open(dir string, opts ...Option) (*Provider, error) {
	conf := defaultConfig()
	for _, o := range opts {
		o(&conf)
	}
	conf.registry.Finalize()

	p := &Provider{
		conf:     conf,
		dir:      dir,
		settings: defaultSettings(),
		dims:     make(map[int]*dimState),
	}
	if err := checkInterruptedRollback(dir); err != nil {
		return nil, err
	}
	if err := p.loadFromDisk(); err != nil {
		p.closeIndexed()
		return nil, err
	}
	return p, nil
}

// closeIndexed closes every open indexed file and returns the first error.
func (p *Provider) closeIndexed() error {
	var firstErr error
	for _, ds := range p.dims {
		if ds.iw == nil {
			continue
		}
		if err := ds.iw.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		ds.iw = nil
	}
	return firstErr
}

// checkDamage refuses a dimension file opened by falling back past a damaged
// checkpoint, unless RecoverDamaged was given. A writable provider first keeps a
// copy: the lost columns are still in the file until the next compaction.
func (c config) checkDamage(iw *format.IndexedWorld, path string) error {
	damage := iw.Damage()
	if damage == nil {
		return nil
	}
	if !c.recoverDamaged {
		return fmt.Errorf("%w: %s: the newest checkpoint cannot be used and an older one holds %d columns; "+
			"restore a backup, or accept the older state with RecoverDamaged: %w", ErrDamaged, path, iw.ChunkCount(), damage)
	}
	if c.readOnly {
		return nil
	}
	if _, err := staging.KeepDamaged(path); err != nil {
		return fmt.Errorf("pile: keep a copy of damaged %s: %w", path, err)
	}
	return nil
}

// loadFromDisk (re)initialises the provider's state from its directory.
func (p *Provider) loadFromDisk() error {
	p.dims = make(map[int]*dimState)
	p.settings = defaultSettings()
	p.settingsExtra = nil
	p.userData = nil

	dims, err := worldDimensions(p.dir)
	if err != nil {
		return err
	}
	var meta *format.Meta
	for _, dim := range dims {
		id, _ := world.DimensionID(dim)
		ds := &dimState{dim: dim, cols: make(map[[2]int32]format.Column), meta: newMetaCache(p.conf.cacheColumns), cache: newColumnCache(p.conf.cacheColumns)}
		p.dims[id] = ds

		path := p.dimPath(dim)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}

		if p.conf.appendMode {
			iw, err := format.OpenIndexed(path, p.conf.registry, p.conf.readOnly, p.conf.readOpts()...)
			if errors.Is(err, format.ErrUnsupportedMode) {
				return fmt.Errorf("pile: %s is a solid file; convert it with `pile mode %s indexed` before using AppendMode", path, p.dir)
			} else if err != nil {
				return fmt.Errorf("pile: open %s: %w", path, err)
			}
			ds.iw = iw
			ds.onDisk = true
			if err := p.conf.checkDamage(iw, path); err != nil {
				return err
			}
			if id == 0 || meta == nil {
				s, u := iw.Meta()
				meta = &format.Meta{Settings: s, UserData: u}
			}
			continue
		}

		file, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("pile: open %s: %w", path, err)
		}
		d, err := format.ReadWorld(file, p.conf.registry, p.conf.readOpts()...)
		if errors.Is(err, format.ErrUnsupportedMode) {
			return fmt.Errorf("pile: %s is an indexed file; open the world with pile.AppendMode()", path)
		} else if err != nil {
			return fmt.Errorf("pile: read %s: %w", path, err)
		}
		ds.onDisk = true
		for _, c := range d.Columns {
			ds.cols[[2]int32{c.X, c.Z}] = c
		}
		// World metadata is duplicated in every dimension file; the overworld
		// wins, otherwise the first file found.
		if id == 0 || meta == nil {
			meta = &format.Meta{Settings: d.Settings, UserData: d.UserData}
		}
	}
	if meta != nil {
		s, extra, err := settingsFromNBT(meta.Settings)
		if err != nil {
			return fmt.Errorf("pile: decode settings: %w", err)
		}
		p.settingsExtra = extra
		p.settings, p.userData = s, meta.UserData
	}
	return nil
}

// dimPath returns the file path for a dimension.
func (p *Provider) dimPath(dim world.Dimension) string {
	return DimPath(p.dir, dim)
}

// Dir returns the world directory.
func (p *Provider) Dir() string { return p.dir }

// IsReadOnly reports whether the provider was opened read-only.
func (p *Provider) IsReadOnly() bool { return p.conf.readOnly }

// Settings returns the world settings. The pointer is the provider's own, not a
// copy: dragonfly mutates it as the world runs and passes it back to
// SaveSettings. Any other caller that changes it must also call SaveSettings, or
// the change is not marked for saving.
func (p *Provider) Settings() *world.Settings {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.settings
}

// SaveSettings stores the world settings, persisted on the next save.
func (p *Provider) SaveSettings(s *world.Settings) {
	if p.conf.readOnly {
		return
	}
	p.mu.Lock()
	p.settings = s
	p.settingsGen++
	p.metaDirty = true
	p.mu.Unlock()
}

// lockWithSettings returns the encoded world settings with p.mu held, even when
// it fails.
//
// p.mu is never held while taking the settings' own mutex: dragonfly's tick
// holds that mutex while loading a chunk, which takes p.mu, so the opposite
// order deadlocks. The settings are encoded without p.mu, and again if they
// were replaced meanwhile.
func (p *Provider) lockWithSettings() ([]byte, error) {
	p.mu.Lock()
	for {
		s, extra, gen := p.settings, p.settingsExtra, p.settingsGen
		p.mu.Unlock()
		b, err := settingsToNBT(s, extra)
		p.mu.Lock()
		if p.settings == s && p.settingsGen == gen {
			return b, err
		}
	}
}

// storable reports whether a change can still reach the disk. An in-memory
// provider writes nothing, so closing it does not matter. Callers hold p.mu.
func (p *Provider) storable() error {
	if (p.closed || p.refusing) && p.dir != "" {
		return ErrClosed
	}
	return nil
}

// readable reports whether columns can still be read. Solid columns stay in
// memory after Close; the append-mode file is closed. Callers hold p.mu.
func (p *Provider) readable() error {
	if p.closed && p.conf.appendMode {
		return ErrClosed
	}
	return nil
}

// pending reports whether anything is waiting to be saved. Callers hold p.mu.
func (p *Provider) pending() bool {
	if p.metaDirty {
		return true
	}
	for _, ds := range p.dims {
		if ds.dirty {
			return true
		}
	}
	return false
}

// LoadColumn returns a copy of the stored column at pos, falling back to the
// template for instances. If there is none, the error matches ErrNotFound. A
// closed append-mode provider returns ErrClosed.
func (p *Provider) LoadColumn(pos world.ChunkPos, dim world.Dimension) (*chunk.Column, error) {
	if err := checkDim(dim); err != nil {
		return nil, err
	}
	var col *chunk.Column
	if p.conf.appendMode {
		key := [2]int32{pos[0], pos[1]}
		p.mu.Lock()
		if err := p.readable(); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		ds := p.dim(dim)
		iw := ds.iw
		if e, ok := ds.cache.Get(key); ok {
			ds.meta.Put(key, chunkMeta{ud: e.ud, side: e.side})
			cloned := cloneColumn(e.col)
			p.mu.Unlock()
			col = cloned
		} else {
			p.mu.Unlock()
			if iw == nil {
				return nil, leveldb.ErrNotFound
			}
			// Capture the record's identity before decoding, so a StoreColumn
			// that lands meanwhile is not undone by caching this stale result.
			id, _ := iw.RecordID(pos[0], pos[1])
			fc, err := iw.Column(pos[0], pos[1])
			if errors.Is(err, format.ErrNoColumn) {
				return nil, leveldb.ErrNotFound
			} else if err != nil {
				return nil, err
			}
			side := sidecarOf(fc)
			p.mu.Lock()
			now, still := iw.RecordID(pos[0], pos[1])
			fresh := still && now == id
			if fresh {
				ds.meta.Put(key, chunkMeta{ud: fc.UserData, side: side})
			}
			if ds.cache != nil {
				if fresh {
					// The cache owns fc.Col; hand the caller a copy.
					ds.cache.Put(key, cacheEntry{col: fc.Col, ud: fc.UserData, side: side})
				}
				col = cloneColumn(fc.Col)
			} else {
				col = fc.Col
			}
			p.mu.Unlock()
			if ds.cache != nil && fresh {
				p.readahead(dim, pos)
			}
		}
	} else {
		p.mu.Lock()
		ds := p.dim(dim)
		c, ok := ds.cols[[2]int32{pos[0], pos[1]}]
		if ok {
			// Clone under the lock: a concurrent store can replace the column.
			col = cloneColumn(c.Col)
		}
		p.mu.Unlock()
		switch {
		case ok:
		case p.base != nil:
			bc, err := p.base.LoadColumn(pos, dim)
			if err != nil {
				return nil, err
			}
			col = bc
		default:
			return nil, leveldb.ErrNotFound
		}
	}
	if p.conf.loadSkip&SkipEntities != 0 {
		col.Entities = nil
	}
	if p.conf.loadSkip&SkipBlockEntities != 0 {
		col.BlockEntities = nil
	}
	if p.conf.loadSkip&SkipScheduledTicks != 0 {
		col.ScheduledBlocks = nil
	}
	adaptColumnRange(col, p.conf.registry, dim.Range())
	return col, nil
}

// adaptColumnRange re-bases a column onto the dimension's vertical range when
// the stored range differs, clipping content outside it. Dragonfly's sub chunk
// indexing trusts the dimension range and panics otherwise.
func adaptColumnRange(col *chunk.Column, reg world.BlockRegistry, rng cube.Range) {
	if col.Chunk.Range() == rng {
		return
	}
	col.Chunk = format.AdaptRange(col.Chunk, reg, rng)
	keepBE := col.BlockEntities[:0]
	for _, be := range col.BlockEntities {
		if be.Pos.Y() >= rng[0] && be.Pos.Y() <= rng[1] {
			keepBE = append(keepBE, be)
		}
	}
	col.BlockEntities = keepBE
	keepST := col.ScheduledBlocks[:0]
	for _, st := range col.ScheduledBlocks {
		if st.Pos.Y() >= rng[0] && st.Pos.Y() <= rng[1] {
			keepST = append(keepST, st)
		}
	}
	col.ScheduledBlocks = keepST
}

// StoreColumn stores a copy of col at pos, applying the configured skip mask
// and filters. Read-only providers ignore the call. After Close it returns
// ErrClosed, except on an in-memory provider.
func (p *Provider) StoreColumn(pos world.ChunkPos, dim world.Dimension, col *chunk.Column) error {
	return p.storeColumn(pos, dim, col, nil)
}

// storeColumn is StoreColumn with an optional explicit sidecar, for callers that
// bring their own preserved states. A nil sidecar inherits the previous column's.
func (p *Provider) storeColumn(pos world.ChunkPos, dim world.Dimension, col *chunk.Column, side *sidecar) error {
	if err := checkDim(dim); err != nil {
		return err
	}
	if p.conf.readOnly {
		return nil
	}
	if p.conf.filterCol != nil && !p.conf.filterCol(pos, dim) {
		return nil
	}
	c := cloneColumn(col)
	safeCompact(c.Chunk, p.conf.registry.AirRuntimeID())
	if p.conf.skip&SkipEntities != 0 {
		c.Entities = nil
	} else if p.conf.filterEnt != nil {
		c.Entities = filterSlice(c.Entities, p.conf.filterEnt)
	}
	if p.conf.skip&SkipBlockEntities != 0 {
		c.BlockEntities = nil
	} else if p.conf.filterBE != nil {
		c.BlockEntities = filterSlice(c.BlockEntities, p.conf.filterBE)
	}
	if p.conf.skip&SkipScheduledTicks != 0 {
		c.ScheduledBlocks = nil
	}

	if p.conf.appendMode {
		return p.storeAppend(pos, dim, c, side)
	}
	p.mu.Lock()
	ds := p.dim(dim)
	key := [2]int32{pos[0], pos[1]}
	prev, had := ds.cols[key]
	userData := prev.UserData
	unknown, unkTicks, unkStates := prev.Unknown, prev.UnknownTicks, prev.UnknownStates
	bioUnknown, bioNames := prev.UnknownBiomes, prev.UnknownBiomeNames
	p.mu.Unlock()
	if side != nil {
		unknown, unkTicks, unkStates = side.unknown, side.ticks, side.states
		bioUnknown, bioNames = side.bioUnknown, side.bioNames
	} else if !had && p.base != nil {
		// First store over a template chunk: inherit its metadata and preserved
		// states.
		userData = p.base.ChunkUserData(pos, dim)
		bs := p.base.columnSidecar(pos, dim)
		unknown, unkTicks, unkStates = bs.unknown, bs.ticks, bs.states
		bioUnknown, bioNames = bs.bioUnknown, bs.bioNames
		// Checked after reading: a closed template answers with nothing, and
		// storing that would drop what the chunk really carries.
		p.base.mu.Lock()
		err := p.base.readable()
		p.base.mu.Unlock()
		if err != nil {
			return err
		}
	}
	if p.conf.skip&SkipChunkUserData != 0 {
		userData = nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.storable(); err != nil {
		return err
	}
	// The sidecar is carried as-is: encoding checks every entry against the
	// placeholder block, so positions the server overwrote drop out.
	ds.cols[key] = format.Column{
		X: pos[0], Z: pos[1], Col: c, UserData: userData,
		Unknown: unknown, UnknownTicks: unkTicks, UnknownStates: unkStates,
		UnknownBiomes: bioUnknown, UnknownBiomeNames: bioNames,
	}
	ds.dirty = true
	return nil
}

// columnSidecar returns a stored column's preserved unknown-state data.
func (p *Provider) columnSidecar(pos world.ChunkPos, dim world.Dimension) sidecar {
	key := [2]int32{pos[0], pos[1]}
	if p.conf.appendMode {
		p.mu.Lock()
		ds := p.dim(dim)
		if m, ok := ds.meta.Get(key); ok {
			p.mu.Unlock()
			return m.side
		}
		iw := ds.iw
		p.mu.Unlock()
		if iw == nil {
			return sidecar{}
		}
		id, ok := iw.RecordID(pos[0], pos[1])
		if !ok {
			return sidecar{}
		}
		fc, err := iw.Column(pos[0], pos[1])
		if err != nil {
			return sidecar{}
		}
		side := sidecarOf(fc)
		p.publishMeta(ds, iw, key, id, chunkMeta{ud: fc.UserData, side: side})
		return side
	}
	p.mu.Lock()
	c, ok := p.dim(dim).cols[key]
	p.mu.Unlock()
	if ok {
		return sidecarOf(c)
	}
	if p.base != nil {
		return p.base.columnSidecar(pos, dim)
	}
	return sidecar{}
}

// publishMeta records a decoded record's per-chunk metadata, unless a store
// replaced the record while it was decoded outside p.mu. The next store without
// an explicit sidecar would otherwise inherit the stale one.
func (p *Provider) publishMeta(ds *dimState, iw *format.IndexedWorld, key [2]int32, id uint64, m chunkMeta) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if now, still := iw.RecordID(key[0], key[1]); !still || now != id {
		return
	}
	ds.meta.Put(key, m)
}

// sidecarOf collects a column's preserved-state fields.
func sidecarOf(c format.Column) sidecar {
	return sidecar{
		unknown: c.Unknown, ticks: c.UnknownTicks, states: c.UnknownStates,
		bioUnknown: c.UnknownBiomes, bioNames: c.UnknownBiomeNames,
	}
}

// filterSlice keeps elements for which keep returns true.
func filterSlice[T any](in []T, keep func(T) bool) []T {
	out := in[:0]
	for _, e := range in {
		if keep(e) {
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// checkDim rejects dimensions pile cannot store. An unregistered one has no ID
// of its own and would alias the overworld, silently merging worlds.
func checkDim(dim world.Dimension) error {
	if _, ok := world.DimensionID(dim); !ok {
		return fmt.Errorf("pile: dimension %v is not registered", dim)
	}
	// Records store a section index and count, so an unaligned range cannot be
	// reproduced exactly.
	if r := dim.Range(); !format.AlignedRange(r) {
		return fmt.Errorf("pile: dimension %v has vertical range %v; pile requires 16-block aligned ranges", dim, r)
	}
	return nil
}

// insertColumn stores a column without cloning it, taking ownership.
func (p *Provider) insertColumn(dim world.Dimension, c format.Column) {
	p.mu.Lock()
	ds := p.dim(dim)
	ds.cols[[2]int32{c.X, c.Z}] = c
	ds.dirty = true
	p.mu.Unlock()
}

// dim returns the state for a dimension, creating it for custom dimensions.
func (p *Provider) dim(dim world.Dimension) *dimState {
	id, _ := world.DimensionID(dim)
	ds, ok := p.dims[id]
	if !ok {
		ds = &dimState{dim: dim, cols: make(map[[2]int32]format.Column), meta: newMetaCache(p.conf.cacheColumns), cache: newColumnCache(p.conf.cacheColumns)}
		p.dims[id] = ds
	}
	return ds
}

// LoadPlayerSpawnPosition delegates to the configured SpawnStore; without
// one, no spawn exists. Pile files never contain player data.
func (p *Provider) LoadPlayerSpawnPosition(id uuid.UUID) (cube.Pos, bool, error) {
	if p.conf.spawns != nil {
		return p.conf.spawns.LoadPlayerSpawn(id)
	}
	return cube.Pos{}, false, nil
}

// SavePlayerSpawnPosition delegates to the configured SpawnStore, if any.
func (p *Provider) SavePlayerSpawnPosition(id uuid.UUID, pos cube.Pos) error {
	if p.conf.spawns == nil || p.conf.readOnly {
		return nil
	}
	return p.conf.spawns.SavePlayerSpawn(id, pos)
}

// ChunkCount returns the number of stored columns in a dimension, including
// base-provider columns not shadowed locally.
func (p *Provider) ChunkCount(dim world.Dimension) int {
	p.mu.Lock()
	if p.conf.appendMode {
		iw := p.dim(dim).iw
		p.mu.Unlock()
		if iw == nil {
			return 0
		}
		return iw.ChunkCount()
	}
	own := len(p.dim(dim).cols)
	p.mu.Unlock()
	if p.base == nil {
		return own
	}
	p.mu.Lock()
	keys := make(map[[2]int32]struct{}, own)
	for k := range p.dim(dim).cols {
		keys[k] = struct{}{}
	}
	p.mu.Unlock()
	for _, k := range p.base.dimKeys(dim) {
		keys[k] = struct{}{}
	}
	return len(keys)
}

// dimKeys returns the column keys of a dimension.
func (p *Provider) dimKeys(dim world.Dimension) [][2]int32 {
	p.mu.Lock()
	ds := p.dim(dim)
	if p.conf.appendMode {
		iw := ds.iw
		p.mu.Unlock()
		if iw == nil {
			return nil
		}
		return iw.Positions()
	}
	defer p.mu.Unlock()
	keys := make([][2]int32, 0, len(ds.cols))
	for k := range ds.cols {
		keys = append(keys, k)
	}
	return keys
}

// Columns iterates over copies of all stored columns of a dimension,
// including base-provider columns not shadowed locally.
//
// The set of positions is fixed when iteration starts, so storing at a new
// position meanwhile is safe and not observed. Columns are produced one at a
// time, so one overwritten during the iteration may be yielded with its new
// content. Check IterError afterwards: an iteration that hits an error ends
// early.
func (p *Provider) Columns(dim world.Dimension) iter.Seq2[world.ChunkPos, *chunk.Column] {
	return func(yield func(world.ChunkPos, *chunk.Column) bool) {
		if p.conf.appendMode {
			p.columnsAppend(dim, yield)
			return
		}
		p.mu.Lock()
		ds := p.dim(dim)
		own := make(map[[2]int32]struct{}, len(ds.cols))
		keys := make([][2]int32, 0, len(ds.cols))
		for k := range ds.cols {
			own[k] = struct{}{}
			keys = append(keys, k)
		}
		p.mu.Unlock()
		for _, k := range keys {
			// Clone one at a time, so the whole dimension is never copied at once.
			p.mu.Lock()
			c, ok := ds.cols[k]
			var col *chunk.Column
			if ok {
				col = cloneColumn(c.Col)
			}
			p.mu.Unlock()
			if !ok {
				continue
			}
			if !yield(world.ChunkPos{k[0], k[1]}, col) {
				return
			}
		}
		if p.base == nil {
			return
		}
		p.base.Columns(dim)(func(pos world.ChunkPos, col *chunk.Column) bool {
			if _, shadowed := own[[2]int32{pos[0], pos[1]}]; shadowed {
				return true
			}
			return yield(pos, col)
		})
		p.noteIterErr(p.base.IterError())
	}
}

// columnsAppend yields an append-mode dimension's columns, decoding one record
// per step so the whole dimension is never held at once.
func (p *Provider) columnsAppend(dim world.Dimension, yield func(world.ChunkPos, *chunk.Column) bool) {
	p.mu.Lock()
	iw, err := p.dim(dim).iw, p.readable()
	p.mu.Unlock()
	if err != nil {
		p.noteIterErr(err)
		return
	}
	if iw == nil {
		return
	}
	for _, k := range iw.Positions() {
		c, err := iw.Column(k[0], k[1])
		if errors.Is(err, format.ErrNoColumn) {
			// Removed since the key list was taken; not data loss.
			continue
		} else if err != nil {
			// Skipping an unreadable record would silently lose data.
			p.noteIterErr(fmt.Errorf("pile: read column (%d,%d): %w", k[0], k[1], err))
			return
		}
		if !yield(world.ChunkPos{c.X, c.Z}, c.Col) {
			return
		}
	}
}

// noteIterErr records the first error an iteration hit, for IterError.
func (p *Provider) noteIterErr(err error) {
	if err == nil {
		return
	}
	p.mu.Lock()
	if p.iterErr == nil {
		p.iterErr = err
	}
	p.mu.Unlock()
}

// IterError returns and clears the first error a Columns iteration hit. Any
// caller for which a short iteration means data loss (conversion, export,
// backup) must check it after iterating.
func (p *Provider) IterError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	err := p.iterErr
	p.iterErr = nil
	return err
}

// snapshotDim returns deep copies of all columns of a dimension, merged with
// the base provider (local columns win).
func (p *Provider) snapshotDim(dim world.Dimension) ([]format.Column, error) {
	if p.conf.appendMode {
		p.mu.Lock()
		iw, err := p.dim(dim).iw, p.readable()
		p.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if iw == nil {
			return nil, nil
		}
		var out []format.Column
		for _, k := range iw.Positions() {
			c, err := iw.Column(k[0], k[1])
			if err != nil {
				// Skipping an unreadable record would silently lose data.
				return nil, fmt.Errorf("pile: read column (%d,%d): %w", k[0], k[1], err)
			}
			out = append(out, c)
		}
		return out, nil
	}
	p.mu.Lock()
	own := make(map[[2]int32]struct{}, len(p.dim(dim).cols))
	snapshot := make([]format.Column, 0, len(p.dim(dim).cols))
	for k, c := range p.dim(dim).cols {
		own[k] = struct{}{}
		snapshot = append(snapshot, format.Column{
			X: c.X, Z: c.Z, Col: cloneColumn(c.Col), UserData: cloneBytes(c.UserData),
			Unknown: c.Unknown, UnknownTicks: c.UnknownTicks, UnknownStates: c.UnknownStates,
			UnknownBiomes: c.UnknownBiomes, UnknownBiomeNames: c.UnknownBiomeNames,
		})
	}
	p.mu.Unlock()
	if p.base != nil {
		baseCols, err := p.base.snapshotDim(dim)
		if err != nil {
			return nil, err
		}
		for _, c := range baseCols {
			if _, shadowed := own[[2]int32{c.X, c.Z}]; !shadowed {
				snapshot = append(snapshot, c)
			}
		}
	}
	return snapshot, nil
}

// cloneBytes copies b, returning nil for empty input.
func cloneBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}
