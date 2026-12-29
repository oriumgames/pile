package format

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/cespare/xxhash/v2"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/oriumgames/pile/internal/dragonfly"
)

// maxY bounds a chunk's range: a block's Y is an int16 in dragonfly.
const maxY = 1<<15 - 1

// CheckRange reports a vertical range that chunks cannot have. It must consist
// of whole sections, as in every dimension.
func CheckRange(r cube.Range) error {
	if r[0]&15 != 0 || (r[1]+1)&15 != 0 || r[1] < r[0] {
		return fmt.Errorf("pile: the vertical range %v does not consist of whole 16-block sections", r)
	}
	if r[0] < -maxY-1 || r[1] > maxY {
		return fmt.Errorf("pile: the vertical range %v is outside of %d to %d", r, -maxY-1, maxY)
	}
	if r[1]-r[0] > maxY {
		// Dragonfly counts from the bottom in an int16 as well.
		return fmt.Errorf("pile: the vertical range %v is higher than %d blocks", r, maxY+1)
	}
	return nil
}

// Column turns the chunk into one of dragonfly's with the vertical range r.
// Content outside of r is left out. The result shares no memory with c.
func (c *Chunk) Column(reg *Registry, r cube.Range) (*chunk.Column, error) {
	if reg.blocks == nil {
		return nil, fmt.Errorf("pile: no block registry")
	}
	if err := CheckRange(r); err != nil {
		return nil, err
	}
	fail := func(err error) (*chunk.Column, error) {
		return nil, fmt.Errorf("pile: chunk (%d,%d): %w", c.X, c.Z, err)
	}
	b := dragonfly.NewBuilder(r)
	defer b.Release()
	if err := c.buildSections(b, reg, r); err != nil {
		return fail(err)
	}
	ch, err := b.Chunk(reg.blocks)
	if err != nil {
		return fail(err)
	}
	if c.LegacyStates {
		ch.MarkLegacyStates()
	}
	col := &chunk.Column{Chunk: ch, Tick: c.Tick}
	inside := func(y int32) bool { return int(y) >= r[0] && int(y) <= r[1] }
	for _, e := range c.BlockEntities {
		if !inside(e.Y) {
			continue
		}
		data, err := unmarshalNBT(e.NBT)
		if err != nil {
			continue // see broken
		}
		pos := cube.Pos{int(c.X)<<4 | int(e.X), int(e.Y), int(c.Z)<<4 | int(e.Z)}
		data["x"], data["y"], data["z"] = int32(pos[0]), int32(pos[1]), int32(pos[2])
		col.BlockEntities = append(col.BlockEntities, chunk.BlockEntity{Pos: pos, Data: data})
	}
	for _, e := range c.Entities {
		data, err := unmarshalNBT(e.NBT)
		if err != nil {
			continue
		}
		data["UniqueID"] = e.ID
		col.Entities = append(col.Entities, chunk.Entity{ID: e.ID, Data: data})
	}
	for _, u := range c.Updates {
		if inside(u.Y) {
			col.ScheduledBlocks = append(col.ScheduledBlocks, chunk.ScheduledBlockUpdate{
				Pos:   cube.Pos{int(c.X)<<4 | int(u.X), int(u.Y), int(c.Z)<<4 | int(u.Z)},
				Block: reg.runtimeID(u.State), Tick: u.Tick,
			})
		}
	}
	return col, nil
}

// buildSections adds the chunk's blocks and biomes in the range r to b.
func (c *Chunk) buildSections(b *dragonfly.Builder, reg *Registry, r cube.Range) error {
	lo, n := r[0]>>4, (r[1]-r[0]+1)>>4
	// layers[s] lists the storages of section lo+s. Storages are sorted by
	// layer, so the layers of a section ascend.
	layers := make([][]int, n)
	for i, s := range c.Blocks.Storages {
		if j := s.Section - lo; j >= 0 && j < n {
			layers[j] = append(layers[j], i)
		}
	}
	u := unpacker{b: &c.Blocks, rids: make([]uint32, len(c.Blocks.Palette))}
	for i, s := range c.Blocks.Palette {
		u.rids[i] = reg.runtimeID(s)
	}
	air := []uint32{reg.air}
	for _, storages := range layers {
		b.Section()
		next := uint8(0)
		for _, i := range storages {
			for ; next < c.Blocks.Storages[i].Layer; next++ {
				b.Storage(air, nil)
			}
			values, idx, err := u.unpack(i)
			if err != nil {
				return err
			}
			b.Storage(values, idx)
			next++
		}
	}
	for s := lo; s < lo+n; s++ {
		i := s - c.MinSection
		if len(c.Biomes.Sections) == 0 {
			b.Biomes([]uint32{reg.plainsID()}, nil)
			continue
		}
		// Sections added above or below the stored ones continue the nearest.
		i = max(0, min(i, len(c.Biomes.Sections)-1))
		sec := c.Biomes.Sections[i]
		if sec.Data == nil {
			id, err := reg.biomeID(c.Biomes.Palette[sec.Uniform])
			if err != nil {
				return err
			}
			b.Biomes([]uint32{id}, nil)
			continue
		}
		values, idx, err := unpackBiomes(sec.Data, c.Biomes.Palette, reg)
		if err != nil {
			return err
		}
		b.Biomes(values, idx)
	}
	return nil
}

