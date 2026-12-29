package format

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
)

// SectionSize is the number of positions in one 16x16x16 section.
const SectionSize = 4096

// Chunk is one 16x16 column of a world or a structure, in pile's own form:
// blocks are named states instead of a server's runtime IDs, so nothing is lost
// when a server does not know a block. A finished Chunk is never changed and
// may share memory with the group it was read from, so it is safe to use from
// many goroutines. Use Edit to make a changed copy.
type Chunk struct {
	// X and Z are the chunk's coordinates: block coordinates divided by 16.
	X, Z int32
	// MinSection is the lowest section, a block's Y divided by 16, and Sections
	// is how many there are. Blocks outside of them do not exist.
	MinSection, Sections int
	// Tick is the world's tick when the chunk was stored. Updates are due at
	// ticks counted by the same clock.
	Tick int64
	// LegacyStates marks a chunk converted from an older Minecraft version whose
	// blocks have not been matched to their neighbours yet, such as fences that
	// are not connected. Dragonfly does that when it loads the chunk.
	LegacyStates bool

	Blocks        Blocks
	Biomes        Biomes
	BlockEntities []BlockEntity // sorted by Y, Z, X
	Entities      []Entity      // sorted by ID
	Updates       []Update      // sorted by Y, Z, X, tick
	UserData      []byte
}

// Blocks holds the blocks of a chunk. The bytes are laid out in whole columns:
// for every x and then z, the 16 blocks from bottom to top of each storage.
type Blocks struct {
	Palette []*State
	// Storages lists the 16x16x16 sections that hold anything but air, sorted by
	// layer and then section.
	Storages []Storage
	// Low and High hold the low and high byte of the palette index of every
	// position. High is nil if all indices fit in one byte.
	Low, High []byte
}

// Storage names one section on one layer. Layer 0 holds the blocks and layer 1
// the water inside waterlogged ones.
type Storage struct {
	Section int
	Layer   uint8
}

// at returns the offset of a position in Low and High.
func (b *Blocks) at(storage int, x, y, z uint8) int {
	return (int(x)<<4|int(z))*len(b.Storages)*16 + storage*16 + int(y)
}

func (b *Blocks) index(at int) int {
	i := int(b.Low[at])
	if b.High != nil {
		i |= int(b.High[at]) << 8
	}
	return i
}

func compareStorages(a, b Storage) int {
	if c := cmp.Compare(a.Layer, b.Layer); c != 0 {
		return c
	}
	return cmp.Compare(a.Section, b.Section)
}

// Biomes holds the biomes of a chunk, one BiomeSection per section from the
// lowest. It is empty if the chunk has no biomes; it then loads as plains.
type Biomes struct {
	Palette  []*Biome
	Sections []BiomeSection
}

// BiomeSection holds the biomes of one section: Uniform everywhere, or if Data
// is not nil, a palette index per position in the order (x<<8)|(z<<4)|y.
type BiomeSection struct {
	Uniform uint8
	Data    []byte
}

func (s BiomeSection) same(o BiomeSection) bool {
	if s.Data == nil || o.Data == nil {
		return s.Data == nil && o.Data == nil && s.Uniform == o.Uniform
	}
	return &s.Data[0] == &o.Data[0] || bytes.Equal(s.Data, o.Data)
}

// BlockEntity is the data of a block such as a chest. X and Z are the position
// inside the chunk, 0 to 15. NBT does not repeat the position.
type BlockEntity struct {
	X, Z uint8
	Y    int32
	NBT  []byte
}

// Entity is a mob, item or other entity. Its position is in its NBT, in world
// coordinates.
type Entity struct {
	ID  int64
	NBT []byte
}

// Update is a block update due at a tick.
type Update struct {
	X, Z  uint8
	Y     int32
	Tick  int64
	State *State
}

func comparePositions(ax, az uint8, ay int32, bx, bz uint8, by int32) int {
	if c := cmp.Compare(ay, by); c != 0 {
		return c
	}
	if c := cmp.Compare(az, bz); c != 0 {
		return c
	}
	return cmp.Compare(ax, bx)
}

