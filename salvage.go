package pile

import (
	"errors"
	"slices"

	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/store"
)

// place is a chunk position in a dimension.
type place struct {
	dimension string
	pos       chunkPos
}

// picked tells for groups of a damaged file which chunks to take from them.
type picked []pickedGroup

type pickedGroup struct {
	group  store.Group
	chunks map[chunkPos]bool
}

// readable decodes a group of a damaged file. It returns nil if that is not
// possible.
func readable(g store.Group, structure bool, reg *format.Registry, lim format.Limits) (*format.Group, error) {
	g.Cells = nil // believe the group itself
	d, err := decodeGroup(&g, structure, reg, lim)
	if errors.Is(err, ErrCorrupt) || errors.Is(err, ErrUnsupported) {
		return nil, nil
	}
	return d, err
}

// pick chooses the newest readable copy of every chunk.
func pick(s *store.Salvage, reg *format.Registry, lim format.Limits, r *RepairReport) (picked, error) {
	structure := s.Kind == store.Structure
	// The chunks of the newest save, and the offset of the group they should be
	// in.
	type entry struct{ offset int64 }
	listed := map[place]entry{}
	if s.Newest != nil && !s.Newest.Single {
		for _, g := range s.Newest.Groups {
			for _, c := range g.Cells {
				c.Each(func(x, z int32) { listed[place{g.Dimension, chunkPos{x, z}}] = entry{g.Offset} })
			}
		}
	}
	found := map[place]int{} // the index in groups
	for i, g := range s.Groups {
		d, err := readable(g, structure, reg, lim)
		if err != nil {
			return nil, err
		}
		if d == nil {
			continue
		}
		for _, c := range d.Chunks {
			at := place{d.Dimension, chunkPos{c.X, c.Z}}
			if s.Newest != nil && !s.Newest.Single {
				// Not chunks that were deleted, or stored by a save that was not
				// finished.
				if e, ok := listed[at]; !ok || g.Offset > e.offset {
					continue
				}
			}
			found[at] = i // later groups are newer
		}
	}
	out := make(picked, len(s.Groups))
	for i, g := range s.Groups {
		out[i] = pickedGroup{group: g, chunks: map[chunkPos]bool{}}
	}
	for at, i := range found {
		out[i].chunks[at.pos] = true
		if e, ok := listed[at]; ok && s.Groups[i].Offset != e.offset {
			r.Older = append(r.Older, DamagedChunk{at.dimension, at.pos[0], at.pos[1]})
		}
	}
	for at := range listed {
		if _, ok := found[at]; !ok {
			r.Lost = append(r.Lost, DamagedChunk{at.dimension, at.pos[0], at.pos[1]})
		}
	}
	for _, l := range [][]DamagedChunk{r.Older, r.Lost} {
		slices.SortFunc(l, func(a, b DamagedChunk) int {
			if c := compareDimensions(a.Dimension, b.Dimension); c != 0 {
				return c
			}
			return format.Order(a.X, a.Z, b.X, b.Z)
		})
	}
	return out, nil
}

// each calls f for all picked chunks. Entities whose data is damaged are left
// out.
func (p picked) each(r *RepairReport, reg *format.Registry, lim format.Limits, f func(dimension string, c *format.Chunk) error) error {
	for _, g := range p {
		if len(g.chunks) == 0 {
			continue
		}
		d, err := readable(g.group, r.Structure, reg, lim)
		if err != nil {
			return err
		}
		if d == nil {
			return errors.New("the file changed while it was read")
		}
		for _, c := range d.Chunks {
			if !g.chunks[chunkPos{c.X, c.Z}] {
				continue
			}
			if checkChunkData(c) != nil {
				n := *c
				n.BlockEntities = slices.DeleteFunc(slices.Clone(c.BlockEntities), func(e format.BlockEntity) bool {
					_, err := format.UnmarshalNBT(e.NBT)
					return err != nil
				})
				n.Entities = slices.DeleteFunc(slices.Clone(c.Entities), func(e format.Entity) bool {
					_, err := format.UnmarshalNBT(e.NBT)
					return err != nil
				})
				r.Entities += len(c.Entities) + len(c.BlockEntities) - len(n.Entities) - len(n.BlockEntities)
				c = &n
			}
			if err := f(d.Dimension, c); err != nil {
				return err
			}
		}
	}
	return nil
}
