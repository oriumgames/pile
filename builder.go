package pile

import (
	"fmt"
	"maps"
	"slices"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
)

// Builder makes a world from code, without a server: arenas, lobbies, islands.
// Provider or Save return the result, after which the Builder is empty again.
//
// It builds the overworld, and is not safe for concurrent use.
type Builder struct {
	reg *format.Registry
	rng cube.Range

	chunks   *editors
	settings *world.Settings
	userData []byte
	markers  []Marker
	nextID   int64
	err      error
}

// NewBuilder returns a Builder for worlds with a vertical range, usually
// world.Overworld.Range(). It must consist of whole sections of 16 blocks. A nil
// registry stands for world.DefaultBlockRegistry.
func NewBuilder(reg world.BlockRegistry, rng cube.Range) *Builder {
	if reg == nil {
		reg = world.DefaultBlockRegistry
	}
	b := &Builder{reg: format.SharedRegistry(reg), rng: rng}
	b.reset()
	return b
}

func (b *Builder) reset() {
	b.chunks = newEditors(func(pos chunkPos) (*format.Editor, error) {
		return format.NewEditor(pos[0], pos[1], b.rng[0]>>4, (b.rng[1]-b.rng[0]+1)>>4, b.reg), nil
	})
	b.settings, b.userData, b.markers, b.nextID = defaultSettings(), nil, nil, 1
	b.err = format.CheckRange(b.rng)
}

func (b *Builder) fail(err error) {
	if b.err == nil {
		b.err = err
	}
}

// chunk returns the editor for the chunk of a block. Opening one never fails.
func (b *Builder) chunk(x, z int) *format.Editor {
	e, _ := b.chunks.at(x, z)
	return e
}

func (b *Builder) state(bl world.Block) *format.State {
	s, err := b.reg.ByRuntimeID(b.reg.Blocks().BlockRuntimeID(bl))
	if err != nil {
		b.fail(err)
		return b.reg.Air()
	}
	return s
}

// SetBlock places a block. Positions outside the vertical range are ignored.
func (b *Builder) SetBlock(pos cube.Pos, bl world.Block) {
	if pos[1] < b.rng[0] || pos[1] > b.rng[1] || !b.reachable(pos) {
		return
	}
	e := b.chunk(pos[0], pos[2])
	x, z := uint8(pos[0]&15), uint8(pos[2]&15)
	e.SetBlock(x, pos[1], z, 0, b.state(bl))
	var data map[string]any
	if n, ok := bl.(world.NBTer); ok {
		data = n.EncodeNBT()
	}
	if data != nil || len(e.Edited().BlockEntities) > 0 {
		e.SetBlockEntity(x, pos[1], z, data)
	}
}

func (b *Builder) reachable(pos cube.Pos) bool {
	if err := checkCoords("position", pos); err != nil {
		b.fail(err)
		return false
	}
	return true
}

// Fill places a block everywhere in an area, both corners included.
func (b *Builder) Fill(lo, hi cube.Pos, bl world.Block) {
	s := b.state(bl)
	b.area(lo, hi, func(e *format.Editor, x uint8, y int, z uint8) { e.SetBlock(x, y, z, 0, s) })
	if n, ok := bl.(world.NBTer); ok {
		b.area(lo, hi, func(e *format.Editor, x uint8, y int, z uint8) { e.SetBlockEntity(x, y, z, n.EncodeNBT()) })
		return
	}
	for _, e := range b.chunks.m {
		c := e.Edited()
		c.BlockEntities = slices.DeleteFunc(c.BlockEntities, func(be format.BlockEntity) bool {
			x, y, z := int(c.X)<<4|int(be.X), int(be.Y), int(c.Z)<<4|int(be.Z)
			return x >= lo[0] && x <= hi[0] && y >= lo[1] && y <= hi[1] && z >= lo[2] && z <= hi[2]
		})
	}
}

