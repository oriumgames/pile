package format_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	_ "github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	_ "github.com/df-mc/dragonfly/server/world/biome"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/store"
)

// blockRegistry returns a registry that can make chunks for dragonfly.
func blockRegistry() *format.Registry {
	world.DefaultBlockRegistry.Finalize()
	return format.NewRegistry(world.DefaultBlockRegistry)
}

func random(seed uint64) *rand.Rand { return rand.New(rand.NewPCG(seed, 7)) }

// randomStates returns states to build chunks from: known ones, unknown ones and
// some of older versions.
func randomStates(reg *format.Registry, n int) []*format.State {
	out := []*format.State{
		reg.Air(), must(reg.State("minecraft:stone", nil, 0)), must(reg.State("minecraft:water", map[string]any{"liquid_depth": int32(3)}, 0)),
		must(reg.State("minecraft:oak_log", map[string]any{"pillar_axis": "x"}, 0)),
	}
	for i := len(out); i < n; i++ {
		version := []int32{0, 17959425, 18090528}[i%3]
		out = append(out, must(reg.State(fmt.Sprintf("test:block_%d", i/2), map[string]any{"n": int32(i), "on": uint8(i & 1), "s": "x"}, version)))
	}
	return out
}

// randomChunk returns a chunk with random content.
func randomChunk(r *rand.Rand, x, z int32, min, sections int, structure bool, states []*format.State, reg *format.Registry) *format.Chunk {
	var e *format.Editor
	if structure {
		e = format.NewStructureEditor(x, z, sections, reg)
		states = append(states[:len(states):len(states)], format.Nothing)
	} else {
		e = format.NewEditor(x, z, min, sections, reg)
	}
	state := func() *format.State { return states[r.IntN(len(states))] }
	lo := min << 4
	pos := func() (uint8, int, uint8) { return uint8(r.IntN(16)), lo + r.IntN(sections<<4), uint8(r.IntN(16)) }
	for s := range sections {
		switch r.IntN(4) {
		case 0: // one block everywhere
			st := state()
			must(0, e.SetSection(format.Storage{Section: min + s}, []*format.State{st}, nil))
		case 1: // noise
			index := new([4096]uint16)
			for i := range index {
				index[i] = uint16(r.IntN(len(states)))
			}
			must(0, e.SetSection(format.Storage{Section: min + s}, states, index))
		case 2:
			for range r.IntN(50) {
				x, _, z := pos()
				y := lo + s<<4 + r.IntN(16)
				if st := state(); st != format.Nothing {
					e.SetBlock(x, y, z, uint8(r.IntN(3)), st)
				}
			}
		}
	}
	for range r.IntN(4) {
		x, y, z := pos()
		e.SetBlockEntity(x, y, z, map[string]any{"id": "Chest", "n": int32(r.IntN(9)), "l": []any{"a", "b"}})
	}
	for i := range r.IntN(4) {
		e.AddEntity(int64(r.IntN(5)-2), map[string]any{"identifier": "test:e", "i": int64(i), "Pos": []any{float32(1), float32(2), float32(3)}})
	}
	c := e.Edited()
	if r.IntN(3) == 0 {
		c.UserData = []byte(strings.Repeat("u", 1+r.IntN(300)))
	}
	if !structure {
		c.Tick = r.Int64N(1000)
		c.LegacyStates = r.IntN(4) == 0
		for range r.IntN(5) {
			x, y, z := pos()
			c.Updates = append(c.Updates, format.Update{X: x, Y: int32(y), Z: z, Tick: r.Int64N(2000), State: states[r.IntN(len(states))]})
		}
		for range []int{0, 0, 1, 40}[r.IntN(4)] {
			x, y, z := pos()
			e.SetBiome(x, y, z, reg.Biome([]string{"minecraft:desert", "test:unknown", "unknown:77"}[r.IntN(3)]))
		}
	}
	return must(e.Chunk())
}