// unpacker turns the storages of a chunk into dragonfly's order, giving every
// section a palette of its own.
type unpacker struct {
	b      *Blocks
	rids   []uint32
	local  [256]int16
	idx    dragonfly.Indices
	values []uint32
}

const (
	lows = 0x0101010101010101
)

func (u *unpacker) unpack(storage int) ([]uint32, *dragonfly.Indices, error) {
	b := u.b
	if b.High != nil {
		return u.unpackWide(storage)
	}
	for i := range u.local {
		u.local[i] = -1
	}
	u.values = u.values[:0]
	stride := len(b.Storages) * 16
	at := storage * 16
	first := func(p byte) (uint16, error) {
		if int(p) >= len(u.rids) {
			return 0, corruptf("block %d of a palette of %d", p, len(u.rids))
		}
		i := len(u.values)
		u.local[p] = int16(i)
		u.values = append(u.values, u.rids[p])
		return uint16(i), nil
	}
	for col := range 256 {
		run := b.Low[at : at+16 : at+16]
		out := u.idx[col<<4 : col<<4+16 : col<<4+16]
		at += stride
		// Most runs of 16 blocks are all the same.
		if x := le64(run); x == le64(run[8:]) && x == uint64(run[0])*lows {
			v := uint16(u.local[run[0]])
			if u.local[run[0]] < 0 {
				var err error
				if v, err = first(run[0]); err != nil {
					return nil, nil, err
				}
			}
			for y := range out {
				out[y] = v
			}
			continue
		}
		for y, p := range run {
			v := u.local[p]
			if v < 0 {
				n, err := first(p)
				if err != nil {
					return nil, nil, err
				}
				v = int16(n)
			}
			out[y] = uint16(v)
		}
	}
	if len(u.values) == 1 {
		return u.values, nil, nil
	}
	return u.values, &u.idx, nil
}

func (u *unpacker) unpackWide(storage int) ([]uint32, *dragonfly.Indices, error) {
	local := map[int]uint16{}
	u.values = u.values[:0]
	for col := range 256 {
		at := col*len(u.b.Storages)*16 + storage*16
		for y := range 16 {
			p := u.b.index(at + y)
			v, ok := local[p]
			if !ok {
				if p >= len(u.rids) {
					return nil, nil, corruptf("block %d of a palette of %d", p, len(u.rids))
				}
				v = uint16(len(u.values))
				local[p] = v
				u.values = append(u.values, u.rids[p])
			}
			u.idx[col<<4|y] = v
		}
	}
	if len(u.values) == 1 {
		return u.values, nil, nil
	}
	return u.values, &u.idx, nil
}

func unpackBiomes(data []byte, pal []*Biome, reg *Registry) ([]uint32, *dragonfly.Indices, error) {
	var local [256]int16
	for i := range local {
		local[i] = -1
	}
	var values []uint32
	idx := new(dragonfly.Indices)
	for i, p := range data {
		if local[p] < 0 {
			if int(p) >= len(pal) {
				return nil, nil, corruptf("biome %d of a palette of %d", p, len(pal))
			}
			id, err := reg.biomeID(pal[p])
			if err != nil {
				return nil, nil, err
			}
			local[p] = int16(len(values))
			values = append(values, id)
		}
		idx[i] = uint16(local[p])
	}
	if len(values) == 1 {
		return values, nil, nil
	}
	return values, idx, nil
}

// ErrLeftOut reports that a chunk was converted without some of its entities, block
// entities or scheduled updates, because their data cannot be stored.
var ErrLeftOut = errors.New("pile: left out of the chunk")

