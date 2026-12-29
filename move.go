package pile

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/lru"
)

var (
	// ErrWouldClip is returned by MoveWorld when content would end up above or
	// below the world.
	ErrWouldClip = errors.New("pile: moving the world would cut off content above or below it")
	// ErrUnmovableUserData is returned by MoveWorld when the world has user data.
	// It may hold positions, which pile cannot see. Markers move along.
	ErrUnmovableUserData = errors.New("pile: the world has user data, which is not moved along")
)

// MoveOptions configures MoveWorld.
type MoveOptions struct {
	// Offset is added to every position. If X and Z are multiples of 16 and Y is
	// 0, whole chunks move, which is much faster.
	Offset cube.Pos
	// Clip allows content above and below the world to be cut off.
	Clip bool
	// KeepUserData moves a world that has user data, leaving it as it is.
	KeepUserData bool
	// DryRun only reports what would happen.
	DryRun bool
	// Snapshot keeps the world as it was under this name, if it is not empty.
	Snapshot string
}

// MoveReport tells what MoveWorld did.
type MoveReport struct {
	// Chunks is the number of chunks after the move.
	Chunks int
	// Markers is the number of markers, all of which moved.
	Markers int
	// The rest was above or below the world.
	ClippedBlocks        int
	ClippedBlockEntities int
	ClippedEntities      int
	ClippedUpdates       int
}

// Clipped returns how much was cut off in total.
func (r *MoveReport) Clipped() int {
	return r.ClippedBlocks + r.ClippedBlockEntities + r.ClippedEntities + r.ClippedUpdates
}

var errDryRun = errors.New("dry run")

// MoveWorld moves everything in a world: blocks, biomes, entities, markers and
// the spawn. Chunks that become empty are not stored. If it fails, the world
// stays as it was; the report is still returned if content would be cut off.
func MoveWorld(path string, o MoveOptions, opts ...Option) (*MoveReport, error) {
	if err := checkCoords("offset", o.Offset); err != nil {
		return nil, err
	}
	r := &MoveReport{}
	err := Rewrite(path, o.Snapshot, func(from, to *Provider) error {
		userData := len(from.userData) > 0
		for _, name := range from.Dimensions() {
			d := from.Dimension(name)
			m := &mover{from: d, by: o.Offset, report: r}
			move := m.chunks
			if o.Offset[0]&15 == 0 && o.Offset[2]&15 == 0 && o.Offset[1] == 0 {
				move = m.whole
			}
			err := move(func(c *format.Chunk) error {
				r.Chunks++
				userData = userData || len(c.UserData) > 0
				return to.Dimension(name).StoreChunk(c)
			})
			if err != nil {
				return err
			}
		}
		if r.Clipped() > 0 && !o.Clip {
			return ErrWouldClip
		}
		if userData && !o.KeepUserData {
			return ErrUnmovableUserData
		}
		r.Markers = len(from.markers)
		if err := to.SetAllMarkers(mapMarkers(from.markers, func(v any) any { return movePlace(v, o.Offset) })); err != nil {
			return err
		}
		to.settings.Spawn = to.settings.Spawn.Add(o.Offset)
		if o.DryRun {
			return errDryRun
		}
		return nil
	}, opts...)
	if errors.Is(err, errDryRun) {
		err = nil
	}
	if err != nil && !errors.Is(err, ErrWouldClip) && !errors.Is(err, ErrUnmovableUserData) {
		return nil, err
	}
	return r, err
}

// mover moves the chunks of a dimension.
type mover struct {
	from   *Dimension
	by     cube.Pos
	report *MoveReport
	open   *lru.Cache[chunkPos, *format.Editor]
}

func checkChunk(x, z int) error {
	if x < math.MinInt32 || x > math.MaxInt32 || z < math.MinInt32 || z > math.MaxInt32 {
		return fmt.Errorf("pile: chunk (%d,%d) is out of range", x, z)
	}
	return nil
}