func randomGroup(r *rand.Rand, structure bool, reg *format.Registry) []*format.Chunk {
	min, sections := r.IntN(8)-4, 1+r.IntN(5)
	if structure {
		min = 0
	}
	states := randomStates(reg, []int{4, 20, 400}[r.IntN(3)])
	var chunks []*format.Chunk
	seen := map[[2]int32]bool{}
	for range 1 + r.IntN(9) {
		p := [2]int32{int32(r.IntN(9)), int32(r.IntN(9))}
		if !structure {
			p[0], p[1] = p[0]-4, p[1]-4
		}
		if !seen[p] {
			seen[p] = true
			chunks = append(chunks, randomChunk(r, p[0], p[1], min, sections, structure, states, reg))
		}
	}
	slices.SortFunc(chunks, func(a, b *format.Chunk) int { return format.Order(a.X, a.Z, b.X, b.Z) })
	return chunks
}

// TestGroups writes random groups and reads them back.
func TestGroups(t *testing.T) {
	t.Parallel()
	reg := format.NewRegistry(nil)
	for seed := range uint64(150) {
		r := random(seed)
		structure := seed%3 == 0
		dim := []string{"overworld", "nether", "my:place"}[seed%3]
		if structure {
			dim = ""
		}
		chunks := randomGroup(r, structure, reg)
		for _, c := range chunks {
			if err := c.Check(structure); err != nil {
				t.Fatalf("seed %d: %v", seed, err)
			}
		}
		stored, compressed := must2(format.EncodeGroup(dim, chunks, format.Compression(seed%4)))
		// Another registry, so that nothing is equal just because it is shared.
		g, err := format.DecodeGroup(stored, compressed, structure, format.NewRegistry(nil), format.Limits{})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if g.Dimension != dim || len(g.Chunks) != len(chunks) {
			t.Fatalf("seed %d: got %d chunks of %q", seed, len(g.Chunks), g.Dimension)
		}
		for i, c := range g.Chunks {
			if !c.Equal(chunks[i]) || !chunks[i].Equal(c) || c.Hash() != chunks[i].Hash() || c.Tick != chunks[i].Tick {
				t.Fatalf("seed %d: chunk (%d,%d) changed", seed, c.X, c.Z)
			}
			if c.Memory() <= 0 {
				t.Fatal("a chunk without a size")
			}
		}
		// What was read is written as the same bytes.
		again, _ := must2(format.EncodeGroup(dim, g.Chunks, format.Compression(seed%4)))
		if !bytes.Equal(stored, again) {
			t.Fatalf("seed %d: the same chunks were written as other bytes", seed)
		}
	}
}

func must2[T, U any](t T, u U, err error) (T, U) {
	if err != nil {
		panic(err)
	}
	return t, u
}

// TestEqual changes one thing at a time.
func TestEqual(t *testing.T) {
	t.Parallel()
	reg := format.NewRegistry(nil)
	chunk := func(change func(e *format.Editor)) *format.Chunk {
		e := must(format.Edit(exampleChunk(0, 0, -1, 4, reg), false, reg))
		change(e)
		return must(e.Chunk())
	}
	stone := must(reg.State("minecraft:stone", nil, 0))
	old := chunk(func(*format.Editor) {})
	changes := map[string]func(e *format.Editor){
		"block": func(e *format.Editor) { e.SetBlock(1, 40, 1, 0, stone) },
		"layer": func(e *format.Editor) { e.SetBlock(1, 40, 1, 1, stone) },
		"older state": func(e *format.Editor) {
			e.SetBlock(5, 4, 4, 0, must(reg.State("example:wall", map[string]any{"kind": "tall", "at": int32(-1)}, 1)))
		},
		"biome":           func(e *format.Editor) { e.SetBiome(1, 40, 1, reg.Biome("a:b")) },
		"block entity":    func(e *format.Editor) { e.SetBlockEntity(1, 1, 2, map[string]any{"id": "Sign"}) },
		"no block entity": func(e *format.Editor) { e.SetBlockEntity(1, 1, 2, nil) },
		"entity":          func(e *format.Editor) { e.AddEntity(9, map[string]any{}) },
		"entity ID":       func(e *format.Editor) { c := e.Edited(); c.Entities = slices.Clone(c.Entities); c.Entities[0].ID-- },
		"update":          func(e *format.Editor) { c := e.Edited(); c.Updates = slices.Clone(c.Updates); c.Updates[0].Tick++ },
		"clock":           func(e *format.Editor) { e.Edited().Tick++ }, // the updates are then due in fewer ticks
		"user data":       func(e *format.Editor) { e.Edited().UserData = []byte("Note") },
		"legacy states":   func(e *format.Editor) { e.Edited().LegacyStates = true },
	}
	for name, change := range changes {
		c := chunk(change)
		if c.Equal(old) || old.Equal(c) {
			t.Errorf("%s: a changed chunk is equal", name)
		}
		if c.Hash() == old.Hash() {
			t.Errorf("%s: a changed chunk has the same hash", name)
		}
	}
	// Changes that are taken back do not count, and neither does the clock if
	// everything in the chunk moves with it.
	same := chunk(func(e *format.Editor) {
		before := e.Block(3, 5, 3, 0)
		e.SetBlock(3, 5, 3, 0, must(reg.State("example:gone", nil, 0)))
		e.SetBlock(3, 5, 3, 0, before)
		c := e.Edited()
		c.Updates = slices.Clone(c.Updates)
		c.Tick += 70
		for i := range c.Updates {
			c.Updates[i].Tick += 70
		}
	})
	if !same.Equal(old) || same.Hash() != old.Hash() {
		t.Error("a chunk is not equal to itself")
	}
}

