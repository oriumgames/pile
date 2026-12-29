package pile

import (
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/oriumgames/pile/format"
)

// anyStructure returns a structure with random blocks, some of them unknown and
// some positions empty, and one of everything else.
func anyStructure(t testing.TB) *Structure {
	s := must(NewStructure([3]int{21, 20, 35}))
	states := []*format.State{
		s.reg.Air(), format.Nothing,
		must(s.reg.State("minecraft:oak_stairs", map[string]any{"weirdo_direction": int32(2), "upside_down_bit": uint8(0)}, 0)),
		must(s.reg.State("minecraft:oak_log", map[string]any{"pillar_axis": "x"}, 0)),
		must(s.reg.State("minecraft:chest", map[string]any{"minecraft:cardinal_direction": "north"}, 0)),
		must(s.reg.State("cube:machine", map[string]any{"facing_direction": int32(3)}, 0)),
	}
	for _, st := range states[2:5] {
		if !st.Known() {
			t.Fatalf("%v is not known", st)
		}
	}
	rng := rand.New(rand.NewPCG(1, 1))
	ed := newEditors(s.edit)
	for x := range 21 {
		for z := range 35 {
			e := must(ed.at(x, z))
			for y := range 20 {
				st := states[rng.IntN(len(states))]
				e.SetBlock(uint8(x&15), y, uint8(z&15), 0, st)
				if st != format.Nothing && rng.IntN(4) == 0 {
					e.SetBlock(uint8(x&15), y, uint8(z&15), 1, must(s.reg.State("minecraft:water", map[string]any{"liquid_depth": int32(0)}, 0)))
				}
			}
		}
	}
	e := must(ed.at(3, 30))
	e.SetBlock(3, 4, 30&15, 0, states[4])
	e.SetBlockEntity(3, 4, 30&15, map[string]any{"id": "Chest", "pairx": int32(4), "pairz": int32(30)})
	addEntity(e, 7, map[string]any{"identifier": "minecraft:cow", "Pos": []any{float32(3.25), float32(5), float32(30.5)}, "Yaw": float32(10)})
	for _, pos := range ed.order {
		check(t, s.finish(pos, ed.m[pos]))
	}
	check(t, s.SetOrigin(cube.Pos{-3, 0, -30}))
	s.SetUserData([]byte("x"))
	return s
}

func sameStructure(t testing.TB, got, want *Structure) {
	t.Helper()
	if got.info != want.info || string(got.user) != string(want.user) || len(got.chunks) != len(want.chunks) {
		t.Fatalf("got %+v with %d chunks, want %+v with %d", got.info, len(got.chunks), want.info, len(want.chunks))
	}
	for x := range want.Dimensions()[0] {
		for y := range want.Dimensions()[1] {
			for z := range want.Dimensions()[2] {
				for l := range uint8(2) {
					if g, w := got.State(x, y, z, l), want.State(x, y, z, l); !g.Same(w) {
						t.Fatalf("%d,%d,%d on %d is %v, want %v", x, y, z, l, g, w)
					}
				}
			}
		}
	}
	for pos, c := range want.chunks {
		// Blocks beyond the size may differ, so chunks are not compared whole.
		if g := got.chunks[pos]; g == nil || !reflect.DeepEqual(g.Entities, c.Entities) || !reflect.DeepEqual(g.BlockEntities, c.BlockEntities) {
			t.Fatalf("chunk %v differs", pos)
		}
	}
}

func TestStructureFile(t *testing.T) {
	s := anyStructure(t)
	path := filepath.Join(t.TempDir(), "s.pile")
	check(t, s.Save(path))
	sameStructure(t, must(LoadStructure(path)), s)
	sameStructure(t, must(LoadStructureBytes(must(s.Bytes()))), s)
	if string(must(os.ReadFile(path))) != string(must(s.Bytes())) {
		t.Fatal("Save and Bytes differ")
	}
	if _, err := LoadStructure(path, StructureMaxDecodedBytes(2000)); !errors.Is(err, ErrDecodeBudget) {
		t.Fatal(err)
	}
	r := must(Verify(path))
	if len(r.Problems) > 0 {
		t.Fatal(r.Problems)
	}
	lib := must(LoadStructureLibrary(filepath.Dir(path)))
	if got, ok := lib.Get("s"); !ok || lib.Len() != 1 || got.Dimensions() != s.Dimensions() {
		t.Fatal(lib.Names())
	}
}

