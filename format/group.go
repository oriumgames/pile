package format

import (
	"bytes"
	"cmp"
	"fmt"
	"math/bits"
	"slices"
	"sync"
)

// Group is a decoded group: up to MaxGroupChunks chunks of one dimension, with
// everything needed to read them.
type Group struct {
	// Dimension is the name of the dimension, such as overworld. It is empty in
	// structures.
	Dimension string
	// BlockVersion is the Minecraft version the blocks were written at.
	BlockVersion int32
	// Chunks are in the order of the file.
	Chunks []*Chunk
	// Size estimates how many bytes of memory the group occupies.
	Size int
}

// Overworld is the name of the main dimension. Files leave it out.
const Overworld = "overworld"

// Section types of a group.
const (
	partBlockEntities = 1
	partEntities      = 2
	partUpdates       = 3
	partClocks        = 4
	partUserData      = 5
	partLegacyStates  = 6
	partGroupMax      = 6
)

// Tags of biome sections past the palette.
const (
	biomeBelow = 254 // the same biomes as the section below
	biomeData  = 255 // one palette index per position
)

// Order compares two chunk positions by the order in which chunks are stored:
// along a Z-shaped curve that keeps neighbours close.
func Order(ax, az, bx, bz int32) int { return cmp.Compare(mortonKey(ax, az), mortonKey(bx, bz)) }

// GroupLimit is the size of decoded blocks past which a group should not grow.
const GroupLimit = 16 << 20

// groupChunks is how many chunks go in a group of a large world. Larger groups
// compress better, but loading any chunk reads all of its group.
const groupChunks = 64

// smallWorld is how many chunks a world has at most for its groups to be as
// large as possible. A world this small is usually loaded whole.
const smallWorld = 4 * MaxGroupChunks

// PlanGroups sorts the positions of the chunks of one dimension and splits them
// into groups, returning slices of them. In large worlds, whole 8x8 areas stay
// together, so that a change far away does not move every chunk to another
// group.
func PlanGroups(positions [][2]int32) [][][2]int32 {
	slices.SortFunc(positions, func(a, b [2]int32) int { return Order(a[0], a[1], b[0], b[1]) })
	if n := len(positions); n <= smallWorld {
		if n == 0 {
			return nil
		}
		parts := (n + MaxGroupChunks - 1) / MaxGroupChunks
		return slices.Collect(slices.Chunk(positions, (n+parts-1)/parts))
	}
	var groups [][][2]int32
	start := 0
	for i := 0; i < len(positions); {
		end := i // of the 8x8 area
		for end < len(positions) && positions[end][0]>>3 == positions[i][0]>>3 && positions[end][1]>>3 == positions[i][1]>>3 {
			end++
		}
		if end-start > groupChunks {
			groups = append(groups, positions[start:i])
			start = i
		}
		i = end
	}
	return append(groups, positions[start:])
}

// SplitGroup splits the chunks of a planned group further if they cannot be
// stored in one: because they differ in height, because they are very large, or
// because they have too many different blocks or biomes together.
func SplitGroup(chunks []*Chunk) [][]*Chunk {
	type span struct{ min, n int }
	var spans []span
	groups := map[span][]*Chunk{}
	for _, c := range chunks {
		k := span{c.MinSection, c.Sections}
		if groups[k] == nil {
			spans = append(spans, k)
		}
		groups[k] = append(groups[k], c)
	}
	var out [][]*Chunk
	for _, k := range spans {
		g := groups[k]
		start, size := 0, 0
		names := newPaletteUnion(g)
		for i, c := range g {
			full := !names.add(c)
			if i > start && (full || size+c.weight() > GroupLimit) {
				out = append(out, g[start:i])
				start, size = i, 0
				names = newPaletteUnion(g[i:])
				names.add(c)
			}
			size += c.weight()
		}
		out = append(out, g[start:])
	}
	return out
}

// paletteUnion collects the different blocks and biomes of the chunks of a group.
// It is nil if there cannot be too many, as almost always.
type paletteUnion struct {
	states map[stateID]struct{}
	biomes map[string]struct{}
}

type stateID struct {
	enc     string
	version int32
}

func newPaletteUnion(chunks []*Chunk) *paletteUnion {
	states, biomes := 0, 1
	for _, c := range chunks {
		states += len(c.Blocks.Palette) + len(c.Updates)
		biomes += len(c.Biomes.Palette)
	}
	if states <= maxPalette && biomes <= maxBiomes {
		return nil
	}
	return &paletteUnion{map[stateID]struct{}{}, map[string]struct{}{}}
}

