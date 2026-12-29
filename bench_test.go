package pile

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
)

// benchWorld makes a map with hills, so that it is neither empty nor noise.
// PILE_BENCH_WORLD names a real one to use instead.
func benchWorld(b *testing.B) string {
	if path := os.Getenv("PILE_BENCH_WORLD"); path != "" {
		return path
	}
	path := filepath.Join(b.TempDir(), "world.pile")
	bld := NewBuilder(nil, world.Overworld.Range())
	r := rand.New(rand.NewPCG(1, 2))
	bld.Fill(cube.Pos{0, 0, 0}, cube.Pos{191, 40, 191}, block.Stone{})
	for range 3000 {
		x, y, z := r.IntN(180), 41+r.IntN(40), r.IntN(180)
		bl := []world.Block{block.Dirt{}, block.Grass{}, block.Sand{}, block.Planks{Wood: block.OakWood()}, block.Glass{}}[r.IntN(5)]
		bld.Fill(cube.Pos{x, y, z}, cube.Pos{x + r.IntN(8), y + r.IntN(4), z + r.IntN(8)}, bl)
	}
	check(b, bld.Save(path))
	return path
}

// BenchmarkOpen opens a world without reading its chunks.
func BenchmarkOpen(b *testing.B) {
	path := benchWorld(b)
	for b.Loop() {
		check(b, must(Open(path, ReadOnly())).Close())
	}
}

// BenchmarkLoadAll opens a world and loads every chunk.
func BenchmarkLoadAll(b *testing.B) {
	path := benchWorld(b)
	for b.Loop() {
		p := must(Open(path, ReadOnly()))
		n := 0
		for range p.Columns(world.Overworld) {
			n++
		}
		if n == 0 {
			b.Fatal("no chunks")
		}
		check(b, p.Close())
	}
}

// BenchmarkLoadColumn loads chunks that are in memory already.
func BenchmarkLoadColumn(b *testing.B) {
	p := must(Open(benchWorld(b), ReadOnly()))
	defer p.Close()
	positions := p.In(world.Overworld).Positions()
	i := 0
	for b.Loop() {
		must(p.LoadColumn(positions[i%len(positions)], world.Overworld))
		i++
	}
}

func BenchmarkStoreColumn(b *testing.B) {
	p := NewMemory()
	defer p.Close()
	from := must(Open(benchWorld(b), ReadOnly()))
	defer from.Close()
	pos := from.In(world.Overworld).Positions()[0]
	col := must(from.LoadColumn(pos, world.Overworld))
	for b.Loop() {
		check(b, p.StoreColumn(pos, world.Overworld, col))
	}
}

// BenchmarkSave changes some chunks of a world and saves it.
func BenchmarkSave(b *testing.B) {
	for _, n := range []int{1, 32} {
		b.Run(fmt.Sprintf("%d_chunks", n), func(b *testing.B) {
			src := must(os.ReadFile(benchWorld(b)))
			path := filepath.Join(b.TempDir(), "w.pile")
			check(b, os.WriteFile(path, src, 0o644))
			p := must(Open(path))
			defer p.Close()
			positions := p.In(world.Overworld).Positions()
			i := 0
			for b.Loop() {
				i++
				for _, pos := range positions[:n] {
					check(b, p.SetChunkUserData(pos, world.Overworld, fmt.Append(nil, i)))
				}
				check(b, p.Save())
			}
		})
	}
}
