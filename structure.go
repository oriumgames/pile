package pile

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/store"
)

// Structure is an area of blocks that can be pasted into worlds, with what is in
// chests, entities and markers. A position in it can also hold nothing, which
// leaves what is already there when the structure is pasted, where air removes
// it.
//
// It implements world.Structure, so tx.BuildStructure places it in a running
// world, without entities. A Structure may be used by many goroutines, but not
// while it is changed.
type Structure struct {
	reg     *format.Registry
	info    format.StructureInfo
	chunks  map[chunkPos]*format.Chunk // those with content
	user    []byte
	markers []Marker
	extra   []format.Part

	skipAir     bool
	ignore      []*format.State
	limits      format.Limits
	compression CompressionLevel
}

var _ world.Structure = (*Structure)(nil)

// StructureOption configures a Structure.
type StructureOption func(*structureConfig)

type structureConfig struct {
	blocks  world.BlockRegistry
	skipAir bool
	ignore  []world.Block
	limits  format.Limits
	level   CompressionLevel
}

// SkipAir treats all air in the structure as nothing when it is pasted.
// ExtractStructure stores no air then, so it also holds for the saved file.
func SkipAir() StructureOption { return func(c *structureConfig) { c.skipAir = true } }

// Ignore makes ExtractStructure put nothing where the world has one of the
// blocks, whatever their other layers hold. Mark positions to leave alone with a
// block you do not use otherwise.
func Ignore(blocks ...world.Block) StructureOption {
	return func(c *structureConfig) { c.ignore = append(c.ignore, blocks...) }
}

// StructureRegistry sets the block registry. The default is
// world.DefaultBlockRegistry. ExtractStructure uses that of the world.
func StructureRegistry(reg world.BlockRegistry) StructureOption {
	return func(c *structureConfig) {
		if reg != nil {
			c.blocks = reg
		}
	}
}

// StructureMaxDecodedBytes refuses structures that would take more than n bytes
// of memory. Set it to load files from people you do not trust. It is
// MaxDecodedBytes for structures, but applies to the whole file, and counts at
// least one byte for every block of the size, also where it is air.
func StructureMaxDecodedBytes(n int64) StructureOption {
	return func(c *structureConfig) { c.limits.MaxBytes = max(0, n) }
}

// StructureCompression sets how hard Save and Bytes compress.
func StructureCompression(level CompressionLevel) StructureOption {
	return func(c *structureConfig) { c.level = level }
}

// NewStructure returns a structure of the given size in blocks. It holds nothing
// anywhere, so only what you set is pasted.
func NewStructure(size [3]int, opts ...StructureOption) (*Structure, error) {
	s, err := newStructure(size, nil, opts)
	if err != nil {
		return nil, err
	}
	return s, s.clear()
}

// clear makes the whole structure hold nothing.
func (s *Structure) clear() error {
	for x := int32(0); x<<4 < s.info.Size[0]; x++ {
		for z := int32(0); z<<4 < s.info.Size[2]; z++ {
			e := format.NewStructureEditor(x, z, s.info.Sections(), s.reg)
			for sec := range s.info.Sections() {
				if err := e.SetSection(format.Storage{Section: sec}, []*format.State{format.Nothing}, nil); err != nil {
					return err
				}
			}
			if err := s.finish(chunkPos{x, z}, e); err != nil {
				return err
			}
		}
	}
	return nil
}