// add adds a chunk and reports whether one group can hold all so far.
func (u *paletteUnion) add(c *Chunk) bool {
	if u == nil {
		return true
	}
	for _, s := range c.Blocks.Palette {
		u.states[stateID{s.enc, s.Version}] = struct{}{}
	}
	for _, t := range c.Updates {
		u.states[stateID{t.State.enc, t.State.Version}] = struct{}{}
	}
	for _, b := range c.Biomes.Palette {
		u.biomes[b.Name] = struct{}{}
	}
	if len(c.Biomes.Sections) == 0 {
		u.biomes[fallbackBiome] = struct{}{}
	}
	return len(u.states) <= maxPalette && len(u.biomes) <= maxBiomes
}

// EncodeGroup encodes chunks of one dimension that have the same vertical range,
// in the order of PlanGroups. An empty dimension means a structure. It returns
// the stored bytes and whether they are compressed. Equal content gives equal
// bytes.
func EncodeGroup(dimension string, chunks []*Chunk, c Compression) (stored []byte, compressed bool, err error) {
	defer encodeSlot()()
	body, blocks, err := encodeGroup(dimension, chunks)
	if err != nil {
		return nil, false, err
	}
	stored, compressed = c.compress(body, len(body)-blocks)
	if err := checkGroup(stored, compressed, dimension, chunks); err != nil {
		// Perhaps the compression is to blame. It is not worth losing a world.
		stored, compressed = body, false
		if err := checkGroup(stored, compressed, dimension, chunks); err != nil {
			return nil, false, err
		}
	}
	return stored, compressed, nil
}

// plain is a registry that takes states as they are.
var plain = sync.OnceValue(func() *Registry { return NewRegistry(nil) })

// checkGroup reads a group that was just encoded and compares it with what it
// should hold. A checksum only tells that the bytes are those that were written,
// not that they were right.
func checkGroup(stored []byte, compressed bool, dimension string, chunks []*Chunk) error {
	g, err := DecodeGroup(stored, compressed, dimension == "", plain(), Limits{})
	if err != nil {
		return fmt.Errorf("pile: chunks could not be read again after they were encoded: %w", err)
	}
	if g.Dimension != dimension || len(g.Chunks) != len(chunks) {
		return fmt.Errorf("pile: %d chunks of %q became %d of %q when they were encoded", len(chunks), dimension, len(g.Chunks), g.Dimension)
	}
	for i, c := range g.Chunks {
		if !c.Equal(chunks[i]) || c.Tick != chunks[i].Tick {
			return fmt.Errorf("pile: chunk (%d,%d) changed when it was encoded", c.X, c.Z)
		}
	}
	return nil
}

// encodeGroup returns the body of a group and how many bytes at its end are
// blocks.
func encodeGroup(dimension string, chunks []*Chunk) (body []byte, blocks int, err error) {
	if len(chunks) == 0 || len(chunks) > MaxGroupChunks {
		return nil, 0, corruptf("a group of %d chunks", len(chunks))
	}
	structure := dimension == ""
	if err := checkString(dimension, "dimension name"); err != nil {
		return nil, 0, err
	}
	size := 1 << 10
	for i, c := range chunks {
		if err := c.check(structure); err != nil {
			return nil, 0, err
		}
		if c.MinSection != chunks[0].MinSection || c.Sections != chunks[0].Sections {
			return nil, 0, corruptf("chunks of one group have different heights")
		}
		if i > 0 && Order(chunks[i-1].X, chunks[i-1].Z, c.X, c.Z) >= 0 {
			return nil, 0, corruptf("chunks of a group are out of order")
		}
		size += len(c.Blocks.Low) + 256
	}
	w := &writer{b: make([]byte, 0, size)}
	w.i32(writeBlockVersion)
	if dimension == Overworld || structure {
		w.str("")
	} else {
		w.str(dimension)
	}
	w.svarint(int64(chunks[0].MinSection))
	w.uvarint(uint64(chunks[0].Sections))
	w.uvarint(uint64(len(chunks)))
	var px, pz int32
	for _, c := range chunks {
		w.svarint(int64(c.X) - int64(px))
		w.svarint(int64(c.Z) - int64(pz))
		px, pz = c.X, c.Z
	}
	pal, remap, err := groupPalette(chunks)
	if err != nil {
		return nil, 0, err
	}
	writeBlockPalette(w, pal)
	biomes, bioRemap, err := groupBiomes(chunks)
	if err != nil {
		return nil, 0, err
	}
	w.uvarint(uint64(len(biomes)))
	for _, b := range biomes {
		w.str(b.Name)
	}
	for _, c := range chunks {
		writeStorages(w, c)
	}
	if len(biomes) > 1 {
		writeBiomes(w, chunks, bioRemap)
	}
	if err := writeEntries(w, chunks, pal); err != nil {
		return nil, 0, err
	}
	at := w.len()
	for i, c := range chunks {
		w.b = appendPlane(w.b, &c.Blocks, remap[i], 0)
	}
	if len(pal) > 256 {
		for i, c := range chunks {
			w.b = appendPlane(w.b, &c.Blocks, remap[i], 8)
		}
	}
	if w.len() > maxGroupBody {
		return nil, 0, corruptf("a group of %d bytes, limit %d", w.len(), maxGroupBody)
	}
	return w.bytes(), w.len() - at, nil
}