// NewChunk converts one of dragonfly's columns. If prev is not nil, it is the
// chunk that col replaces: wherever col still holds the placeholder that a block
// or biome unknown to the server loaded as, the original is kept, and so is the
// user data. If prev is higher or lower than col, so are the blocks there: the
// height of a dimension may have been changed by mistake. col is only read.
//
// An entity that cannot be stored must not keep the blocks around it from being
// saved. So it is left out, and the chunk is returned together with an error that
// matches ErrLeftOut. For all other errors the chunk is nil.
func NewChunk(x, z int32, col *chunk.Column, reg *Registry, prev *Chunk) (*Chunk, error) {
	if col == nil || col.Chunk == nil {
		return nil, fmt.Errorf("pile: chunk (%d,%d) has no blocks", x, z)
	}
	fail := func(err error) (*Chunk, error) { return nil, fmt.Errorf("pile: chunk (%d,%d): %w", x, z, err) }
	r := col.Chunk.Range()
	if err := CheckRange(r); err != nil {
		return fail(err)
	}
	e := &Editor{
		reg: reg, structure: false,
		c: Chunk{
			X: x, Z: z, MinSection: r[0] >> 4, Sections: (r[1] - r[0] + 1) >> 4,
			Tick: col.Tick, LegacyStates: col.Chunk.LegacyStates(),
		},
	}
	if err := e.readBlocks(col.Chunk); err != nil {
		return fail(err)
	}
	if err := e.readBiomes(col.Chunk); err != nil {
		return fail(err)
	}
	left := e.readEntities(col)
	seen := make(map[Update]struct{}, len(col.ScheduledBlocks))
	for _, t := range col.ScheduledBlocks {
		s, err := reg.ByRuntimeID(t.Block)
		if err == nil {
			err = e.inside(t.Pos)
		}
		if err != nil {
			left = append(left, fmt.Errorf("block update: %w", err))
			continue
		}
		u := Update{X: uint8(t.Pos[0] & 15), Z: uint8(t.Pos[2] & 15), Y: int32(t.Pos[1]), Tick: t.Tick, State: s}
		if _, ok := seen[u]; !ok { // dragonfly can hold an update twice
			seen[u] = struct{}{}
			e.c.Updates = append(e.c.Updates, u)
		}
	}
	if prev != nil {
		e.c.UserData = bytes.Clone(prev.UserData) // not to keep all of its group in memory
		if err := e.keepUnknown(prev); err != nil {
			return fail(err)
		}
		if err := e.keepOutside(prev); err != nil {
			return fail(err)
		}
		e.keepBroken(prev)
	}
	c, err := e.Chunk()
	if err != nil {
		return nil, err
	}
	if len(left) > 0 {
		err = fmt.Errorf("%w (%d,%d): %w", ErrLeftOut, x, z, errors.Join(left...))
	}
	return c, err
}

// keepOutside takes over what prev has above and below the chunk.
func (e *Editor) keepOutside(prev *Chunk) error {
	c := &e.c
	lo, hi := min(c.MinSection, prev.MinSection), max(c.MinSection+c.Sections, prev.MinSection+prev.Sections)
	if lo == c.MinSection && hi == c.MinSection+c.Sections {
		return nil
	}
	outside := func(section int) bool { return section < c.MinSection || section >= c.MinSection+c.Sections }
	for i, s := range prev.Blocks.Storages {
		if !outside(s.Section) {
			continue
		}
		st := new([SectionSize]uint16)
		e.setStorage(s, st)
		for col := range 256 {
			at := col*len(prev.Blocks.Storages)*16 + i*16
			for y := range 16 {
				n, err := e.intern(prev.Blocks.Palette[prev.Blocks.index(at+y)])
				if err != nil {
					return err
				}
				st[col<<4|y] = n
			}
		}
	}
	for _, b := range prev.BlockEntities {
		if outside(int(b.Y >> 4)) {
			c.BlockEntities = append(c.BlockEntities, b)
		}
	}
	for _, u := range prev.Updates {
		if outside(int(u.Y >> 4)) {
			u.Tick += c.Tick - prev.Tick
			c.Updates = append(c.Updates, u)
		}
	}
	biomes := make([]BiomeSection, 0, hi-lo)
	for s := lo; s < hi; s++ {
		from := c.Biomes
		i := s - c.MinSection
		if outside(s) {
			from, i = prev.Biomes, s-prev.MinSection
		}
		if i < 0 || i >= len(from.Sections) {
			plains, err := e.internBiome(e.reg.Biome(fallbackBiome))
			if err != nil {
				return err
			}
			biomes = append(biomes, BiomeSection{Uniform: plains})
			continue
		}
		b := from.Sections[i]
		if outside(s) {
			var err error
			if b, err = e.takeBiomes(b, prev.Biomes.Palette); err != nil {
				return err
			}
		}
		biomes = append(biomes, b)
	}
	c.Biomes.Sections = biomes
	c.MinSection, c.Sections = lo, hi-lo
	return nil
}

