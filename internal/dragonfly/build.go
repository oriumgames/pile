// Package dragonfly is the only place in pile that builds and reads
// dragonfly's chunks. It uses dragonfly's public functions alone: chunks are
// built by handing dragonfly its own network encoding and read back the same
// way, so a change to dragonfly's private memory layout cannot break pile.
package dragonfly

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sync"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

// SectionSize is the number of positions in one 16x16x16 section.
const SectionSize = 4096

// Indices holds one palette index per position of a section, in the order
// (x<<8)|(z<<4)|y.
type Indices = [SectionSize]uint16

// maxNetworkSections is the most sections one network chunk can address,
// because dragonfly keeps the section index in a byte while decoding.
const maxNetworkSections = 256

// Builder assembles one chunk. Call Section for every section from the bottom
// up, adding its layers with Storage, then Biomes once per section, then Chunk.
type Builder struct {
	r        cube.Range
	sections []byte // encoded sections, back to back
	ends     []int  // end offset of every section in sections
	biomes   []byte
	counts   int // offset of the current section's layer count
}

var builders = sync.Pool{New: func() any { return new(Builder) }}

// NewBuilder returns a builder for a chunk with the vertical range r. Release it
// after use.
func NewBuilder(r cube.Range) *Builder {
	b := builders.Get().(*Builder)
	b.r = r
	b.sections, b.ends, b.biomes = b.sections[:0], b.ends[:0], b.biomes[:0]
	return b
}

// Release returns the builder's buffers for reuse.
func (b *Builder) Release() { builders.Put(b) }

// Section starts the next section.
func (b *Builder) Section() {
	b.endSection()
	b.counts = len(b.sections) + 1
	b.sections = append(b.sections, 8, 0) // version 8, no layers yet
	b.ends = append(b.ends, len(b.sections))
}

func (b *Builder) endSection() {
	if n := len(b.ends); n > 0 {
		b.ends[n-1] = len(b.sections)
	}
}

// Storage adds a layer to the current section. A nil idx means every position
// holds values[0].
func (b *Builder) Storage(values []uint32, idx *Indices) {
	b.sections[b.counts]++
	b.sections = appendStorage(b.sections, values, idx)
}

// Biomes adds the biomes of the next section.
func (b *Builder) Biomes(values []uint32, idx *Indices) {
	b.biomes = appendStorage(b.biomes, values, idx)
}

// Chunk builds the chunk.
func (b *Builder) Chunk(br chunk.BlockRegistry) (*chunk.Chunk, error) {
	b.endSection()
	total := (b.r[1] - b.r[0] + 1) >> 4
	if len(b.ends) != total {
		return nil, fmt.Errorf("pile: chunk has %d sections, its range needs %d", len(b.ends), total)
	}
	n := total
	if n > maxNetworkSections {
		n = 0 // too tall for one pass: the sections are added below
	}
	data := b.biomes
	if n > 0 {
		b.sections = append(b.sections, b.biomes...)
		data = b.sections
	}
	ch, err := chunk.NetworkDecodeBuffer(br, bytes.NewBuffer(data), n, b.r)
	if err != nil {
		return nil, fmt.Errorf("pile: build chunk: %w", err)
	}
	subs := ch.Sub()
	for lo := n; lo < total; lo += maxNetworkSections {
		part, err := b.part(br, lo, min(lo+maxNetworkSections, total))
		if err != nil {
			return nil, err
		}
		copy(subs[lo:], part)
	}
	for _, sub := range subs {
		for _, st := range sub.Layers() {
			primePalette(st.Palette())
		}
	}
	for y := b.r[0]; y <= b.r[1]; y += 16 {
		// The same for the biomes, whose palettes are not reachable: position 0
		// always uses palette entry 0, so storing it again changes nothing.
		ch.SetBiome(0, int16(y), 0, ch.Biome(0, int16(y), 0))
	}
	return ch, nil
}

// part decodes the sections [lo, hi) through a shorter chunk of their own.
func (b *Builder) part(br chunk.BlockRegistry, lo, hi int) ([]*chunk.SubChunk, error) {
	start := 0
	if lo > 0 {
		start = b.ends[lo-1]
	}
	data := append([]byte(nil), b.sections[start:b.ends[hi-1]]...)
	for range hi - lo {
		data = append(data, 1, 0) // a uniform biome, never looked at
	}
	ch, err := chunk.NetworkDecodeBuffer(br, bytes.NewBuffer(data), hi-lo, cube.Range{0, (hi-lo)*16 - 1})
	if err != nil {
		return nil, fmt.Errorf("pile: build chunk: %w", err)
	}
	return ch.Sub(), nil
}

// primePalette fills in the palette's record of its last lookup. Dragonfly
// leaves it zeroed in a decoded palette, where it claims that value 0 is entry
// 0. Until another value was looked up, placing the block with runtime ID 0
// would then place the palette's first block instead.
func primePalette(p *chunk.Palette) {
	if p.Len() > 0 {
		p.Index(p.Value(0))
	}
}

// indexBits lists the index widths dragonfly uses.
var indexBits = [...]int{0, 1, 2, 3, 4, 5, 6, 8, 16}

// bitsFor returns the index width for a palette of n values.
func bitsFor(n int) int {
	for _, bits := range indexBits {
		if n <= 1<<bits {
			return bits
		}
	}
	return 16
}

// wordsFor returns how many 32-bit words hold the indices at a width.
func wordsFor(bits int) int {
	if bits == 0 {
		return 0
	}
	per := 32 / bits
	return (SectionSize + per - 1) / per
}

// appendStorage appends a storage in dragonfly's network encoding: the index
// width, the packed indices, and the palette.
func appendStorage(b []byte, values []uint32, idx *Indices) []byte {
	bits := bitsFor(len(values))
	if idx == nil {
		bits = 0
		values = values[:1]
	}
	b = append(b, byte(bits<<1|1))
	if bits > 0 {
		b = appendPacked(b, bits, idx)
		b = binary.AppendVarint(b, int64(len(values)))
	}
	for _, v := range values {
		b = binary.AppendVarint(b, int64(int32(v)))
	}
	return b
}

// appendPacked packs indices into 32-bit words, as many whole ones as fit.
func appendPacked(b []byte, bits int, idx *Indices) []byte {
	n := wordsFor(bits)
	at := len(b)
	b = append(b, make([]byte, n*4)...)
	out := b[at:]
	s := idx[:]
	switch bits {
	case 4: // the most common width that is worth unrolling
		for i := 0; i < SectionSize/8; i++ {
			c := s[i*8 : i*8+8 : i*8+8]
			v := uint32(c[0]) | uint32(c[1])<<4 | uint32(c[2])<<8 | uint32(c[3])<<12 |
				uint32(c[4])<<16 | uint32(c[5])<<20 | uint32(c[6])<<24 | uint32(c[7])<<28
			binary.LittleEndian.PutUint32(out[i*4:], v)
		}
	default:
		per := 32 / bits
		for i := range n {
			k := min(per, len(s))
			var v uint32
			for j := k - 1; j >= 0; j-- {
				v = v<<(bits&31) | uint32(s[j])
			}
			binary.LittleEndian.PutUint32(out[i*4:], v)
			s = s[k:]
		}
	}
	return b
}