// groupPalette builds the palette of a group, most used block first, and the
// number each entry of each chunk's palette gets in it.
func groupPalette(chunks []*Chunk) ([]*State, [][]uint16, error) {
	type entry struct {
		state *State
		count uint64
	}
	var entries []entry
	byPtr := map[*State]int{}
	byKey := map[string]int{}
	add := func(s *State, n uint64) int {
		i, ok := byPtr[s]
		if !ok {
			key := s.enc
			if s.overridden() {
				key += string(binaryVersion(s.Version))
			}
			if i, ok = byKey[key]; !ok {
				i = len(entries)
				entries = append(entries, entry{state: s})
				byKey[key] = i
			}
			byPtr[s] = i
		}
		entries[i].count += n
		return i
	}
	local := make([][]int, len(chunks))
	for ci, c := range chunks {
		b := &c.Blocks
		counts := make([]uint64, max(len(b.Palette), 256))
		if b.High == nil {
			for _, p := range b.Low {
				counts[p]++
			}
		} else {
			for at := range b.Low {
				p := b.index(at)
				if p >= len(counts) {
					return nil, nil, corruptf("block %d of a palette of %d", p, len(b.Palette))
				}
				counts[p]++
			}
		}
		local[ci] = make([]int, len(b.Palette))
		for p, n := range counts {
			if n == 0 {
				continue
			}
			if p >= len(b.Palette) {
				return nil, nil, corruptf("block %d of a palette of %d", p, len(b.Palette))
			}
			local[ci][p] = add(b.Palette[p], n)
		}
		for _, u := range c.Updates {
			add(u.State, 0)
		}
	}
	if len(entries) > maxPalette {
		return nil, nil, corruptf("a group with %d different blocks", len(entries))
	}
	order := make([]int, len(entries))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if c := cmp.Compare(entries[b].count, entries[a].count); c != 0 {
			return c
		}
		return compareStates(entries[a].state, entries[b].state)
	})
	final := make([]uint16, len(entries))
	pal := make([]*State, len(entries))
	for to, from := range order {
		final[from] = uint16(to)
		pal[to] = entries[from].state
	}
	remap := make([][]uint16, len(chunks))
	for ci, l := range local {
		remap[ci] = make([]uint16, max(len(l), 256))
		for p, e := range l {
			if len(final) > 0 {
				remap[ci][p] = final[e]
			}
		}
	}
	return pal, remap, nil
}

func binaryVersion(v int32) []byte {
	w := &writer{}
	w.i32(v)
	return w.bytes()
}

// appendPlane appends one byte per position: the group's palette index of the
// block, shifted right.
func appendPlane(out []byte, b *Blocks, remap []uint16, shift int) []byte {
	var table [256]byte
	for i := range table {
		table[i] = byte(remap[i] >> shift)
	}
	at := len(out)
	out = slices.Grow(out, len(b.Low))[:at+len(b.Low)]
	dst := out[at:]
	if b.High == nil {
		for i, p := range b.Low {
			dst[i] = table[p]
		}
		return out
	}
	for i := range dst {
		dst[i] = byte(remap[b.index(i)] >> shift)
	}
	return out
}

// writeStorages writes which sections of each layer hold blocks.
func writeStorages(w *writer, c *Chunk) {
	layers := 0
	if n := len(c.Blocks.Storages); n > 0 {
		layers = int(c.Blocks.Storages[n-1].Layer) + 1
	}
	w.uvarint(uint64(layers))
	size := (c.Sections + 7) / 8
	set := make([]byte, layers*size)
	for _, s := range c.Blocks.Storages {
		i := s.Section - c.MinSection
		set[int(s.Layer)*size+i/8] |= 1 << (i % 8)
	}
	w.raw(set)
}

