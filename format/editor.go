package format

import (
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
)

// Editor builds a chunk or a changed copy of one. It is not safe for concurrent
// use.
type Editor struct {
	reg       *Registry
	structure bool
	c         Chunk // everything but the blocks, which are in storages

	palette  []*State // palette[0] is air
	index    map[*State]uint16
	storages map[Storage]*[SectionSize]uint16 // in the order (x<<8)|(z<<4)|y

	// The storage used last, because edits usually stay close together.
	lastKey Storage
	last    *[SectionSize]uint16
	// The same for the state.
	lastState *State
	lastIndex uint16

	err error

	ownBiomes []bool // sections whose biome data belongs to the editor
}

// NewEditor returns an editor for an empty chunk of a world.
func NewEditor(x, z int32, minSection, sections int, reg *Registry) *Editor {
	return &Editor{reg: reg, c: Chunk{X: x, Z: z, MinSection: minSection, Sections: sections}}
}

// NewStructureEditor returns an editor for an empty chunk of a structure, whose
// lowest section is 0. It may hold Nothing.
func NewStructureEditor(x, z int32, sections int, reg *Registry) *Editor {
	e := NewEditor(x, z, 0, sections, reg)
	e.structure = true
	return e
}

// Edit returns an editor holding a copy of c. structure tells whether c belongs
// to a structure.
func Edit(c *Chunk, structure bool, reg *Registry) (*Editor, error) {
	e := &Editor{reg: reg, structure: structure, c: *c}
	b := c.Blocks
	e.c.Blocks = Blocks{}
	e.c.BlockEntities = slices.Clone(c.BlockEntities)
	e.c.Entities = slices.Clone(c.Entities)
	e.c.Updates = slices.Clone(c.Updates)
	e.c.Biomes = Biomes{Palette: slices.Clone(c.Biomes.Palette), Sections: slices.Clone(c.Biomes.Sections)}
	remap := make([]int32, len(b.Palette))
	for i := range remap {
		remap[i] = -1
	}
	for i, st := range b.Storages {
		out := new([SectionSize]uint16)
		for col := range 256 {
			at := col*len(b.Storages)*16 + i*16
			for y := range 16 {
				p := b.index(at + y)
				if p >= len(b.Palette) {
					return nil, corruptf("chunk (%d,%d): block %d of a palette of %d", c.X, c.Z, p, len(b.Palette))
				}
				if remap[p] < 0 {
					n, err := e.intern(b.Palette[p])
					if err != nil {
						return nil, err
					}
					remap[p] = int32(n)
				}
				out[col<<4|y] = uint16(remap[p])
			}
		}
		e.setStorage(st, out)
	}
	return e, nil
}

// intern returns the palette index of a state.
func (e *Editor) intern(s *State) (uint16, error) {
	if e.index == nil {
		e.palette = []*State{e.reg.airState}
		e.index = map[*State]uint16{e.reg.airState: 0}
	}
	if i, ok := e.index[s]; ok {
		return i, nil
	}
	if s.IsAir() && len(s.Properties) == 0 {
		e.index[s] = 0
		return 0, nil
	}
	if !s.known {
		// Unknown states are not guaranteed to be shared.
		for i, o := range e.palette {
			if o.Same(s) {
				e.index[s] = uint16(i)
				return uint16(i), nil
			}
		}
	}
	if len(e.palette) >= maxPalette {
		return 0, fmt.Errorf("pile: chunk (%d,%d) has more than %d different blocks", e.c.X, e.c.Z, maxPalette)
	}
	i := uint16(len(e.palette))
	e.palette = append(e.palette, s)
	e.index[s] = i
	return i, nil
}

func (e *Editor) internBiome(b *Biome) (uint8, error) { return e.addBiome(b, maxBiomes) }

