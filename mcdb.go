package pile

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/df-mc/dragonfly/server/world/mcdb"
	"github.com/df-mc/goleveldb/leveldb"
	"github.com/df-mc/goleveldb/leveldb/opt"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/staging"
)

// IsMCDB reports whether dir holds a leveldb world, the format of Bedrock and of
// dragonfly by default.
func IsMCDB(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "level.dat"))
	return err == nil
}

// ImportMCDB converts a leveldb world, in the directory src, to a pile world in
// the new file dst, and returns how many chunks it has. src is not changed.
//
// If the error matches ErrLeftOut, the world was made, but something is missing: some
// entities or block entities whose data is broken, or the newest changes if the program
// that wrote src did not close it. The error says what.
//
// Blocks and biomes that the registry does not have are kept as they are. A
// server that has them loads them. It fails for dimensions that are not registered.
func ImportMCDB(src, dst string, opts ...Option) (int, error) {
	conf := newConfig(opts)
	if conf.readOnly {
		return 0, fmt.Errorf("pile: import into %s: %w", dst, ErrReadOnly)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			err = fmt.Errorf("pile: %s already exists", dst)
		}
		return 0, err
	}
	if inside, err := isWithin(dst, src); err != nil {
		return 0, fmt.Errorf("pile: open mcdb %s: %w", src, err)
	} else if inside {
		return 0, fmt.Errorf("pile: destination %s lies inside the source world %s", dst, src)
	}
	reg := newOpenRegistry(conf.blocks)
	want, journal, err := countMCDB(src)
	if err != nil {
		return 0, fmt.Errorf("pile: read mcdb %s: %w", src, err)
	}
	db, done, err := openMCDB(src, reg)
	if err != nil {
		return 0, fmt.Errorf("pile: open mcdb %s: %w", src, err)
	}
	defer done()

	total := 0
	var left []error
	if journal != nil {
		left = append(left, incomplete{fmt.Errorf("pile: the newest changes of %s may be missing, because its journal is damaged or was cut off: %w", src, journal)})
	}
	err = create(dst, func(p *Provider) error {
		it := db.NewColumnIterator(nil)
		defer it.Release()
		for it.Next() {
			col := it.Column()
			dedupeBlockEntities(col)
			if err := p.StoreColumn(it.Position(), it.Dimension(), col); errors.Is(err, ErrLeftOut) {
				left = append(left, err)
			} else if err != nil {
				return fmt.Errorf("pile: store chunk %v: %w", it.Position(), err)
			}
			total++
		}
		if err := it.Error(); err != nil {
			return fmt.Errorf("pile: read mcdb %s: %w", src, err)
		}
		if total != want {
			return fmt.Errorf("pile: read mcdb %s: only %d of %d chunks can be read", src, total, want)
		}
		p.SaveSettings(db.Settings())
		return nil
	}, append(opts[:len(opts):len(opts)], Registry(reg))...)
	if err != nil {
		return 0, err
	}
	return total, errors.Join(left...)
}

// incomplete is an error that matches ErrLeftOut.
type incomplete struct{ error }

func (e incomplete) Is(target error) bool { return target == ErrLeftOut }
func (e incomplete) Unwrap() error        { return e.error }

// openMCDB opens a leveldb world without changing it. Dragonfly writes level.dat again
// when it closes a world, so it gets a directory with a copy of that.
func openMCDB(src string, reg world.BlockRegistry) (db *mcdb.DB, done func(), err error) {
	dir, err := os.MkdirTemp("", "pile-mcdb-*")
	if err != nil {
		return nil, nil, err
	}
	remove := func() { _ = os.RemoveAll(dir) }
	b, err := os.ReadFile(filepath.Join(src, "level.dat"))
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "level.dat"), b, 0o600)
	}
	data, aerr := filepath.Abs(filepath.Join(src, "db"))
	if err = errors.Join(err, aerr); err != nil {
		remove()
		return nil, nil, err
	}
	if err := os.Symlink(data, filepath.Join(dir, "db")); err != nil {
		// Windows does not let everybody make links.
		remove()
		dir = src
	}
	// Read-only, because goleveldb rewrites some files when it opens a world.
	db, err = (mcdb.Config{Blocks: reg, LDBOptions: &opt.Options{ReadOnly: true}}).Open(dir)
	if err != nil {
		if dir != src {
			remove()
		}
		return nil, nil, err
	}
	return db, func() {
		_ = db.Close()
		if dir != src {
			remove()
		}
	}, nil
}

// countMCDB reads all of a leveldb world and counts its chunks. Dragonfly's own iterator
// ends without an error where the database is damaged, so its chunks have to be compared
// with this. journal is not nil if the changes that came last cannot be read completely.
func countMCDB(dir string) (chunks int, journal, err error) {
	open := func(strict opt.Strict) (*leveldb.DB, error) {
		return leveldb.OpenFile(filepath.Join(dir, "db"), &opt.Options{ReadOnly: true, Strict: strict})
	}
	db, err := open(opt.DefaultStrict | opt.StrictJournal)
	if err != nil {
		strict := err
		if db, err = open(opt.DefaultStrict); err != nil {
			return 0, nil, err
		}
		journal = strict
	}
	defer func() { _ = db.Close() }()
	seen := map[[12]byte]struct{}{}
	it := db.NewIterator(nil, nil)
	defer it.Release()
	for it.Next() {
		k := it.Key()
		// The version of a chunk: its position, outside the overworld the dimension,
		// and the tag, which was another one once.
		if n := len(k); (n == 9 || n == 13) && (k[n-1] == ',' || k[n-1] == 'v') {
			var at [12]byte
			copy(at[:], k[:n-1])
			seen[at] = struct{}{}
		}
	}
	return len(seen), journal, it.Error()
}

