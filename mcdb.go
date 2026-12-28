package pile

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/df-mc/dragonfly/server/world/mcdb"
	"github.com/df-mc/goleveldb/leveldb/opt"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/staging"
)

// IsMCDB reports whether dir holds a dragonfly leveldb world.
func IsMCDB(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "level.dat"))
	return err == nil
}

// IsPile reports whether dir holds a pile world.
func IsPile(dir string) bool {
	matches, _ := filepath.Glob(filepath.Join(dir, "*.pile"))
	return len(matches) > 0
}

// ImportMCDB converts a dragonfly leveldb world into a fresh pile world and
// returns the number of columns converted.
//
// The output is garbage-free by construction: only live columns are visited,
// and a pile save is a canonical full rewrite, so the result is byte-identical
// to any other conversion of the same content. That is the property worth
// converting for -- an mcdb world accumulates dead keys that a copy preserves.
//
// dst must not already hold a pile world. Refusing rather than merging is
// deliberate: a conversion into an existing world would mix two worlds' columns
// and leave no way to tell which came from where. It must not be src or lie
// inside it either. Nothing appears in dst until the conversion has succeeded.
//
// Options are the provider options the destination is opened with, so a caller
// can choose compression, append mode or a block registry. Reading the source
// takes none: it is a leveldb world and its cost is bounded by its own files.
func ImportMCDB(src, dst string, opts ...Option) (int, error) {
	if IsPile(dst) {
		return 0, fmt.Errorf("pile: %s already contains a pile world; refusing to write into it", dst)
	}
	// The source is read with the same registry the destination is written
	// with. mcdb.Open would use dragonfly's default, so a caller who passed
	// Registry() -- the only way to convert a world holding blocks from a
	// behaviour pack, see RegisterMCDBStates -- had their registry used for
	// one half of the conversion and ignored for the other.
	conf := defaultConfig()
	for _, o := range opts {
		o(&conf)
	}
	if conf.readOnly {
		return 0, fmt.Errorf("pile: import into %s: %w", dst, ErrReadOnly)
	}
	if inside, err := isWithin(dst, src); err != nil {
		return 0, fmt.Errorf("pile: open mcdb %s: %w", src, err)
	} else if inside {
		return 0, fmt.Errorf("pile: destination %s is the source world %s or lies inside it", dst, src)
	}
	// Read-only: goleveldb's default rewrites the manifest and journal on open,
	// so converting a world modified it.
	db, err := (mcdb.Config{
		Blocks:     conf.registry,
		LDBOptions: &opt.Options{ReadOnly: true},
	}).Open(src)
	if err != nil {
		return 0, fmt.Errorf("pile: open mcdb %s: %w", src, err)
	}
	defer func() { _ = db.Close() }()

	built, cleanup, err := stageConversion(dst)
	if err != nil {
		return 0, err
	}
	defer cleanup()

	p, err := Open(built, opts...)
	if err != nil {
		return 0, err
	}
	closed := false
	// Closing saves, into the staging directory, which is removed either way.
	defer func() {
		if !closed {
			_ = p.Close()
		}
	}()
	total := 0
	it := db.NewColumnIterator(nil)
	defer it.Release()
	for it.Next() {
		col := it.Column()
		dedupeBlockEntities(col)
		if err := p.StoreColumn(it.Position(), it.Dimension(), col); err != nil {
			return 0, fmt.Errorf("pile: store column %v: %w", it.Position(), err)
		}
		total++
	}
	if err := it.Error(); err != nil {
		return 0, fmt.Errorf("pile: iterate mcdb: %w", err)
	}
	p.SaveSettings(db.Settings())
	// Close is where a solid world is written, so it is where validation
	// happens: every column above can store fine and the whole conversion
	// still fail here.
	if err := p.Close(); err != nil {
		return 0, err
	}
	closed = true
	if err := publishConversion(built, dst); err != nil {
		return 0, fmt.Errorf("pile: publish %s: %w", dst, err)
	}
	return total, nil
}

