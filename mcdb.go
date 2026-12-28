package pile

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/df-mc/dragonfly/server/world/mcdb"
	"github.com/df-mc/goleveldb/leveldb/opt"
	"github.com/oriumgames/pile/format"
)

// mcdbDimensions is the set a conversion walks. dragonfly's provider interface
// is per-dimension and has no "every dimension" call, so the list is written
// out; a custom dimension has no leveldb encoding of its own and so cannot
// appear in one of these worlds.
var mcdbDimensions = []world.Dimension{world.Overworld, world.Nether, world.End}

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

	// Build the world in a directory of this call's own and publish it when it
	// is complete. A conversion that fails must leave nothing, since a partial
	// world opens, renders and looks like a finished one, and it must not take
	// anything else with it: this used to remove dst on failure, which deleted
	// whatever dst already held, and the source world itself when the two were
	// the same directory.
	parent, base := filepath.Split(filepath.Clean(dst))
	if parent == "" {
		parent = "."
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return 0, fmt.Errorf("pile: create %s: %w", parent, err)
	}
	staging, err := os.MkdirTemp(parent, base+".import-*")
	if err != nil {
		return 0, fmt.Errorf("pile: create staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()
	// One level down, so the world directory gets ordinary permissions rather
	// than MkdirTemp's private ones.
	built := filepath.Join(staging, "world")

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
	if err := publishImport(built, dst); err != nil {
		return 0, fmt.Errorf("pile: publish %s: %w", dst, err)
	}
	return total, nil
}

// publishImport moves a finished conversion to dst. A dst that already exists
// keeps what it holds and gains the world's files.
func publishImport(built, dst string) error {
	if _, err := os.Stat(dst); errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(built, dst); err != nil {
			return err
		}
		return syncDir(filepath.Dir(dst))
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
	return syncDir(dst)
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
// keys rather than whatever was there plus this world on top.
//
// Options are the provider options the *source* is opened with. A caller
// converting a world it did not write should pass MaxDecodedBytes: this walks
// every column of every dimension, so it is exactly the operation a hostile
// file makes expensive.
func ExportMCDB(src, dst string, opts ...Option) (int, error) {
	if IsMCDB(dst) {
		return 0, fmt.Errorf("pile: %s already contains an mcdb world; refusing to write into it", dst)
	}
	p, err := Open(src, append(opts, ReadOnly())...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = p.Close() }()

	db, err := mcdb.Open(dst)
	if err != nil {
		return 0, fmt.Errorf("pile: create mcdb %s: %w", dst, err)
	}
	total := 0
	for _, dim := range mcdbDimensions {
		for pos, col := range p.Columns(dim) {
			if err := db.StoreColumn(pos, dim, col); err != nil {
				_ = db.Close()
				return total, fmt.Errorf("pile: store column %v (%v): %w", pos, dim, err)
			}
			total++
		}
		// A short iteration would silently drop chunks from the output, and a
		// conversion that loses part of a world without saying so is worse
		// than one that fails.
		if err := p.IterError(); err != nil {
			_ = db.Close()
			return total, err
		}
	}
	db.SaveSettings(p.Settings())
	if err := db.Close(); err != nil {
		return total, err
	}
	return total, nil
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