// dropUnusedBiomes takes biomes that no section uses out of the palette if it is too
// large.
func (e *Editor) dropUnusedBiomes() error {
	b := &e.c.Biomes
	if len(b.Palette) <= maxBiomes {
		return nil
	}
	old, sections := b.Palette, b.Sections
	b.Palette, b.Sections = nil, make([]BiomeSection, len(sections))
	for i, s := range sections {
		var err error
		if b.Sections[i], err = e.takeBiomes(s, old); err != nil {
			return err
		}
	}
	return nil
}

func (e *Editor) addBiome(b *Biome, limit int) (uint8, error) {
	for i, o := range e.c.Biomes.Palette {
		if o == b || o.Name == b.Name {
			return uint8(i), nil
		}
	}
	if len(e.c.Biomes.Palette) >= limit {
		return 0, fmt.Errorf("pile: chunk (%d,%d) has more than %d different biomes", e.c.X, e.c.Z, maxBiomes)
	}
	e.c.Biomes.Palette = append(e.c.Biomes.Palette, b)
	return uint8(len(e.c.Biomes.Palette) - 1), nil
}

func (e *Editor) setStorage(k Storage, s *[SectionSize]uint16) {
	if e.storages == nil {
		e.storages = map[Storage]*[SectionSize]uint16{}
	}
	e.storages[k] = s
	if e.lastKey == k {
		e.last = s
	}
}

func (e *Editor) storage(k Storage) *[SectionSize]uint16 {
	if e.last == nil || e.lastKey != k {
		e.lastKey, e.last = k, e.storages[k]
	}
	return e.last
}

// Contains reports whether the chunk has blocks at a height.
func (e *Editor) Contains(y int) bool {
	return y>>4 >= e.c.MinSection && y>>4 < e.c.MinSection+e.c.Sections
}

// Layers returns how many layers the chunk uses.
func (e *Editor) Layers() int {
	n := 0
	for k := range e.storages {
		n = max(n, int(k.Layer)+1)
	}
	return n
}

// Block returns the state at a position, with x and z from 0 to 15.
func (e *Editor) Block(x uint8, y int, z uint8, layer uint8) *State {
	s := e.storage(Storage{Section: y >> 4, Layer: layer})
	if s == nil {
		return e.reg.airState
	}
	return e.palette[s[int(x)<<8|int(z)<<4|y&15]]
}

// SetBlock changes the block at a position. Positions outside the chunk are
// ignored.
func (e *Editor) SetBlock(x uint8, y int, z uint8, layer uint8, s *State) {
	if !e.Contains(y) || x > 15 || z > 15 {
		return
	}
	if s != e.lastState {
		i, err := e.intern(s)
		if err != nil {
			e.fail(err)
			return
		}
		e.lastState, e.lastIndex = s, i
	}
	i := e.lastIndex
	k := Storage{Section: y >> 4, Layer: layer}
	st := e.storage(k)
	if st == nil {
		if i == 0 {
			return
		}
		st = new([SectionSize]uint16)
		e.setStorage(k, st)
	}
	st[int(x)<<8|int(z)<<4|y&15] = i
}

// fail remembers the first error for Chunk.
func (e *Editor) fail(err error) {
	if e.err == nil {
		e.err = err
	}
}

// Biome returns the biome at a position, or nil if the chunk has no biomes.
func (e *Editor) Biome(x uint8, y int, z uint8) *Biome {
	if len(e.c.Biomes.Sections) == 0 || !e.Contains(y) {
		return nil
	}
	s := e.c.Biomes.Sections[y>>4-e.c.MinSection]
	if s.Data == nil {
		return e.c.Biomes.Palette[s.Uniform]
	}
	return e.c.Biomes.Palette[s.Data[int(x)<<8|int(z)<<4|y&15]]
}