// stageConversion creates a directory to build dst's world in and returns the
// path to build it at. The caller publishes the world once it is complete and
// calls cleanup either way.
//
// A conversion that fails must leave nothing, since a partial world opens,
// renders and looks like a finished one, and it must not take anything else
// with it: ImportMCDB used to remove dst on failure, which deleted whatever dst
// already held, and the source world itself when the two were the same
// directory.
func stageConversion(dst string) (built string, cleanup func(), err error) {
	parent, base := filepath.Split(filepath.Clean(dst))
	if parent == "" {
		parent = "."
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", nil, fmt.Errorf("pile: create %s: %w", parent, err)
	}
	partial, err := os.MkdirTemp(parent, base+".partial-*")
	if err != nil {
		return "", nil, fmt.Errorf("pile: create staging directory: %w", err)
	}
	// One level down, so the world directory gets ordinary permissions rather
	// than MkdirTemp's private ones.
	return filepath.Join(partial, "world"), func() { _ = os.RemoveAll(partial) }, nil
}

// publishConversion moves a finished conversion to dst. A dst that already exists
// keeps what it holds and gains the world's files.
func publishConversion(built, dst string) error {
	if _, err := os.Stat(dst); errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(built, dst); err != nil {
			return err
		}
		return staging.SyncDir(filepath.Dir(dst))
	}
	entries, err := os.ReadDir(built)
	if err != nil {
		return err
	}
	var placed []string
	for _, e := range entries {
		to := filepath.Join(dst, e.Name())
		_, err := os.Lstat(to)
		if err == nil {
			err = fmt.Errorf("%s already exists", to)
		} else if errors.Is(err, os.ErrNotExist) {
			err = os.Rename(filepath.Join(built, e.Name()), to)
		}
		if err != nil {
			for _, path := range placed {
				_ = os.Remove(path)
			}
			return err
		}
		placed = append(placed, to)
	}
	return staging.SyncDir(dst)
}

// isWithin reports whether path is dir or lies inside it, comparing directories
// rather than names so a symlink or a relative path does not hide it. path need
// not exist.
func isWithin(path, dir string) (bool, error) {
	want, err := os.Stat(dir)
	if err != nil {
		return false, err
	}
	if path, err = filepath.Abs(path); err != nil {
		return false, err
	}
	// Resolve the part that exists; what does not exist yet has no links.
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			path = resolved
			break
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(path) == path {
			return false, err
		}
		path = filepath.Dir(path)
	}
	for {
		if fi, err := os.Stat(path); err == nil && os.SameFile(fi, want) {
			return true, nil
		}
		if filepath.Dir(path) == path {
			return false, nil
		}
		path = filepath.Dir(path)
	}
}

// ExportMCDB converts a pile world into a freshly created leveldb world and
// returns the number of columns converted.
//
// dst must not already hold an mcdb world, so the result contains only live
// keys rather than whatever was there plus this world on top. Nothing appears
// in dst until the conversion has succeeded.
//
// Block states the registry does not know, which pile preserves, are written
// under their own names. The exported world is then like any other that uses a
// behaviour pack: dragonfly loads those chunks only with the states registered,
// and ImportMCDB needs RegisterMCDBStates. A biome the registry does not know
// fails the export, because leveldb stores biomes by number and pile only has
// the name.
//
// Options are the provider options the *source* is opened with. A caller
// converting a world it did not write should pass MaxDecodedBytes: this walks
// every column of every dimension, so it is exactly the operation a hostile
// file makes expensive.
func ExportMCDB(src, dst string, opts ...Option) (int, error) {
	if IsMCDB(dst) {
		return 0, fmt.Errorf("pile: %s already contains an mcdb world; refusing to write into it", dst)
	}
	conf := defaultConfig()
	for _, o := range opts {
		o(&conf)
	}
	reg := newExportRegistry(conf.registry)
	p, err := Open(src, append(slices.Clone(opts), Registry(reg), ReadOnly())...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = p.Close() }()

	built, cleanup, err := stageConversion(dst)
	if err != nil {
		return 0, err
	}
	defer cleanup()
	db, err := mcdb.Config{Blocks: reg}.Open(built)
	if err != nil {
		return 0, fmt.Errorf("pile: create mcdb %s: %w", dst, err)
	}
	total := 0
	for _, id := range slices.Sorted(maps.Keys(p.dims)) {
		n, err := p.exportDimension(db, p.dims[id].dim)
		if err != nil {
			_ = db.Close()
			return 0, err
		}
		total += n
	}
	db.SaveSettings(p.Settings())
	if err := db.Close(); err != nil {
		return 0, err
	}
	if err := publishConversion(built, dst); err != nil {
		return 0, fmt.Errorf("pile: publish %s: %w", dst, err)
	}
	return total, nil
}