// TestEditor compares an editor with a map that gets the same changes.
func TestEditor(t *testing.T) {
	t.Parallel()
	reg := format.NewRegistry(nil)
	states := randomStates(reg, 300)
	type key struct {
		x, z, layer uint8
		y           int
	}
	for seed := range uint64(10) {
		r := random(seed)
		var c *format.Chunk
		blocks, biomes := map[key]*format.State{}, map[key]string{}
		for range 4 {
			e := format.NewEditor(3, -3, -2, 5, reg)
			if c != nil {
				e = must(format.Edit(c, false, reg))
			}
			for range 1500 {
				k := key{uint8(r.IntN(16)), uint8(r.IntN(16)), uint8(r.IntN(3)), r.IntN(80) - 32}
				s := states[r.IntN(len(states))]
				e.SetBlock(k.x, k.y, k.z, k.layer, s)
				blocks[k] = s
				k.layer = 0
				biomes[k] = []string{"minecraft:plains", "minecraft:desert", "a:b"}[r.IntN(3)]
				e.SetBiome(k.x, k.y, k.z, reg.Biome(biomes[k]))
			}
			e.SetBlock(0, 48, 0, 0, states[1]) // above the chunk
			e.SetBlock(0, -33, 0, 0, states[1])
			c = must(e.Chunk())
		}
		e := must(format.Edit(c, false, reg))
		for x := range uint8(16) {
			for z := range uint8(16) {
				for y := -32; y < 48; y++ {
					for layer := range uint8(3) {
						want := blocks[key{x, z, layer, y}]
						if want == nil {
							want = reg.Air()
						}
						if got := c.Block(x, y, z, layer, reg); !got.Same(want) || !e.Block(x, y, z, layer).Same(want) {
							t.Fatalf("seed %d: (%d,%d,%d) layer %d is %v, want %v", seed, x, y, z, layer, got, want)
						}
					}
					want := biomes[key{x, z, 0, y}]
					if want == "" {
						want = "minecraft:plains"
					}
					if got := e.Biome(x, y, z); got.Name != want {
						t.Fatalf("seed %d: biome at (%d,%d,%d) is %s, want %s", seed, x, y, z, got.Name, want)
					}
				}
			}
		}
	}
}

// TestColumns converts random chunks to dragonfly's and back.
func TestColumns(t *testing.T) {
	t.Parallel()
	reg := blockRegistry()
	states := randomStates(reg, 40)
	for seed := range uint64(60) {
		r := random(seed)
		c := randomChunk(r, int32(seed), -2, -1, 3, false, states, reg)
		col, err := c.Column(reg, cube.Range{-16, 31})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		back, err := format.NewChunk(c.X, c.Z, col, reg, c)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		// Updates of unknown blocks load as updates of the placeholder.
		if !back.Equal(c) {
			t.Fatalf("seed %d: the chunk changed", seed)
		}
	}
}