// groupBiomes is groupPalette for biomes, counted in sections.
func groupBiomes(chunks []*Chunk) ([]*Biome, [][]byte, error) {
	type entry struct {
		biome *Biome
		count int
	}
	var entries []entry
	find := func(b *Biome) int {
		for i, e := range entries {
			if e.biome == b || e.biome.Name == b.Name {
				return i
			}
		}
		entries = append(entries, entry{biome: b})
		return len(entries) - 1
	}
	with := 0
	local := make([][]int, len(chunks))
	for ci, c := range chunks {
		if len(c.Biomes.Sections) > 0 {
			with++
		}
		// Only biomes that the chunk uses. It can share its palette with others.
		var used [256]bool
		for _, s := range c.Biomes.Sections {
			if s.Data == nil {
				used[s.Uniform] = true
			}
			for _, p := range s.Data {
				used[p] = true
			}
		}
		local[ci] = make([]int, len(c.Biomes.Palette))
		for p, u := range used {
			if u && p >= len(c.Biomes.Palette) {
				return nil, nil, corruptf("biome %d of a palette of %d", p, len(c.Biomes.Palette))
			}
			if u {
				local[ci][p] = find(c.Biomes.Palette[p])
			} else if p < len(c.Biomes.Palette) {
				local[ci][p] = -1
			}
		}
		for _, s := range c.Biomes.Sections {
			if s.Data == nil {
				entries[local[ci][s.Uniform]].count++
			}
		}
	}
	if with == 0 {
		return nil, nil, nil
	}
	plains := -1
	if with < len(chunks) {
		// Some chunks have biomes and some do not. The latter load as plains.
		plains = find(&Biome{Name: fallbackBiome})
	}
	if len(entries) > maxBiomes {
		return nil, nil, corruptf("a group with %d different biomes, limit %d", len(entries), maxBiomes)
	}
	order := make([]int, len(entries))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if c := cmp.Compare(entries[b].count, entries[a].count); c != 0 {
			return c
		}
		return cmp.Compare(entries[a].biome.Name, entries[b].biome.Name)
	})
	final := make([]byte, len(entries))
	pal := make([]*Biome, len(entries))
	for to, from := range order {
		final[from] = byte(to)
		pal[to] = entries[from].biome
	}
	remap := make([][]byte, len(chunks))
	for ci, l := range local {
		remap[ci] = make([]byte, 256)
		for p, e := range l {
			if e >= 0 {
				remap[ci][p] = final[e]
			}
		}
		if plains >= 0 && len(chunks[ci].Biomes.Sections) == 0 {
			remap[ci][0] = final[plains]
		}
	}
	return pal, remap, nil
}

// writeBiomes writes one tag per section and then the data of sections that
// have several biomes.
func writeBiomes(w *writer, chunks []*Chunk, remap [][]byte) {
	var data [][]byte
	var tables [][]byte
	for ci, c := range chunks {
		secs := c.Biomes.Sections
		if len(secs) == 0 {
			secs = make([]BiomeSection, c.Sections) // all plains, see groupBiomes
		}
		for i, s := range secs {
			switch {
			case s.Data == nil:
				w.u8(remap[ci][s.Uniform])
			case i > 0 && s.same(secs[i-1]):
				w.u8(biomeBelow)
			default:
				w.u8(biomeData)
				data = append(data, s.Data)
				tables = append(tables, remap[ci])
			}
		}
	}
	for i, d := range data {
		at := w.len()
		w.raw(d)
		for j, p := range w.b[at:] {
			w.b[at+j] = tables[i][p]
		}
	}
}

// part writes a part with a type, unless it is empty.
func (w *writer) part(typ int, body *writer) {
	if body.len() > 0 {
		w.uvarint(uint64(typ) << 1)
		w.blob(body.bytes())
	}
}

// writeEntries writes the parts of a group.
func writeEntries(w *writer, chunks []*Chunk, pal []*State) error {
	counts := func(n func(c *Chunk) int) *writer {
		s, total := &writer{}, 0
		for _, c := range chunks {
			s.uvarint(uint64(n(c)))
			total += n(c)
		}
		if total == 0 {
			return &writer{}
		}
		return s
	}
	// Values of one kind are kept together, because that compresses better.
	bes := counts(func(c *Chunk) int { return len(c.BlockEntities) })
	for _, c := range chunks {
		for _, e := range c.BlockEntities {
			bes.u8(e.X | e.Z<<4)
			bes.svarint(int64(e.Y))
		}
	}
	ents := counts(func(c *Chunk) int { return len(c.Entities) })
	for _, c := range chunks {
		for _, e := range c.Entities {
			ents.u64(uint64(e.ID))
		}
	}
	for _, c := range chunks {
		for _, e := range c.BlockEntities {
			bes.uvarint(uint64(len(e.NBT)))
		}
		for _, e := range c.Entities {
			ents.uvarint(uint64(len(e.NBT)))
		}
	}
	for _, c := range chunks {
		for _, e := range c.BlockEntities {
			bes.raw(e.NBT)
		}
		for _, e := range c.Entities {
			ents.raw(e.NBT)
		}
	}
	w.part(partBlockEntities, bes)
	w.part(partEntities, ents)

	ups := counts(func(c *Chunk) int { return len(c.Updates) })
	if ups.len() > 0 {
		ref := make(map[*State]int, len(pal))
		for i, s := range pal {
			ref[s] = i
		}
		for _, c := range chunks {
			for _, u := range c.Updates {
				i, ok := ref[u.State]
				if !ok {
					i = slices.IndexFunc(pal, u.State.Same)
				}
				ups.u8(u.X | u.Z<<4)
				ups.svarint(int64(u.Y))
				ups.uvarint(uint64(i))
				ups.svarint(u.Tick - c.Tick)
			}
		}
	}
	w.part(partUpdates, ups)

	clocks, users, legacy := &writer{}, &writer{}, &writer{}
	if slices.ContainsFunc(chunks, func(c *Chunk) bool { return c.Tick != 0 }) {
		for _, c := range chunks {
			clocks.svarint(c.Tick)
		}
	}
	if slices.ContainsFunc(chunks, func(c *Chunk) bool { return len(c.UserData) > 0 }) {
		for _, c := range chunks {
			users.uvarint(uint64(len(c.UserData)))
		}
		for _, c := range chunks {
			users.raw(c.UserData)
		}
	}
	if slices.ContainsFunc(chunks, func(c *Chunk) bool { return c.LegacyStates }) {
		set := make([]byte, (len(chunks)+7)/8)
		for i, c := range chunks {
			if c.LegacyStates {
				set[i/8] |= 1 << (i % 8)
			}
		}
		legacy.raw(set)
	}
	w.part(partClocks, clocks)
	w.part(partUserData, users)
	w.part(partLegacyStates, legacy)
	return nil
}