// whole moves by whole chunks.
func (m *mover) whole(store func(*format.Chunk) error) error {
	for old, err := range m.from.Chunks() {
		if err != nil {
			return err
		}
		c := *old
		x, z := int(c.X)+m.by[0]>>4, int(c.Z)+m.by[2]>>4
		if err := checkChunk(x, z); err != nil {
			return err
		}
		c.X, c.Z = int32(x), int32(z)
		if c.Entities, err = moveNBT(old.Entities, func(e *format.Entity) *[]byte { return &e.NBT }, "Pos", func(data map[string]any) {
			if p, ok := entityPos(data); ok {
				setEntityPos(data, m.position(p))
			}
		}); err != nil {
			return err
		}
		if c.BlockEntities, err = moveNBT(old.BlockEntities, func(e *format.BlockEntity) *[]byte { return &e.NBT }, "pairx", func(data map[string]any) {
			movePair(data, m.column)
		}); err != nil {
			return err
		}
		if err := store(&c); err != nil {
			return err
		}
	}
	return nil
}

func (m *mover) position(p [3]float64) [3]float64 {
	return [3]float64{p[0] + float64(m.by[0]), p[1] + float64(m.by[1]), p[2] + float64(m.by[2])}
}

func (m *mover) column(x, z int) (int, int) { return x + m.by[0], z + m.by[2] }

