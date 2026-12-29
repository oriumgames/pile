package pile

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/staging"
	v2 "github.com/oriumgames/pile/internal/v2"
)

// UpgradeOptions configures Upgrade.
type UpgradeOptions struct {
	// Dimensions names custom dimensions by the number in the name of their file:
	// 1000 for dim1000.pile. It is not needed for registered ones.
	Dimensions map[int]string
	// Recover accepts files whose newest state is damaged, taking the state
	// before it.
	Recover bool
}

// UpgradeReport tells what Upgrade did.
type UpgradeReport struct {
	// Path is the new file.
	Path string
	// Structure is set if it is a structure and not a world.
	Structure bool
	// Backup is where the old file of a structure is now. Worlds stay where they
	// were.
	Backup string
	// Chunks is the number of chunks, not counting those of snapshots.
	Chunks int
	// OldSize and NewSize are the bytes on disk, without snapshots.
	OldSize, NewSize int64
	// Snapshots lists the upgraded snapshots.
	Snapshots []string
	// Skipped lists old snapshots that were not upgraded, because their names start with a
	// dot. They can be upgraded like worlds.
	Skipped []string
	// Recovered lists old files of which an earlier state was used.
	Recovered []string
	// Unfinished lists old files with something after the state that was used, usually
	// a save that broke off in a crash.
	Unfinished []string
}

// Upgrade converts a world or structure of pile version 2.
//
// A world is a directory such as maps/lobby. It becomes the file dst, or
// maps/lobby.pile if dst is empty, and its snapshots go to
// maps/lobby.snapshots. The directory is not changed; delete it when you are
// sure that you do not need it. A structure is a file. It is replaced if dst is
// empty, and the old file then gets .v2 at the end of its name.
//
// Every chunk is read back and compared with the original before Upgrade
// returns.
func Upgrade(src, dst string, o UpgradeOptions, opts ...Option) (*UpgradeReport, error) {
	st, err := os.Stat(src)
	if err != nil {
		return nil, err
	}
	u := &upgrader{o: o, opts: opts, conf: newConfig(opts), report: &UpgradeReport{Path: dst}}
	u.reg = format.SharedRegistry(u.conf.blocks)
	if st.IsDir() {
		if !isOldWorld(src) {
			return nil, fmt.Errorf("pile: %s holds no world of pile version 2", src)
		}
		return u.report, u.world(filepath.Clean(src))
	}
	return u.report, u.structure(src)
}

type upgrader struct {
	o      UpgradeOptions
	opts   []Option
	conf   config
	reg    *format.Registry
	report *UpgradeReport
}

func (u *upgrader) open(path string) (*v2.File, error) {
	f, err := v2.Open(path, u.reg, u.conf.limits.MaxBytes)
	if err != nil {
		if head, rerr := readHead(path); rerr == nil && !v2.Is(head) {
			return nil, fmt.Errorf("pile: %s was not made by pile version 2", path)
		}
		return nil, fmt.Errorf("pile: read %s: %w", path, err)
	}
	if f.Damage != nil {
		if !u.o.Recover {
			_ = f.Close()
			return nil, fmt.Errorf("%w: the newest state of %s cannot be read, but an earlier one can: %w", ErrDamaged, path, f.Damage)
		}
		u.report.Recovered = append(u.report.Recovered, path)
	}
	if f.Behind {
		u.report.Unfinished = append(u.report.Unfinished, path)
	}
	return f, nil
}

func readHead(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b := make([]byte, 8)
	_, err = f.ReadAt(b, 0)
	return b, err
}

// world converts a directory with its snapshots.
func (u *upgrader) world(dir string) error {
	if u.report.Path == "" {
		full, err := filepath.Abs(dir) // for one such as . or ..
		if err != nil {
			return err
		}
		if u.report.Path = dir + fileExt; filepath.Base(full) != filepath.Base(dir) {
			u.report.Path = full + fileExt
		}
	}
	var err error
	// Before all the work, not after it.
	if _, err := os.Lstat(u.report.Path); !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(fmt.Errorf("pile: %s already exists", u.report.Path), err)
	}
	// The world comes last. If something interrupts this, there is no world yet, and
	// it can simply be done again.
	entries, err := os.ReadDir(filepath.Join(dir, "snapshots"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		from := filepath.Join(dir, "snapshots", e.Name())
		if !e.IsDir() || !isOldWorld(from) {
			continue
		}
		if strings.HasPrefix(e.Name(), ".") {
			// Not a name for a snapshot any more, or what a crash left of one.
			u.report.Skipped = append(u.report.Skipped, from)
			continue
		}
		to, err := SnapshotPath(u.report.Path, e.Name())
		if err != nil {
			return err
		}
		if err := staging.MkdirAll(filepath.Dir(to)); err != nil {
			return err
		}
		if err := u.snapshot(from, to); err != nil {
			return fmt.Errorf("snapshot %s: %w", e.Name(), err)
		}
		u.report.Snapshots = append(u.report.Snapshots, e.Name())
	}
	if u.report.Chunks, u.report.OldSize, err = u.directory(dir, u.report.Path); err != nil {
		return err
	}
	st, err := os.Stat(u.report.Path)
	if err == nil {
		u.report.NewSize = st.Size()
	}
	return err
}