// DecodeGroup decodes a stored group. The chunks share memory with each other,
// and with stored if it is not compressed. structure tells what kind of file the
// group comes from.
func DecodeGroup(stored []byte, compressed, structure bool, reg *Registry, lim Limits) (*Group, error) {
	b := lim.budget()
	body, err := decompress(stored, compressed, maxGroupBody, b)
	if err != nil {
		return nil, err
	}
	d := &groupDecoder{r: &reader{b: body}, reg: reg, structure: structure, budget: b, strict: b != nil}
	if err := d.decode(); err != nil {
		return nil, err
	}
	d.g.Size = len(body)
	for _, c := range d.g.Chunks {
		d.g.Size += c.Memory() - len(c.Blocks.Low) - len(c.Blocks.High)
	}
	return &d.g, nil
}

type groupDecoder struct {
	r         *reader
	reg       *Registry
	structure bool
	budget    *budget
	// strict charges for the memory that NBT turns into.
	strict bool
	g      Group
	pal    []*State
	derive []bool // see readBlockPalette
}

func (d *groupDecoder) decode() error {
	r := d.r
	v, err := r.u32()
	if err != nil {
		return err
	}
	if d.g.BlockVersion = int32(v); v == 0 {
		return corruptf("block version 0")
	}
	if d.g.Dimension, err = r.str(); err != nil {
		return err
	}
	switch {
	case d.structure && d.g.Dimension != "":
		return corruptf("a structure with a dimension")
	case d.g.Dimension == Overworld:
		return corruptf("the overworld is written without its name")
	case d.g.Dimension == "" && !d.structure:
		d.g.Dimension = Overworld
	}
	minSection, err := r.svarint()
	if err != nil {
		return err
	}
	sections, err := r.uvarint()
	if err != nil {
		return err
	}
	if minSection < MinSection || minSection > MaxSection || sections < 1 || sections > uint64(MaxSection+1-minSection) {
		return corruptf("%d sections from %d", sections, minSection)
	}
	if d.structure && minSection != 0 {
		return corruptf("a structure that starts at section %d", minSection)
	}
	if err := d.positions(int(minSection), int(sections)); err != nil {
		return err
	}
	if d.pal, d.derive, err = readBlockPalette(r, d.reg, d.g.BlockVersion, d.structure, d.budget); err != nil {
		return err
	}
	biomes, err := readBiomePalette(r, d.reg)
	if err != nil {
		return err
	}
	if d.structure && len(biomes) > 0 {
		return corruptf("a structure with biomes")
	}
	total, err := d.storages()
	if err != nil {
		return err
	}
	// The blocks are at the end.
	blocks := total * SectionSize
	if len(d.pal) > 256 {
		blocks *= 2
	}
	if blocks > r.remaining() {
		return corruptf("%d sections do not fit", total)
	}
	end := len(r.b) - blocks
	if err := d.blocks(r.b[end:]); err != nil {
		return err
	}
	r.b = r.b[:end]
	if len(biomes) > 0 {
		if err := d.biomes(biomes); err != nil {
			return err
		}
	}
	return r.eachPart(partGroupMax, d.part, func(uint64, []byte) error { return nil })
}