func TestWorldData(t *testing.T) {
	t.Parallel()
	worlds := []*format.World{
		{Settings: format.Settings{TickRange: 1}},
		{
			Settings: exampleWorld().Settings, Clock: format.Clock{Time: -5, Tick: 1 << 40, RainTime: 3, ThunderTime: 9, Raining: true},
			UserData: []byte("data"), Markers: exampleMarkers(format.Overworld), Extra: []format.Part{{Type: 99, Data: []byte{1}}},
		},
		{Structure: &format.StructureInfo{Size: [3]int32{1, 2, 3}, Origin: [3]int32{-1, 0, 7}}, Markers: exampleMarkers("")},
	}
	for i, w := range worlds {
		for c := format.CompressionBest; c <= format.CompressionNone; c++ {
			stored, compressed := must2(format.EncodeWorld(w, c))
			got, err := format.DecodeWorld(stored, compressed, w.Structure != nil, format.Limits{})
			if err != nil {
				t.Fatalf("world %d: %v", i, err)
			}
			if !reflect.DeepEqual(got, w) {
				t.Fatalf("world %d changed:\n%+v\n%+v", i, got, w)
			}
			if _, err := format.DecodeWorld(stored, compressed, w.Structure == nil, format.Limits{}); !errors.Is(err, format.ErrCorrupt) {
				t.Errorf("world %d as the other kind: %v", i, err)
			}
		}
	}
	h := must(worlds[1].Hash())
	worlds[1].Clock.Time++
	if must(worlds[1].Hash()) != h {
		t.Error("the hash depends on the time")
	}
	worlds[1].Settings.Name += "x"
	if must(worlds[1].Hash()) == h {
		t.Error("the hash does not depend on the name")
	}
}

// TestRefusedContent tries to write what no reader would accept.
func TestRefusedContent(t *testing.T) {
	t.Parallel()
	reg := format.NewRegistry(nil)
	deep := any("x")
	for range 70 {
		deep = []any{deep}
	}
	for name, v := range map[string]any{
		"infinite": math.Inf(1), "not a number": format.Pos{math.NaN(), 0, 0}, "too deep": deep,
		"box": format.Box{Min: format.Block{1, 0, 0}}, "far block": format.Block{1 << 41, 0, 0},
		"text": "a\xff", "long text": strings.Repeat("a", 1<<16), "type": struct{}{}, "long key": map[string]any{strings.Repeat("a", 1<<16): nil},
	} {
		if err := format.CheckMarkers([]format.Marker{{Name: "m", Dimension: format.Overworld, Value: v}}, false); err == nil {
			t.Errorf("a marker with %s was accepted", name)
		}
	}
	if format.CheckMarkers([]format.Marker{{Name: "m", Dimension: "nether"}}, true) == nil {
		t.Error("a marker of a structure has a dimension")
	}
	for name, change := range map[string]func(c *format.Chunk){
		"block entity outside": func(c *format.Chunk) { c.BlockEntities = []format.BlockEntity{{Y: 1000}} },
		"entities out of order": func(c *format.Chunk) {
			c.Entities = []format.Entity{{ID: 2, NBT: []byte{10, 0, 0, 0}}, {ID: 1, NBT: []byte{10, 0, 0, 0}}}
		},
		"update of nothing": func(c *format.Chunk) { c.Updates = []format.Update{{State: format.Nothing}} },
		"nothing":           func(c *format.Chunk) { c.Blocks.Palette = append(slices.Clone(c.Blocks.Palette), format.Nothing) },
		"user data":         func(c *format.Chunk) { c.UserData = make([]byte, 16<<20+1) },
	} {
		c := *exampleChunk(0, 0, 0, 2, reg)
		change(&c)
		if err := c.Check(false); err == nil {
			t.Errorf("a chunk with %s was accepted", name)
		}
	}
	a, b := exampleChunk(0, 0, 0, 2, reg), exampleChunk(1, 0, 0, 3, reg)
	for name, chunks := range map[string][]*format.Chunk{"no chunks": nil, "two heights": {a, b}, "one chunk twice": {a, a}, "wrong order": {exampleChunk(1, 0, 0, 2, reg), a}} {
		if _, _, err := format.EncodeGroup("nether", chunks, 0); err == nil {
			t.Errorf("a group with %s was accepted", name)
		}
	}
	if _, err := reg.State(strings.Repeat("a", 1<<16), nil, 0); err == nil {
		t.Error("a block name of 65536 bytes was accepted")
	}
	if _, err := reg.State("a:b", map[string]any{"x": 1.5}, 0); err == nil {
		t.Error("a block property with a fraction was accepted")
	}
}