// SetBiome changes the biome at a position. A chunk without biomes gets plains
// everywhere else.
func (e *Editor) SetBiome(x uint8, y int, z uint8, b *Biome) {
	if !e.Contains(y) || x > 15 || z > 15 {
		return
	}
	if len(e.c.Biomes.Sections) == 0 {
		if _, err := e.internBiome(e.reg.plains); err != nil {
			e.fail(err)
			return
		}
		e.c.Biomes.Sections = make([]BiomeSection, e.c.Sections)
	}
	n, err := e.internBiome(b)
	if err != nil {
		e.fail(err)
		return
	}
	i := y>>4 - e.c.MinSection
	s := &e.c.Biomes.Sections[i]
	if s.Data == nil && s.Uniform == n {
		return
	}
	if e.ownBiomes == nil {
		e.ownBiomes = make([]bool, e.c.Sections)
	}
	if s.Data == nil || !e.ownBiomes[i] {
		// The slice may belong to another chunk or section.
		data := make([]byte, SectionSize)
		if copy(data, s.Data) == 0 {
			for p := range data {
				data[p] = s.Uniform
			}
		}
		s.Data, e.ownBiomes[i] = data, true
	}
	s.Data[int(x)<<8|int(z)<<4|y&15] = n
}

// SetBlockEntity stores a block's data, replacing any at that position. nil
// removes it.
func (e *Editor) SetBlockEntity(x uint8, y int, z uint8, data map[string]any) {
	e.c.BlockEntities = slices.DeleteFunc(e.c.BlockEntities, func(b BlockEntity) bool {
		return b.X == x && b.Z == z && int(b.Y) == y
	})
	if data != nil && e.Contains(y) {
		if err := e.addBlockEntity(x, int32(y), z, data); err != nil {
			e.fail(err)
		}
	}
}

// AddEntity adds an entity. Its position is in data, as Pos.
func (e *Editor) AddEntity(id int64, data map[string]any) {
	if err := e.addEntity(id, data); err != nil {
		e.fail(err)
	}
}

// Edited gives access to everything but the blocks and biomes. Changes to it
// are part of the chunk that Chunk returns.
func (e *Editor) Edited() *Chunk { return &e.c }

// Chunk returns the finished chunk. The editor must not be used afterwards.
func (e *Editor) Chunk() (*Chunk, error) {
	if e.err != nil {
		return nil, e.err
	}
	c := e.c
	if e.structure {
		e.clearAboveNothing()
	}
	keys := slices.SortedFunc(maps.Keys(e.storages), compareStorages)
	used := make([]bool, len(e.palette))
	kept := keys[:0]
	for _, k := range keys {
		any := false
		prev := uint16(0)
		for _, i := range e.storages[k] {
			if i != prev {
				used[i], any, prev = true, true, i
			}
		}
		if any {
			kept = append(kept, k)
			// The loop above skips air at the start and after other blocks.
			used[0] = used[0] || slices.Contains(e.storages[k][:], 0)
		}
	}
	remap := make([]uint16, len(e.palette))
	b := Blocks{Storages: slices.Clone(kept)}
	for i, u := range used {
		if u {
			remap[i] = uint16(len(b.Palette))
			b.Palette = append(b.Palette, e.palette[i])
		}
	}
	b.Low = make([]byte, len(kept)*SectionSize)
	if len(b.Palette) > 256 {
		b.High = make([]byte, len(b.Low))
	}
	for i, k := range kept {
		st := e.storages[k]
		for col := range 256 {
			at := col*len(kept)*16 + i*16
			out := b.Low[at : at+16]
			for y, p := range st[col<<4 : col<<4+16] {
				v := remap[p]
				out[y] = byte(v)
				if b.High != nil {
					b.High[at+y] = byte(v >> 8)
				}
			}
		}
	}
	c.Blocks = b
	c.Biomes = tidyBiomes(e.c.Biomes)
	slices.SortStableFunc(c.BlockEntities, compareBlockEntities)
	slices.SortFunc(c.Entities, compareEntities)
	slices.SortFunc(c.Updates, compareUpdates)
	c.Updates = compactUpdates(c.Updates)
	if err := c.check(e.structure); err != nil {
		return nil, err
	}
	return &c, nil
}