func TestStructureRotate(t *testing.T) {
	s := anyStructure(t)
	r := must(s.Rotate(1))
	if r.Dimensions() != [3]int{35, 20, 21} || r.Origin() != (cube.Pos{-4, 0, -3}) {
		t.Fatal(r.Dimensions(), r.Origin())
	}
	// The chest that was at the origin still is.
	st := r.State(4, 4, 3, 0)
	if st.Name != "minecraft:chest" || st.Properties["minecraft:cardinal_direction"] != "east" {
		t.Fatal(st)
	}
	if be := r.blockEntity(4, 4, 3); be["pairx"] != int32(4) || be["pairz"] != int32(4) {
		t.Fatal(be)
	}
	for x := range 21 {
		for z := range 35 {
			a, b := s.State(x, 1, z, 0), r.State(34-z, 1, x, 0)
			if a.Name != b.Name {
				t.Fatalf("%v became %v", a, b)
			}
			if a.Name == "cube:machine" && b.Properties["facing_direction"] != int32(4) {
				t.Fatalf("an unknown block did not turn: %v", b)
			}
		}
	}
	sameStructure(t, must(r.Rotate(3)), s)
	sameStructure(t, must(s.Rotate(-1)), must(s.Rotate(7)))
}

// TestPasteAndExtract pastes at places that do not line up with chunks and cuts
// the same area out again.
func TestPasteAndExtract(t *testing.T) {
	s := anyStructure(t)
	for _, at := range []cube.Pos{{0, 0, 0}, {-5, 70, 1001}, {1<<20 + 7, -3, -9}} {
		p := NewMemory()
		check(t, p.In(world.Overworld).paste(s, at, -4, 24))
		base := at.Add(s.Origin())
		got := must(ExtractStructure(p, world.Overworld, base, base.Add(cube.Pos{20, 19, 34})))
		// What the structure left alone is air in an empty world.
		for x := range 21 {
			for y := range 20 {
				for z := range 35 {
					for l := range uint8(2) {
						want := s.State(x, y, z, l)
						if s.State(x, y, z, 0) == format.Nothing {
							want = s.reg.Air()
						}
						if g := got.State(x, y, z, l); !g.Same(want) {
							t.Fatalf("at %v: %d,%d,%d on %d is %v, want %v", at, x, y, z, l, g, want)
						}
					}
				}
			}
		}
		if !reflect.DeepEqual(got.blockEntity(3, 4, 30), s.blockEntity(3, 4, 30)) {
			t.Fatalf("got %v", got.blockEntity(3, 4, 30))
		}
		n := 0
		for _, c := range got.Chunks() {
			for _, e := range c.Entities {
				pos, _ := entityPos(must(format.UnmarshalNBT(e.NBT)))
				if n++; pos != [3]float64{3.25, 5, 30.5} {
					t.Fatal(pos)
				}
			}
		}
		if n != 1 {
			t.Fatalf("%d entities", n)
		}
	}
}

func TestPasteLeavesNothingAlone(t *testing.T) {
	p := NewMemory()
	put(t, p, world.Overworld, 1, area(2)...)
	b := NewBuilder(nil, world.Overworld.Range())
	b.Fill(cube.Pos{-16, 0, -16}, cube.Pos{15, 20, 15}, block.Stone{})
	b.AddBlockEntity(cube.Pos{1, 5, 1}, map[string]any{"id": "keep"})
	b.AddBlockEntity(cube.Pos{2, 5, 1}, map[string]any{"id": "gone"})
	p = must(b.Provider())

	s := must(NewStructure([3]int{4, 4, 4}))
	check(t, s.SetBlock(cube.Pos{2, 0, 1}, block.Dirt{}))
	check(t, s.SetBlock(cube.Pos{3, 0, 1}, block.Air{}))
	check(t, s.SetBlock(cube.Pos{9, 9, 9}, block.Dirt{})) // outside
	check(t, s.PasteInto(p, world.Overworld, cube.Pos{0, 5, 0}))
	d := p.In(world.Overworld)
	c := must(d.Chunk(0, 0))
	name := func(x uint8) string { return c.Block(x, 5, 1, 0, p.reg).Name }
	if name(1) != "minecraft:stone" || name(2) != "minecraft:dirt" || name(3) != "minecraft:air" || name(4) != "minecraft:stone" {
		t.Fatal(name(1), name(2), name(3), name(4))
	}
	if len(c.BlockEntities) != 1 || c.BlockEntities[0].X != 1 {
		t.Fatal(c.BlockEntities)
	}
	s.skipAir = true
	check(t, s.PasteInto(p, world.Overworld, cube.Pos{5, 5, 0}))
	if c = must(d.Chunk(0, 0)); name(7) != "minecraft:dirt" || name(8) != "minecraft:stone" {
		t.Fatal(name(7), name(8))
	}
	if err := s.PasteInto(p, world.Overworld, cube.Pos{1 << 40, 0, 0}); err == nil {
		t.Fatal("pasted out of the world")
	}
	check(t, s.PasteInto(p, world.Overworld, cube.Pos{100, 319, 0})) // the top is cut off
	check(t, s.PasteInto(p, world.Overworld, cube.Pos{200, 900, 0}))

	// Ignored blocks are left out of what is cut out, also air.
	x := must(ExtractStructure(p, world.Overworld, cube.Pos{0, 5, 0}, cube.Pos{3, 40, 3}, Ignore(block.Stone{}, block.Air{})))
	if x.State(0, 0, 0, 0) != format.Nothing || x.State(0, 30, 0, 0) != format.Nothing || x.State(2, 0, 1, 0).Name != "minecraft:dirt" {
		t.Fatal(x.State(0, 0, 0, 0), x.State(0, 30, 0, 0), x.State(2, 0, 1, 0))
	}
}