func TestMemoryLimit(t *testing.T) {
	t.Parallel()
	reg := format.NewRegistry(nil)
	var chunks []*format.Chunk
	for _, p := range must1(format.PlanGroups(square(8))) {
		chunks = append(chunks, must(format.NewEditor(p[0], p[1], -4, 24, reg).Chunk()))
	}
	stored, compressed := must2(format.EncodeGroup("overworld", chunks, 0))
	if len(stored) > 2000 {
		t.Fatalf("64 empty chunks take %d bytes", len(stored))
	}
	if _, err := format.DecodeGroup(stored, compressed, false, reg, format.Limits{MaxBytes: 4096}); !errors.Is(err, format.ErrDecodeBudget) || errors.Is(err, format.ErrCorrupt) {
		t.Errorf("small limit: %v", err)
	}
	g := must(format.DecodeGroup(stored, compressed, false, reg, format.Limits{MaxBytes: 1 << 20}))
	if g.Size > 1<<20 {
		t.Errorf("the group occupies %d bytes, over the limit", g.Size)
	}
	w := &format.World{UserData: make([]byte, 1<<20)}
	stored, compressed = must2(format.EncodeWorld(w, 0))
	if _, err := format.DecodeWorld(stored, compressed, false, format.Limits{MaxBytes: 1 << 19}); !errors.Is(err, format.ErrDecodeBudget) {
		t.Errorf("small limit for the world: %v", err)
	}
}

// TestSmallFileMuchMemory reads small data that becomes as large as possible and
// measures the memory.
func TestSmallFileMuchMemory(t *testing.T) {
	reg := format.NewRegistry(nil)
	stone := must(reg.State("minecraft:stone", nil, 0))
	var list []any
	for range 100000 {
		list = append(list, map[string]any{})
	}
	bombs := map[string]func(e *format.Editor){
		"blocks": func(e *format.Editor) {
			for s := range 24 {
				check(t, e.SetSection(format.Storage{Section: s - 4}, []*format.State{stone}, nil))
			}
		},
		"entities": func(e *format.Editor) {
			for i := range 3000 {
				e.AddEntity(int64(i), map[string]any{})
			}
		},
		"data of a block": func(e *format.Editor) { e.SetBlockEntity(0, 0, 0, map[string]any{"l": list}) },
	}
	for name, fill := range bombs {
		var chunks []*format.Chunk
		for _, p := range must1(format.PlanGroups(square(8))) {
			e := format.NewEditor(p[0], p[1], -4, 24, reg)
			fill(e)
			chunks = append(chunks, must(e.Chunk()))
		}
		stored, compressed := must2(format.EncodeGroup("overworld", chunks, 0))
		const limit = 4 << 20
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := format.DecodeGroup(stored, compressed, false, reg, format.Limits{MaxBytes: limit})
		if err == nil && name == "data of a block" {
			_, err = format.UnmarshalNBT(chunks[0].BlockEntities[0].NBT)
		}
		runtime.ReadMemStats(&after)
		if used := after.TotalAlloc - before.TotalAlloc; !errors.Is(err, format.ErrDecodeBudget) || used > 3*limit {
			t.Errorf("%s: %d bytes of data took %d MB: %v", name, len(stored), used>>20, err)
		}
	}
}

// TestLongNames reads many files whose blocks and biomes have very long names, which
// the registry of the server must not remember for ever.
func TestLongNames(t *testing.T) {
	reg := format.NewRegistry(nil)
	used := func() int64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	before := used()
	for i := range 40 {
		e := format.NewEditor(0, 0, 0, 1, format.NewRegistry(nil))
		for j := range 200 {
			name := fmt.Sprintf("a:%d_%d_%s", i, j, strings.Repeat("x", 30000))
			e.SetBlock(uint8(j&15), 0, uint8(j>>4), 0, must(reg.State(name, nil, 0)))
			reg.Biome(name)
		}
		stored, compressed := must2(format.EncodeGroup("overworld", []*format.Chunk{must(e.Chunk())}, format.CompressionFast))
		must(format.DecodeGroup(stored, compressed, false, reg, format.Limits{}))
	}
	if n := used() - before; n > 90<<20 {
		t.Fatalf("%d MB stay in memory", n>>20)
	}
	runtime.KeepAlive(reg)
}