func newStructure(size [3]int, reg *format.Registry, opts []StructureOption) (*Structure, error) {
	conf := structureConfig{blocks: world.DefaultBlockRegistry}
	for _, o := range opts {
		o(&conf)
	}
	if reg == nil {
		reg = format.SharedRegistry(conf.blocks)
	}
	s := &Structure{
		reg: reg, chunks: map[chunkPos]*format.Chunk{},
		skipAir: conf.skipAir, limits: conf.limits, compression: conf.level,
	}
	for _, b := range conf.ignore {
		st, err := reg.ByRuntimeID(reg.Blocks().BlockRuntimeID(b))
		if err != nil {
			return nil, err
		}
		s.ignore = append(s.ignore, st)
	}
	for i, n := range size {
		limit := format.MaxStructureSide
		if i == 1 {
			limit = format.MaxStructureHeight
		}
		if n < 1 || n > limit {
			return nil, fmt.Errorf("pile: a structure of %d by %d by %d blocks; at most %d by %d by %d are possible",
				size[0], size[1], size[2], format.MaxStructureSide, format.MaxStructureHeight, format.MaxStructureSide)
		}
		s.info.Size[i] = int32(n)
	}
	return s, nil
}

// LoadStructure reads a structure from a file.
func LoadStructure(path string, opts ...StructureOption) (*Structure, error) {
	s, err := newStructure([3]int{1, 1, 1}, nil, opts)
	if err != nil {
		return nil, err
	}
	f, err := openStore(path, store.Structure, s.limits)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := s.load(f); err != nil {
		return nil, fmt.Errorf("pile: load structure %s: %w", path, err)
	}
	return s, nil
}

// LoadStructureBytes reads a structure from the content of a file. b must not be
// changed afterwards.
func LoadStructureBytes(b []byte, opts ...StructureOption) (*Structure, error) {
	s, err := newStructure([3]int{1, 1, 1}, nil, opts)
	if err != nil {
		return nil, err
	}
	f, err := store.OpenBytes(b, s.limits)
	if err == nil {
		err = checkKind(f, store.Structure)
	}
	if errors.Is(err, store.ErrVersion2) {
		return nil, ErrOldVersion
	}
	if err != nil {
		return nil, err
	}
	if err := s.load(f); err != nil {
		return nil, fmt.Errorf("pile: load structure: %w", err)
	}
	return s, nil
}

func (s *Structure) load(f *store.File) error {
	w, err := format.DecodeWorld(f.WorldData, f.Compressed, true, s.limits)
	if err != nil {
		return err
	}
	s.info, s.user, s.markers, s.extra = *w.Structure, w.UserData, w.Markers, w.Extra
	left := s.limits.MaxBytes
	// Chunks that are not in the file are air, and take their time when the
	// structure is pasted. So a tiny file can be a very large structure.
	columns := (int64(s.info.Size[0]+15) >> 4) * (int64(s.info.Size[2]+15) >> 4)
	if left > 0 && columns*int64(s.info.Sections())*format.SectionSize > left {
		return fmt.Errorf("%w: a structure of %d by %d by %d blocks", ErrDecodeBudget, s.info.Size[0], s.info.Size[1], s.info.Size[2])
	}
	return inOrder(f.Groups, func(g store.Group) (*format.Group, error) {
		d, err := decodeGroup(&g, true, s.reg, s.limits)
		if err != nil {
			return nil, err
		}
		if g.Cells != nil {
			listed := map[chunkPos]bool{}
			for _, c := range g.Cells {
				c.Each(func(x, z int32) { listed[chunkPos{x, z}] = true })
			}
			d.Chunks = slices.DeleteFunc(d.Chunks, func(c *format.Chunk) bool { return !listed[chunkPos{c.X, c.Z}] })
			if len(d.Chunks) != len(listed) {
				return nil, fmt.Errorf("%w: a group does not hold the chunks listed in it", ErrCorrupt)
			}
		}
		return d, nil
	}, func(d *format.Group) error {
		if s.limits.MaxBytes > 0 {
			if left -= int64(d.Size); left < 0 {
				return ErrDecodeBudget
			}
		}
		for _, c := range d.Chunks {
			if c.MinSection != 0 || c.Sections != s.info.Sections() || c.X < 0 || c.Z < 0 || c.X<<4 >= s.info.Size[0] || c.Z<<4 >= s.info.Size[2] {
				return fmt.Errorf("%w: a chunk lies outside of the structure", ErrCorrupt)
			}
			s.chunks[chunkPos{c.X, c.Z}] = c
		}
		return nil
	})
}