func TestBuildStructure(t *testing.T) {
	s := must(NewStructure([3]int{3, 3, 3}))
	check(t, s.SetBlock(cube.Pos{1, 1, 1}, block.Dirt{}))
	w := world.Config{Synchronous: true, Provider: NewMemory(), SaveInterval: -1}.New()
	defer w.Close()
	w.Do(func(tx *world.Tx) {
		tx.SetBlock(cube.Pos{0, 10, 0}, block.Stone{}, nil)
		tx.BuildStructure(cube.Pos{0, 10, 0}, s)
		if tx.Block(cube.Pos{0, 10, 0}) != (block.Stone{}) || tx.Block(cube.Pos{1, 11, 1}) != (block.Dirt{}) {
			t.Error(tx.Block(cube.Pos{0, 10, 0}), tx.Block(cube.Pos{1, 11, 1}))
		}
	})
}

func TestStructureSize(t *testing.T) {
	for _, size := range [][3]int{{0, 1, 1}, {1, -1, 1}, {1, format.MaxStructureHeight + 1, 1}, {1 << 40, 1, 1}} {
		if _, err := NewStructure(size); err == nil {
			t.Errorf("%v was accepted", size)
		}
	}
	p := NewMemory()
	if _, err := ExtractStructure(p, world.Overworld, cube.Pos{0, 0, 0}, cube.Pos{-1, 5, 5}); err == nil {
		t.Error("corners in the wrong order")
	}
}

// moveFixture is a world with something at every edge.
func moveFixture(t testing.TB, path string) *Provider {
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(4)...)
	put(t, p, world.Nether, 1, area(1)...)
	d := p.In(world.Overworld)
	for _, pos := range d.Positions() {
		e := must(format.Edit(must(d.Chunk(pos[0], pos[1])), false, p.reg))
		e.SetBlock(15, 100, 0, 1, must(p.reg.State("cube:machine", nil, 0)))
		e.SetBiome(3, 100, 3, p.reg.Biome("cube:swamp"))
		x, z := int32(pos[0])*16+3, int32(pos[1])*16+4
		e.SetBlockEntity(3, -62, 4, map[string]any{"id": "Chest", "pairx": x + 1, "pairz": z})
		check(t, d.StoreChunk(must(e.Chunk())))
	}
	check(t, SetMarkers(p, "a", []Pos{{0.5, 1, 2}}))
	p.Settings().Spawn = cube.Pos{1, 2, 3}
	check(t, p.Save())
	return p
}

