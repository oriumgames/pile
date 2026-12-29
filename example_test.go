package pile_test

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile"
	"github.com/oriumgames/pile/format"
)

func Example() {
	dir, err := os.MkdirTemp("", "pile")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)

	p, err := pile.Open(filepath.Join(dir, "lobby.pile"))
	if err != nil {
		panic(err)
	}
	defer p.AutoSave(time.Minute)()
	w := world.Config{Provider: p}.New()
	w.Do(func(tx *world.Tx) {
		tx.SetBlock(cube.Pos{0, 60, 0}, block.Stone{}, nil)
	})
	if err := w.Close(); err != nil {
		panic(err)
	}
	fmt.Println(filepath.Base(p.Path()))
	// Output: lobby.pile
}

func ExampleSetMarkers() {
	type Spawn struct {
		At   pile.Pos
		Look pile.Facing
		Team string
	}
	p := pile.NewMemory()
	if err := pile.SetMarkers(p, "spawn", []Spawn{
		{At: pile.Pos{0.5, 65, 0.5}, Look: pile.Facing{90, 0}, Team: "red"},
	}); err != nil {
		panic(err)
	}
	spawns, err := pile.Markers[Spawn](p, "spawn")
	fmt.Println(spawns, err)
	// Output: [{[0.5 65 0.5] [90 0] red}] <nil>
}

func ExampleStructure_Rotate() {
	b := pile.NewBuilder(nil, world.Overworld.Range())
	b.Fill(cube.Pos{0, 60, 0}, cube.Pos{3, 61, 1}, block.Stone{})
	p, err := b.Provider()
	if err != nil {
		panic(err)
	}
	s, err := pile.ExtractStructure(p, world.Overworld, cube.Pos{0, 60, 0}, cube.Pos{3, 61, 1})
	if err != nil {
		panic(err)
	}
	if s, err = s.Rotate(1); err != nil {
		panic(err)
	}
	fmt.Println(s.Dimensions(), s.PasteInto(p, world.Overworld, cube.Pos{100, 60, 100}))
	// Output: [2 2 4] <nil>
}

func ExampleDimension_Chunks() {
	b := pile.NewBuilder(nil, world.Overworld.Range())
	b.Fill(cube.Pos{0, 60, 0}, cube.Pos{31, 63, 31}, block.Stone{})
	p, err := b.Provider()
	if err != nil {
		panic(err)
	}
	d, reg := p.In(world.Overworld), p.Registry()
	gold, err := reg.State("minecraft:gold_block", nil, 0)
	if err != nil {
		panic(err)
	}
	n := 0
	for c, err := range d.Chunks() {
		if err != nil {
			panic(err)
		}
		e, err := format.Edit(c, false, reg)
		if err != nil {
			panic(err)
		}
		e.SetBlock(0, 100, 0, 0, gold)
		if c, err = e.Chunk(); err != nil {
			panic(err)
		}
		if err := d.StoreChunk(c); err != nil {
			panic(err)
		}
		n++
	}
	fmt.Println(n, "chunks")
	// Output: 4 chunks
}
