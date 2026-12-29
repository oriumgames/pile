package format

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"slices"
)

// ListGroup is what the chunk list of a file records about one group.
type ListGroup struct {
	// Offset is where the group's frame starts in the file and Length the size
	// of the data inside the frame.
	Offset int64
	Length uint32
	// Dimension is the name of the group's dimension, empty in structures.
	Dimension string
	// Chunks is how many chunks the group holds, and Cells tells which of them
	// to read. The others are older copies of chunks in later groups.
	Chunks int
	Cells  []Cell
}

// Live returns how many chunks are read from the group.
func (g *ListGroup) Live() (n int) {
	for _, c := range g.Cells {
		n += bits.OnesCount64(c.Mask)
	}
	return n
}

// Cell names some of the chunks of one 8x8 area.
type Cell struct {
	// X and Z are the coordinates of the area: chunk coordinates divided by 8.
	X, Z int32
	// Mask has a bit set for every chunk: bit (z&7)<<3 | (x&7).
	Mask uint64
}

// CellBit returns the area a chunk is in and its bit in the mask.
func CellBit(x, z int32) (cell [2]int32, bit uint64) {
	return [2]int32{x >> 3, z >> 3}, 1 << (uint(z&7)<<3 | uint(x&7))
}

// Each calls f for every chunk of the cell.
func (c Cell) Each(f func(x, z int32)) {
	for m := c.Mask; m != 0; m &= m - 1 {
		i := int32(bits.TrailingZeros64(m))
		f(c.X<<3|i&7, c.Z<<3|i>>3)
	}
}

// CellsOf returns the cells that hold the given positions, in order.
func CellsOf(positions [][2]int32) []Cell {
	var cells []Cell
	index := map[[2]int32]int{}
	for _, p := range positions {
		k, bit := CellBit(p[0], p[1])
		i, ok := index[k]
		if !ok {
			i = len(cells)
			index[k] = i
			cells = append(cells, Cell{X: k[0], Z: k[1]})
		}
		cells[i].Mask |= bit
	}
	slices.SortFunc(cells, compareCells)
	return cells
}

func compareCells(a, b Cell) int { return Order(a.X, a.Z, b.X, b.Z) }

const (
	maxListBody   = maxGroupBody
	maxChunks     = 1 << 26
	maxDimensions = 1 << 16
	// FrameHeaderSize is the size of the header in front of every block of data
	// in a file, and HeaderSize that of the header of the file.
	FrameHeaderSize = 16
	HeaderSize      = 8
)

// EncodeList encodes a chunk list. The groups must be in the order of the file.
func EncodeList(groups []ListGroup, structure bool) (stored []byte, compressed bool, err error) {
	w := &writer{}
	var names []string
	refs := map[string]int{}
	for _, g := range groups {
		if structure != (g.Dimension == "") {
			return nil, false, fmt.Errorf("pile: groups of worlds, and only those, have a dimension")
		}
		if _, ok := refs[g.Dimension]; !ok {
			refs[g.Dimension] = len(names)
			names = append(names, g.Dimension)
		}
	}
	w.uvarint(uint64(len(names)))
	for _, n := range names {
		if err := checkString(n, "dimension name"); err != nil {
			return nil, false, err
		}
		if n == Overworld {
			n = ""
		}
		w.str(n)
	}
	w.uvarint(uint64(len(groups)))
	// Numbers of one kind are kept together, because that compresses better.
	at := int64(HeaderSize)
	for _, g := range groups {
		if g.Offset < at {
			return nil, false, fmt.Errorf("pile: groups of the chunk list are out of order")
		}
		w.uvarint(uint64(g.Offset - at))
		at = g.Offset + FrameHeaderSize + int64(g.Length)
	}
	cells, chunks := 0, 0
	for _, g := range groups {
		w.uvarint(uint64(g.Length))
	}
	for _, g := range groups {
		w.uvarint(uint64(refs[g.Dimension]))
	}
	for _, g := range groups {
		if len(g.Cells) == 0 {
			return nil, false, fmt.Errorf("pile: a group of the chunk list has no chunks")
		}
		w.uvarint(uint64(len(g.Cells)))
		cells += len(g.Cells)
	}
	for _, g := range groups {
		if n := g.Live(); g.Chunks < n || g.Chunks > MaxGroupChunks {
			return nil, false, fmt.Errorf("pile: %d chunks of a group of %d", n, g.Chunks)
		}
		w.uvarint(uint64(g.Chunks))
		if chunks += g.Live(); chunks > maxChunks {
			return nil, false, fmt.Errorf("pile: more than %d chunks", maxChunks)
		}
	}
	var px, pz int32
	for _, g := range groups {
		for _, c := range g.Cells {
			w.svarint(int64(c.X) - int64(px))
			w.svarint(int64(c.Z) - int64(pz))
			px, pz = c.X, c.Z
		}
	}
	w.b = slices.Grow(w.b, cells*8)
	for _, g := range groups {
		for _, c := range g.Cells {
			w.u64(c.Mask)
		}
	}
	if w.len() > maxListBody {
		return nil, false, fmt.Errorf("pile: the chunk list is %d bytes, limit %d", w.len(), maxListBody)
	}
	stored, compressed = Compress(w.bytes(), CompressionDefault)
	return stored, compressed, nil
}