// moveNBT returns a copy of entries, changed by f if their data has a key.
func moveNBT[T any](in []T, nbt func(*T) *[]byte, key string, f func(map[string]any)) ([]T, error) {
	out := slices.Clone(in)
	for i := range out {
		b := nbt(&out[i])
		if !bytes.Contains(*b, []byte(key)) {
			continue
		}
		data, err := format.UnmarshalNBT(*b)
		if err != nil {
			return nil, err
		}
		f(data)
		if *b, err = format.MarshalNBT(data); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// chunks moves by any number of blocks, putting every new chunk together from up
// to four old ones.
func (m *mover) chunks(store func(*format.Chunk) error) error {
	m.open = lru.New[chunkPos, *format.Editor](64, 0, nil)
	exists := map[chunkPos]bool{}
	for _, p := range m.from.Positions() {
		exists[chunkPos(p)] = true
	}
	var targets []chunkPos
	seen := map[chunkPos]bool{}
	for p := range exists {
		for _, t := range m.targets(p) {
			if err := checkChunk(t[0], t[1]); err != nil {
				return err
			}
			k := chunkPos{int32(t[0]), int32(t[1])}
			if !seen[k] {
				seen[k] = true
				targets = append(targets, k)
			}
		}
	}
	slices.SortFunc(targets, func(a, b chunkPos) int { return format.Order(a[0], a[1], b[0], b[1]) })
	for _, t := range targets {
		var parts []*format.Editor
		// The chunks that cover the corners of the new one before the move.
		x0, z0 := int(t[0])<<4-m.by[0], int(t[1])<<4-m.by[2]
		all := sources(x0, z0)
		for _, p := range all {
			if err := checkChunk(p[0], p[1]); err != nil {
				continue
			}
			k := chunkPos{int32(p[0]), int32(p[1])}
			if !exists[k] {
				continue
			}
			e, ok := m.open.Get(k)
			if !ok {
				c, err := m.from.Chunk(k[0], k[1])
				if err != nil {
					return err
				}
				if e, err = format.Edit(c, false, m.from.p.reg); err != nil {
					return err
				}
				m.open.Put(k, e)
			}
			parts = append(parts, e)
		}
		c, err := m.assemble(t, parts)
		if err != nil {
			return err
		}
		if c.Empty() && len(parts) < len(all) {
			continue // only the rim of a chunk, with nothing on it
		}
		if err := store(c); err != nil {
			return err
		}
	}
	return nil
}

// targets returns the chunks that the blocks of a chunk move to.
func (m *mover) targets(p chunkPos) [][2]int {
	return sources(int(p[0])<<4+m.by[0], int(p[1])<<4+m.by[2])
}

// sources returns the chunks that an area of 16 by 16 blocks touches.
func sources(x, z int) [][2]int {
	out := [][2]int{{x >> 4, z >> 4}}
	if x&15 != 0 {
		out = append(out, [2]int{x>>4 + 1, z >> 4})
	}
	if z&15 != 0 {
		out = append(out, [2]int{x >> 4, z>>4 + 1})
	}
	if x&15 != 0 && z&15 != 0 {
		out = append(out, [2]int{x>>4 + 1, z>>4 + 1})
	}
	return out
}

// assemble makes the chunk at t from the chunks that move onto it.
func (m *mover) assemble(t chunkPos, parts []*format.Editor) (*format.Chunk, error) {
	reg := m.from.p.reg
	first := parts[0].Edited()
	lo, hi := first.MinSection, first.MinSection+first.Sections
	for _, p := range parts {
		c := p.Edited()
		lo, hi = min(lo, c.MinSection), max(hi, c.MinSection+c.Sections)
	}
	to := format.NewEditor(t[0], t[1], lo, hi-lo, reg)
	out := to.Edited()
	for _, p := range parts {
		out.Tick = max(out.Tick, p.Edited().Tick)
	}
	for _, part := range parts {
		c := part.Edited()
		out.LegacyStates = out.LegacyStates || c.LegacyStates
		ox, oz := int(c.X)<<4+m.by[0], int(c.Z)<<4+m.by[2] // where the chunk moves to
		tx, tz := int(t[0])<<4, int(t[1])<<4
		inside := func(x, z int) bool { return x>>4 == int(t[0]) && z>>4 == int(t[1]) }
		layers := part.Layers()
		for wx := max(ox, tx); wx <= min(ox, tx)+15; wx++ {
			for wz := max(oz, tz); wz <= min(oz, tz)+15; wz++ {
				x, z := uint8(wx-ox), uint8(wz-oz)
				for y := c.MinSection << 4; y < (c.MinSection+c.Sections)<<4; y++ {
					wy := y + m.by[1]
					ok := to.Contains(wy)
					for l := range layers {
						s := part.Block(x, y, z, uint8(l))
						if s == reg.Air() {
							continue
						}
						if !ok {
							m.report.ClippedBlocks++
							continue
						}
						to.SetBlock(uint8(wx&15), wy, uint8(wz&15), uint8(l), s)
					}
					if b := part.Biome(x, y, z); b != nil && ok {
						to.SetBiome(uint8(wx&15), wy, uint8(wz&15), b)
					}
				}
			}
		}
		for _, e := range c.BlockEntities {
			wx, wz := ox+int(e.X), oz+int(e.Z)
			if !inside(wx, wz) {
				continue
			}
			if !to.Contains(int(e.Y) + m.by[1]) {
				m.report.ClippedBlockEntities++
				continue
			}
			data, err := format.UnmarshalNBT(e.NBT)
			if err != nil {
				return nil, err
			}
			movePair(data, m.column)
			to.SetBlockEntity(uint8(wx&15), int(e.Y)+m.by[1], uint8(wz&15), data)
		}
		for _, u := range c.Updates {
			wx, wz := ox+int(u.X), oz+int(u.Z)
			if !inside(wx, wz) {
				continue
			}
			if !to.Contains(int(u.Y) + m.by[1]) {
				m.report.ClippedUpdates++
				continue
			}
			u.X, u.Z, u.Y = uint8(wx&15), uint8(wz&15), u.Y+int32(m.by[1])
			u.Tick += out.Tick - c.Tick // the chunks may have different clocks
			out.Updates = append(out.Updates, u)
		}
		for _, e := range c.Entities {
			data, err := format.UnmarshalNBT(e.NBT)
			if err != nil {
				return nil, err
			}
			at := chunkPos{int32(ox >> 4), int32(oz >> 4)}
			if p, ok := entityPos(data); ok {
				was := int(math.Floor(p[1])) >> 4
				p = m.position(p)
				// An entity may have strayed from its chunk. It then goes with it.
				if n := chunkOf(p); slices.Contains(sources(ox, oz), [2]int{int(n[0]), int(n[1])}) {
					at = n
				}
				// One that was above or below the world before may stay there.
				if y := int(math.Floor(p[1])); (y>>4 >= hi || y>>4 < lo) && was < hi && was >= lo {
					if at == t {
						m.report.ClippedEntities++
					}
					continue
				}
				setEntityPos(data, p)
			}
			if at == t {
				addEntity(to, e.ID, data)
			}
		}
		if ox>>4 == int(t[0]) && oz>>4 == int(t[1]) {
			out.UserData = c.UserData
		}
	}
	return to.Chunk()
}