// keepBroken takes over entities whose data cannot be read, and block entities if
// the block has no new one. Pile does not write such data, but another program may
// have. Column leaves it out, so that the rest of the chunk can be used.
func (e *Editor) keepBroken(prev *Chunk) {
	for _, n := range prev.Entities {
		if validateNBT(n.NBT) != nil {
			e.c.Entities = append(e.c.Entities, n)
		}
	}
	for _, n := range prev.BlockEntities {
		if validateNBT(n.NBT) != nil && !slices.ContainsFunc(e.c.BlockEntities, func(b BlockEntity) bool { return compareBlockEntities(b, n) == 0 }) {
			e.c.BlockEntities = append(e.c.BlockEntities, n)
		}
	}
}

// takeBiomes returns a section with another palette for this chunk.
func (e *Editor) takeBiomes(b BiomeSection, pal []*Biome) (BiomeSection, error) {
	if b.Data == nil {
		n, err := e.internBiome(pal[b.Uniform])
		return BiomeSection{Uniform: n}, err
	}
	data := make([]byte, len(b.Data))
	for i, p := range b.Data {
		n, err := e.internBiome(pal[p])
		if err != nil {
			return b, err
		}
		data[i] = n
	}
	return BiomeSection{Data: data}, nil
}

// readBlocks takes over the blocks of a dragonfly chunk.
func (e *Editor) readBlocks(ch *chunk.Chunk) error {
	local := map[uint32]uint16{}
	for i := range ch.Sub() {
		layers, err := dragonfly.ReadLayers(ch, i)
		if err != nil {
			return err
		}
		if len(layers) > MaxLayers {
			return fmt.Errorf("a section has %d layers, limit %d", len(layers), MaxLayers)
		}
		for l, st := range layers {
			// Map the section's palette to the chunk's.
			remap := make([]uint16, len(st.Values))
			air := true
			for j, rid := range st.Values {
				to, ok := local[rid]
				if !ok {
					s, err := e.reg.ByRuntimeID(rid)
					if err != nil {
						// A palette can hold entries that no block uses.
						if st.Index != nil && !slices.Contains(st.Index[:], uint16(j)) {
							continue
						}
						return err
					}
					if to, err = e.intern(s); err != nil {
						return err
					}
					local[rid] = to
				}
				remap[j] = to
				air = air && to == 0
			}
			if air {
				continue
			}
			out := new([SectionSize]uint16)
			if st.Index == nil {
				for p := range out {
					out[p] = remap[0]
				}
			} else {
				for p, j := range st.Index {
					out[p] = remap[j]
				}
			}
			e.setStorage(Storage{Section: e.c.MinSection + i, Layer: uint8(l)}, out)
		}
	}
	return nil
}

// readBiomes takes over the biomes of a dragonfly chunk.
func (e *Editor) readBiomes(ch *chunk.Chunk) error {
	secs, err := dragonfly.ReadBiomes(ch)
	if err != nil {
		return err
	}
	e.c.Biomes.Sections = make([]BiomeSection, len(secs))
	for i, st := range secs {
		if i > 0 && st.Index != nil && st.Index == secs[i-1].Index {
			e.c.Biomes.Sections[i] = e.c.Biomes.Sections[i-1]
			continue
		}
		if st.Index == nil {
			b, err := e.internBiome(e.reg.biomeForID(st.Values[0]))
			if err != nil {
				return err
			}
			e.c.Biomes.Sections[i] = BiomeSection{Uniform: b}
			continue
		}
		remap := make([]int16, len(st.Values))
		for j := range remap {
			remap[j] = -1
		}
		data := make([]byte, SectionSize)
		for p, j := range st.Index {
			if remap[j] < 0 {
				b, err := e.internBiome(e.reg.biomeForID(st.Values[j]))
				if err != nil {
					return err
				}
				remap[j] = int16(b)
			}
			data[p] = byte(remap[j])
		}
		e.c.Biomes.Sections[i] = uniformBiomes(data)
	}
	return nil
}