// DecodeList decodes a chunk list. end is the offset in the file before which
// all groups must end.
func DecodeList(stored []byte, compressed, structure bool, end int64, lim Limits) ([]ListGroup, error) {
	b := lim.budget()
	body, err := decompress(stored, compressed, maxListBody, b)
	if err != nil {
		return nil, err
	}
	r := &reader{b: body}
	n, err := r.count(maxDimensions, "dimension")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, min(n, maxPrealloc))
	used := map[string]bool{}
	for range n {
		name, err := r.str()
		if err != nil {
			return nil, err
		}
		if name == Overworld || structure && name != "" {
			return nil, corruptf("a chunk list with dimension %q", name)
		}
		if name == "" && !structure {
			name = Overworld
		}
		if used[name] {
			return nil, corruptf("a chunk list with dimension %q twice", name)
		}
		used[name] = true
		names = append(names, name)
	}
	if n, err = r.count(maxChunks, "group"); err != nil {
		return nil, err
	}
	if n > r.remaining()/15 { // five numbers and a cell
		return nil, corruptf("%d groups do not fit in the chunk list", n)
	}
	if err := b.charge(int64(n) * 64); err != nil {
		return nil, err
	}
	groups := make([]ListGroup, n)
	gaps := make([]uint64, n)
	for i := range gaps {
		if gaps[i], err = r.uvarint(); err != nil {
			return nil, err
		}
	}
	at := int64(HeaderSize)
	for i := range groups {
		l, err := r.count(math.MaxUint32, "group length")
		if err != nil {
			return nil, err
		}
		if gaps[i] > uint64(end-at) || uint64(l)+FrameHeaderSize > uint64(end-at)-gaps[i] {
			return nil, corruptf("a group is outside the file")
		}
		groups[i].Offset, groups[i].Length = at+int64(gaps[i]), uint32(l)
		at = groups[i].Offset + FrameHeaderSize + int64(l)
	}
	last := -1
	for i := range groups {
		ref, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		if ref >= uint64(len(names)) || int(ref) > last+1 {
			return nil, corruptf("a group in dimension %d of %d", ref, len(names))
		}
		last = max(last, int(ref))
		groups[i].Dimension = names[ref]
	}
	if last != len(names)-1 {
		return nil, corruptf("a chunk list with a dimension that has no chunks")
	}
	total := 0
	counts := make([]int, n)
	for i := range counts {
		if counts[i], err = r.count(MaxGroupChunks, "cell"); err != nil {
			return nil, err
		}
		if counts[i] == 0 {
			return nil, corruptf("a group without chunks")
		}
		total += counts[i]
	}
	for i := range groups {
		if groups[i].Chunks, err = r.count(MaxGroupChunks, "chunk"); err != nil {
			return nil, err
		}
	}
	if total > r.remaining()/10 {
		return nil, corruptf("%d cells do not fit in the chunk list", total)
	}
	if err := b.charge(int64(total) * 64); err != nil {
		return nil, err
	}
	cells := make([]Cell, total)
	masks := r.b[len(r.b)-total*8:]
	r.b = r.b[:len(r.b)-total*8]
	type area struct {
		dim  string
		cell [2]int32
	}
	seen := make(map[area]uint64, min(total, maxPrealloc))
	var x, z int64
	chunks := 0
	for i := range groups {
		g := &groups[i]
		g.Cells, cells = cells[:counts[i]:counts[i]], cells[counts[i]:]
		inGroup := 0
		for j := range g.Cells {
			dx, err := r.svarint()
			if err != nil {
				return nil, err
			}
			dz, err := r.svarint()
			if err != nil {
				return nil, err
			}
			x, z = x+dx, z+dz
			if x < math.MinInt32>>3 || x > math.MaxInt32>>3 || z < math.MinInt32>>3 || z > math.MaxInt32>>3 {
				return nil, corruptf("a chunk position out of range")
			}
			c := Cell{X: int32(x), Z: int32(z), Mask: binary.LittleEndian.Uint64(masks)}
			masks = masks[8:]
			if c.Mask == 0 {
				return nil, corruptf("a cell without chunks")
			}
			if j > 0 && compareCells(g.Cells[j-1], c) >= 0 {
				return nil, corruptf("cells are out of order")
			}
			k := area{g.Dimension, [2]int32{c.X, c.Z}}
			if seen[k]&c.Mask != 0 {
				return nil, corruptf("a chunk is listed twice")
			}
			seen[k] |= c.Mask
			g.Cells[j] = c
			inGroup += bits.OnesCount64(c.Mask)
		}
		if inGroup > g.Chunks {
			return nil, corruptf("%d chunks of a group of %d", inGroup, g.Chunks)
		}
		chunks += inGroup
	}
	if chunks > maxChunks {
		return nil, corruptf("%d chunks, limit %d", chunks, maxChunks)
	}
	if r.remaining() != 0 {
		return nil, corruptf("the chunk list has %d bytes too many", r.remaining())
	}
	return groups, nil
}
