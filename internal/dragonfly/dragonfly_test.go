package dragonfly

import (
	"math/rand/v2"
	"testing"

	_ "github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

type part struct {
	values []uint32
	index  *Indices
}

func (p part) at(i int) uint32 {
	if p.index == nil {
		return p.values[0]
	}
	return p.values[p.index[i]]
}

func randomPart(r *rand.Rand, most, limit uint32) part {
	n := 1 + r.Uint32N(most)
	p := part{}
	seen := map[uint32]bool{}
	for uint32(len(p.values)) < n {
		if v := r.Uint32N(limit); !seen[v] {
			seen[v] = true
			p.values = append(p.values, v)
		}
	}
	if n > 1 {
		p.index = new(Indices)
		for i := range p.index {
			p.index[i] = uint16(r.Uint32N(n))
		}
		for i := range p.values {
			p.index[i*3%SectionSize] = uint16(i) // use all of them
		}
	}
	return p
}

// TestBuildAndRead builds chunks, compares every position with what dragonfly
// says is there, and reads them back.
func TestBuildAndRead(t *testing.T) {
	reg := world.DefaultBlockRegistry
	reg.Finalize()
	for seed, rng := range []cube.Range{{-64, 319}, {0, 15}, {0, 255}, {-32, 47}, {-16384, 16383}, {-64, 319}, {-64, 319}} {
		r := rand.New(rand.NewPCG(uint64(seed), 1))
		b := NewBuilder(rng)
		n := (rng[1] - rng[0] + 1) >> 4
		layers, biomes := make([][]part, n), make([]part, n)
		for s := range n {
			b.Section()
			if n > 100 && r.IntN(20) > 0 {
				biomes[s] = part{values: []uint32{1}}
				b.Biomes(biomes[s].values, nil)
				continue
			}
			for range r.IntN(4) {
				p := randomPart(r, []uint32{1, 2, 17, 300, 4096}[r.IntN(5)], uint32(reg.BlockCount()))
				layers[s] = append(layers[s], p)
				b.Storage(p.values, p.index)
			}
			biomes[s] = randomPart(r, 20, 60)
			b.Biomes(biomes[s].values, biomes[s].index)
		}
		ch, err := b.Chunk(reg)
		b.Release()
		if err != nil {
			t.Fatalf("%v: %v", rng, err)
		}
		compare := func(ch *chunk.Chunk) {
			t.Helper()
			back, err := ReadBiomes(ch)
			if err != nil {
				t.Fatalf("%v: %v", rng, err)
			}
			for s := range n {
				stored, err := ReadLayers(ch, s)
				if err != nil {
					t.Fatalf("%v: %v", rng, err)
				}
				for i := range SectionSize {
					x, z, y := uint8(i>>8), uint8(i>>4&15), int16(rng[0]+s<<4+i&15)
					for l, p := range layers[s] {
						want := p.at(i)
						if got := ch.Block(x, y, z, uint8(l)); got != want {
							t.Fatalf("%v: block (%d,%d,%d) of layer %d is %d, want %d", rng, x, y, z, l, got, want)
						}
						got := reg.AirRuntimeID()
						if l < len(stored) {
							got = part{stored[l].Values, stored[l].Index}.at(i)
						}
						if got != want {
							t.Fatalf("%v: block (%d,%d,%d) of layer %d is read as %d, want %d", rng, x, y, z, l, got, want)
						}
					}
					want := biomes[s].at(i)
					if got := ch.Biome(x, y, z); got != want {
						t.Fatalf("%v: biome (%d,%d,%d) is %d, want %d", rng, x, y, z, got, want)
					}
					if got := (part{back[s].Values, back[s].Index}).at(i); got != want {
						t.Fatalf("%v: biome (%d,%d,%d) is read as %d, want %d", rng, x, y, z, got, want)
					}
				}
			}
		}
		compare(ch)
		// Changes made through dragonfly must be read as well.
		for range 200 {
			s := r.IntN(n)
			if len(layers[s]) == 0 {
				continue
			}
			i, l := r.IntN(SectionSize), r.IntN(len(layers[s]))
			v := r.Uint32N(uint32(reg.BlockCount()))
			p := &layers[s][l]
			p.values = append(p.values, v)
			if p.index == nil {
				p.index = new(Indices)
			}
			p.index[i] = uint16(len(p.values) - 1)
			ch.SetBlock(uint8(i>>8), int16(rng[0]+s<<4+i&15), uint8(i>>4&15), uint8(l), v)
		}
		compare(ch)
	}
}

func TestBuilderRefusesMissingSections(t *testing.T) {
	b := NewBuilder(cube.Range{0, 31})
	defer b.Release()
	b.Section()
	b.Biomes([]uint32{0}, nil)
	if _, err := b.Chunk(world.DefaultBlockRegistry); err == nil {
		t.Error("a chunk without all of its sections was built")
	}
}