// TestManyEmptyLayers reads a group of two kilobytes that says it has millions of
// sections.
func TestManyEmptyLayers(t *testing.T) {
	uv := func(b []byte, v uint64) []byte { return binary.AppendUvarint(b, v) }
	b := []byte{0x21, 0x3c, 21, 1, 0}
	b = uv(uv(uv(b, 4095), 4096), 1) // from section -2048
	b = append(b, 0, 0)
	b = append(b, 1, 3, 'a', ':', 'b', 0, 0, 0) // one block, no versions, no biomes
	b = append(uv(b, 255), bytes.Repeat([]byte{255}, 255*512)...)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := format.DecodeGroup(b, false, false, format.NewRegistry(nil), format.Limits{})
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; !errors.Is(err, format.ErrCorrupt) || used > 4<<20 {
		t.Fatalf("%d bytes: %v", used, err)
	}
}

func must1[T any](v []T) T { return v[0] }

func square(side int32) (out [][2]int32) {
	for x := range side {
		for z := range side {
			out = append(out, [2]int32{x - side/2, z - side/2})
		}
	}
	return out
}

func TestPlanGroups(t *testing.T) {
	t.Parallel()
	for _, side := range []int32{1, 11, 12, 22, 23, 60, 150} {
		all := square(side)
		random(uint64(side)).Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
		want := slices.Clone(all)
		seen := map[[2]int32]bool{}
		groups := format.PlanGroups(all)
		for _, g := range groups {
			if len(g) == 0 || len(g) > format.MaxGroupChunks {
				t.Fatalf("%d x %d: a group of %d chunks", side, side, len(g))
			}
			for i, p := range g {
				if seen[p] || i > 0 && format.Order(g[i-1][0], g[i-1][1], p[0], p[1]) >= 0 {
					t.Fatalf("%d x %d: chunk %v is out of order", side, side, p)
				}
				seen[p] = true
			}
		}
		if len(seen) != len(want) {
			t.Fatalf("%d x %d: %d chunks planned", side, side, len(seen))
		}
		if most := (len(want)+format.MaxGroupChunks-1)/format.MaxGroupChunks + len(want)/40; len(groups) > most {
			t.Errorf("%d x %d: %d groups, at most %d expected", side, side, len(groups), most)
		}
	}
}

// TestSplitGroup makes chunks that have too much in common palettes together.
func TestSplitGroup(t *testing.T) {
	t.Parallel()
	reg := format.NewRegistry(nil)
	var chunks []*format.Chunk
	for i := range 6 {
		e := format.NewEditor(int32(i), 0, 0, 5, reg)
		for j := range 100 {
			e.SetBiome(uint8(j>>4), 1, uint8(j&15), reg.Biome(fmt.Sprintf("test:biome_%d", i*50+j)))
		}
		for at := range 5 * 4096 {
			e.SetBlock(uint8(at&15), at>>8, uint8(at>>4&15), 0, must(reg.State(fmt.Sprintf("test:%d", i*10000+at), nil, 0)))
		}
		chunks = append(chunks, must(e.Chunk()))
	}
	chunks = append(chunks, must(format.NewEditor(6, 0, 0, 5, reg).Chunk()), must(format.NewEditor(7, 0, 0, 4, reg).Chunk()))
	total := 0
	groups := format.SplitGroup(chunks)
	for _, g := range groups {
		total += len(g)
		stored, compressed := must2(format.EncodeGroup("overworld", g, format.CompressionFast))
		if back := must(format.DecodeGroup(stored, compressed, false, reg, format.Limits{})); !back.Chunks[0].Equal(g[0]) {
			t.Error("a chunk changed")
		}
	}
	if total != len(chunks) || len(groups) != 3 {
		t.Errorf("%d chunks in %d groups, want %d in 3", total, len(groups), len(chunks))
	}
}

