package pile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/store"
)

// VerifyReport tells what Verify found.
type VerifyReport struct {
	// Structure is set if the file is a structure and not a world.
	Structure bool
	// Chunks is how many chunks can be read, and Groups in how many groups.
	Chunks, Groups int
	// Recovered is set if the file ends with a save that was not finished, as
	// after a crash. The world is then that of the save before, and the next save
	// removes the rest.
	Recovered bool
	// Size is the size of the file, and Unused how much of it is old data that a
	// later save will remove.
	Size, Unused int64
	// Problems lists what is damaged.
	Problems []error
	// Damaged lists the chunks that cannot be read.
	Damaged []DamagedChunk
}

// DamagedChunk names a chunk that cannot be read.
type DamagedChunk struct {
	Dimension string
	X, Z      int32
}

// Verify reads all of a world or structure and reports what is damaged. The
// error tells only that the file cannot be opened at all.
func Verify(path string, opts ...Option) (*VerifyReport, error) {
	conf := newConfig(opts)
	reg := format.SharedRegistry(conf.blocks)
	f, err := openStore(path, store.World, conf.limits)
	if errors.Is(err, ErrWrongKind) {
		f, err = openStore(path, store.Structure, conf.limits)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := &VerifyReport{Structure: f.Kind == store.Structure, Recovered: f.Recovered, Groups: len(f.Groups)}
	r.Size, r.Unused = f.Size()
	w, err := format.DecodeWorld(f.WorldData, f.Compressed, r.Structure, conf.limits)
	if err != nil {
		r.Problems = append(r.Problems, fmt.Errorf("world data: %w", err))
	}
	type result struct {
		bad      []DamagedChunk
		problems []error
		good     int
	}
	err = inOrder(f.Groups, func(g store.Group) (out result, _ error) {
		d, err := decodeGroup(&g, r.Structure, reg, conf.limits)
		if err != nil {
			out.problems = append(out.problems, fmt.Errorf("group at %d: %w", g.Offset, err))
			for _, c := range g.Cells {
				c.Each(func(x, z int32) { out.bad = append(out.bad, DamagedChunk{g.Dimension, x, z}) })
			}
			return out, nil
		}
		if g.Cells == nil {
			describe(&g, d)
		}
		for _, cell := range g.Cells {
			cell.Each(func(x, z int32) {
				c, err := chunkIn(d, chunkPos{x, z})
				if err == nil {
					err = checkChunkData(c)
				}
				if err == nil && r.Structure && w != nil && !fits(c, w.Structure) {
					err = fmt.Errorf("%w: it lies outside of the structure", ErrCorrupt)
				}
				if err != nil {
					out.problems = append(out.problems, fmt.Errorf("chunk (%d,%d) of %s: %w", x, z, g.Dimension, err))
					out.bad = append(out.bad, DamagedChunk{g.Dimension, x, z})
					return
				}
				out.good++
			})
		}
		return out, nil
	}, func(out result) error {
		r.Chunks += out.good
		r.Problems = append(r.Problems, out.problems...)
		r.Damaged = append(r.Damaged, out.bad...)
		return nil
	})
	return r, err
}

func fits(c *format.Chunk, s *format.StructureInfo) bool {
	return c.MinSection == 0 && c.Sections == s.Sections() && c.X >= 0 && c.Z >= 0 && c.X<<4 < s.Size[0] && c.Z<<4 < s.Size[2]
}

// checkChunkData checks the data of entities and block entities, which is only
// decoded when a server needs it.
func checkChunkData(c *format.Chunk) error {
	for _, e := range c.BlockEntities {
		if _, err := format.UnmarshalNBT(e.NBT); err != nil {
			return fmt.Errorf("block entity: %w", err)
		}
	}
	for _, e := range c.Entities {
		if _, err := format.UnmarshalNBT(e.NBT); err != nil {
			return fmt.Errorf("entity %d: %w", e.ID, err)
		}
	}
	return nil
}

// RepairReport tells what Repair could recover.
type RepairReport struct {
	Structure bool
	// Chunks is how many chunks the repaired file has.
	Chunks int
	// Older lists chunks of which only a copy from an earlier save was readable.
	Older []DamagedChunk
	// Lost lists chunks of which nothing was readable. It is not known if the
	// list of all chunks was damaged too; ListDamaged is then set.
	Lost        []DamagedChunk
	ListDamaged bool
	// WorldDataLost is set if settings, markers and user data were lost, and
	// WorldDataOlder if they may be from an earlier save.
	WorldDataLost, WorldDataOlder bool
	// Entities is how many entities and block entities were left out because their data
	// is damaged.
	Entities int
}

// Repair writes everything that is readable in the damaged file src to the new
// file dst. src is not changed. It takes the newest readable copy of every
// chunk, which can be from an earlier save as long as the file still has it.
func Repair(src, dst string, opts ...Option) (*RepairReport, error) {
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			err = fmt.Errorf("pile: %s already exists", dst)
		}
		return nil, err
	}
	conf := newConfig(opts)
	s, err := store.OpenSalvage(src)
	if errors.Is(err, store.ErrVersion2) {
		return nil, oldVersionError(src)
	}
	if err != nil {
		return nil, fmt.Errorf("pile: repair %s: %w", src, err)
	}
	defer s.Close()
	r := &RepairReport{Structure: s.Kind == store.Structure, ListDamaged: s.Newest == nil}
	data, compressed := s.WorldData, s.Compressed
	if s.Newest != nil {
		data, compressed = s.Newest.WorldData, s.Newest.Compressed
	} else {
		r.WorldDataOlder = true
	}
	w, err := format.DecodeWorld(data, compressed, r.Structure, conf.limits)
	if err != nil {
		if r.Structure || errors.Is(err, ErrDecodeBudget) || errors.Is(err, ErrUnsupported) {
			return nil, fmt.Errorf("pile: repair %s: world data: %w", src, err)
		}
		w, r.WorldDataLost, r.WorldDataOlder = nil, true, false
	}
	reg := format.SharedRegistry(conf.blocks)
	picked, err := pick(s, reg, conf.limits, r)
	if err != nil {
		return nil, fmt.Errorf("pile: repair %s: %w", src, err)
	}
	if w == nil && !slices.ContainsFunc(picked, func(g pickedGroup) bool { return len(g.chunks) > 0 }) {
		return nil, fmt.Errorf("pile: repair %s: %w: nothing in it can be read", src, ErrCorrupt)
	}
	if r.Structure {
		return r, repairStructure(dst, w, picked, reg, conf, r)
	}
	err = create(dst, func(p *Provider) error {
		p.reg = reg
		if w != nil {
			p.settings, p.userData, p.markers, p.extra = loadSettings(w), w.UserData, w.Markers, w.Extra
		}
		return picked.each(r, reg, conf.limits, func(dimension string, c *format.Chunk) error {
			r.Chunks++
			return p.Dimension(dimension).StoreChunk(c)
		})
	}, opts...)
	return r, err
}

func repairStructure(dst string, w *format.World, picked picked, reg *format.Registry, conf config, r *RepairReport) error {
	s := &Structure{
		reg: reg, info: *w.Structure, chunks: map[chunkPos]*format.Chunk{},
		user: w.UserData, markers: w.Markers, extra: w.Extra, compression: conf.compression,
	}
	err := picked.each(r, reg, conf.limits, func(_ string, c *format.Chunk) error {
		if fits(c, w.Structure) {
			r.Chunks++
			s.chunks[chunkPos{c.X, c.Z}] = c
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.Save(dst)
}