func (d *groupDecoder) positions(minSection, sections int) error {
	n, err := d.r.count(MaxGroupChunks, "chunk")
	if err != nil {
		return err
	}
	if n == 0 {
		return corruptf("a group without chunks")
	}
	if err := d.budget.charge(int64(n) * chunkCost); err != nil {
		return err
	}
	chunks := make([]Chunk, n)
	d.g.Chunks = make([]*Chunk, n)
	var x, z int64
	for i := range chunks {
		dx, err := d.r.svarint()
		if err != nil {
			return err
		}
		dz, err := d.r.svarint()
		if err != nil {
			return err
		}
		nx, nz := x+dx, z+dz
		if nx != int64(int32(nx)) || nz != int64(int32(nz)) {
			return corruptf("chunk position out of range")
		}
		if d.structure && (nx < 0 || nz < 0 || nx > MaxStructureSide/16 || nz > MaxStructureSide/16) {
			return corruptf("chunk (%d,%d) is outside the structure", nx, nz)
		}
		if i > 0 && Order(int32(x), int32(z), int32(nx), int32(nz)) >= 0 {
			return corruptf("chunks of a group are out of order")
		}
		x, z = nx, nz
		chunks[i] = Chunk{X: int32(x), Z: int32(z), MinSection: minSection, Sections: sections}
		d.g.Chunks[i] = &chunks[i]
	}
	return nil
}

// storages reads which sections of each layer hold blocks, and returns how many
// there are in total.
func (d *groupDecoder) storages() (total int, err error) {
	r := d.r
	for _, c := range d.g.Chunks {
		layers, err := r.count(MaxLayers, "layer")
		if err != nil {
			return 0, err
		}
		n := 0
		for l := range layers {
			set, err := r.take((c.Sections + 7) / 8)
			if err != nil {
				return 0, err
			}
			if err := bitsetTail(set, c.Sections); err != nil {
				return 0, err
			}
			// Refuse what cannot fit before it takes any memory: one bit of the
			// file stands for a whole section.
			more := 0
			for _, b := range set {
				more += bits.OnesCount8(b)
			}
			if (total+len(c.Blocks.Storages)+more)*SectionSize > r.remaining() {
				return 0, corruptf("the blocks do not fit")
			}
			if err := d.budget.charge(int64(more) * 32); err != nil {
				return 0, err
			}
			for i, b := range set {
				for ; b != 0; b &= b - 1 {
					sec := c.MinSection + i*8 + bits.TrailingZeros8(b)
					c.Blocks.Storages = append(c.Blocks.Storages, Storage{Section: sec, Layer: uint8(l)})
				}
			}
			if l == layers-1 && len(c.Blocks.Storages) == n {
				return 0, corruptf("the highest layer of a chunk is empty")
			}
			n = len(c.Blocks.Storages)
		}
		total += n
	}
	return total, nil
}

// blocks hands every chunk its part of the block data p.
func (d *groupDecoder) blocks(p []byte) error {
	if len(p) > 0 && len(d.pal) == 0 {
		return corruptf("blocks without a palette")
	}
	next := func(c *Chunk) []byte {
		n := len(c.Blocks.Storages) * SectionSize
		part := p[:n:n]
		p = p[n:]
		return part
	}
	for _, c := range d.g.Chunks {
		c.Blocks.Palette, c.Blocks.Low = d.pal, next(c)
	}
	if len(d.pal) > 256 {
		for _, c := range d.g.Chunks {
			c.Blocks.High = next(c)
		}
	}
	if len(d.pal) < 1<<16 && len(d.pal) != 256 {
		for _, c := range d.g.Chunks {
			if err := c.Blocks.checkIndices(); err != nil {
				return err
			}
		}
	}
	if d.derive != nil && !d.structure {
		for _, c := range d.g.Chunks {
			c.LegacyStates = c.Blocks.uses(d.derive)
		}
	}
	return nil
}

// checkIndices refuses blocks that name a palette entry that does not exist.
func (b *Blocks) checkIndices() error {
	if b.High == nil {
		if m := checkBytes(b.Low, len(b.Palette)); m >= 0 {
			return corruptf("block %d of a palette of %d", m, len(b.Palette))
		}
		return nil
	}
	for at := range b.Low {
		if p := b.index(at); p >= len(b.Palette) {
			return corruptf("block %d of a palette of %d", p, len(b.Palette))
		}
	}
	return nil
}

// checkBytes returns the first byte that is n or more, or -1. It looks at 32
// bytes at a time, because it runs over all blocks of a world.
func checkBytes(p []byte, n int) int {
	const highs = 0x80 * lows
	// Adding this to the low seven bits of a byte sets its high bit if they are
	// at least n, or for a large n, at least n - 128.
	add := uint64(0x80-n&0x7F) * lows
	if n&0x7F == 0 {
		add = highs
	}
	rest, whole := p, len(p)&^31
	for at := 0; at < whole; at += 32 {
		b := p[at : at+32 : at+32]
		v0, v1, v2, v3 := le64(b), le64(b[8:]), le64(b[16:]), le64(b[24:])
		s0, s1, s2, s3 := v0&^highs+add, v1&^highs+add, v2&^highs+add, v3&^highs+add
		if n <= 0x80 {
			s0, s1, s2, s3 = s0|v0, s1|v1, s2|v2, s3|v3
		} else {
			s0, s1, s2, s3 = s0&v0, s1&v1, s2&v2, s3&v3
		}
		if (s0|s1|s2|s3)&highs != 0 {
			break // the loop below finds it
		}
		rest = p[at+32:]
	}
	for _, b := range rest {
		if int(b) >= n {
			return int(b)
		}
	}
	return -1
}