// snapshot converts a snapshot. If an upgrade that was interrupted did that already,
// it only makes sure that it is the same.
func (u *upgrader) snapshot(from, to string) error {
	if _, err := os.Lstat(to); errors.Is(err, fs.ErrNotExist) {
		_, _, err := u.directory(from, to)
		return err
	}
	again := to + ".again"
	if err := staging.Remove(again); err != nil {
		return err
	}
	defer func() { _ = staging.Remove(again) }()
	if _, _, err := u.directory(from, again); err != nil {
		return err
	}
	a, err := hashFile(to)
	if err != nil {
		return err
	}
	if b, err := hashFile(again); err != nil || a != b {
		return errors.Join(fmt.Errorf("pile: %s already exists and holds something else", to), err)
	}
	return nil
}

func hashFile(path string) (uint64, error) {
	p, err := Open(path, ReadOnly())
	if err != nil {
		return 0, err
	}
	defer func() { _ = p.Close() }()
	return p.Hash()
}

// dimensionOf returns the name of the dimension in a file of an old world.
func (u *upgrader) dimensionOf(file string) (string, error) {
	base := strings.TrimSuffix(file, fileExt)
	switch base {
	case format.Overworld, "nether", "end":
		return base, nil
	}
	var id int
	if _, err := fmt.Sscanf(base, "dim%d", &id); err != nil {
		return "", err
	}
	if name := u.o.Dimensions[id]; name != "" {
		return name, nil
	}
	if _, ok := world.DimensionByID(id); ok {
		if name, ok := dimensionNameByID(id); ok {
			return name, nil
		}
	}
	return "", fmt.Errorf("pile: %s belongs to a dimension with number %d, whose name is not known; give the name it is registered with", file, id)
}

// directory converts the files of one directory to one file.
func (u *upgrader) directory(dir, dst string) (chunks int, size int64, err error) {
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			err = fmt.Errorf("pile: %s already exists", dst)
		}
		return 0, 0, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, err
	}
	files := map[string]*v2.File{} // by dimension
	paths := map[string]string{}
	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), ".rollbackold"); ok && isOldDimension(name) {
			if _, err := os.Lstat(filepath.Join(dir, name)); errors.Is(err, fs.ErrNotExist) {
				return 0, 0, fmt.Errorf("pile: a rollback of %s was interrupted; rename %s back to %s first", dir, e.Name(), name)
			}
		}
		if !isOldDimension(e.Name()) {
			continue
		}
		name, err := u.dimensionOf(e.Name())
		if err != nil {
			return 0, 0, err
		}
		if files[name] != nil {
			return 0, 0, fmt.Errorf("pile: %s and %s are both called %s", paths[name], filepath.Join(dir, e.Name()), name)
		}
		f, err := u.open(filepath.Join(dir, e.Name()))
		if err != nil {
			return 0, 0, err
		}
		if f.World.Structure != nil {
			_ = f.Close()
			return 0, 0, fmt.Errorf("pile: %s is a structure", filepath.Join(dir, e.Name()))
		}
		files[name] = f
		paths[name] = filepath.Join(dir, e.Name())
		if st, err := os.Stat(filepath.Join(dir, e.Name())); err == nil {
			size += st.Size()
		}
	}
	names := slices.SortedFunc(maps.Keys(files), compareDimensions)
	err = create(dst, func(p *Provider) error {
		// Every file repeats the world data. That of the overworld counts.
		w := files[names[0]].World
		p.reg = u.reg
		p.settings, p.userData = loadSettings(&w), w.UserData
		for _, name := range names {
			d := p.Dimension(name)
			for c, err := range files[name].Chunks() {
				if err != nil {
					return fmt.Errorf("pile: read %s of %s: %w", name, dir, err)
				}
				if err := d.StoreChunk(c); err != nil {
					return err
				}
				chunks++
			}
		}
		if err := p.Save(); err != nil {
			return err
		}
		for _, name := range names {
			// The files are read again, because a version 2 file is decoded only
			// once to save memory.
			again, err := v2.Open(paths[name], u.reg, u.conf.limits.MaxBytes)
			if err != nil {
				return err
			}
			_ = files[name].Close()
			files[name] = again
			d := p.Dimension(name)
			n := 0
			for c, err := range again.Chunks() {
				if err != nil {
					return err
				}
				got, err := d.Chunk(c.X, c.Z)
				if err != nil {
					return fmt.Errorf("pile: compare with the original: %w", err)
				}
				if !got.Equal(c) {
					return fmt.Errorf("pile: chunk (%d,%d) of %s differs from the original; please report this", c.X, c.Z, name)
				}
				n++
			}
			if d.Count() != n {
				return fmt.Errorf("pile: %s has %d chunks instead of %d; please report this", name, d.Count(), n)
			}
		}
		return nil
	}, u.opts...)
	return chunks, size, err
}