// clearAboveNothing makes positions with nothing on layer 0 empty on all other
// layers, where Nothing itself has no meaning.
func (e *Editor) clearAboveNothing() {
	nothing, ok := e.index[Nothing]
	if !ok {
		return
	}
	for k, st := range e.storages {
		if k.Layer == 0 {
			continue
		}
		base := e.storages[Storage{Section: k.Section}]
		for i := range st {
			if st[i] == nothing || base != nil && base[i] == nothing {
				st[i] = 0
			}
		}
	}
}

// tidyBiomes drops unused biomes and folds sections that became uniform. Plains
// everywhere are the same as no biomes, and stored like that.
func tidyBiomes(b Biomes) Biomes {
	if len(b.Sections) == 0 {
		return Biomes{}
	}
	var used [256]bool
	secs := slices.Clone(b.Sections)
	for i, s := range secs {
		if s.Data == nil {
			used[s.Uniform] = true
			continue
		}
		if i > 0 && secs[i-1].Data != nil && &s.Data[0] == &secs[i-1].Data[0] {
			continue
		}
		if secs[i] = uniformBiomes(s.Data); secs[i].Data == nil {
			used[secs[i].Uniform] = true
			continue
		}
		for _, p := range s.Data {
			used[p] = true
		}
	}
	var remap [256]byte
	var pal []*Biome
	moved := false
	for i, biome := range b.Palette {
		if used[i] {
			remap[i] = byte(len(pal))
			moved = moved || int(remap[i]) != i
			pal = append(pal, biome)
		}
	}
	if moved {
		for i, s := range secs {
			if s.Data == nil {
				secs[i].Uniform = remap[s.Uniform]
				continue
			}
			data := make([]byte, SectionSize)
			for p, v := range s.Data {
				data[p] = remap[v]
			}
			secs[i].Data = data
		}
	}
	return Biomes{Palette: pal, Sections: secs}.orNone()
}

func le64(b []byte) uint64 { return binary.LittleEndian.Uint64(b) }

// SetSection replaces one section of a layer. index holds an index into palette
// for every position, in the order (x<<8)|(z<<4)|y with each from 0 to 15.
// If it is nil, every position holds palette[0].
func (e *Editor) SetSection(s Storage, palette []*State, index *[SectionSize]uint16) error {
	if s.Section < e.c.MinSection || s.Section >= e.c.MinSection+e.c.Sections || s.Layer >= MaxLayers {
		return fmt.Errorf("pile: chunk (%d,%d) has no section %d on layer %d", e.c.X, e.c.Z, s.Section, s.Layer)
	}
	remap := make([]uint16, len(palette))
	for i, st := range palette {
		var err error
		if remap[i], err = e.intern(st); err != nil {
			return err
		}
	}
	out := new([SectionSize]uint16)
	for p := range out {
		i := 0
		if index != nil {
			i = int(index[p])
		}
		if i >= len(remap) {
			return corruptf("block %d of a palette of %d", i, len(remap))
		}
		out[p] = remap[i]
	}
	e.setStorage(s, out)
	return nil
}

// SetBiomes replaces the biomes of one section, given like the blocks of
// SetSection. If a chunk has biomes in one section it must have them in all.
func (e *Editor) SetBiomes(section int, palette []*Biome, index *[SectionSize]uint16) error {
	i := section - e.c.MinSection
	if i < 0 || i >= e.c.Sections {
		return fmt.Errorf("pile: chunk (%d,%d) has no section %d", e.c.X, e.c.Z, section)
	}
	remap := make([]uint8, len(palette))
	for j, b := range palette {
		var err error
		if remap[j], err = e.internBiome(b); err != nil {
			return err
		}
	}
	if len(e.c.Biomes.Sections) == 0 {
		e.c.Biomes.Sections = make([]BiomeSection, e.c.Sections)
	}
	if index == nil {
		e.c.Biomes.Sections[i] = BiomeSection{Uniform: remap[0]}
		return nil
	}
	data := make([]byte, SectionSize)
	for p, j := range index {
		if int(j) >= len(remap) {
			return corruptf("biome %d of a palette of %d", j, len(remap))
		}
		data[p] = remap[j]
	}
	e.c.Biomes.Sections[i] = BiomeSection{Data: data}
	return nil
}