// uniformBiomes returns a section with the given biomes in its shortest form.
func uniformBiomes(data []byte) BiomeSection {
	if bytes.Count(data, data[:1]) == len(data) {
		return BiomeSection{Uniform: data[0]}
	}
	return BiomeSection{Data: data}
}

// readEntities takes over the entities and block entities of a column.
func (e *Editor) readEntities(col *chunk.Column) (left []error) {
	at := map[cube.Pos]bool{}
	for _, be := range col.BlockEntities {
		err := e.inside(be.Pos)
		if err == nil && at[be.Pos] {
			err = errors.New("there is another at the position")
		}
		if err == nil {
			err = e.addBlockEntity(uint8(be.Pos[0]&15), int32(be.Pos[1]), uint8(be.Pos[2]&15), be.Data)
		}
		if err != nil {
			left = append(left, fmt.Errorf("block entity %v at %v: %w", be.Data["id"], be.Pos, err))
			continue
		}
		at[be.Pos] = true
	}
	for _, en := range col.Entities {
		if err := e.addEntity(en.ID, en.Data); err != nil {
			left = append(left, fmt.Errorf("entity %v with ID %d: %w", en.Data["identifier"], en.ID, err))
		}
	}
	return left
}

// inside reports a position that is not in the chunk. Only the lowest bits of X
// and Z are stored, so such a position would silently move.
func (e *Editor) inside(p cube.Pos) error {
	if p[0]>>4 != int(e.c.X) || p[2]>>4 != int(e.c.Z) || p[1]>>4 < e.c.MinSection || p[1]>>4 >= e.c.MinSection+e.c.Sections {
		return fmt.Errorf("position %v is not in the chunk", p)
	}
	return nil
}

// keepUnknown puts back what the server could not know: blocks, updates and
// biomes of prev that loaded as a placeholder and still are one.
func (e *Editor) keepUnknown(prev *Chunk) error {
	unknown := make([]bool, len(prev.Blocks.Palette))
	found := false
	for i, s := range prev.Blocks.Palette {
		unknown[i] = !s.known && s.Name != ""
		found = found || unknown[i]
	}
	if found {
		placeholder := e.reg.placeholder
		for i, st := range prev.Blocks.Storages {
			if st.Section < e.c.MinSection || st.Section >= e.c.MinSection+e.c.Sections {
				continue
			}
			for col := range 256 {
				at := col*len(prev.Blocks.Storages)*16 + i*16
				for y := range 16 {
					p := prev.Blocks.index(at + y)
					if p >= len(unknown) || !unknown[p] {
						continue
					}
					x, z, wy := uint8(col>>4), uint8(col&15), st.Section<<4|y
					if cur := e.Block(x, wy, z, st.Layer); cur.known && cur.rid == placeholder {
						e.SetBlock(x, wy, z, st.Layer, prev.Blocks.Palette[p])
					}
				}
			}
		}
	}
	for _, u := range prev.Updates {
		if u.State.known {
			continue
		}
		// Not by tick, because dragonfly counts from another one after a restart.
		for i, n := range e.c.Updates {
			if n.X == u.X && n.Y == u.Y && n.Z == u.Z && n.State.known && n.State.rid == e.reg.placeholder {
				e.c.Updates[i].State = u.State
				break
			}
		}
	}
	return e.keepUnknownBiomes(prev)
}

func (e *Editor) keepUnknownBiomes(prev *Chunk) error {
	if !slices.ContainsFunc(prev.Biomes.Palette, func(b *Biome) bool { return !b.known }) {
		return nil
	}
	fallback := e.reg.plainsID()
	for i := range prev.Biomes.Sections {
		s := prev.MinSection + i
		if s < e.c.MinSection || s >= e.c.MinSection+e.c.Sections {
			continue
		}
		old := prev.Biomes.Sections[i]
		cur := e.c.Biomes.Sections[s-e.c.MinSection]
		at := func(s BiomeSection, p int) uint8 {
			if s.Data != nil {
				return s.Data[p]
			}
			return s.Uniform
		}
		data := make([]byte, SectionSize)
		changed := false
		for p := range data {
			data[p] = at(cur, p)
			was := at(old, p)
			if int(was) >= len(prev.Biomes.Palette) {
				continue
			}
			if b := prev.Biomes.Palette[was]; !b.known {
				if now := e.c.Biomes.Palette[data[p]]; now.known && now.id == fallback {
					// The placeholder may not be used any more at the end, so allow some
					// more for now.
					n, err := e.addBiome(b, 256)
					if err != nil {
						return err
					}
					data[p], changed = n, true
				}
			}
		}
		if changed {
			e.c.Biomes.Sections[s-e.c.MinSection] = uniformBiomes(data)
		}
	}
	return e.dropUnusedBiomes()
}