func compareBlockEntities(a, b BlockEntity) int {
	return comparePositions(a.X, a.Z, a.Y, b.X, b.Z, b.Y)
}

// compactUpdates drops updates that are the same as the one before. Two block states of
// an older version can have become the same one.
func compactUpdates(sorted []Update) []Update {
	return slices.CompactFunc(sorted, func(a, b Update) bool { return compareUpdates(a, b) == 0 })
}

func compareUpdates(a, b Update) int {
	if c := comparePositions(a.X, a.Z, a.Y, b.X, b.Z, b.Y); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Tick, b.Tick); c != 0 {
		return c
	}
	return compareStates(a.State, b.State)
}

// Block returns the state at a position, where x and z are 0 to 15 and y is the
// block's Y.
func (c *Chunk) Block(x uint8, y int, z uint8, layer uint8, reg *Registry) *State {
	i, ok := slices.BinarySearchFunc(c.Blocks.Storages, Storage{Section: y >> 4, Layer: layer}, compareStorages)
	if !ok {
		return reg.airState
	}
	return c.Blocks.Palette[c.Blocks.index(c.Blocks.at(i, x, uint8(y&15), z))]
}

// States returns the block states that the chunk uses, without air if all of a
// section is air.
func (c *Chunk) States() []*State {
	used := make([]bool, max(len(c.Blocks.Palette), 256))
	if c.Blocks.High == nil {
		for _, p := range c.Blocks.Low {
			used[p] = true
		}
	} else {
		for at := range c.Blocks.Low {
			used[c.Blocks.index(at)] = true
		}
	}
	var out []*State
	for i, s := range c.Blocks.Palette {
		if used[i] {
			out = append(out, s)
		}
	}
	return out
}

// Empty reports whether the chunk holds nothing at all: no blocks, entities,
// updates or user data. A stored empty chunk still means "nothing here", where a
// missing one sends the server to its world generator.
func (c *Chunk) Empty() bool {
	return len(c.Blocks.Storages) == 0 && len(c.BlockEntities) == 0 && len(c.Entities) == 0 &&
		len(c.Updates) == 0 && len(c.UserData) == 0
}

// Memory estimates how many bytes the chunk occupies.
func (c *Chunk) Memory() int {
	n := chunkCost + len(c.Blocks.Low) + len(c.Blocks.High) + 8*len(c.Blocks.Palette) + len(c.UserData)
	for _, s := range c.Biomes.Sections {
		n += len(s.Data) + 32
	}
	for _, e := range c.BlockEntities {
		n += len(e.NBT) + 48
	}
	for _, e := range c.Entities {
		n += len(e.NBT) + 48
	}
	return n + 40*len(c.Updates)
}

// Equal reports whether two chunks hold the same content. The clock of a chunk
// only matters relative to its updates: a server stores a new one each time.
func (c *Chunk) Equal(o *Chunk) bool {
	if c == o {
		return true
	}
	if c.X != o.X || c.Z != o.Z || c.MinSection != o.MinSection || c.Sections != o.Sections ||
		c.LegacyStates != o.LegacyStates || !bytes.Equal(c.UserData, o.UserData) {
		return false
	}
	return slices.EqualFunc(c.BlockEntities, o.BlockEntities, func(a, b BlockEntity) bool {
		return compareBlockEntities(a, b) == 0 && bytes.Equal(a.NBT, b.NBT)
	}) && slices.EqualFunc(c.Entities, o.Entities, func(a, b Entity) bool {
		return a.ID == b.ID && bytes.Equal(a.NBT, b.NBT)
	}) && slices.EqualFunc(c.Updates, o.Updates, func(a, b Update) bool {
		return comparePositions(a.X, a.Z, a.Y, b.X, b.Z, b.Y) == 0 && a.Tick-c.Tick == b.Tick-o.Tick && a.State.Same(b.State)
	}) && c.Blocks.equal(&o.Blocks) && c.Biomes.equal(&o.Biomes)
}