// structure converts a structure.
func (u *upgrader) structure(src string) error {
	f, err := u.open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	if f.World.Structure == nil {
		return fmt.Errorf("pile: %s is part of a world; upgrade its directory %s", src, filepath.Dir(src))
	}
	s := &Structure{
		reg: u.reg, info: *f.World.Structure, chunks: map[chunkPos]*format.Chunk{},
		user: f.World.UserData, compression: u.conf.compression,
	}
	for c, err := range f.Chunks() {
		if err != nil {
			return fmt.Errorf("pile: read %s: %w", src, err)
		}
		if !c.Empty() {
			s.chunks[chunkPos{c.X, c.Z}] = c
		}
	}
	if err := pairInside(s); err != nil {
		return err
	}
	b, err := s.Bytes()
	if err != nil {
		return err
	}
	back, err := LoadStructureBytes(b, StructureRegistry(u.conf.blocks))
	if err != nil {
		return err
	}
	if len(back.chunks) != len(s.chunks) || back.info != s.info || string(back.user) != string(s.user) {
		return fmt.Errorf("pile: the new %s differs from the original; please report this", src)
	}
	for pos, c := range s.chunks {
		if got := back.chunks[pos]; got == nil || !got.Equal(c) {
			return fmt.Errorf("pile: chunk (%d,%d) of %s differs from the original; please report this", c.X, c.Z, src)
		}
	}
	r := u.report
	r.Structure, r.Chunks, r.NewSize = true, len(s.chunks), int64(len(b))
	if st, err := os.Stat(src); err == nil {
		r.OldSize = st.Size()
	}
	if r.Path != "" {
		if _, err := os.Lstat(r.Path); !errors.Is(err, fs.ErrNotExist) {
			return errors.Join(err, fmt.Errorf("pile: %s already exists", r.Path))
		}
		return s.Save(r.Path)
	}
	r.Path, r.Backup = src, src+".v2"
	if old, err := os.ReadFile(r.Backup); err == nil {
		// An upgrade that was interrupted may have made it.
		if now, err := os.ReadFile(src); err != nil || !bytes.Equal(old, now) {
			return errors.Join(err, fmt.Errorf("pile: %s already exists", r.Backup))
		}
		return s.Save(src)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// A copy, so that there is a file at src at all times.
	if err := copyFile(src, r.Backup); err != nil {
		return err
	}
	return s.Save(src)
}

// pairInside changes the positions of the other halves of double chests from those in the
// world that a structure was cut out of to those in the structure. Version 2 kept the
// former, which nobody knows any more. But the halves of a chest are neighbours and name
// each other, both with the same offset.
func pairInside(s *Structure) error {
	type half struct{ x, z, pairX, pairZ int }
	halves := map[[3]int]half{}
	each := func(f func(at [3]int, data map[string]any) bool) error {
		for _, c := range s.chunks {
			for i, e := range c.BlockEntities {
				data, err := format.UnmarshalNBT(e.NBT)
				if err != nil {
					return err
				}
				if _, ok := data["pairx"].(int32); !ok {
					continue
				}
				if !f([3]int{int(c.X)<<4 | int(e.X), int(e.Y), int(c.Z)<<4 | int(e.Z)}, data) {
					continue
				}
				if c.BlockEntities[i].NBT, err = format.MarshalNBT(data); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := each(func(at [3]int, data map[string]any) bool {
		x, _ := data["pairx"].(int32)
		z, _ := data["pairz"].(int32)
		halves[at] = half{at[0], at[2], int(x), int(z)}
		return false
	}); err != nil {
		return err
	}
	return each(func(at [3]int, data map[string]any) bool {
		me := halves[at]
		delete(data, "pairx")
		delete(data, "pairz")
		for _, d := range [][2]int{{1, 0}, {-1, 0}, {0, 1}, {0, -1}} {
			o, ok := halves[[3]int{at[0] + d[0], at[1], at[2] + d[1]}]
			if ok && me.pairX-o.x == o.pairX-me.x && me.pairZ-o.z == o.pairZ-me.z {
				data["pairx"], data["pairz"] = int32(o.x), int32(o.z)
			}
		}
		return true
	})
}