func TestChunkList(t *testing.T) {
	t.Parallel()
	for seed := range uint64(40) {
		r := random(seed)
		structure := seed%4 == 0
		var groups []format.ListGroup
		at := int64(8)
		for i, positions := range format.PlanGroups(square(1 + int32(r.IntN(50)))) {
			g := format.ListGroup{Offset: at + int64(r.IntN(3)*r.IntN(5000)), Length: uint32(r.IntN(1 << 20)), Dimension: []string{"overworld", "a:b"}[i&1], Chunks: format.MaxGroupChunks}
			if structure {
				g.Dimension = ""
			}
			for _, p := range positions {
				if r.IntN(10) == 0 && len(positions) > 1 {
					continue // replaced by a later copy
				}
				g.Cells = nil
				_ = p
			}
			g.Cells = format.CellsOf(positions)
			if g.Live() != len(positions) {
				t.Fatalf("%d chunks in the cells, want %d", g.Live(), len(positions))
			}
			var back [][2]int32
			for _, c := range g.Cells {
				c.Each(func(x, z int32) { back = append(back, [2]int32{x, z}) })
			}
			slices.SortFunc(back, func(a, b [2]int32) int { return format.Order(a[0], a[1], b[0], b[1]) })
			if !slices.Equal(back, positions) {
				t.Fatal("the cells name other chunks")
			}
			groups = append(groups, g)
			at = g.Offset + format.FrameHeaderSize + int64(g.Length)
		}
		stored, compressed := must2(format.EncodeList(groups, structure))
		got, err := format.DecodeList(stored, compressed, structure, at, format.Limits{})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if !reflect.DeepEqual(got, groups) {
			t.Fatalf("seed %d: the list changed", seed)
		}
		if _, err := format.DecodeList(stored, compressed, structure, at-1, format.Limits{}); !errors.Is(err, format.ErrCorrupt) {
			t.Errorf("seed %d: a group past the end: %v", seed, err)
		}
	}
}

func TestMapPlaces(t *testing.T) {
	v := any(map[string]any{"a": []any{format.Pos{1, 2, 3}, int64(5)}, "b": format.Block{1, 2, 3}})
	got := format.MapPlaces(v, func(p any) any {
		if b, ok := p.(format.Block); ok {
			b[0]++
			return b
		}
		return p
	})
	want := map[string]any{"a": []any{format.Pos{1, 2, 3}, int64(5)}, "b": format.Block{2, 2, 3}}
	if !reflect.DeepEqual(got, want) || v.(map[string]any)["b"] != (format.Block{1, 2, 3}) {
		t.Errorf("got %v from %v", got, v)
	}
}

// eachBody calls f with the decompressed frames of the example files.
func eachBody(f func(group, world []byte, structure bool)) {
	for _, pattern := range []string{"testdata/*.pile", "testdata/invalid/*.pile"} {
		for _, path := range must(filepath.Glob(filepath.FromSlash(pattern))) {
			file, err := store.OpenBytes(must(os.ReadFile(path)), format.Limits{})
			if err != nil {
				continue
			}
			structure := file.Kind == store.Structure
			if b, err := format.Decompress(file.WorldData, file.Compressed, 1<<20, format.Limits{}); err == nil {
				f(nil, b, structure)
			}
			for _, g := range file.Groups {
				stored, compressed, err := g.Read()
				if err != nil {
					continue
				}
				if b, err := format.Decompress(stored, compressed, 1<<20, format.Limits{}); err == nil {
					f(b, nil, structure)
				}
			}
		}
	}
}

var fuzzLimits = format.Limits{MaxBytes: 32 << 20}

// goodError fails for errors that do not tell what is wrong with the data.
func goodError(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, format.ErrCorrupt) && !errors.Is(err, format.ErrUnsupported) && !errors.Is(err, format.ErrDecodeBudget) {
		t.Fatalf("an error of no kind: %v", err)
	}
}