func (d *groupDecoder) biomes(pal []*Biome) error {
	if len(pal) == 1 {
		for _, c := range d.g.Chunks {
			c.Biomes = Biomes{Palette: pal, Sections: make([]BiomeSection, c.Sections)}.orNone()
		}
		return d.budget.charge(int64(len(d.g.Chunks)*d.g.Chunks[0].Sections) * 32)
	}
	n := d.g.Chunks[0].Sections
	tags, err := d.r.take(n * len(d.g.Chunks))
	if err != nil {
		return err
	}
	if err := d.budget.charge(int64(len(tags)) * 32); err != nil {
		return err
	}
	data, err := d.r.take(bytes.Count(tags, []byte{biomeData}) * SectionSize)
	if err != nil {
		return err
	}
	if m := checkBytes(data, len(pal)); m >= 0 {
		return corruptf("biome %d of a palette of %d", m, len(pal))
	}
	for ci, c := range d.g.Chunks {
		secs := make([]BiomeSection, n)
		for i, t := range tags[ci*n : ci*n+n] {
			switch {
			case t == biomeData:
				secs[i].Data, data = data[:SectionSize:SectionSize], data[SectionSize:]
			case t == biomeBelow:
				if i == 0 {
					return corruptf("the lowest biomes refer to a section below")
				}
				secs[i] = secs[i-1]
			case int(t) < len(pal):
				secs[i].Uniform = t
			default:
				return corruptf("biome %d of a palette of %d", t, len(pal))
			}
		}
		c.Biomes = Biomes{Palette: pal, Sections: secs}.orNone()
	}
	return nil
}

// eachPart calls f for each section up to the end of the data, and unknown for
// those of a type past known. An unknown section marked as required is refused.
func (r *reader) eachPart(known int, f func(typ int, r *reader) error, unknown func(typ uint64, p []byte) error) error {
	prev := uint64(0)
	for r.remaining() > 0 {
		tag, err := r.uvarint()
		if err != nil {
			return err
		}
		typ, required := tag>>1, tag&1 != 0
		if typ <= prev {
			return corruptf("part %d follows part %d", typ, prev)
		}
		prev = typ
		n, err := r.uvarint()
		if err != nil {
			return err
		}
		if n > uint64(r.remaining()) {
			return corruptf("part %d is %d bytes long, %d are left", typ, n, r.remaining())
		}
		p, err := r.take(int(n))
		if err != nil {
			return err
		}
		if typ > uint64(known) {
			if required {
				return fmt.Errorf("%w: it has a part of type %d", ErrUnsupported, typ)
			}
			if err := unknown(typ, p); err != nil {
				return err
			}
			continue
		}
		if required {
			return corruptf("part %d has the required mark", typ)
		}
		s := &reader{b: p}
		if err := f(int(typ), s); err != nil {
			return err
		}
		if s.remaining() != 0 {
			return corruptf("part %d has %d bytes too many", typ, s.remaining())
		}
	}
	return nil
}

func (d *groupDecoder) part(typ int, r *reader) error {
	if d.structure && (typ == partUpdates || typ == partClocks || typ == partLegacyStates) {
		return corruptf("a structure with section %d", typ)
	}
	switch typ {
	case partBlockEntities:
		return d.blockEntities(r)
	case partEntities:
		return d.entities(r)
	case partUpdates:
		return d.updates(r)
	case partClocks:
		for _, c := range d.g.Chunks {
			v, err := r.svarint()
			if err != nil {
				return err
			}
			c.Tick = v
			for i := range c.Updates {
				c.Updates[i].Tick += v
			}
		}
	case partUserData:
		lens := make([]int, len(d.g.Chunks))
		for i := range lens {
			n, err := r.count(maxBlobLen, "user data")
			if err != nil {
				return err
			}
			lens[i] = n
		}
		for i, c := range d.g.Chunks {
			p, err := r.take(lens[i])
			if err != nil {
				return err
			}
			if len(p) > 0 {
				c.UserData = p[:len(p):len(p)]
			}
		}
	case partLegacyStates:
		set, err := r.take((len(d.g.Chunks) + 7) / 8)
		if err != nil {
			return err
		}
		if err := bitsetTail(set, len(d.g.Chunks)); err != nil {
			return err
		}
		for i, c := range d.g.Chunks {
			c.LegacyStates = c.LegacyStates || set[i/8]>>(i%8)&1 != 0
		}
	}
	return nil
}

