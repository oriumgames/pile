package pile

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	_ "github.com/df-mc/dragonfly/server/world/biome"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/oriumgames/pile/format"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func worldPath(t testing.TB) string { return filepath.Join(t.TempDir(), "w.pile") }

func open(t testing.TB, path string, opts ...Option) *Provider {
	t.Helper()
	p, err := Open(path, opts...)
	check(t, err)
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func stone() uint32 {
	world.DefaultBlockRegistry.Finalize()
	return world.DefaultBlockRegistry.BlockRuntimeID(block.Stone{})
}

func dirt() uint32 {
	world.DefaultBlockRegistry.Finalize()
	return world.DefaultBlockRegistry.BlockRuntimeID(block.Dirt{})
}

// column returns a column of some variety whose content depends on seed.
func column(pos world.ChunkPos, r cube.Range, seed uint64) *chunk.Column {
	world.DefaultBlockRegistry.Finalize()
	rng := rand.New(rand.NewPCG(seed, uint64(uint32(pos[0]))<<32|uint64(uint32(pos[1]))))
	ch := chunk.New(world.DefaultBlockRegistry, r)
	n := world.DefaultBlockRegistry.BlockCount()
	for x := range uint8(16) {
		for z := range uint8(16) {
			top := r[0] + 10 + rng.IntN(20)
			for y := r[0]; y < top; y++ {
				ch.SetBlock(x, int16(y), z, 0, stone())
			}
			ch.SetBlock(x, int16(top), z, 0, uint32(rng.IntN(n)))
			ch.SetBlock(x, int16(top+1), z, uint8(rng.IntN(3)), dirt())
			for y := r[0]; y <= r[1]; y++ {
				ch.SetBiome(x, int16(y), z, 1)
			}
		}
	}
	bx, bz := int(pos[0])<<4, int(pos[1])<<4
	return &chunk.Column{
		Chunk: ch, Tick: 100,
		Entities: []chunk.Entity{{ID: int64(seed)<<20 ^ int64(bx)<<32 ^ int64(bz) + 1, Data: map[string]any{
			"identifier": "minecraft:cow", "Pos": []any{float32(bx) + 1.5, float32(r[0] + 3), float32(bz) + 2.5}, "Yaw": float32(30),
		}}},
		BlockEntities:   []chunk.BlockEntity{{Pos: cube.Pos{bx + 3, r[0] + 2, bz + 4}, Data: map[string]any{"id": "Chest", "seed": int64(seed)}}},
		ScheduledBlocks: []chunk.ScheduledBlockUpdate{{Pos: cube.Pos{bx + 5, r[0] + 1, bz + 6}, Block: dirt(), Tick: 110}},
	}
}

func put(t testing.TB, p *Provider, dim world.Dimension, seed uint64, positions ...world.ChunkPos) {
	t.Helper()
	for _, pos := range positions {
		check(t, p.StoreColumn(pos, dim, column(pos, dim.Range(), seed)))
	}
}

func area(n int32) (out []world.ChunkPos) {
	for x := range n {
		for z := range n {
			out = append(out, world.ChunkPos{x - n/2, z - n/2})
		}
	}
	return out
}

// same compares all that is stored in two worlds.
func same(t testing.TB, got, want *Provider) {
	t.Helper()
	if g, w := got.Dimensions(), want.Dimensions(); !reflect.DeepEqual(g, w) {
		t.Fatalf("dimensions are %v, want %v", g, w)
	}
	for _, name := range want.Dimensions() {
		g, w := got.Dimension(name), want.Dimension(name)
		if g.Count() != w.Count() || !reflect.DeepEqual(g.Positions(), w.Positions()) {
			t.Fatalf("%s has %d chunks, want %d", name, g.Count(), w.Count())
		}
		for c, err := range w.Chunks() {
			check(t, err)
			o, err := g.Chunk(c.X, c.Z)
			check(t, err)
			if !o.Equal(c) || o.Hash() != c.Hash() {
				t.Fatalf("chunk (%d,%d) of %s differs: %s", c.X, c.Z, name, differ(o, c))
			}
		}
	}
	if !bytes.Equal(got.UserData(), want.UserData()) {
		t.Fatalf("user data is %q, want %q", got.UserData(), want.UserData())
	}
	if g, w := got.AllMarkers(), want.AllMarkers(); len(g)+len(w) > 0 && !reflect.DeepEqual(g, w) {
		t.Fatalf("markers are %v, want %v", g, w)
	}
	var g, w format.World
	check(t, storeSettings(got.Settings(), &g))
	check(t, storeSettings(want.Settings(), &w))
	if g.Settings != w.Settings || g.Clock != w.Clock {
		t.Fatalf("settings are %+v %+v, want %+v %+v", g.Settings, g.Clock, w.Settings, w.Clock)
	}
}

func fileSize(t testing.TB, path string) int64 {
	t.Helper()
	st, err := os.Stat(path)
	check(t, err)
	return st.Size()
}

// differ tells where two chunks differ.
func differ(a, b *format.Chunk) string {
	reg := format.NewRegistry(nil)
	for y := b.MinSection << 4; y < (b.MinSection+b.Sections)<<4; y++ {
		for i := range 256 {
			for l := range uint8(4) {
				x, z := uint8(i>>4), uint8(i&15)
				if g, w := a.Block(x, y, z, l, reg), b.Block(x, y, z, l, reg); !g.Same(w) {
					return fmt.Sprintf("%v and not %v at %d,%d,%d on layer %d", g, w, x, y, z, l)
				}
			}
		}
	}
	return fmt.Sprintf("not in the blocks: %d and %d entities, %d and %d block entities, %d and %d updates, %v and %v, hashes %x and %x",
		len(a.Entities), len(b.Entities), len(a.BlockEntities), len(b.BlockEntities), len(a.Updates), len(b.Updates), a.Blocks.Storages, b.Blocks.Storages, a.Hash(), b.Hash())
}