// FuzzGroup reads any bytes as a group. What is accepted must survive being
// written.
func FuzzGroup(f *testing.F) {
	eachBody(func(group, _ []byte, structure bool) {
		if group != nil {
			f.Add(group, structure)
		}
	})
	reg := blockRegistry()
	f.Fuzz(func(t *testing.T, b []byte, structure bool) {
		g, err := format.DecodeGroup(b, false, structure, reg, fuzzLimits)
		if err != nil {
			goodError(t, err)
			return
		}
		for _, c := range g.Chunks {
			for _, e := range c.Entities {
				if _, err := format.UnmarshalNBT(e.NBT); err != nil {
					goodError(t, err)
					return
				}
			}
			for _, e := range c.BlockEntities {
				if _, err := format.UnmarshalNBT(e.NBT); err != nil {
					goodError(t, err)
					return
				}
			}
			if !structure {
				if _, err := c.Column(reg, cube.Range{-64, 319}); err != nil {
					goodError(t, err)
				}
			}
		}
		stored, compressed, err := format.EncodeGroup(g.Dimension, g.Chunks, format.CompressionNone)
		if err != nil {
			t.Fatalf("what was read cannot be written: %v", err)
		}
		again, err := format.DecodeGroup(stored, compressed, structure, reg, format.Limits{})
		if err != nil {
			t.Fatalf("what was written cannot be read: %v", err)
		}
		for i, c := range again.Chunks {
			if !c.Equal(g.Chunks[i]) || c.Hash() != g.Chunks[i].Hash() {
				t.Fatalf("chunk %d changed", i)
			}
		}
	})
}

func FuzzWorldData(f *testing.F) {
	eachBody(func(_, world []byte, structure bool) {
		if world != nil {
			f.Add(world, structure)
		}
	})
	f.Fuzz(func(t *testing.T, b []byte, structure bool) {
		w, err := format.DecodeWorld(b, false, structure, fuzzLimits)
		if err != nil {
			goodError(t, err)
			return
		}
		stored, compressed, err := format.EncodeWorld(w, format.CompressionNone)
		if err != nil {
			t.Fatalf("what was read cannot be written: %v", err)
		}
		again, err := format.DecodeWorld(stored, compressed, structure, format.Limits{})
		if err != nil {
			t.Fatalf("what was written cannot be read: %v", err)
		}
		if b, _ := must2(format.EncodeWorld(again, format.CompressionNone)); !bytes.Equal(b, stored) {
			t.Fatal("the world data changed")
		}
	})
}

func FuzzList(f *testing.F) {
	groups := []format.ListGroup{
		{Offset: 8, Length: 90, Dimension: "overworld", Chunks: 3, Cells: []format.Cell{{X: -1, Z: 0, Mask: 6}}},
		{Offset: 200, Length: 5, Dimension: "nether", Chunks: 64, Cells: []format.Cell{{Mask: math.MaxUint64}}},
	}
	b, compressed := must2(format.EncodeList(groups, false))
	f.Add(must(format.Decompress(b, compressed, 1<<20, format.Limits{})), false)
	f.Add([]byte{0, 0}, true)
	f.Fuzz(func(t *testing.T, b []byte, structure bool) {
		const end = 1 << 20
		l, err := format.DecodeList(b, false, structure, end, fuzzLimits)
		if err != nil {
			goodError(t, err)
			return
		}
		stored, compressed, err := format.EncodeList(l, structure)
		if err != nil {
			t.Fatalf("what was read cannot be written: %v", err)
		}
		again, err := format.DecodeList(stored, compressed, structure, end, format.Limits{})
		if err != nil || len(again) != len(l) || len(l) > 0 && !reflect.DeepEqual(again, l) {
			t.Fatalf("the list changed: %v", err)
		}
	})
}

func FuzzNBT(f *testing.F) {
	f.Add(must(format.MarshalNBT(map[string]any{
		"a": uint8(1), "b": int16(2), "c": int32(3), "d": int64(4), "e": float32(5), "f": 6.0, "g": "text",
		"h": []any{int32(1)}, "i": map[string]any{"x": []any{}}, "j": [2]uint8{1, 2}, "k": [1]int32{7}, "l": [1]int64{8},
	})))
	f.Add([]byte{10, 0, 0, 0})
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := format.UnmarshalNBT(b)
		if err != nil {
			goodError(t, err)
			return
		}
		again, err := format.MarshalNBT(m)
		if err != nil {
			t.Fatalf("what was read cannot be written: %v", err)
		}
		if !bytes.Equal(again, b) {
			t.Fatalf("NBT changed:\n%x\n%x", b, again)
		}
	})
}