// exportDimension writes every column of a dimension to db, reading append-mode
// columns one at a time. The columns are not copied: the provider is the
// export's own.
func (p *Provider) exportDimension(db *mcdb.DB, dim world.Dimension) (int, error) {
	ds := p.dim(dim)
	n := 0
	for _, k := range p.dimKeys(dim) {
		pos := world.ChunkPos{k[0], k[1]}
		c := ds.cols[k]
		if ds.iw != nil {
			var err error
			if c, err = ds.iw.Column(k[0], k[1]); err != nil {
				return n, fmt.Errorf("pile: read column %v (%v): %w", pos, dim, err)
			}
		}
		if len(c.UnknownBiomes) > 0 {
			name := c.UnknownBiomeNames[c.UnknownBiomes[0].State]
			return n, fmt.Errorf("pile: column %v (%v) uses biome %q, which is not registered; "+
				"leveldb stores biomes by number, so it cannot be exported", pos, dim, name)
		}
		if err := db.StoreColumn(pos, dim, c.Col); err != nil {
			return n, fmt.Errorf("pile: store column %v (%v): %w", pos, dim, err)
		}
		n++
	}
	return n, nil
}

// exportRegistry is a block registry that also holds every state it is asked
// for and does not know, under runtime IDs past the real ones. Decoding a world
// with it resolves everything, so the encoder on the other side writes back the
// states the file has rather than a placeholder's. It is only good for moving
// states: such a runtime ID has no block behind it.
type exportRegistry struct {
	world.BlockRegistry
	mu     sync.Mutex
	base   uint32
	states []world.BlockState
	ids    map[string]uint32
}

func newExportRegistry(reg world.BlockRegistry) *exportRegistry {
	reg.Finalize()
	return &exportRegistry{BlockRegistry: reg, base: uint32(reg.BlockCount()), ids: map[string]uint32{}}
}

func (r *exportRegistry) StateToRuntimeID(name string, props map[string]any) (uint32, bool) {
	key := name + "\x00" + exportKey(props)
	if rid, ok := r.BlockRegistry.StateToRuntimeID(name, props); ok {
		// dragonfly answers unknown properties with the block's default state.
		if gotName, got, ok := r.BlockRegistry.RuntimeIDToState(rid); ok && gotName+"\x00"+exportKey(got) == key {
			return rid, true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	rid, ok := r.ids[key]
	if !ok {
		rid = r.base + uint32(len(r.states))
		r.ids[key] = rid
		r.states = append(r.states, world.BlockState{Name: name, Properties: maps.Clone(props)})
	}
	return rid, true
}

func (r *exportRegistry) RuntimeIDToState(rid uint32) (string, map[string]any, bool) {
	if rid < r.base {
		return r.BlockRegistry.RuntimeIDToState(rid)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if i := int(rid - r.base); i < len(r.states) {
		return r.states[i].Name, r.states[i].Properties, true
	}
	return "", nil, false
}

// exportKey is stateKey with the value types told apart, except that a boolean
// is the byte Bedrock stores it as.
func exportKey(props map[string]any) string {
	typed := make(map[string]any, len(props))
	for k, v := range props {
		if b, ok := v.(bool); ok {
			v = uint8(0)
			if b {
				v = uint8(1)
			}
		}
		typed[k] = fmt.Sprintf("%T:%v", v, v)
	}
	return stateKey(typed)
}

// dedupeBlockEntities drops block entities that repeat an earlier one at the
// same position exactly.
//
// The format requires one block entity per position, since two have no defined
// record order, and real worlds carry repeats: one bedwars map stores the same
// Jukebox four times at one block. An exact repeat states the same fact twice,
// so keeping the first loses nothing. Entries that differ are left alone and
// the writer refuses them, because choosing between two different facts at one
// position would be guessing.
func dedupeBlockEntities(col *chunk.Column) {
	if len(col.BlockEntities) < 2 {
		return
	}
	seen := make(map[cube.Pos][]byte, len(col.BlockEntities))
	kept := col.BlockEntities[:0]
	for _, be := range col.BlockEntities {
		encoded, err := format.MarshalNBT(be.Data)
		if err != nil {
			kept = append(kept, be)
			continue
		}
		if prev, ok := seen[be.Pos]; ok && bytes.Equal(prev, encoded) {
			continue
		}
		if _, ok := seen[be.Pos]; !ok {
			seen[be.Pos] = encoded
		}
		kept = append(kept, be)
	}
	col.BlockEntities = kept
}