// entryCounts reads how many entries of a kind each chunk has. Every entry is at
// least size bytes long.
func (d *groupDecoder) entryCounts(r *reader, size int) ([]int, error) {
	counts, total := make([]int, len(d.g.Chunks)), 0
	for i := range counts {
		n, err := r.count(maxPerChunk, "entry")
		if err != nil {
			return nil, err
		}
		counts[i] = n
		total += n
	}
	if total > r.remaining()/size {
		return nil, corruptf("%d entries do not fit", total)
	}
	return counts, d.budget.charge(int64(total) * entryCost)
}

// nbt reads the lengths of all blobs and then the blobs, handing each to set.
func (d *groupDecoder) nbt(r *reader, counts []int, set func(c *Chunk, i int, p []byte) error) error {
	total := 0
	for _, n := range counts {
		total += n
	}
	lens := make([]int, total)
	for i := range lens {
		n, err := r.count(maxBlobLen, "NBT")
		if err != nil {
			return err
		}
		lens[i] = n
	}
	for ci, c := range d.g.Chunks {
		for i := range counts[ci] {
			p, err := r.take(lens[0])
			if err != nil {
				return err
			}
			lens = lens[1:]
			if d.strict {
				n, err := measureNBT(p)
				if err != nil {
					return err
				}
				if err := d.budget.charge(int64(n)*nbtContainerCost + int64(len(p))*4); err != nil {
					return err
				}
			}
			if err := set(c, i, p[:len(p):len(p)]); err != nil {
				return err
			}
		}
	}
	return nil
}

// position reads the position of an entry inside a chunk.
func position(r *reader, c *Chunk) (x, z uint8, y int32, err error) {
	xz, err := r.u8()
	if err != nil {
		return 0, 0, 0, err
	}
	v, err := r.svarint()
	if err != nil {
		return 0, 0, 0, err
	}
	if v < int64(c.MinSection)*16 || v >= int64(c.MinSection+c.Sections)*16 {
		return 0, 0, 0, corruptf("an entry at Y %d is outside the chunk", v)
	}
	return xz & 15, xz >> 4, int32(v), nil
}

func (d *groupDecoder) blockEntities(r *reader) error {
	counts, err := d.entryCounts(r, 4)
	if err != nil {
		return err
	}
	for ci, c := range d.g.Chunks {
		if counts[ci] == 0 {
			continue
		}
		c.BlockEntities = make([]BlockEntity, counts[ci])
		for i := range c.BlockEntities {
			e := &c.BlockEntities[i]
			if e.X, e.Z, e.Y, err = position(r, c); err != nil {
				return err
			}
			if i > 0 && compareBlockEntities(c.BlockEntities[i-1], *e) >= 0 {
				return corruptf("block entities are out of order")
			}
		}
	}
	return d.nbt(r, counts, func(c *Chunk, i int, p []byte) error {
		c.BlockEntities[i].NBT = p
		return nil
	})
}

func (d *groupDecoder) entities(r *reader) error {
	counts, err := d.entryCounts(r, 9)
	if err != nil {
		return err
	}
	for ci, c := range d.g.Chunks {
		if counts[ci] == 0 {
			continue
		}
		c.Entities = make([]Entity, counts[ci])
		for i := range c.Entities {
			id, err := r.u64()
			if err != nil {
				return err
			}
			c.Entities[i].ID = int64(id)
			if i > 0 && c.Entities[i-1].ID > int64(id) {
				return corruptf("entities are out of order")
			}
		}
	}
	return d.nbt(r, counts, func(c *Chunk, i int, p []byte) error {
		c.Entities[i].NBT = p
		return nil
	})
}

func (d *groupDecoder) updates(r *reader) error {
	counts, err := d.entryCounts(r, 4)
	if err != nil {
		return err
	}
	type key struct {
		pos   int64
		delay int64
		ref   uint64
	}
	for ci, c := range d.g.Chunks {
		if counts[ci] == 0 {
			continue
		}
		c.Updates = make([]Update, counts[ci])
		seen := make(map[key]struct{}, counts[ci])
		for i := range c.Updates {
			u := &c.Updates[i]
			if u.X, u.Z, u.Y, err = position(r, c); err != nil {
				return err
			}
			ref, err := r.uvarint()
			if err != nil {
				return err
			}
			if ref >= uint64(len(d.pal)) || d.pal[ref] == Nothing {
				return corruptf("a block update for block %d of %d", ref, len(d.pal))
			}
			// The clock is added when its section is read.
			if u.Tick, err = r.svarint(); err != nil {
				return err
			}
			u.State = d.pal[ref]
			k := key{int64(u.Y)<<8 | int64(u.Z)<<4 | int64(u.X), u.Tick, ref}
			if _, dup := seen[k]; dup {
				return corruptf("a block update is stored twice")
			}
			seen[k] = struct{}{}
		}
		slices.SortStableFunc(c.Updates, compareUpdates)
		c.Updates = compactUpdates(c.Updates)
	}
	return nil
}