// create makes a new world file. Nothing appears at path until f filled the world
// and it is saved.
func create(path string, f func(p *Provider) error, opts ...Option) error {
	p := newProvider(opts)
	p.path = path + ".new"
	p.conf.snapshotKeep = 0 // it is not a world yet
	if err := staging.Remove(p.path); err != nil {
		return err
	}
	p.metaGen++ // a world without chunks is one too
	defer func() {
		_ = staging.Remove(p.path)
		_ = staging.Remove(p.path + ".tmp")
	}()
	if err := f(p); err != nil {
		p.Discard()
		return err
	}
	if err := p.finish(); err != nil {
		p.Discard()
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("pile: %s already exists", path)
	}
	if err := staging.Rename(p.path, path); err != nil {
		return err
	}
	return staging.Settle(path)
}

// Discard closes the world without saving what changed since the last save. With
// ManualSave, that is all since the last call of a method that saves. It does nothing
// after Close.
func (p *Provider) Discard() {
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.cache.clear()
	p.unclaim()
	if p.file != nil {
		_ = p.file.Close()
	}
}

// ExportMCDB converts a pile world to a new leveldb world in the directory dst,
// and returns how many chunks it has. Markers and user data have no place there
// and are left out.
//
// Blocks unknown to the registry are written under their own names. A biome that
// is not registered fails the export, because leveldb stores biomes by number.
func ExportMCDB(src, dst string, opts ...Option) (int, error) {
	if IsMCDB(dst) {
		return 0, fmt.Errorf("pile: %s already holds a world", dst)
	}
	reg := newOpenRegistry(newConfig(opts).blocks)
	p, err := Open(src, append(opts[:len(opts):len(opts)], Registry(reg), ReadOnly())...)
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
	ids := map[int64]bool{}
	for _, name := range p.Dimensions() {
		dim, ok := DimensionByName(name)
		if !ok {
			err = fmt.Errorf("pile: dimension %q is not registered", name)
			break
		}
		for pos, col := range p.Columns(dim) {
			for i := range col.Entities {
				// Leveldb worlds store all entities by their ID.
				e := &col.Entities[i]
				for ids[e.ID] {
					e.ID = otherID(e.ID)
				}
				ids[e.ID] = true
				e.Data["UniqueID"] = e.ID
			}
			if err = db.StoreColumn(pos, dim, col); err != nil {
				err = fmt.Errorf("pile: store chunk %v of %s: %w", pos, name, err)
				break
			}
			total++
		}
		if err = errors.Join(err, p.IterError()); err != nil {
			break
		}
	}
	if err != nil {
		_ = db.Close()
		return 0, err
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

// stageConversion creates a directory to build dst's world in and returns the
// path to build it at. The caller publishes the finished world and calls
// cleanup either way. Building beside dst means a failed conversion leaves no
// partial world, which would open like a finished one, and dst is not touched.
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

// publishConversion moves a finished conversion to dst. An existing dst keeps
// what it holds and gains the world's files.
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
				_ = staging.Remove(path)
			}
			return err
		}
		placed = append(placed, to)
	}
	return staging.SyncDir(dst)
}

// isWithin reports whether path is dir or lies inside it. It compares file
// identity, so symlinks and relative paths are seen through. path need not exist.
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

// openRegistry is a block registry that gives every state it does not have a
// runtime ID past the real ones, so that a conversion loses none. There is no
// block behind such an ID.
type openRegistry struct {
	world.BlockRegistry
	mu     sync.Mutex
	base   uint32
	states []world.BlockState
	ids    map[string]uint32
}

var _ format.Extender = (*openRegistry)(nil)

func newOpenRegistry(reg world.BlockRegistry) *openRegistry {
	reg.Finalize()
	return &openRegistry{BlockRegistry: reg, base: uint32(reg.BlockCount()), ids: map[string]uint32{}}
}

func (r *openRegistry) StateToRuntimeID(name string, props map[string]any) (uint32, bool) {
	if rid, ok := r.BlockRegistry.StateToRuntimeID(name, props); ok {
		// Dragonfly answers unknown properties with the block's default state.
		if n, got, ok := r.BlockRegistry.RuntimeIDToState(rid); ok && n == name && stateKey(got) == stateKey(props) {
			return rid, true
		}
	}
	return r.UnknownState(name, props), true
}

func (r *openRegistry) UnknownState(name string, props map[string]any) uint32 {
	key := name + "\x00" + stateKey(props)
	r.mu.Lock()
	defer r.mu.Unlock()
	rid, ok := r.ids[key]
	if !ok {
		rid = r.base + uint32(len(r.states))
		r.ids[key] = rid
		r.states = append(r.states, world.BlockState{Name: name, Properties: maps.Clone(props)})
	}
	return rid
}

func (r *openRegistry) UnknownBiome(name string) (uint32, error) {
	if id, ok := format.UnknownBiomeID(name); ok {
		return id, nil
	}
	return 0, fmt.Errorf("biome %q is not registered, so its number is not known", name)
}

func (r *openRegistry) RuntimeIDToState(rid uint32) (string, map[string]any, bool) {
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

// dedupeBlockEntities drops block entities that exactly repeat an earlier one at
// the same position, which real worlds contain and the format does not allow. Of
// entries that differ, StoreColumn takes the first and reports the others.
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