// FillBiome sets the biome everywhere in an area, both corners included.
// Everything else is plains.
func (b *Builder) FillBiome(lo, hi cube.Pos, bio world.Biome) {
	biome := b.reg.Biome(bio.String())
	if !biome.Known() {
		b.fail(fmt.Errorf("pile: biome %q is not registered", bio.String()))
		return
	}
	b.area(lo, hi, func(e *format.Editor, x uint8, y int, z uint8) { e.SetBiome(x, y, z, biome) })
}

func (b *Builder) area(lo, hi cube.Pos, f func(e *format.Editor, x uint8, y int, z uint8)) {
	y0, y1 := max(lo[1], b.rng[0]), min(hi[1], b.rng[1])
	if y0 > y1 || lo[0] > hi[0] || lo[2] > hi[2] || !b.reachable(lo) || !b.reachable(hi) {
		return
	}
	for cx := lo[0] >> 4; cx <= hi[0]>>4; cx++ {
		for cz := lo[2] >> 4; cz <= hi[2]>>4; cz++ {
			e := b.chunk(cx<<4, cz<<4)
			for x := max(cx<<4, lo[0]); x <= min(cx<<4+15, hi[0]); x++ {
				for z := max(cz<<4, lo[2]); z <= min(cz<<4+15, hi[2]); z++ {
					for y := y0; y <= y1; y++ {
						f(e, uint8(x&15), y, uint8(z&15))
					}
				}
			}
		}
	}
}

// AddEntity adds an entity from its data, which must have a position under Pos;
// other data is ignored. If it has no UniqueID, the entity gets one.
func (b *Builder) AddEntity(data map[string]any) {
	pos, ok := entityPos(data)
	if !ok {
		return
	}
	id, ok := data["UniqueID"].(int64)
	if !ok {
		id = b.nextID
		b.nextID++
	}
	c := chunkOf(pos)
	addEntity(b.chunk(int(c[0])<<4, int(c[1])<<4), id, data)
}

// AddBlockEntity stores data with the block at a position, replacing any there.
func (b *Builder) AddBlockEntity(pos cube.Pos, data map[string]any) {
	if b.reachable(pos) {
		b.chunk(pos[0], pos[2]).SetBlockEntity(uint8(pos[0]&15), pos[1], uint8(pos[2]&15), maps.Clone(data))
	}
}

// Settings sets the settings of the world.
func (b *Builder) Settings(s *world.Settings) { b.settings = s }

// SetUserData stores data of your program with the world.
func (b *Builder) SetUserData(data []byte) { b.userData = cloneBytes(data) }

// AllMarkers returns the markers as they are stored, in order.
func (b *Builder) AllMarkers() []Marker { return slices.Clip(b.markers) }

func (b *Builder) markerDimension() (string, error) { return format.Overworld, nil }

func (b *Builder) editMarkers(f func([]Marker) []Marker) error {
	markers := f(b.markers)
	if err := format.CheckMarkers(markers, false); err != nil {
		return fmt.Errorf("pile: %w", err)
	}
	b.markers = markers
	return nil
}

// Provider returns the world, which is only in memory. The Registry option is
// ignored in favour of the Builder's. An error means that something was built
// that cannot be stored; the Builder is empty afterwards too.
func (b *Builder) Provider(opts ...Option) (*Provider, error) {
	defer b.reset()
	p := newProvider(append(slices.Clone(opts), Registry(b.reg.Blocks())))
	p.reg = b.reg
	if b.err != nil {
		return nil, b.err
	}
	p.settings, p.userData, p.markers = b.settings, b.userData, b.markers
	for _, pos := range b.chunks.order {
		c, err := b.chunks.m[pos].Chunk()
		if err != nil {
			return nil, err
		}
		p.put(format.Overworld, pos, c)
	}
	return p, nil
}

// Save writes the world to a file.
func (b *Builder) Save(path string, opts ...Option) error {
	p, err := b.Provider(opts...)
	if err != nil {
		return err
	}
	return p.SaveAs(path)
}