// addBlockEntity adds a block entity, leaving out the position that Bedrock
// repeats in the data.
func (e *Editor) addBlockEntity(x uint8, y int32, z uint8, data map[string]any) error {
	if data["x"] != nil || data["y"] != nil || data["z"] != nil {
		data = maps.Clone(data)
		delete(data, "x")
		delete(data, "y")
		delete(data, "z")
	}
	nbt, err := marshalNBT(data)
	if err != nil {
		return err
	}
	if err := checkBlob(nbt, "data"); err != nil {
		return err
	}
	e.c.BlockEntities = append(e.c.BlockEntities, BlockEntity{X: x, Y: y, Z: z, NBT: nbt})
	return nil
}

// addEntity adds an entity. Its ID is stored apart from the data.
func (e *Editor) addEntity(id int64, data map[string]any) error {
	if _, ok := data["UniqueID"]; ok {
		data = maps.Clone(data)
		delete(data, "UniqueID")
	}
	nbt, err := marshalNBT(data)
	if err != nil {
		return err
	}
	if err := checkBlob(nbt, "data"); err != nil {
		return err
	}
	e.c.Entities = append(e.c.Entities, Entity{ID: id, NBT: nbt})
	return nil
}

func compareEntities(a, b Entity) int {
	if c := cmp.Compare(a.ID, b.ID); c != 0 {
		return c
	}
	return bytes.Compare(a.NBT, b.NBT)
}

// Hash returns a number that is equal for chunks with equal content. Like
// Equal, it ignores the chunk's clock.
func (c *Chunk) Hash() uint64 {
	h := xxhash.New()
	w := &writer{}
	w.svarint(int64(c.X))
	w.svarint(int64(c.Z))
	w.svarint(int64(c.MinSection))
	w.uvarint(uint64(c.Sections))
	// Number the states in the order they first appear, so the numbering of the
	// palette does not matter.
	order := make([]int, len(c.Blocks.Palette))
	next := 0
	// States of different versions can have become the same one.
	numbers := map[stateID]int{}
	for _, s := range c.Blocks.Storages {
		w.uvarint(uint64(s.Layer))
		w.svarint(int64(s.Section))
	}
	out := make([]byte, 0, len(c.Blocks.Low)*2)
	for at := range c.Blocks.Low {
		p := c.Blocks.index(at)
		if order[p] == 0 {
			id := stateID{c.Blocks.Palette[p].enc, c.Blocks.Palette[p].hashVersion()}
			if order[p] = numbers[id]; order[p] == 0 {
				next++
				order[p], numbers[id] = next, next
				w.str(id.enc)
				w.i32(id.version)
			}
		}
		out = append(out, byte(order[p]), byte(order[p]>>8))
	}
	_, _ = h.Write(out)
	for _, s := range c.Biomes.Sections {
		if s.Data == nil {
			w.u8(0)
			w.str(c.Biomes.Palette[s.Uniform].Name)
			continue
		}
		w.u8(1)
		for at := 0; at < len(s.Data); {
			end := at + 1
			for end < len(s.Data) && s.Data[end] == s.Data[at] {
				end++
			}
			w.uvarint(uint64(end - at))
			w.str(c.Biomes.Palette[s.Data[at]].Name)
			at = end
		}
	}
	for _, e := range c.BlockEntities {
		w.u8(e.X | e.Z<<4)
		w.svarint(int64(e.Y))
		w.blob(e.NBT)
	}
	w.uvarint(uint64(len(c.Entities)))
	for _, e := range c.Entities {
		w.svarint(e.ID)
		w.blob(e.NBT)
	}
	w.uvarint(uint64(len(c.Updates)))
	for _, u := range c.Updates {
		w.u8(u.X | u.Z<<4)
		w.svarint(int64(u.Y))
		w.svarint(u.Tick - c.Tick)
		w.str(u.State.enc)
		w.i32(u.State.hashVersion())
	}
	w.blob(c.UserData)
	if c.LegacyStates {
		w.u8(1)
	}
	_, _ = h.Write(w.bytes())
	return h.Sum64()
}

// hashVersion is the version a state counts as in a hash. States at the current
// version count as 0, so that updating pile does not change every hash.
func (s *State) hashVersion() int32 {
	if s.overridden() {
		return s.Version
	}
	return 0
}