func (b *Blocks) equal(o *Blocks) bool {
	if !slices.Equal(b.Storages, o.Storages) {
		return false
	}
	// match remembers which entry of o each entry of b turned out to equal.
	match := make([]int, len(b.Palette))
	for i := range match {
		match[i] = -1
	}
	if b.High == nil && o.High == nil {
		// Runs of equal bytes are common, so compare a run only once.
		pa, pb, ok := -1, -1, true
		for at, x := range b.Low {
			y := o.Low[at]
			if int(x) == pa && int(y) == pb {
				continue
			}
			pa, pb = int(x), int(y)
			if match[pa] != pb {
				if ok = b.Palette[pa].Same(o.Palette[pb]); !ok {
					return false
				}
				match[pa] = pb
			}
		}
		return true
	}
	for at := range b.Low {
		x, y := b.index(at), o.index(at)
		if match[x] != y {
			if !b.Palette[x].Same(o.Palette[y]) {
				return false
			}
			match[x] = y
		}
	}
	return true
}

func (b *Biomes) equal(o *Biomes) bool {
	if len(b.Sections) != len(o.Sections) {
		return false
	}
	name := func(b *Biomes, s BiomeSection, i int) string {
		if s.Data != nil {
			return b.Palette[s.Data[i]].Name
		}
		return b.Palette[s.Uniform].Name
	}
	for i, x := range b.Sections {
		y := o.Sections[i]
		if x.Data == nil && y.Data == nil {
			if name(b, x, 0) != name(o, y, 0) {
				return false
			}
			continue
		}
		var last [2]int
		last[0] = -1
		for at := range SectionSize {
			cur := [2]int{int(x.Uniform), int(y.Uniform)}
			if x.Data != nil {
				cur[0] = int(x.Data[at])
			}
			if y.Data != nil {
				cur[1] = int(y.Data[at])
			}
			if cur == last {
				continue
			}
			last = cur
			if b.Palette[cur[0]].Name != o.Palette[cur[1]].Name {
				return false
			}
		}
	}
	return true
}

// Check reports content that cannot be stored. structure tells whether the chunk
// belongs to a structure. Chunks from an Editor or a file are always valid.
func (c *Chunk) Check(structure bool) error { return c.check(structure) }

