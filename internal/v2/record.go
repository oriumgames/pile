package v2

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"unicode/utf8"

	"github.com/cespare/xxhash/v2"
	"github.com/oriumgames/pile/format"
)

// reader reads the basic types of the format.
type reader struct{ b []byte }

func (r *reader) take(n int) ([]byte, error) {
	if n < 0 || n > len(r.b) {
		return nil, corruptf("the data ends early")
	}
	p := r.b[:n]
	r.b = r.b[n:]
	return p, nil
}

func (r *reader) end() error {
	if len(r.b) != 0 {
		return corruptf("%d bytes too many", len(r.b))
	}
	return nil
}

func (r *reader) u8() (uint8, error) {
	p, err := r.take(1)
	if err != nil {
		return 0, err
	}
	return p[0], nil
}

func (r *reader) u32() (uint32, error) {
	p, err := r.take(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(p), nil
}

func (r *reader) u64() (uint64, error) {
	p, err := r.take(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(p), nil
}

func (r *reader) uvarint() (uint64, error) {
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		return 0, corruptf("invalid number")
	}
	r.b = r.b[n:]
	return v, nil
}

func (r *reader) svarint() (int64, error) {
	v, n := binary.Varint(r.b)
	if n <= 0 {
		return 0, corruptf("invalid number")
	}
	r.b = r.b[n:]
	return v, nil
}

func (r *reader) count(limit uint64, what string) (int, error) {
	n, err := r.uvarint()
	if err != nil {
		return 0, err
	}
	if n > limit {
		return 0, corruptf("%s count %d, limit %d", what, n, limit)
	}
	// Whatever is counted takes at least one byte, or is a size that take
	// checks.
	if n > uint64(len(r.b)) {
		return 0, corruptf("%s count %d with %d bytes left", what, n, len(r.b))
	}
	return int(n), nil
}

func (r *reader) str() (string, error) {
	n, err := r.count(1<<16-1, "string")
	if err != nil {
		return "", err
	}
	p, err := r.take(n)
	if err == nil && !utf8.Valid(p) {
		return "", corruptf("a string is not UTF-8")
	}
	return string(p), err
}

func (r *reader) blob() ([]byte, error) {
	n, err := r.count(16<<20, "data")
	if err != nil {
		return nil, err
	}
	return r.take(n)
}

func (r *reader) nbt() (map[string]any, error) {
	p, err := r.blob()
	if err != nil {
		return nil, err
	}
	return format.UnmarshalNBT(p)
}

// readBlockPalette appends a palette written at a Minecraft version.
func (v *File) readBlockPalette(r *reader, version int32) error {
	type entry struct {
		name    string
		props   map[string]any
		version int32
	}
	if version == 0 {
		return corruptf("block version 0")
	}
	n, err := r.count(1<<20, "block palette")
	if err != nil {
		return err
	}
	if v.max > 0 && int64(n)*512 > v.max {
		return format.ErrDecodeBudget
	}
	var entries []entry
	for range n {
		e := entry{version: version}
		if e.name, err = r.str(); err != nil {
			return err
		}
		props, err := r.count(64, "property")
		if err != nil {
			return err
		}
		if props > 0 {
			e.props = make(map[string]any, props)
		}
		for range props {
			k, err := r.str()
			if err != nil {
				return err
			}
			t, err := r.u8()
			if err != nil {
				return err
			}
			switch t {
			case 0:
				e.props[k], err = r.u8()
			case 1:
				var i uint32
				i, err = r.u32()
				e.props[k] = int32(i)
			case 2:
				e.props[k], err = r.str()
			default:
				err = corruptf("property of type %d", t)
			}
			if err != nil {
				return err
			}
		}
		entries = append(entries, e)
	}
	overrides, err := r.count(uint64(n), "version")
	if err != nil {
		return err
	}
	at := uint64(0)
	for range overrides {
		d, err := r.uvarint()
		if err != nil {
			return err
		}
		if at += d; at >= uint64(len(entries)) {
			return corruptf("version of block %d of %d", at, len(entries))
		}
		o, err := r.u32()
		if err != nil {
			return err
		}
		entries[at].version = int32(o)
	}
	for _, e := range entries {
		s, derive, err := v.reg.StateOf(e.name, e.props, e.version)
		if err != nil {
			return corruptf("%v", err)
		}
		if derive {
			if v.derive == nil {
				v.derive = map[*format.State]bool{}
			}
			v.derive[s] = true
		}
		v.blocks = append(v.blocks, s)
	}
	return nil
}

func (v *File) readBiomePalette(r *reader) error {
	n, err := r.count(1<<20, "biome palette")
	if err != nil {
		return err
	}
	for range n {
		name, err := r.str()
		if err != nil {
			return err
		}
		v.biomes = append(v.biomes, v.reg.Biome(name))
	}
	return nil
}

// blob is one section of blocks or biomes: the palette entries it uses and an
// index into them for every position.
type blob struct {
	refs  []uint32
	index []byte
}

func readBlob(r *reader) (b blob, err error) {
	n, err := r.count(1<<16, "section palette")
	if err != nil {
		return b, err
	}
	if n == 0 {
		return b, corruptf("a section without a palette")
	}
	b.refs = make([]uint32, n)
	for i := range b.refs {
		v, err := r.uvarint()
		if err != nil {
			return b, err
		}
		if v > 1<<20 {
			return b, corruptf("palette entry %d", v)
		}
		b.refs[i] = uint32(v)
	}
	width, err := r.u8()
	if err != nil {
		return b, err
	}
	if width > 2 || (width == 0) != (n == 1) || width == 1 && n > 256 {
		return b, corruptf("a section of width %d with %d entries", width, n)
	}
	b.index, err = r.take(int(width) * format.SectionSize)
	return b, err
}

// resolve returns the palette of a section and its indices, nil if uniform.
func resolve[T any](b blob, palette []T) ([]T, *[format.SectionSize]uint16, error) {
	pal := make([]T, len(b.refs))
	for i, ref := range b.refs {
		if int(ref) >= len(palette) {
			return nil, nil, corruptf("palette entry %d of %d", ref, len(palette))
		}
		pal[i] = palette[ref]
	}
	if len(b.index) == 0 {
		return pal, nil, nil
	}
	idx := new([format.SectionSize]uint16)
	for i := range idx {
		if len(b.index) == format.SectionSize {
			idx[i] = uint16(b.index[i])
		} else {
			idx[i] = binary.LittleEndian.Uint16(b.index[i*2:])
		}
	}
	return pal, idx, nil
}

// record is the stored form of one chunk.
type record struct {
	x, z     int32
	min, n   int
	layers   [][]blob // by section, nil for an empty one
	biomes   []*blob  // by section, nil where the default applies
	bes      []blockEntity
	entities [][]byte
	tick     int64
	updates  []update
	userData []byte
}

type blockEntity struct {
	x, z uint8
	y    int64
	nbt  []byte
}

type update struct {
	x, z  uint8
	y, at int64
	ref   uint64
}

func readRecord(r *reader, section func(*reader) (blob, error), light bool) (rec record, err error) {
	minSection, err := r.svarint()
	if err != nil {
		return rec, err
	}
	n, err := r.uvarint()
	if err != nil {
		return rec, err
	}
	if minSection < format.MinSection || minSection > format.MaxSection || n < 1 || n > uint64(format.MaxSection+1-minSection) {
		return rec, corruptf("%d sections from %d", n, minSection)
	}
	rec.min, rec.n = int(minSection), int(n)
	present := func() (func(i int) bool, error) {
		set, err := r.take((rec.n + 7) / 8)
		return func(i int) bool { return set[i/8]>>(i%8)&1 != 0 }, err
	}
	has, err := present()
	if err != nil {
		return rec, err
	}
	rec.layers = make([][]blob, rec.n)
	for i := range rec.n {
		if has(i) {
			if rec.layers[i], err = readLayers(r, section); err != nil {
				return rec, err
			}
		}
	}
	if has, err = present(); err != nil {
		return rec, err
	}
	rec.biomes = make([]*blob, rec.n)
	for i := range rec.n {
		if has(i) {
			b, err := section(r)
			if err != nil {
				return rec, err
			}
			rec.biomes[i] = &b
		}
	}
	if light {
		// Light is not converted: servers calculate it when they load a chunk.
		if has, err = present(); err != nil {
			return rec, err
		}
		for i := range rec.n {
			if !has(i) {
				continue
			}
			f, err := r.u8()
			if err != nil {
				return rec, err
			}
			if _, err := r.take(int(f&1+f>>1&1) * 2048); err != nil {
				return rec, err
			}
		}
	}
	if n, err := r.count(1<<20, "block entity"); err != nil {
		return rec, err
	} else {
		for range n {
			var e blockEntity
			xz, err := r.u8()
			if err != nil {
				return rec, err
			}
			e.x, e.z = xz&15, xz>>4
			if e.y, err = r.svarint(); err != nil {
				return rec, err
			}
			if e.nbt, err = r.blob(); err != nil {
				return rec, err
			}
			rec.bes = append(rec.bes, e)
		}
	}
	if n, err := r.count(1<<20, "entity"); err != nil {
		return rec, err
	} else {
		for range n {
			p, err := r.blob()
			if err != nil {
				return rec, err
			}
			rec.entities = append(rec.entities, p)
		}
	}
	if rec.tick, err = r.svarint(); err != nil {
		return rec, err
	}
	if n, err := r.count(1<<20, "block update"); err != nil {
		return rec, err
	} else {
		for range n {
			var u update
			xz, err := r.u8()
			if err != nil {
				return rec, err
			}
			u.x, u.z = xz&15, xz>>4
			if u.y, err = r.svarint(); err != nil {
				return rec, err
			}
			if u.ref, err = r.uvarint(); err != nil {
				return rec, err
			}
			if u.at, err = r.svarint(); err != nil {
				return rec, err
			}
			rec.updates = append(rec.updates, u)
		}
	}
	rec.userData, err = r.blob()
	return rec, err
}

func readLayers(r *reader, section func(*reader) (blob, error)) ([]blob, error) {
	n, err := r.count(format.MaxLayers, "layer")
	if err != nil {
		return nil, err
	}
	layers := make([]blob, n)
	for i := range layers {
		if layers[i], err = section(r); err != nil {
			return nil, err
		}
	}
	return layers, nil
}

// setLayers puts the layers of one section into a chunk.
func (v *File) setLayers(e *format.Editor, section int, layers []blob) error {
	for l, b := range layers {
		pal, idx, err := resolve(b, v.blocks)
		if err != nil {
			return err
		}
		if idx == nil && pal[0].IsAir() {
			continue
		}
		if v.World.Structure == nil && slices.ContainsFunc(pal, func(s *format.State) bool { return v.derive[s] }) {
			e.Edited().LegacyStates = true
		}
		if err := e.SetSection(format.Storage{Section: section, Layer: uint8(l)}, pal, idx); err != nil {
			return err
		}
	}
	return nil
}

// convert turns a record into a chunk of the current version.
func (v *File) convert(rec *record) (*format.Chunk, error) {
	fail := func(err error) (*format.Chunk, error) {
		return nil, fmt.Errorf("chunk (%d,%d): %w", rec.x, rec.z, err)
	}
	e := format.NewEditor(rec.x, rec.z, rec.min, rec.n, v.reg)
	for i, layers := range rec.layers {
		if err := v.setLayers(e, rec.min+i, layers); err != nil {
			return fail(err)
		}
	}
	// Sections without biomes have the default biome of the file, or plains. A
	// chunk with neither has no biomes at all.
	fallback, stored := v.reg.Biome("minecraft:plains"), false
	if v.flags&flagDefaultBiome != 0 {
		i := int(v.flags >> 16)
		if i >= len(v.biomes) {
			return fail(corruptf("default biome %d of %d", i, len(v.biomes)))
		}
		fallback, stored = v.biomes[i], true
	}
	for _, b := range rec.biomes {
		stored = stored || b != nil
	}
	if stored {
		for i, b := range rec.biomes {
			pal, idx := []*format.Biome{fallback}, (*[format.SectionSize]uint16)(nil)
			if b != nil {
				var err error
				if pal, idx, err = resolve(*b, v.biomes); err != nil {
					return fail(err)
				}
			}
			if err := e.SetBiomes(rec.min+i, pal, idx); err != nil {
				return fail(err)
			}
		}
	}
	for _, be := range rec.bes {
		if !e.Contains(int(be.y)) {
			return fail(corruptf("a block entity at Y %d", be.y))
		}
		data, err := format.UnmarshalNBT(be.nbt)
		if err != nil {
			return fail(err)
		}
		e.SetBlockEntity(be.x, int(be.y), be.z, data)
	}
	for i, p := range rec.entities {
		data, err := format.UnmarshalNBT(p)
		if err != nil {
			return fail(err)
		}
		id, ok := data["UniqueID"].(int64)
		if !ok {
			id = madeUpID(rec.x, rec.z, i)
		}
		e.AddEntity(id, data)
	}
	c := e.Edited()
	c.Tick = rec.tick
	for _, u := range rec.updates {
		if u.ref >= uint64(len(v.blocks)) || !e.Contains(int(u.y)) {
			return fail(corruptf("a block update at Y %d for block %d", u.y, u.ref))
		}
		c.Updates = append(c.Updates, format.Update{X: u.x, Z: u.z, Y: int32(u.y), Tick: u.at, State: v.blocks[u.ref]})
	}
	if len(rec.userData) > 0 {
		c.UserData = append([]byte(nil), rec.userData...)
	}
	out, err := e.Chunk()
	if err != nil {
		return fail(err)
	}
	return out, nil
}

// madeUpID returns the ID version 2 gave an entity stored without one.
func madeUpID(x, z int32, index int) int64 {
	var b [16]byte
	binary.LittleEndian.PutUint32(b[0:], uint32(x))
	binary.LittleEndian.PutUint32(b[4:], uint32(z))
	binary.LittleEndian.PutUint64(b[8:], uint64(index))
	return max(1, int64(xxhash.Sum64(b[:])&^(1<<63)))
}

// readStructure reads the content of a structure. Its 16x16x16 cells become the
// sections of chunks.
func (v *File) readStructure(r *reader, section func(*reader) (blob, error)) error {
	s := &format.StructureInfo{}
	for i := range s.Size {
		n, err := r.uvarint()
		if err != nil {
			return err
		}
		if n < 1 || n > format.MaxStructureSide {
			return corruptf("a structure side of %d blocks", n)
		}
		s.Size[i] = int32(n)
	}
	for i := range s.Origin {
		o, err := r.svarint()
		if err != nil {
			return err
		}
		if o < math.MinInt32 || o > math.MaxInt32 {
			return corruptf("structure origin %d", o)
		}
		s.Origin[i] = int32(o)
	}
	if s.Size[1] > format.MaxStructureHeight {
		return fmt.Errorf("pile: the structure is %d blocks high, version 3 holds at most %d", s.Size[1], format.MaxStructureHeight)
	}
	v.World.Structure = s
	nx, ny, nz := int(s.Size[0]+15)/16, int(s.Size[1]+15)/16, int(s.Size[2]+15)/16
	if nx*nz > 1<<20 || nx*ny*nz > 1<<20 {
		return corruptf("a structure of %d cells", nx*ny*nz)
	}
	set, err := r.take((nx*ny*nz + 7) / 8)
	if err != nil {
		return err
	}
	chunks := make([]record, nx*nz)
	for i := range chunks {
		chunks[i] = record{x: int32(i / nz), z: int32(i % nz), n: ny, layers: make([][]blob, ny)}
	}
	for i := range nx * ny * nz {
		if set[i/8]>>(i%8)&1 != 0 {
			if chunks[i/ny].layers[i%ny], err = readLayers(r, section); err != nil {
				return err
			}
		}
	}
	n, err := r.count(1<<20, "block entity")
	if err != nil {
		return err
	}
	for range n {
		var p [3]int
		for i := range p {
			c, err := r.uvarint()
			if err != nil {
				return err
			}
			if c >= uint64(s.Size[i]) {
				return corruptf("a block entity outside the structure")
			}
			p[i] = int(c)
		}
		nbt, err := r.blob()
		if err != nil {
			return err
		}
		c := &chunks[p[0]/16*nz+p[2]/16]
		c.bes = append(c.bes, blockEntity{x: uint8(p[0] & 15), z: uint8(p[2] & 15), y: int64(p[1]), nbt: nbt})
	}
	if n, err = r.count(1<<20, "entity"); err != nil {
		return err
	}
	for range n {
		p, err := r.blob()
		if err != nil {
			return err
		}
		data, err := format.UnmarshalNBT(p)
		if err != nil {
			return err
		}
		c := &chunks[cellOf(data["Pos"], 0, nx)*nz+cellOf(data["Pos"], 2, nz)]
		c.entities = append(c.entities, p)
	}
	v.solid = chunks
	return r.end()
}

// cellOf returns which of n chunks along an axis an entity's position is in.
func cellOf(pos any, axis, n int) int {
	l, _ := pos.([]any)
	if len(l) != 3 {
		return 0
	}
	var f float64
	switch x := l[axis].(type) {
	case float32:
		f = float64(x)
	case float64:
		f = x
	}
	if !(f > 0) {
		return 0
	}
	return int(min(f/16, float64(n-1)))
}

// readMeta reads the settings and user data.
func (v *File) readMeta(r *reader, stats bool) error {
	settings, err := r.blob()
	if err != nil {
		return err
	}
	v.World.Settings = defaultSettings()
	if len(settings) > 0 {
		m, err := format.UnmarshalNBT(settings)
		if err != nil {
			return err
		}
		v.readSettings(m)
	}
	data, err := r.blob()
	if err != nil {
		return err
	}
	if len(data) > 0 {
		v.World.UserData = append([]byte(nil), data...)
	}
	if stats {
		_, err = r.blob()
	}
	return err
}

// defaultSettings are the values of settings a file does not mention.
func defaultSettings() format.Settings {
	return format.Settings{Name: "World", TimeCycle: true, WeatherCycle: true, Difficulty: 2, TickRange: 6}
}

func (v *File) readSettings(m map[string]any) {
	s, c := &v.World.Settings, &v.World.Clock
	get(m, "name", &s.Name)
	get(m, "spawnX", &s.Spawn[0])
	get(m, "spawnY", &s.Spawn[1])
	get(m, "spawnZ", &s.Spawn[2])
	flag(m, "timeCycle", &s.TimeCycle)
	flag(m, "weatherCycle", &s.WeatherCycle)
	get(m, "requiredSleepTicks", &s.RequiredSleepTicks)
	get(m, "defaultGameMode", &s.GameMode)
	get(m, "difficulty", &s.Difficulty)
	get(m, "tickRange", &s.TickRange)
	get(m, "time", &c.Time)
	get(m, "currentTick", &c.Tick)
	get(m, "rainTime", &c.RainTime)
	get(m, "thunderTime", &c.ThunderTime)
	flag(m, "raining", &c.Raining)
	flag(m, "thundering", &c.Thundering)
}

func get[T any](m map[string]any, key string, out *T) {
	if v, ok := m[key].(T); ok {
		*out = v
	}
}

func flag(m map[string]any, key string, out *bool) {
	if v, ok := m[key].(uint8); ok {
		*out = v != 0
	}
}