// Save writes the structure to a file.
//
// It does not replace a world.
func (s *Structure) Save(path string) error {
	path = followLink(path)
	if kind, ok := store.KindOf(path); ok && kind == store.World {
		return fmt.Errorf("pile: save structure %s: %w: there is a world", path, ErrWrongKind)
	}
	f, err := s.write(path)
	if err != nil {
		return fmt.Errorf("pile: save structure %s: %w", path, err)
	}
	return f.Close()
}

// Bytes returns the content of a file with the structure.
func (s *Structure) Bytes() ([]byte, error) {
	f, err := s.write("")
	if err != nil {
		return nil, fmt.Errorf("pile: encode structure: %w", err)
	}
	return f.Bytes(), nil
}

func (s *Structure) write(path string) (*store.File, error) {
	w, err := store.Create(path, store.Structure)
	if err != nil {
		if w != nil {
			w.Abort()
		}
		return nil, err
	}
	f, err := func() (*store.File, error) {
		positions := make([]chunkPos, 0, len(s.chunks))
		for pos := range s.chunks {
			positions = append(positions, pos)
		}
		err := inOrder(format.PlanGroups(positions), func(positions []chunkPos) ([]encoded, error) {
			chunks := make([]*format.Chunk, len(positions))
			for i, pos := range positions {
				chunks[i] = s.chunks[pos]
			}
			var out []encoded
			for _, g := range format.SplitGroup(chunks) {
				e, bad := encodeGroups("", g, s.compression)
				if len(bad) > 0 {
					return nil, bad[0].err
				}
				out = append(out, e...)
			}
			return out, nil
		}, func(groups []encoded) error {
			for _, g := range groups {
				if err := w.Add(g.stored, g.compressed, "", g.cells); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		info := s.info
		stored, compressed, err := format.EncodeWorld(&format.World{
			UserData: s.user, Markers: s.markers, Structure: &info, Extra: s.extra,
		}, s.compression)
		if err != nil {
			return nil, err
		}
		if err := w.Prepare(stored, compressed); err != nil {
			return nil, err
		}
		return w.Commit()
	}()
	if err != nil {
		w.Abort()
		return nil, err
	}
	return f, w.SyncDir()
}

// Dimensions returns the size of the structure in blocks.
func (s *Structure) Dimensions() [3]int {
	return [3]int{int(s.info.Size[0]), int(s.info.Size[1]), int(s.info.Size[2])}
}

// Origin returns the offset from the position the structure is pasted at to its
// lowest corner.
func (s *Structure) Origin() cube.Pos {
	return cube.Pos{int(s.info.Origin[0]), int(s.info.Origin[1]), int(s.info.Origin[2])}
}

// SetOrigin sets the offset from the position the structure is pasted at to its
// lowest corner. To paste a tree by its trunk, use minus the trunk's position in
// the structure.
func (s *Structure) SetOrigin(o cube.Pos) error {
	for i, v := range o {
		if v < math.MinInt32 || v > math.MaxInt32 {
			return fmt.Errorf("pile: the origin %v is out of range", o)
		}
		s.info.Origin[i] = int32(v)
	}
	return nil
}

// UserData returns a copy of the data your program stored with the structure.
func (s *Structure) UserData() []byte { return cloneBytes(s.user) }

// SetUserData stores data of your program with the structure.
func (s *Structure) SetUserData(b []byte) { s.user = cloneBytes(b) }

// AllMarkers returns the markers as they are stored, in order. Their positions
// count from the lowest corner of the structure. They are shared and must not be
// changed.
func (s *Structure) AllMarkers() []Marker { return slices.Clip(s.markers) }

// SetAllMarkers replaces all markers. They must not be changed afterwards.
func (s *Structure) SetAllMarkers(markers []Marker) error {
	markers = slices.Clone(markers)
	return s.editMarkers(func([]Marker) []Marker { return markers })
}

func (s *Structure) markerDimension() (string, error) { return "", nil }

func (s *Structure) editMarkers(f func([]Marker) []Marker) error {
	markers := f(s.markers)
	if err := format.CheckMarkers(markers, true); err != nil {
		return fmt.Errorf("pile: %w", err)
	}
	s.markers = markers
	return nil
}

func (s *Structure) contains(x, y, z int) bool {
	return x >= 0 && y >= 0 && z >= 0 && x < int(s.info.Size[0]) && y < int(s.info.Size[1]) && z < int(s.info.Size[2])
}

// Registry returns the registry that the states of the structure belong to.
func (s *Structure) Registry() *format.Registry { return s.reg }

// Chunks returns the chunks of the structure that hold anything, in order. They
// are shared and must not be changed. Chunk 0,0 starts at the lowest corner.
func (s *Structure) Chunks() []*format.Chunk {
	out := make([]*format.Chunk, 0, len(s.chunks))
	for _, c := range s.chunks {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b *format.Chunk) int { return format.Order(a.X, a.Z, b.X, b.Z) })
	return out
}

// State returns the state at a position on a layer: 0 for blocks and 1 for the
// water in them. It is format.Nothing if the structure has nothing there.
func (s *Structure) State(x, y, z int, layer uint8) *format.State {
	if !s.contains(x, y, z) {
		return format.Nothing
	}
	c := s.chunks[chunkPos{int32(x >> 4), int32(z >> 4)}]
	if c == nil {
		return s.reg.Air()
	}
	return c.Block(uint8(x&15), y, uint8(z&15), layer, s.reg)
}

// At returns the block and the liquid at a position, for tx.BuildStructure. It
// returns a nil block where the structure has nothing. Dragonfly keeps the block
// that is there then, but takes away its water.
//
// tx.BuildStructure puts the lowest corner at the position it is given. To place
// a structure like PasteInto does, give it pos.Add(s.Origin()).
func (s *Structure) At(x, y, z int, _ func(x, y, z int) world.Block) (world.Block, world.Liquid) {
	state := s.State(x, y, z, 0)
	if state == format.Nothing {
		return nil, nil
	}
	reg := s.reg.Blocks()
	var liquid world.Liquid
	if l := s.State(x, y, z, 1); !l.IsAir() {
		if rid, ok := l.RuntimeID(); ok {
			b, _ := reg.BlockByRuntimeID(rid)
			liquid, _ = b.(world.Liquid)
		}
	}
	if state.IsAir() {
		if s.skipAir {
			return nil, liquid
		}
		return reg.Air(), liquid
	}
	rid, ok := state.RuntimeID()
	if !ok {
		// The server does not know this block. Air would dig a hole.
		return nil, liquid
	}
	b, ok := reg.BlockByRuntimeID(rid)
	if !ok {
		return nil, liquid
	}
	if n, ok := b.(world.NBTer); ok {
		if data := s.blockEntity(x, y, z); data != nil {
			// The other half of a double chest is not where the structure had it.
			delete(data, "pairx")
			delete(data, "pairz")
			if withData, ok := n.DecodeNBT(data).(world.Block); ok {
				b = withData
			}
		}
	}
	return b, liquid
}

// blockEntity returns the data of the block at a position, or nil.
func (s *Structure) blockEntity(x, y, z int) map[string]any {
	c := s.chunks[chunkPos{int32(x >> 4), int32(z >> 4)}]
	if c == nil {
		return nil
	}
	for _, e := range c.BlockEntities {
		if int(e.X) == x&15 && int(e.Y) == y && int(e.Z) == z&15 {
			data, err := format.UnmarshalNBT(e.NBT)
			if err != nil {
				return nil
			}
			return data
		}
	}
	return nil
}

// SetBlock changes the block at a position, and removes any water in it.
// Positions outside of the structure are ignored.
func (s *Structure) SetBlock(pos cube.Pos, b world.Block) error {
	state, err := s.reg.ByRuntimeID(s.reg.Blocks().BlockRuntimeID(b))
	if err != nil {
		return err
	}
	var data map[string]any
	if n, ok := b.(world.NBTer); ok {
		data = n.EncodeNBT()
	}
	return s.set(pos, state, data)
}

// SetNothing makes a position hold nothing: pasting the structure then leaves
// what is already there.
func (s *Structure) SetNothing(pos cube.Pos) error { return s.set(pos, format.Nothing, nil) }

func (s *Structure) set(pos cube.Pos, state *format.State, data map[string]any) error {
	if !s.contains(pos[0], pos[1], pos[2]) {
		return nil
	}
	k := chunkPos{int32(pos[0] >> 4), int32(pos[2] >> 4)}
	e, err := s.edit(k)
	if err != nil {
		return err
	}
	x, z := uint8(pos[0]&15), uint8(pos[2]&15)
	for l := range max(1, e.Layers()) {
		e.SetBlock(x, pos[1], z, uint8(l), s.reg.Air())
	}
	e.SetBlock(x, pos[1], z, 0, state)
	e.SetBlockEntity(x, pos[1], z, data)
	return s.finish(k, e)
}

// edit returns an editor for a chunk of the structure.
func (s *Structure) edit(pos chunkPos) (*format.Editor, error) {
	if c := s.chunks[pos]; c != nil {
		return format.Edit(c, true, s.reg)
	}
	return format.NewStructureEditor(pos[0], pos[1], s.info.Sections(), s.reg), nil
}

func (s *Structure) finish(pos chunkPos, e *format.Editor) error {
	c, err := e.Chunk()
	if err != nil {
		return err
	}
	if delete(s.chunks, pos); !c.Empty() {
		s.chunks[pos] = c
	}
	return nil
}

// editors holds the chunks that are being changed.
type editors struct {
	m     map[chunkPos]*format.Editor
	order []chunkPos
	open  func(chunkPos) (*format.Editor, error)

	lastPos chunkPos
	last    *format.Editor
}

func newEditors(open func(chunkPos) (*format.Editor, error)) *editors {
	return &editors{m: map[chunkPos]*format.Editor{}, open: open}
}

// at returns the editor of the chunk that holds a block.
func (e *editors) at(x, z int) (*format.Editor, error) {
	pos := chunkPos{int32(x >> 4), int32(z >> 4)}
	if e.last != nil && e.lastPos == pos {
		return e.last, nil
	}
	ed := e.m[pos]
	if ed == nil {
		var err error
		if ed, err = e.open(pos); err != nil {
			return nil, err
		}
		e.m[pos] = ed
		e.order = append(e.order, pos)
	}
	e.lastPos, e.last = pos, ed
	return ed, nil
}

// maxCoord bounds block coordinates, so that every chunk has a position.
const maxCoord = 1<<35 - 1

func checkCoords(what string, p cube.Pos) error {
	for _, v := range p {
		if int64(v) < -maxCoord-1 || int64(v) > maxCoord {
			return fmt.Errorf("pile: %s %v is out of range", what, p)
		}
	}
	return nil
}

// ExtractStructure copies an area of a world, both corners included, with block
// entities, entities, and the markers whose positions all lie in the area.
// Chunks that are not stored count as air. Biomes and scheduled updates are not
// copied.
func ExtractStructure(p *Provider, dim world.Dimension, lo, hi cube.Pos, opts ...StructureOption) (*Structure, error) {
	d := p.In(dim)
	if d.err != nil {
		return nil, d.err
	}
	return d.Extract(lo, hi, opts...)
}

// Extract is ExtractStructure for a dimension.
func (d *Dimension) Extract(lo, hi cube.Pos, opts ...StructureOption) (*Structure, error) {
	if d.err != nil {
		return nil, d.err
	}
	for _, p := range []cube.Pos{lo, hi} {
		if err := checkCoords("corner", p); err != nil {
			return nil, err
		}
	}
	size := [3]int{hi[0] - lo[0] + 1, hi[1] - lo[1] + 1, hi[2] - lo[2] + 1}
	s, err := newStructure(size, d.p.reg, opts)
	if err != nil {
		return nil, err
	}
	if s.skipAir {
		s.ignore = append(s.ignore, s.reg.Air())
	}
	if slices.ContainsFunc(s.ignore, (*format.State).IsAir) {
		// Air is not stored, so all that is not something else is air.
		if err := s.clear(); err != nil {
			return nil, err
		}
	}
	out := newEditors(s.edit)
	for cx := lo[0] >> 4; cx <= hi[0]>>4; cx++ {
		for cz := lo[2] >> 4; cz <= hi[2]>>4; cz++ {
			c, err := d.Chunk(int32(cx), int32(cz))
			if errors.Is(err, ErrNotFound) {
				continue
			} else if err != nil {
				return nil, err
			}
			if err := s.extractChunk(out, c, lo, hi); err != nil {
				return nil, err
			}
		}
	}
	for _, pos := range out.order {
		if err := s.finish(pos, out.m[pos]); err != nil {
			return nil, err
		}
	}
	for _, m := range d.AllMarkers() {
		if placesInside(m.Value, lo, hi) {
			m.Dimension = ""
			s.markers = append(s.markers, m)
		}
	}
	s.markers = mapMarkers(s.markers, func(v any) any { return movePlace(v, cube.Pos{-lo[0], -lo[1], -lo[2]}) })
	return s, nil
}

func (s *Structure) extractChunk(out *editors, c *format.Chunk, lo, hi cube.Pos) error {
	src, err := format.Edit(c, false, s.reg)
	if err != nil {
		return err
	}
	ox, oz := int(c.X)<<4, int(c.Z)<<4
	x0, x1 := max(ox, lo[0]), min(ox+15, hi[0])
	z0, z1 := max(oz, lo[2]), min(oz+15, hi[2])
	y0, y1 := max(c.MinSection<<4, lo[1]), min((c.MinSection+c.Sections)<<4-1, hi[1])
	for _, st := range c.Blocks.Storages {
		for x := x0; x <= x1; x++ {
			for z := z0; z <= z1; z++ {
				var to *format.Editor
				for y := max(y0, st.Section<<4); y <= min(y1, st.Section<<4+15); y++ {
					state := src.Block(uint8(x&15), y, uint8(z&15), st.Layer)
					if state == s.reg.Air() {
						continue
					}
					if st.Layer == 0 && slices.ContainsFunc(s.ignore, state.Same) {
						state = format.Nothing
					}
					if to == nil {
						if to, err = out.at(x-lo[0], z-lo[2]); err != nil {
							return err
						}
					}
					to.SetBlock(uint8((x-lo[0])&15), y-lo[1], uint8((z-lo[2])&15), st.Layer, state)
				}
			}
		}
	}
	for _, e := range c.BlockEntities {
		x, y, z := ox|int(e.X), int(e.Y), oz|int(e.Z)
		if x < x0 || x > x1 || y < y0 || y > y1 || z < z0 || z > z1 {
			continue
		}
		data, err := format.UnmarshalNBT(e.NBT)
		if err != nil {
			return fmt.Errorf("pile: chunk (%d,%d): %w", c.X, c.Z, err)
		}
		movePair(data, func(x, z int) (int, int) { return x - lo[0], z - lo[2] })
		to, err := out.at(x-lo[0], z-lo[2])
		if err != nil {
			return err
		}
		if to.Block(uint8((x-lo[0])&15), y-lo[1], uint8((z-lo[2])&15), 0) != format.Nothing {
			to.SetBlockEntity(uint8((x-lo[0])&15), y-lo[1], uint8((z-lo[2])&15), data)
		}
	}
	for _, e := range c.Entities {
		data, err := format.UnmarshalNBT(e.NBT)
		if err != nil {
			return fmt.Errorf("pile: chunk (%d,%d): %w", c.X, c.Z, err)
		}
		pos, ok := entityPos(data)
		if !ok {
			continue
		}
		in := true
		for i := range 3 {
			in = in && pos[i] >= float64(lo[i]) && pos[i] < float64(hi[i]+1)
			pos[i] -= float64(lo[i])
		}
		if !in {
			continue
		}
		setEntityPos(data, pos)
		to, err := out.at(int(pos[0]), int(pos[2]))
		if err != nil {
			return err
		}
		addEntity(to, e.ID, data)
	}
	return nil
}

// PasteInto writes the structure into a stored world, at a position plus the
// structure's origin. Its markers are added to those of the world. What lies
// above or below the dimension is left out.
//
// Do not use it on the world of a running server: dragonfly keeps loaded chunks
// in memory and writes them over the change. Use tx.BuildStructure there.
func (s *Structure) PasteInto(p *Provider, dim world.Dimension, at cube.Pos) error {
	d := p.In(dim)
	if d.err != nil {
		return d.err
	}
	r := dim.Range()
	return d.paste(s, at, r[0]>>4, (r[1]-r[0]+1)>>4)
}

// Paste is PasteInto for a dimension. A chunk that does not exist yet gets the
// height of the others, so there must be at least one.
func (d *Dimension) Paste(s *Structure, at cube.Pos) error {
	if d.err != nil {
		return d.err
	}
	if dim, ok := DimensionByName(d.name); ok {
		return s.PasteInto(d.p, dim, at)
	}
	for _, pos := range d.Positions() {
		c, err := d.Chunk(pos[0], pos[1])
		if err != nil {
			return err
		}
		return d.paste(s, at, c.MinSection, c.Sections)
	}
	return fmt.Errorf("pile: the height of dimension %s is not known", d.name)
}

func (d *Dimension) paste(s *Structure, at cube.Pos, minSection, sections int) error {
	if d.p.conf.readOnly {
		return ErrReadOnly
	}
	if err := checkCoords("position", at); err != nil {
		return err
	}
	base := at.Add(s.Origin())
	if err := errors.Join(checkCoords("position", base), checkCoords("position", base.Add(s.Dimensions()).Sub(cube.Pos{1, 1, 1}))); err != nil {
		return err
	}
	world := newEditors(func(pos chunkPos) (*format.Editor, error) {
		c, err := d.Chunk(pos[0], pos[1])
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		return d.p.editor(c, pos, minSection, sections)
	})
	state := s.translator(d.p.reg)
	size := s.info.Size
	for cx := int32(0); cx<<4 < size[0]; cx++ {
		for cz := int32(0); cz<<4 < size[2]; cz++ {
			if err := s.pasteChunk(world, chunkPos{cx, cz}, base, state); err != nil {
				return err
			}
		}
	}
	for _, pos := range world.order {
		c, err := world.m[pos].Chunk()
		if err != nil {
			return err
		}
		if err := d.StoreChunk(c); err != nil {
			return err
		}
	}
	if len(s.markers) == 0 {
		return nil
	}
	markers := mapMarkers(s.markers, func(v any) any { return movePlace(v, base) })
	for i := range markers {
		markers[i].Dimension = d.name
	}
	return d.editMarkers(func(old []Marker) []Marker { return slices.Concat(old, markers) })
}

// translator returns a function that gives a state of the structure in another
// registry.
func (s *Structure) translator(to *format.Registry) func(*format.State) (*format.State, error) {
	if to == s.reg {
		return func(st *format.State) (*format.State, error) { return st, nil }
	}
	known := map[*format.State]*format.State{s.reg.Air(): to.Air()}
	return func(st *format.State) (*format.State, error) {
		n := known[st]
		if n == nil {
			var err error
			if n, err = to.State(st.Name, st.Properties, st.Version); err != nil {
				return nil, err
			}
			known[st] = n
		}
		return n, nil
	}
}

func (s *Structure) pasteChunk(world *editors, pos chunkPos, base cube.Pos, translate func(*format.State) (*format.State, error)) error {
	src, err := s.edit(pos)
	if err != nil {
		return err
	}
	layers := max(1, src.Layers())
	air := s.reg.Air()
	ox, oz := int(pos[0])<<4, int(pos[1])<<4
	// owned reports whether the structure decides what is at a position.
	owned := func(x, y, z int) bool {
		b := src.Block(uint8(x&15), y, uint8(z&15), 0)
		if b == format.Nothing {
			return false
		}
		if !s.skipAir || b != air {
			return true
		}
		for l := 1; l < layers; l++ {
			if src.Block(uint8(x&15), y, uint8(z&15), uint8(l)) != air {
				return true
			}
		}
		return false
	}
	for x := ox; x < min(ox+16, int(s.info.Size[0])); x++ {
		for z := oz; z < min(oz+16, int(s.info.Size[2])); z++ {
			// The chunk is only opened if the structure changes it.
			var to *format.Editor
			wx, wz := base[0]+x, base[2]+z
			lx, lz := uint8(wx&15), uint8(wz&15)
			n := 0
			for y := range int(s.info.Size[1]) {
				if !owned(x, y, z) {
					continue
				}
				if to == nil {
					if to, err = world.at(wx, wz); err != nil {
						return err
					}
					n = max(layers, to.Layers())
				}
				wy := base[1] + y
				if !to.Contains(wy) {
					continue
				}
				for l := range n {
					st, err := translate(src.Block(uint8(x&15), y, uint8(z&15), uint8(l)))
					if err != nil {
						return err
					}
					to.SetBlock(lx, wy, lz, uint8(l), st)
				}
			}
			if to == nil {
				continue
			}
			c := to.Edited()
			c.BlockEntities = slices.DeleteFunc(c.BlockEntities, func(e format.BlockEntity) bool {
				y := int(e.Y) - base[1]
				return e.X == lx && e.Z == lz && y >= 0 && y < int(s.info.Size[1]) && owned(x, y, z)
			})
			// Updates of blocks that are no longer there.
			c.Updates = slices.DeleteFunc(c.Updates, func(u format.Update) bool {
				y := int(u.Y) - base[1]
				return u.X == lx && u.Z == lz && y >= 0 && y < int(s.info.Size[1]) && owned(x, y, z)
			})
		}
	}
	from := src.Edited()
	for _, e := range from.BlockEntities {
		wx, wy, wz := base[0]+ox+int(e.X), base[1]+int(e.Y), base[2]+oz+int(e.Z)
		data, err := format.UnmarshalNBT(e.NBT)
		if err != nil {
			return err
		}
		movePair(data, func(x, z int) (int, int) { return x + base[0], z + base[2] })
		to, err := world.at(wx, wz)
		if err != nil {
			return err
		}
		if to.Contains(wy) {
			to.SetBlockEntity(uint8(wx&15), wy, uint8(wz&15), data)
		}
	}
	for _, e := range from.Entities {
		data, err := format.UnmarshalNBT(e.NBT)
		if err != nil {
			return err
		}
		p, ok := entityPos(data)
		if !ok {
			continue
		}
		for i := range p {
			p[i] += float64(base[i])
		}
		to, err := world.at(int(math.Floor(p[0])), int(math.Floor(p[2])))
		if err != nil {
			return err
		}
		if !to.Contains(int(math.Floor(p[1]))) {
			continue
		}
		setEntityPos(data, p)
		// Another ID at every place, because the structure can be pasted more than once.
		id := e.ID
		for _, v := range base {
			id = otherID(id ^ int64(v))
		}
		addEntity(to, id, data)
	}
	return nil
}