// check reports content that a reader would refuse. structure allows Nothing
// and forbids what only worlds have.
func (c *Chunk) check(structure bool) error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("pile: chunk (%d,%d): %w", c.X, c.Z, fmt.Errorf(format, args...))
	}
	if c.Sections < 1 || c.MinSection < MinSection || c.MinSection+c.Sections-1 > MaxSection {
		return fail("sections %d to %d are outside of %d to %d", c.MinSection, c.MinSection+c.Sections-1, MinSection, MaxSection)
	}
	inside := func(y int32) bool {
		return int(y>>4) >= c.MinSection && int(y>>4) < c.MinSection+c.Sections
	}
	b := &c.Blocks
	if len(b.Low) != len(b.Storages)*SectionSize || b.High != nil && len(b.High) != len(b.Low) {
		return fail("block data has the wrong size")
	}
	if len(b.Palette) > maxPalette {
		return fail("%d different blocks, limit %d", len(b.Palette), maxPalette)
	}
	for i, s := range b.Storages {
		if s.Section < c.MinSection || s.Section >= c.MinSection+c.Sections {
			return fail("part %d is outside the chunk", s.Section)
		}
		if s.Layer >= MaxLayers {
			return fail("more than %d layers", MaxLayers)
		}
		if i > 0 && compareStorages(b.Storages[i-1], s) >= 0 {
			return fail("sections are out of order")
		}
	}
	if !structure && slices.Contains(b.Palette, Nothing) {
		return fail("only structures can hold nothing")
	}
	if n := len(c.Biomes.Sections); n != 0 && n != c.Sections {
		return fail("%d biome sections for %d sections", n, c.Sections)
	}
	if len(c.Biomes.Palette) > maxBiomes {
		return fail("%d different biomes, limit %d", len(c.Biomes.Palette), maxBiomes)
	}
	for _, n := range []int{len(c.BlockEntities), len(c.Entities), len(c.Updates)} {
		if n > maxPerChunk {
			return fail("%d entries of one kind, limit %d", n, maxPerChunk)
		}
	}
	for i, e := range c.BlockEntities {
		if !inside(e.Y) || e.X > 15 || e.Z > 15 {
			return fail("block entity at Y %d is outside the chunk", e.Y)
		}
		if i > 0 && compareBlockEntities(c.BlockEntities[i-1], e) >= 0 {
			return fail("two block entities at one position")
		}
		if err := checkBlob(e.NBT, "block entity"); err != nil {
			return fail("%w", err)
		}
	}
	for i, e := range c.Entities {
		if i > 0 && c.Entities[i-1].ID > e.ID {
			return fail("entities are out of order")
		}
		if err := checkBlob(e.NBT, "entity"); err != nil {
			return fail("%w", err)
		}
	}
	for i, u := range c.Updates {
		if !inside(u.Y) || u.X > 15 || u.Z > 15 {
			return fail("block update at Y %d is outside the chunk", u.Y)
		}
		if u.State == nil || u.State == Nothing {
			return fail("a block update without a block")
		}
		if i > 0 && compareUpdates(c.Updates[i-1], u) >= 0 {
			return fail("a block update is stored twice")
		}
	}
	if structure && (len(c.Biomes.Sections) > 0 || len(c.Updates) > 0 || c.Tick != 0 || c.LegacyStates) {
		return fail("structures have no biomes, block updates or clock")
	}
	if err := checkBlob(c.UserData, "user data"); err != nil {
		return fail("%w", err)
	}
	return nil
}

// weight is roughly the size of the chunk in the body of a group. Equal chunks
// weigh the same whatever they were made from, so they are grouped the same.
func (c *Chunk) weight() int {
	n := len(c.Blocks.Storages)*SectionSize + len(c.UserData)
	for _, s := range c.Biomes.Sections {
		n += len(s.Data)
	}
	for _, e := range c.BlockEntities {
		n += len(e.NBT)
	}
	for _, e := range c.Entities {
		n += len(e.NBT)
	}
	return n
}

// orNone returns no biomes if there are only plains, because chunks without
// biomes are plains.
func (b Biomes) orNone() Biomes {
	for _, s := range b.Sections {
		if s.Data != nil {
			s = uniformBiomes(s.Data)
		}
		if s.Data != nil || int(s.Uniform) >= len(b.Palette) || b.Palette[s.Uniform].Name != fallbackBiome {
			return b
		}
	}
	return Biomes{}
}

// With returns the chunk for use with another registry. It shares all but its
// states with c.
func (c *Chunk) With(reg *Registry) *Chunk {
	state := func(s *State) *State {
		if s.Name == "" {
			return Nothing
		}
		return reg.state([]byte(s.enc), s.Version, func() (string, map[string]any) { return s.Name, normalProperties(s.Properties) }).state
	}
	n := *c
	n.Blocks.Palette = make([]*State, len(c.Blocks.Palette))
	for i, s := range c.Blocks.Palette {
		n.Blocks.Palette[i] = state(s)
	}
	n.Updates = slices.Clone(c.Updates)
	for i, u := range n.Updates {
		n.Updates[i].State = state(u.State)
	}
	// The order depends on the names, and two can have become the same.
	slices.SortStableFunc(n.Updates, compareUpdates)
	n.Updates = compactUpdates(n.Updates)
	return &n
}

// uses reports whether any block is one of the states of the palette that are marked.
func (b *Blocks) uses(marked []bool) bool {
	if b.High == nil {
		for _, p := range b.Low {
			if marked[p] {
				return true
			}
		}
		return false
	}
	for i := range b.Low {
		if marked[b.index(i)] {
			return true
		}
	}
	return false
}