func TestMoveWorld(t *testing.T) {
	path := worldPath(t)
	p := moveFixture(t, path)
	was := must(OpenBytes(must(p.Bytes())))
	check(t, p.Close())
	move := func(by cube.Pos) *Provider {
		t.Helper()
		r, err := MoveWorld(path, MoveOptions{Offset: by})
		check(t, err)
		if r.Clipped() != 0 || r.Markers != 1 {
			t.Fatalf("%+v", r)
		}
		q := open(t, path, ReadOnly())
		if n := q.ChunkCount(world.Overworld); n != r.Chunks-q.ChunkCount(world.Nether) {
			t.Fatal(n, r.Chunks)
		}
		return q
	}
	for _, by := range []cube.Pos{{16, 0, -48}, {5, 0, 0}, {-7, 20, 1003}, {10000, 0, 0}} {
		back := cube.Pos{-by[0], -by[1], -by[2]}
		q := move(by)
		if got := must(Markers[Pos](q, "a")); got[0] != (Pos{0.5 + float64(by[0]), 1 + float64(by[1]), 2 + float64(by[2])}) || q.Settings().Spawn != (cube.Pos{1, 2, 3}).Add(by) {
			t.Fatal(got, q.Settings().Spawn)
		}
		// The same area holds the same content.
		cut := func(p *Provider, by cube.Pos) *Structure {
			return must(ExtractStructure(p, world.Overworld, cube.Pos{-32, -64, -32}.Add(by), cube.Pos{31, 200, 31}.Add(by)))
		}
		sameStructure(t, cut(q, by), cut(was, cube.Pos{}))
		for _, pos := range q.In(world.Overworld).Positions() {
			for _, e := range must(q.In(world.Overworld).Chunk(pos[0], pos[1])).BlockEntities {
				data := must(format.UnmarshalNBT(e.NBT))
				if data["pairx"].(int32) != pos[0]*16+int32(e.X)+1 || data["pairz"].(int32) != pos[1]*16+int32(e.Z) {
					t.Fatalf("the chest at %d,%d of %v is paired with %v", e.X, e.Z, pos, data)
				}
			}
		}
		_ = q.Close()
		q = move(back)
		for _, pos := range was.In(world.Overworld).Positions() {
			a, b := must(was.In(world.Overworld).Chunk(pos[0], pos[1])), must(q.In(world.Overworld).Chunk(pos[0], pos[1]))
			if !b.Equal(a) {
				t.Fatalf("chunk %v differs after moving by %v and back: %s", pos, by, differ(b, a))
			}
		}
		_ = q.Close()
	}
}

func TestMoveWorldRefuses(t *testing.T) {
	path := worldPath(t)
	p := moveFixture(t, path)
	check(t, p.SetChunkUserData(world.ChunkPos{0, 0}, world.Overworld, []byte("x")))
	check(t, p.Close())
	before := must(os.ReadFile(path))
	unchanged := func() {
		t.Helper()
		if !slices.Equal(before, must(os.ReadFile(path))) {
			t.Fatal("the world changed")
		}
	}
	r, err := MoveWorld(path, MoveOptions{Offset: cube.Pos{0, 250, 0}})
	if !errors.Is(err, ErrWouldClip) || r.ClippedBlocks == 0 {
		t.Fatal(r, err)
	}
	if _, err := MoveWorld(path, MoveOptions{Offset: cube.Pos{0, 1, 0}}); !errors.Is(err, ErrUnmovableUserData) {
		t.Fatal(err)
	}
	if _, err := MoveWorld(path, MoveOptions{Offset: cube.Pos{0, 1, 0}, KeepUserData: true, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := MoveWorld(path, MoveOptions{Offset: cube.Pos{1 << 30, 0, 0}, KeepUserData: true}); err != nil {
		t.Fatal(err) // still a valid chunk position
	}
	check(t, os.WriteFile(path, before, 0o644))
	if _, err := MoveWorld(path, MoveOptions{Offset: cube.Pos{1<<35 - 1, 0, 0}, KeepUserData: true}); err == nil {
		t.Fatal("moved out of the world")
	}
	unchanged()
	_, err = MoveWorld(path, MoveOptions{Offset: cube.Pos{0, 250, 0}, KeepUserData: true, Clip: true, Snapshot: "before"})
	check(t, err)
	p = open(t, path)
	check(t, p.Rollback("before"))
	check(t, p.Close())
	same(t, open(t, path), must(OpenBytes(before)))
}

func TestExtractEntityOnEdge(t *testing.T) {
	p := NewMemory()
	col := column(world.ChunkPos{0, 0}, world.Overworld.Range(), 1)
	col.Entities = []chunk.Entity{
		{ID: 1, Data: map[string]any{"identifier": "a:b", "Pos": []any{float32(0), float32(0), float32(0)}}},
		{ID: 2, Data: map[string]any{"identifier": "a:b", "Pos": []any{float32(4), float32(0), float32(0)}}},
	}
	check(t, p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, col))
	s := must(ExtractStructure(p, world.Overworld, cube.Pos{0, 0, 0}, cube.Pos{3, 3, 3}))
	if c := s.Chunks()[0]; len(c.Entities) != 1 || c.Entities[0].ID != 1 {
		t.Fatal(c.Entities)
	}
}
