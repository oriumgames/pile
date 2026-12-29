package format

import (
	"bytes"
	"strconv"
	"testing"

	_ "github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/world"
)

func TestCheckBytes(t *testing.T) {
	for n := range 256 {
		for _, size := range []int{0, 1, 31, 32, 33, 100} {
			fine := bytes.Repeat([]byte{byte(max(0, n-1))}, size)
			if n > 0 {
				if got := checkBytes(fine, n); got != -1 {
					t.Fatalf("%d bytes of %d: found %d", size, n-1, got)
				}
			}
			for at := range fine {
				for _, bad := range []int{n, (n + 255) / 2, 255} {
					b := bytes.Clone(fine)
					b[at] = byte(bad)
					if got := checkBytes(b, n); n > 0 && got != bad {
						t.Fatalf("%d at %d of %d bytes, limit %d: found %d", bad, at, size, n, got)
					}
				}
			}
		}
	}
	if checkBytes([]byte{0}, 0) != 0 {
		t.Error("a byte was accepted without any to choose from")
	}
}

// TestNextVersion reads states of today with a later version of Minecraft. No
// change that came with today's version may be made to them again.
func TestNextVersion(t *testing.T) {
	world.DefaultBlockRegistry.Finalize()
	reg, now := NewRegistry(world.DefaultBlockRegistry), writeBlockVersion
	writeBlockVersion++
	defer func() { writeBlockVersion = now }()
	for rid := range uint32(world.DefaultBlockRegistry.BlockCount()) {
		name, props, _ := world.DefaultBlockRegistry.RuntimeIDToState(rid)
		s, err := reg.State(name, props, now)
		if err != nil {
			t.Fatal(err)
		}
		if s.Name != name || !sameProperties(s.Properties, props) {
			t.Errorf("%s %v became %v", name, props, s)
		}
	}
}

// TestOldStates reads every block as an old version of Minecraft wrote it, without any
// properties. A server must not crash on it, and dragonfly has to connect fences again.
func TestOldStates(t *testing.T) {
	world.DefaultBlockRegistry.Finalize()
	reg := NewRegistry(world.DefaultBlockRegistry)
	names := map[string]bool{}
	for rid := range uint32(world.DefaultBlockRegistry.BlockCount()) {
		name, _, _ := world.DefaultBlockRegistry.RuntimeIDToState(rid)
		names[name] = true
	}
	derived := 0
	for name := range names {
		for _, version := range []int32{17694723, 17959425, 18090528, 18153475, writeBlockVersion - 1, writeBlockVersion, writeBlockVersion + 1} {
			s, derive, err := reg.StateOf(name, nil, version)
			if err != nil || s == nil {
				t.Fatalf("%s: %v", name, err)
			}
			if derive {
				derived++
			}
		}
	}
	if derived == 0 {
		t.Error("nothing has to be derived")
	}
	group := func(version int32, props map[string]any) *Chunk {
		old := NewRegistry(nil)
		s, err := old.State("minecraft:glass_pane", props, version)
		if err != nil {
			t.Fatal(err)
		}
		e := NewEditor(0, 0, 0, 2, old)
		e.SetBlock(3, 5, 3, 0, s)
		c, err := e.Chunk()
		if err != nil {
			t.Fatal(err)
		}
		stored, compressed, err := EncodeGroup("overworld", []*Chunk{c}, CompressionDefault)
		if err != nil {
			t.Fatal(err)
		}
		g, err := DecodeGroup(stored, compressed, false, reg, Limits{})
		if err != nil {
			t.Fatal(err)
		}
		return g.Chunks[0]
	}
	if c := group(writeBlockVersion, nil); !c.LegacyStates || !c.Block(3, 5, 3, 0, reg).Known() {
		t.Error("a glass pane without its connections is not marked")
	}
	full, _ := world.DefaultBlockRegistry.DefaultProperties("minecraft:glass_pane")
	if c := group(writeBlockVersion, full); c.LegacyStates {
		t.Error("a complete glass pane is marked")
	}
}

// TestWithOtherNames gives a chunk to a registry in which two updates are the same.
func TestWithOtherNames(t *testing.T) {
	world.DefaultBlockRegistry.Finalize()
	raw := NewRegistry(nil)
	const old = 17959425
	a, _ := raw.State("minecraft:grass", nil, old)
	b, _ := raw.State("minecraft:grass_block", nil, old)
	e := NewEditor(0, 0, 0, 2, raw)
	e.Edited().Updates = []Update{{Y: 5, Tick: 7, State: a}, {Y: 5, Tick: 7, State: b}}
	c, err := e.Chunk()
	if err != nil {
		t.Fatal(err)
	}
	n := c.With(NewRegistry(world.DefaultBlockRegistry))
	if _, _, err := EncodeGroup("overworld", []*Chunk{n}, CompressionDefault); err != nil || len(n.Updates) != 1 {
		t.Errorf("%d updates: %v", len(n.Updates), err)
	}
}

// TestPlainsAsData has biome data that is plains everywhere, as another program could
// write it.
func TestPlainsAsData(t *testing.T) {
	reg := NewRegistry(nil)
	plains, desert := reg.Biome("minecraft:plains"), reg.Biome("minecraft:desert")
	pal := []*Biome{desert, plains}
	body, _, err := encodeGroup("overworld", []*Chunk{
		{X: 0, Sections: 1, Biomes: Biomes{Palette: pal, Sections: []BiomeSection{{Uniform: 0}}}},
		{X: 1, Sections: 1, Biomes: Biomes{Palette: pal, Sections: []BiomeSection{{Data: bytes.Repeat([]byte{1}, SectionSize)}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	g, err := DecodeGroup(body, false, false, reg, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := EncodeGroup("overworld", g.Chunks[1:], CompressionDefault); err != nil {
		t.Error(err)
	}
}

// TestFullOfBiomes stores a chunk with as many biomes as possible, one of them unknown.
func TestFullOfBiomes(t *testing.T) {
	world.DefaultBlockRegistry.Finalize()
	reg := NewRegistry(world.DefaultBlockRegistry)
	unknown := reg.Biome("a:unknown")
	prev := Chunk{MinSection: -4, Sections: 24}
	prev.Biomes.Palette = []*Biome{unknown}
	e := NewEditor(0, 0, -4, 24, reg)
	e.c.Biomes.Palette = []*Biome{reg.plains}
	for i := range maxBiomes - 1 {
		b := &Biome{Name: "a:" + strconv.Itoa(i), id: uint32(1000 + i), known: true}
		e.c.Biomes.Palette = append(e.c.Biomes.Palette, b)
		prev.Biomes.Palette = append(prev.Biomes.Palette, b)
	}
	data, was := make([]byte, SectionSize), make([]byte, SectionSize)
	for i := range data {
		data[i], was[i] = byte(i%maxBiomes), byte(i%maxBiomes)
	}
	for range 24 {
		e.c.Biomes.Sections = append(e.c.Biomes.Sections, BiomeSection{Data: data})
		prev.Biomes.Sections = append(prev.Biomes.Sections, BiomeSection{Data: was})
	}
	if err := e.keepUnknownBiomes(&prev); err != nil {
		t.Fatal(err)
	}
	if b := e.Biome(0, -64, 0); len(e.c.Biomes.Palette) != maxBiomes || b != unknown {
		t.Errorf("%d biomes, and the unknown one is %v", len(e.c.Biomes.Palette), b)
	}
}
