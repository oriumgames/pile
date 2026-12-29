package pile

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/block/model"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/biome"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/store"
)

// TestEveryBlock stores every block that dragonfly knows, opens the file with
// another registry cache, and expects the same blocks back.
func TestEveryBlock(t *testing.T) {
	stone() // finalizes the registry
	n := uint32(world.DefaultBlockRegistry.BlockCount())
	path := worldPath(t)
	p := open(t, path)
	each := func(f func(pos world.ChunkPos, x uint8, y int16, z uint8, rid uint32)) {
		for rid := range n {
			at := rid % (16 * 16 * 128)
			f(world.ChunkPos{int32(rid / (16 * 16 * 128)), 0}, uint8(at&15), int16(at>>8), uint8(at>>4&15), rid)
		}
	}
	chunks := map[world.ChunkPos]*chunk.Chunk{}
	each(func(pos world.ChunkPos, x uint8, y int16, z uint8, rid uint32) {
		if chunks[pos] == nil {
			chunks[pos] = chunk.New(world.DefaultBlockRegistry, world.Overworld.Range())
		}
		chunks[pos].SetBlock(x, y, z, 0, rid)
	})
	for pos, c := range chunks {
		check(t, p.StoreColumn(pos, world.Overworld, &chunk.Column{Chunk: c}))
	}
	check(t, p.Close())
	p = open(t, path)
	for pos := range chunks {
		chunks[pos] = must(p.LoadColumn(pos, world.Overworld)).Chunk
	}
	wrong := 0
	each(func(pos world.ChunkPos, x uint8, y int16, z uint8, rid uint32) {
		got := chunks[pos].Block(x, y, z, 0)
		if got == rid {
			return
		}
		// Two numbers may stand for one block.
		a, ap, _ := world.DefaultBlockRegistry.RuntimeIDToState(rid)
		b, bp, _ := world.DefaultBlockRegistry.RuntimeIDToState(got)
		if a != b || !reflect.DeepEqual(ap, bp) {
			if wrong++; wrong < 10 {
				t.Errorf("%s %v came back as %s %v", a, ap, b, bp)
			}
		}
	})
}

// TestOtherHeight loads a world whose dimension became lower and higher.
func TestOtherHeight(t *testing.T) {
	p := NewMemory()
	odd := must(p.reg.State("cube:machine", nil, 0))
	e := format.NewEditor(0, 0, -8, 60, p.reg) // -128 to 831
	for _, y := range []int{-100, 10, 700} {
		e.SetBlock(1, y, 1, 0, odd)
		e.SetBlock(2, y, 1, 0, must(p.reg.ByRuntimeID(stone())))
		e.SetBlockEntity(2, y, 1, map[string]any{"id": "Chest"})
	}
	d := p.In(world.Overworld)
	check(t, d.StoreChunk(must(e.Chunk())))
	check(t, d.StoreChunk(must(format.NewEditor(1, 0, 0, 2, p.reg).Chunk())))
	for x := range int32(2) {
		pos := world.ChunkPos{x, 0}
		col := must(p.LoadColumn(pos, world.Overworld))
		if col.Chunk.Range() != world.Overworld.Range() {
			t.Fatalf("chunk %v has range %v", pos, col.Chunk.Range())
		}
		col.Chunk.SetBlock(9, 300, 9, 0, stone())
		check(t, p.StoreColumn(pos, world.Overworld, col))
	}
	c := must(d.Chunk(0, 0))
	if !c.Block(1, 10, 1, 0, p.reg).Same(odd) || c.Block(2, 10, 1, 0, p.reg).Name != "minecraft:stone" || c.Block(9, 300, 9, 0, p.reg).Name != "minecraft:stone" || len(c.BlockEntities) != 3 {
		t.Fatal("a chunk of another height was not taken over")
	}
	// What is above and below stays, in case the height was a mistake.
	if c.MinSection != -8 || c.Sections != 60 || !c.Block(1, -100, 1, 0, p.reg).Same(odd) || c.Block(2, 700, 1, 0, p.reg).Name != "minecraft:stone" {
		t.Fatalf("blocks outside of the new height are gone: %d sections from %d", c.Sections, c.MinSection)
	}
}

// TestExtremeNumbers stores values at the ends of their ranges.
func TestExtremeNumbers(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	corners := []world.ChunkPos{{math.MaxInt32, math.MinInt32}, {math.MinInt32, math.MaxInt32}, {0, 0}}
	want := map[world.ChunkPos]*chunk.Column{}
	for i, pos := range corners {
		c := column(pos, world.Overworld.Range(), 1)
		c.Tick = []int64{math.MaxInt64, math.MinInt64, 0}[i]
		c.ScheduledBlocks[0].Tick = []int64{math.MinInt64, math.MaxInt64, math.MinInt64}[i]
		c.Entities[0].ID = []int64{math.MinInt64, math.MaxInt64, 0}[i]
		c.Entities[0].Data["long"] = strings.Repeat("a", math.MaxInt16)
		c.Entities[0].Data["arrays"] = [2]int32{1, 2}
		want[pos] = c
		check(t, p.StoreColumn(pos, world.Overworld, c))
	}
	s := p.Settings()
	s.Time, s.CurrentTick, s.RequiredSleepTicks, s.TickRange = math.MinInt64, math.MaxInt64, math.MinInt64, math.MaxInt32
	s.Spawn = cube.Pos{math.MinInt32, math.MaxInt32, 0}
	check(t, p.Close())
	was := open(t, path)
	for pos, w := range want {
		g := must(was.LoadColumn(pos, world.Overworld))
		if g.Tick != w.Tick || g.ScheduledBlocks[0] != w.ScheduledBlocks[0] || g.Entities[0].ID != w.Entities[0].ID ||
			g.Entities[0].Data["long"] != w.Entities[0].Data["long"] || !reflect.DeepEqual(g.Entities[0].Data["arrays"], [2]int32{1, 2}) || g.BlockEntities[0].Pos != w.BlockEntities[0].Pos {
			t.Errorf("chunk %v changed", pos)
		}
	}
	if g := was.Settings(); g.Time != s.Time || g.CurrentTick != s.CurrentTick || g.Spawn != s.Spawn || g.TickRange != s.TickRange {
		t.Errorf("settings changed: %+v", g)
	}
	// What cannot be stored is left out, and the rest is stored.
	for name, change := range map[string]func(c *chunk.Column){
		"text":         func(c *chunk.Column) { c.Entities[0].Data["long"] = strings.Repeat("a", math.MaxInt16+1) },
		"type":         func(c *chunk.Column) { c.Entities[0].Data["x"] = struct{ a chan int }{} },
		"block entity": func(c *chunk.Column) { c.BlockEntities[0].Pos[0] += 16 },
		"update":       func(c *chunk.Column) { c.ScheduledBlocks[0].Pos[1] = 5000 },
		"block":        func(c *chunk.Column) { c.ScheduledBlocks[0].Block = math.MaxUint32 },
	} {
		c := column(corners[2], world.Overworld.Range(), 2)
		change(c)
		if err := was.StoreColumn(corners[2], world.Overworld, c); !errors.Is(err, ErrLeftOut) {
			t.Errorf("a chunk with a bad %s: %v", name, err)
		}
		g := must(was.LoadColumn(corners[2], world.Overworld))
		if n := len(g.Entities) + len(g.BlockEntities) + len(g.ScheduledBlocks); n != 2 || g.Chunk.Block(0, -64, 0, 0) != stone() {
			t.Errorf("of a chunk with a bad %s, %d entities are left", name, n)
		}
	}
}

// TestFileCutWhileOpen shortens the file of an open world, as another program
// could.
func TestFileCutWhileOpen(t *testing.T) {
	path := worldPath(t)
	p := bigWorld(t, path)
	check(t, p.Close())
	check(t, os.WriteFile(path, must(os.ReadFile(path)), 0o644))
	p = open(t, path, MemoryLimit(0))
	check(t, os.Truncate(path, 1<<20))
	failed := 0
	for _, pos := range area(14) {
		if _, err := p.LoadColumn(pos, world.Overworld); err != nil {
			if failed++; !errors.Is(err, ErrCorrupt) {
				t.Fatal(err)
			}
		}
	}
	if failed == 0 {
		t.Fatal("chunks came from nowhere")
	}
	p.SetUserData([]byte("x"))
	if err := p.Save(); err == nil {
		t.Fatal("saved to a file that another program changed")
	}
	if n := fileSize(t, path); n != 1<<20 {
		t.Fatalf("the file has %d bytes now", n)
	}
}

// TestInstancesTogether runs many matches on one map at once.
func TestInstancesTogether(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(6)...)
	check(t, p.Close())
	before := must(os.ReadFile(path))
	tmpl := must(OpenTemplate(path, MemoryLimit(0)))
	defer tmpl.Close()
	var wg sync.WaitGroup
	for i := range uint64(8) {
		wg.Go(func() {
			inst := tmpl.Instance()
			for _, pos := range area(6) {
				col, err := inst.LoadColumn(pos, world.Overworld)
				if err != nil {
					t.Error(err)
					return
				}
				col.Chunk.SetBlock(0, 200, 0, 0, uint32(100+i))
				if err := inst.StoreColumn(pos, world.Overworld, col); err != nil {
					t.Error(err)
				}
			}
			for _, col := range inst.Columns(world.Overworld) {
				if got := col.Chunk.Block(0, 200, 0, 0); got != uint32(100+i) {
					t.Errorf("match %d sees block %d of another", i, got)
					return
				}
			}
			if err := errors.Join(inst.IterError(), inst.Close()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if !slices.Equal(before, must(os.ReadFile(path))) {
		t.Error("a match changed the map")
	}
}

func TestBuilderBiomesAndSettings(t *testing.T) {
	b := NewBuilder(nil, world.Overworld.Range())
	b.Fill(cube.Pos{0, 0, 0}, cube.Pos{31, 0, 15}, block.Stone{})
	b.FillBiome(cube.Pos{5, -64, 0}, cube.Pos{20, 319, 15}, biome.Desert{})
	s := defaultSettings()
	s.Name = "Built"
	b.Settings(s)
	p := must(b.Provider())
	col := must(p.LoadColumn(world.ChunkPos{1, 0}, world.Overworld))
	desert, plains := uint32(biome.Desert{}.EncodeBiome()), uint32(biome.Plains{}.EncodeBiome())
	if col.Chunk.Biome(4, 100, 3) != desert || col.Chunk.Biome(5, 100, 3) != plains || p.Settings().Name != "Built" {
		t.Fatal(col.Chunk.Biome(4, 100, 3), col.Chunk.Biome(5, 100, 3), p.Settings().Name)
	}
}

func TestSkipAirAndLibrary(t *testing.T) {
	b := NewBuilder(nil, world.Overworld.Range())
	b.SetBlock(cube.Pos{0, 0, 0}, block.Dirt{})
	b.SetBlock(cube.Pos{2, 0, 0}, block.Dirt{})
	p := must(b.Provider())
	s := must(ExtractStructure(p, world.Overworld, cube.Pos{0, 0, 0}, cube.Pos{2, 0, 0}, SkipAir()))
	check(t, s.SetNothing(cube.Pos{2, 0, 0}))
	dir := t.TempDir()
	check(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	check(t, s.Save(filepath.Join(dir, "row.pile")))
	check(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o644))
	l := must(LoadStructureLibrary(dir))
	if names := l.Names(); !slices.Equal(names, []string{"row"}) || l.Len() != 1 {
		t.Fatal(names)
	}
	s, ok := l.Get("row")
	if !ok {
		t.Fatal("no structure")
	}
	floor := NewBuilder(nil, world.Overworld.Range())
	floor.Fill(cube.Pos{0, 0, 0}, cube.Pos{2, 0, 0}, block.Stone{})
	p = must(floor.Provider())
	check(t, s.PasteInto(p, world.Overworld, cube.Pos{}))
	c := must(p.In(world.Overworld).Chunk(0, 0))
	for x, want := range []string{"dirt", "stone", "stone"} {
		if got := c.Block(uint8(x), 0, 0, 0, p.reg).Name; got != "minecraft:"+want {
			t.Errorf("block %d is %s, want %s", x, got, want)
		}
	}
	check(t, os.WriteFile(filepath.Join(dir, "bad.pile"), []byte("x"), 0o644))
	if _, err := LoadStructureLibrary(dir); err == nil || !strings.Contains(err.Error(), "bad") {
		t.Errorf("a library with a broken file: %v", err)
	}
}

// TestPalettesOfMCDB cuts and changes a stored section of a leveldb world.
func TestPalettesOfMCDB(t *testing.T) {
	c := chunk.New(world.DefaultBlockRegistry, world.Overworld.Range())
	stone()
	for x := range uint8(16) {
		c.SetBlock(x, 0, 0, 0, uint32(x)*50+1)
		c.SetBlock(x, 0, 0, 1, dirt())
	}
	b := chunk.EncodeSubChunk(c, chunk.DiskEncoding, 4)
	all := must(mcdbSubChunkPalette(b))
	if len(all) < 17 {
		t.Fatalf("%d states", len(all))
	}
	for i := range len(b) {
		if got, err := mcdbSubChunkPalette(b[:i]); err == nil {
			t.Fatalf("%d of %d bytes gave %d states", i, len(b), len(got))
		}
	}
	for i := range min(len(b), 6000) {
		d := slices.Clone(b)
		d[i] ^= 0xFF
		_, _ = mcdbSubChunkPalette(d) // must not crash
	}
}

// crate is a block of a server.
type crate int

func (c crate) EncodeBlock() (string, map[string]any) {
	return fmt.Sprintf("test:crate_%d", int(c)), nil
}
func (c crate) Hash() (uint64, uint64)  { return 1<<40 + uint64(c), 0 }
func (c crate) Model() world.BlockModel { return model.Solid{} }

// TestOtherRegistry runs a world whose blocks have other numbers than those the
// provider was opened with.
func TestOtherRegistry(t *testing.T) {
	stone()
	path := worldPath(t)
	reg := world.NewBlockRegistry()
	for i := range 50 {
		name, props := crate(i).EncodeBlock()
		reg.RegisterBlockState(world.BlockState{Name: name, Properties: props})
		reg.RegisterBlock(crate(i)) // the numbers of all other blocks change
	}
	reg.Finalize()
	if reg.BlockRuntimeID(block.Dirt{}) == dirt() {
		t.Fatal("the numbers are the same")
	}
	pos := cube.Pos{3, 70, 3}
	planks := block.Planks{Wood: block.OakWood()}
	for _, want := range []world.Block{planks, block.Dirt{}} {
		p := open(t, path)
		put(t, p, world.Nether, 1, world.ChunkPos{0, 0}) // waits to be saved
		w := world.Config{Provider: p, Blocks: reg, Synchronous: true, SaveInterval: -1}.New()
		w.Do(func(tx *world.Tx) { tx.SetBlock(pos, want, nil) })
		check(t, w.Close())
		p = open(t, path, ReadOnly())
		if got := must(p.In(world.Overworld).Chunk(0, 0)).Block(3, 70, 3, 0, p.reg); !got.Same(must(p.reg.ByRuntimeID(world.DefaultBlockRegistry.BlockRuntimeID(want)))) {
			t.Fatalf("%T was saved as %v", want, got)
		}
	}
	tmpl := must(OpenTemplate(path))
	w := world.Config{Provider: tmpl.Instance(), Blocks: reg, Synchronous: true, SaveInterval: -1}.New()
	w.Do(func(tx *world.Tx) {
		if got := tx.Block(pos); got != (block.Dirt{}) {
			t.Errorf("a match has %T", got)
		}
	})
	check(t, w.Close())
}

// TestOnlyDamageLeft deletes everything but chunks that cannot be read.
func TestOnlyDamageLeft(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(4)...)
	put(t, p, world.Nether, 1, area(2)...)
	check(t, p.Save())
	g := p.groups[0].Group
	check(t, p.Close())
	b := must(os.ReadFile(path))
	b[g.Offset+200] ^= 1
	check(t, os.WriteFile(path, b, 0o644))
	p = open(t, path)
	for _, pos := range area(2) {
		check(t, p.In(world.Nether).DeleteChunk(pos[0], pos[1]))
	}
	check(t, p.Close())
	if n := open(t, path).ChunkCount(world.Overworld); n != 16 {
		t.Fatalf("%d chunks", n)
	}
	if r := must(Verify(path)); len(r.Damaged) != 16 {
		t.Fatalf("%d chunks are reported as damaged", len(r.Damaged))
	}
}

func TestRepeatedUpdate(t *testing.T) {
	p := NewMemory()
	pos := world.ChunkPos{0, 0}
	c := column(pos, world.Overworld.Range(), 1)
	c.ScheduledBlocks = append(c.ScheduledBlocks, c.ScheduledBlocks...)
	check(t, p.StoreColumn(pos, world.Overworld, c))
	if n := len(must(p.LoadColumn(pos, world.Overworld)).ScheduledBlocks); n != 1 {
		t.Fatalf("%d updates", n)
	}
}

// TestLoadSkipKeepsTheFile changes a chunk that was loaded without some of its
// data.
func TestLoadSkipKeepsTheFile(t *testing.T) {
	src := NewMemory()
	pos := world.ChunkPos{0, 0}
	put(t, src, world.Overworld, 1, pos)
	b := must(src.Bytes())
	want := must(src.LoadColumn(pos, world.Overworld))
	p := must(OpenBytes(b, LoadSkip(SkipEntities|SkipBlockEntities|SkipScheduledTicks|SkipBiomes)))
	c := must(p.LoadColumn(pos, world.Overworld))
	c.Chunk.SetBlock(9, 200, 9, 0, stone())
	check(t, p.StoreColumn(pos, world.Overworld, c))
	got := must(must(OpenBytes(must(p.Bytes()))).LoadColumn(pos, world.Overworld))
	if len(got.Entities) != 1 || len(got.BlockEntities) != 1 || !reflect.DeepEqual(got.ScheduledBlocks, want.ScheduledBlocks) || got.Chunk.Block(9, 200, 9, 0) != stone() {
		t.Fatalf("got %+v", got)
	}
	// The chest is gone, and its data with it.
	c.Chunk.SetBlock(3, int16(want.BlockEntities[0].Pos[1]), 4, 0, dirt())
	check(t, p.StoreColumn(pos, world.Overworld, c))
	if c := must(p.In(world.Overworld).Chunk(0, 0)); len(c.BlockEntities) != 0 {
		t.Fatal("the data of a block that is gone stayed")
	}
}

func TestLinkedFile(t *testing.T) {
	dir := t.TempDir()
	real, link := filepath.Join(dir, "real.pile"), filepath.Join(dir, "link.pile")
	p := open(t, real)
	put(t, p, world.Overworld, 1, area(1)...)
	check(t, p.Close())
	if err := os.Symlink(real, link); err != nil {
		t.Skip(err)
	}
	p = open(t, link)
	put(t, p, world.Overworld, 2, area(3)...)
	check(t, p.Close())
	_, err := MoveWorld(link, MoveOptions{Offset: cube.Pos{16, 0, 0}})
	check(t, err)
	if st := must(os.Lstat(link)); st.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the link became a file")
	}
	if n := open(t, real).ChunkCount(world.Overworld); n != 9 {
		t.Fatalf("the file has %d chunks", n)
	}
}

// TestLoadDuringRollback loads chunks while the world goes back.
func TestLoadDuringRollback(t *testing.T) {
	p := open(t, worldPath(t))
	put(t, p, world.Overworld, 1, area(4)...)
	check(t, SetMarkers(p, "m", make([]Pos, 20000)))
	check(t, p.Snapshot("a"))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, pos := range area(4) {
					if _, err := p.LoadColumn(pos, world.Overworld); err != nil {
						t.Error(err)
						return
					}
				}
			}
		})
	}
	for range 8 {
		check(t, p.Rollback("a"))
	}
	close(stop)
	wg.Wait()
}

// TestManyChunksSameFile makes a new file from more chunks than fit in one save.
func TestManyChunksSameFile(t *testing.T) {
	src := NewMemory()
	d := src.In(world.Overworld)
	c := must(format.NewChunk(0, 0, column(world.ChunkPos{0, 0}, world.Overworld.Range(), 1), src.reg, nil))
	c = must(must(format.Edit(c, false, src.reg)).Chunk())
	for _, pos := range area(40) {
		n := *c
		n.X, n.Z, n.UserData = pos[0], pos[1], []byte{byte(pos[0]), byte(pos[1])}
		check(t, d.StoreChunk(&n))
	}
	path := worldPath(t)
	check(t, src.SaveAs(path))
	want := must(os.ReadFile(path))
	other := worldPath(t)
	check(t, create(other, func(p *Provider) error {
		p.conf.memoryLimit = 0
		for c, err := range d.Chunks() {
			if err := errors.Join(err, p.In(world.Overworld).StoreChunk(c)); err != nil {
				return err
			}
			if c.X == 5 && c.Z&3 == 0 {
				if err := p.Save(); err != nil {
					return err
				}
			}
		}
		return nil
	}))
	if !slices.Equal(want, must(os.ReadFile(other))) {
		t.Fatalf("%d bytes in one save and %d in several", len(want), fileSize(t, other))
	}
}

func TestManualSave(t *testing.T) {
	path := worldPath(t)
	p := open(t, path, ManualSave(), MemoryLimit(0))
	c := must(format.Edit(must(format.NewChunk(0, 0, column(world.ChunkPos{0, 0}, world.Overworld.Range(), 1), p.reg, nil)), false, p.reg))
	c.Edited().UserData = make([]byte, 8<<20)
	big := must(c.Chunk())
	for i := range int32(8) {
		n := *big
		n.X = i
		check(t, p.In(world.Overworld).StoreChunk(&n))
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("the world was saved without being asked")
	}
}

// TestRotateLikeDragonfly compares turned blocks with what dragonfly says.
func TestRotateLikeDragonfly(t *testing.T) {
	stone()
	s := must(NewStructure([3]int{1, 1, 1}))
	compared := 0
	for _, b := range world.DefaultBlockRegistry.Blocks() {
		v := reflect.ValueOf(b)
		if v.Kind() != reflect.Struct {
			continue
		}
		r := s.rotateState(must(s.reg.ByRuntimeID(world.DefaultBlockRegistry.BlockRuntimeID(b))))
		rid, _ := r.RuntimeID()
		got, _ := world.DefaultBlockRegistry.BlockByRuntimeID(rid)
		if reflect.TypeOf(got) != v.Type() {
			t.Errorf("%T became %T", b, got)
			continue
		}
		for i := range v.NumField() {
			if !v.Type().Field(i).IsExported() {
				continue
			}
			var want any
			switch x := v.Field(i).Interface().(type) {
			case cube.Direction:
				if x > 3 {
					continue
				}
				want = x.RotateRight()
				if _, ok := b.(block.Lever); ok && reflect.ValueOf(got).FieldByName("Facing").Interface().(cube.Face) > cube.FaceUp {
					continue // means nothing on a wall
				}
				if _, ok := b.(block.Lever); ok && want != cube.North {
					want = cube.Direction(map[cube.Direction]cube.Direction{cube.South: cube.North, cube.West: cube.West, cube.East: cube.West}[want.(cube.Direction)])
				}
			case cube.Face:
				want = x.RotateRight()
			case cube.Axis:
				want = map[cube.Axis]cube.Axis{cube.X: cube.Z, cube.Y: cube.Y, cube.Z: cube.X}[x]
			default:
				continue
			}
			compared++
			if g := reflect.ValueOf(got).Field(i).Interface(); g != want {
				t.Errorf("%T with %s %v: turned to %v, want %v", b, v.Type().Field(i).Name, v.Field(i).Interface(), g, want)
			}
		}
	}
	if compared < 1000 {
		t.Fatalf("only %d blocks compared", compared)
	}
	// Four turns are none, for every state.
	for rid := range uint32(world.DefaultBlockRegistry.BlockCount()) {
		st := must(s.reg.ByRuntimeID(rid))
		r := st
		for range 4 {
			r = s.rotateState(r)
		}
		if !r.Same(st) {
			t.Errorf("%v became %v after four turns", st, r)
		}
	}
}

// TestEmptyStructureOfGiantSize loads a tiny file that says it is very large.
func TestEmptyStructureOfGiantSize(t *testing.T) {
	stored, compressed, err := format.EncodeWorld(&format.World{Structure: &format.StructureInfo{Size: [3]int32{1 << 20, 1 << 15, 1 << 20}}}, 0)
	check(t, err)
	w := must(store.Create("", store.Structure))
	check(t, w.Prepare(stored, compressed))
	b := must(w.Commit()).Bytes()
	if _, err := LoadStructureBytes(b, StructureMaxDecodedBytes(1<<30)); !errors.Is(err, ErrDecodeBudget) {
		t.Fatal(err)
	}
}

// TestMoveKeepsEntityAboveTheWorld moves an entity sideways that is higher than
// blocks can be.
func TestMoveKeepsEntityAboveTheWorld(t *testing.T) {
	path := worldPath(t)
	b := NewBuilder(nil, world.Overworld.Range())
	b.SetBlock(cube.Pos{0, 0, 0}, block.Stone{})
	b.AddEntity(map[string]any{"identifier": "a:b", "Pos": []any{float32(1), float32(325), float32(1)}})
	check(t, b.Save(path))
	_, err := MoveWorld(path, MoveOptions{Offset: cube.Pos{1, 0, 0}})
	check(t, err)
	c := must(open(t, path).LoadColumn(world.ChunkPos{0, 0}, world.Overworld))
	if len(c.Entities) != 1 || c.Entities[0].Data["Pos"].([]any)[1] != float32(325) {
		t.Fatalf("entities: %v", c.Entities)
	}
}

// TestOpenTwice opens a world while it is open. An island that is loaded again while
// its last save runs would otherwise lose one of the two.
func TestOpenTwice(t *testing.T) {
	path := worldPath(t)
	refused := func(when string) {
		t.Helper()
		if _, err := Open(path); !errors.Is(err, ErrInUse) {
			t.Fatalf("%s: %v", when, err)
		}
		if _, err := MoveWorld(path, MoveOptions{Offset: cube.Pos{16, 0, 0}}); !errors.Is(err, ErrInUse) {
			t.Fatalf("moving it %s: %v", when, err)
		}
		check(t, must(Open(path, ReadOnly())).Close())
	}
	p := open(t, path) // there is no file yet
	if _, err := Open(path); !errors.Is(err, ErrInUse) {
		t.Fatalf("a new world was opened twice: %v", err)
	}
	p.Discard()
	p = open(t, path)
	check(t, p.Close()) // without a change, so there is still no file
	p = open(t, path)
	put(t, p, world.Overworld, 1, area(2)...)
	check(t, p.Save())
	refused("after the first save")

	// Another program makes a world with the same name.
	other := worldPath(t)
	late := open(t, other)
	put(t, late, world.Overworld, 2, area(2)...)
	check(t, os.WriteFile(other, must(os.ReadFile(path)), 0o644))
	if err := late.Save(); !errors.Is(err, ErrChanged) {
		t.Fatalf("a new world replaced another: %v", err)
	}
	late.Discard()
	put(t, p, world.Overworld, 3, area(3)...)
	check(t, p.Snapshot("a"))
	refused("after the file was replaced")
	check(t, p.Rollback("a"))
	refused("after a rollback")
	defer func(n int64) { smallFile = n }(smallFile)
	smallFile = 0
	put(t, p, world.Overworld, 4, area(1)...)
	check(t, p.Save())
	refused("after a save was added")
	check(t, p.Close())
	p = open(t, path)
	refused("after it was opened again")
	p.Discard()
	check(t, open(t, path).Close())
}

// TestTwoWriters saves a world whose file was replaced by a program that does not
// care about locks. What that saved must stay.
func TestTwoWriters(t *testing.T) {
	path := worldPath(t)
	first := open(t, path)
	put(t, first, world.Overworld, 1, area(2)...)
	check(t, first.Save())
	other := worldPath(t)
	check(t, os.WriteFile(other, must(os.ReadFile(path)), 0o644))
	second := open(t, other)
	put(t, second, world.Overworld, 2, world.ChunkPos{0, 0})
	check(t, second.Close())
	want := must(os.ReadFile(other))
	check(t, os.Rename(other, path))
	put(t, first, world.Overworld, 3, area(1)...)
	for range 2 {
		if err := first.Save(); !errors.Is(err, ErrChanged) {
			t.Fatal(err)
		}
	}
	if !slices.Equal(want, must(os.ReadFile(path))) {
		t.Fatal("the save of the second one is gone")
	}
	check(t, first.SaveAs(other))
	same(t, open(t, other, ReadOnly()), first)
	first.Discard()
	second = open(t, path)
	// A new date alone means nothing.
	later := time.Now().Add(time.Hour)
	check(t, os.Chtimes(path, later, later))
	put(t, second, world.Overworld, 4, world.ChunkPos{0, 0})
	check(t, second.Save())
}

func TestKeepSnapshots(t *testing.T) {
	path := worldPath(t)
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var reported []error
	p := open(t, path, KeepSnapshots(time.Hour, 3), OnSaveError(func(err error) { reported = append(reported, err) }),
		func(c *config) { c.now = func() time.Time { return now } })
	put(t, p, world.Nether, 7, area(1)...)
	for i := range uint64(12) {
		put(t, p, world.Overworld, i, area(2)...)
		check(t, SetMarkers(p, "round", []uint64{i}))
		check(t, p.Save())
		check(t, p.Save()) // nothing to save, so no snapshot either
		if i == 0 {
			check(t, p.Snapshot("mine"))
		}
		now = now.Add(30 * time.Minute)
	}
	names := must(p.Snapshots())
	if len(names) != 4 || names[3] != "mine" || names[2] != "auto-20260501-170000" {
		t.Fatal(names)
	}
	want := must(OpenBytes(must(os.ReadFile(must(SnapshotPath(path, names[0]))))))
	check(t, p.Close())

	// Damage in the world gets into no snapshot, and pushes out none.
	b := must(os.ReadFile(path))
	b[100] ^= 1
	check(t, os.WriteFile(path, b, 0o644))
	p = open(t, path, KeepSnapshots(time.Hour, 3), OnSaveError(func(err error) { reported = append(reported, err) }),
		func(c *config) { c.now = func() time.Time { return now.Add(time.Hour) } })
	put(t, p, world.Nether, 1, area(1)...)
	check(t, p.Save())
	if after := must(p.Snapshots()); !slices.Equal(after, names) || len(reported) != 1 {
		t.Fatal(after, reported)
	}
	p.Discard()

	// A world that cannot be opened at all.
	check(t, os.WriteFile(path, b[:50], 0o644))
	if _, err := Open(path); !errors.Is(err, ErrDamaged) {
		t.Fatal(err)
	}
	if got := must(Snapshots(path)); !slices.Equal(got, names) {
		t.Fatal(got)
	}
	check(t, RestoreSnapshot(path, names[0]))
	same(t, open(t, path), want)
	if !slices.Equal(must(os.ReadFile(path+".damaged")), b[:50]) {
		t.Fatal("the damaged file was not kept")
	}
	if err := RestoreSnapshot(path, "none"); err == nil {
		t.Fatal("restored nothing")
	}
}

func TestOnSaveError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "x")
	failed := make(chan error, 10)
	p := open(t, filepath.Join(dir, "w.pile"), OnSaveError(func(err error) { failed <- err }))
	check(t, os.WriteFile(dir, nil, 0o644)) // a file where a directory should be
	put(t, p, world.Overworld, 1, area(1)...)
	p.SaveAsync()
	select {
	case err := <-failed:
		if err == nil {
			t.Fatal("no error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nobody was told")
	}
	check(t, os.Remove(dir))
	if err := p.Save(); err == nil {
		t.Fatal("Save does not know of it")
	}
	check(t, p.Save())
	if must(OpenBytes(must(os.ReadFile(p.Path())))).ChunkCount(world.Overworld) != 1 {
		t.Fatal("the changes are lost")
	}
}

// TestFailedLoadIsNotReplaced loads a chunk while the file cannot be read. The
// server then has an empty chunk, which must not replace the real one.
func TestFailedLoadIsNotReplaced(t *testing.T) {
	path := worldPath(t)
	p := bigWorld(t, path)
	check(t, p.Close())
	good := must(os.ReadFile(path))
	p = open(t, path, MemoryLimit(0))
	pos := world.ChunkPos{0, 0}
	g := p.dims[format.Overworld].saved.find(chunkPos(pos))
	f := must(os.OpenFile(path, os.O_RDWR, 0))
	defer f.Close()
	must(f.WriteAt([]byte{good[g.Offset+300] ^ 1}, g.Offset+300))
	if _, err := p.LoadColumn(pos, world.Overworld); err == nil {
		t.Fatal("loaded a chunk that cannot be read")
	}
	must(f.WriteAt(good[g.Offset+300:g.Offset+301], g.Offset+300)) // it was only for a moment
	empty := &chunk.Column{Chunk: chunk.New(world.DefaultBlockRegistry, world.Overworld.Range())}
	if err := p.StoreColumn(pos, world.Overworld, empty); err == nil {
		t.Fatal("an empty chunk replaced one that could not be loaded")
	}
	col := must(p.LoadColumn(pos, world.Overworld))
	check(t, p.StoreColumn(pos, world.Overworld, col))
}

// TestBrokenEntity has data in the file that cannot be read, as another program
// could write it.
func TestBrokenEntity(t *testing.T) {
	p := NewMemory()
	pos := world.ChunkPos{0, 0}
	put(t, p, world.Overworld, 1, pos)
	c := *must(p.In(world.Overworld).Chunk(0, 0))
	bad := []byte{10, 0, 0, 9, 9, 9}
	c.Entities = append(slices.Clone(c.Entities), format.Entity{ID: math.MaxInt64, NBT: bad})
	c.BlockEntities = append(slices.Clone(c.BlockEntities), format.BlockEntity{X: 1, Y: 300, Z: 1, NBT: bad})
	check(t, p.In(world.Overworld).StoreChunk(&c))
	col := must(p.LoadColumn(pos, world.Overworld))
	if len(col.Entities) != 1 || len(col.BlockEntities) != 1 {
		t.Fatalf("%d entities, %d block entities", len(col.Entities), len(col.BlockEntities))
	}
	col.Chunk.SetBlock(9, 200, 9, 0, stone())
	check(t, p.StoreColumn(pos, world.Overworld, col))
	if n := must(p.In(world.Overworld).Chunk(0, 0)); len(n.Entities) != 2 || len(n.BlockEntities) != 2 {
		t.Fatalf("%d entities, %d block entities", len(n.Entities), len(n.BlockEntities))
	}
}

// TestIdleWorldsAreSmall opens many worlds, as a server with islands does.
func TestIdleWorldsAreSmall(t *testing.T) {
	defer func(d time.Duration) { cacheIdle = d }(cacheIdle)
	cacheIdle = 20 * time.Millisecond
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(8)...)
	check(t, p.Close())
	used := func() int64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	open(t, path, ReadOnly())
	time.Sleep(100 * time.Millisecond)
	before := used()
	var worlds []*Provider
	for range 100 {
		worlds = append(worlds, open(t, path, ReadOnly()))
		must(worlds[0].LoadColumn(world.ChunkPos{0, 0}, world.Overworld))
	}
	time.Sleep(200 * time.Millisecond)
	each := (used() - before) / 100
	t.Logf("%d KB for a world of 64 chunks in a file of %d KB", each>>10, fileSize(t, path)>>10)
	if limit := fileSize(t, path) + 64<<10; each > limit {
		t.Errorf("an idle world takes %d bytes, more than %d", each, limit)
	}
	must(worlds[5].LoadColumn(world.ChunkPos{1, 1}, world.Overworld))
	runtime.KeepAlive(worlds)
}

// TestWorkingDirectory changes the working directory while a world is open.
func TestWorkingDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	p := open(t, "w.pile")
	put(t, p, world.Overworld, 1, area(1)...)
	here := must(os.Getwd())
	t.Chdir(t.TempDir())
	check(t, p.Snapshot("a"))
	check(t, p.Close())
	if n := open(t, filepath.Join(here, "w.pile")).ChunkCount(world.Overworld); n != 1 || len(must(os.ReadDir("."))) != 0 {
		t.Fatalf("%d chunks", n)
	}
}

// TestPanicWhileSaving makes the server's own code panic during a save. The other
// worlds of the server must go on, and the changes must stay.
func TestPanicWhileSaving(t *testing.T) {
	err := inOrder(area(20), func(world.ChunkPos) (int, error) { panic("oh no") }, func(int) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "oh no") {
		t.Fatal(err)
	}
}

// TestFlowGoesOn opens a world in which water was about to flow, which stopped for
// good on other servers.
func TestFlowGoesOn(t *testing.T) {
	path := worldPath(t)
	source, next := cube.Pos{8, 61, 8}, cube.Pos{9, 61, 8}
	run := func(f func(w *world.World)) {
		w := world.Config{Provider: open(t, path), Synchronous: true, SaveInterval: -1}.New()
		f(w)
		check(t, w.Close())
	}
	run(func(w *world.World) {
		w.Do(func(tx *world.Tx) {
			for x := range 16 {
				for z := range 16 {
					tx.SetBlock(cube.Pos{x, 60, z}, block.Stone{}, nil)
				}
			}
			tx.SetBlock(source, block.Water{Still: true, Depth: 8}, nil)
			tx.ScheduleBlockUpdate(source, block.Water{Still: true, Depth: 8}, 250*time.Millisecond)
		})
	})
	run(func(w *world.World) {
		w.Do(func(tx *world.Tx) { tx.Block(source) }) // loads the chunk
		for range 40 {
			w.AdvanceTick()
		}
		w.Do(func(tx *world.Tx) {
			if l, ok := tx.Liquid(next); !ok {
				t.Errorf("the water did not flow: %v", l)
			}
		})
	})
}

// TestNotOverAnother writes to paths where there is something else.
func TestNotOverAnother(t *testing.T) {
	path, other := worldPath(t), worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(1)...)
	check(t, p.Save())
	want := must(os.ReadFile(path))
	q := NewMemory()
	put(t, q, world.Overworld, 2, area(2)...)
	if err := q.SaveAs(path); !errors.Is(err, ErrInUse) {
		t.Errorf("SaveAs over a world that is open: %v", err)
	}
	s := must(NewStructure([3]int{1, 1, 1}))
	if err := s.Save(path); !errors.Is(err, ErrWrongKind) {
		t.Errorf("a structure over a world: %v", err)
	}
	if !slices.Equal(want, must(os.ReadFile(path))) {
		t.Error("the world was replaced")
	}
	check(t, s.Save(other))
	check(t, s.Save(other))
}

// TestLargeAndUnknown stores an entity that is too large, and an update of a block that
// the server does not know after its clock moved on.
func TestLargeAndUnknown(t *testing.T) {
	p := NewMemory()
	pos := world.ChunkPos{0, 0}
	odd := must(p.reg.State("cube:machine", nil, 0))
	e := format.NewEditor(0, 0, -4, 24, p.reg)
	e.SetBlock(1, 1, 1, 0, odd)
	e.Edited().Tick = 100
	e.Edited().Updates = []format.Update{{X: 1, Y: 1, Z: 1, Tick: 150, State: odd}}
	check(t, p.In(world.Overworld).StoreChunk(must(e.Chunk())))
	c := must(p.LoadColumn(pos, world.Overworld))
	c.Tick, c.ScheduledBlocks[0].Tick = 7, 40 // as dragonfly counts after a restart
	large := make([]any, 600)
	for i := range large {
		large[i] = strings.Repeat("x", 30000)
	}
	c.Entities = []chunk.Entity{{ID: 1, Data: map[string]any{"l": large}}, {ID: 2, Data: map[string]any{"identifier": "a:b"}}}
	if err := p.StoreColumn(pos, world.Overworld, c); !errors.Is(err, ErrLeftOut) {
		t.Fatal(err)
	}
	got := must(p.In(world.Overworld).Chunk(0, 0))
	if len(got.Entities) != 1 || len(got.Updates) != 1 || !got.Updates[0].State.Same(odd) || got.Updates[0].Tick != 40 {
		t.Fatalf("%d entities, updates %+v", len(got.Entities), got.Updates)
	}
}

// TestRollbackToDamagedSnapshot must not give up a healthy world.
func TestRollbackToDamagedSnapshot(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(3)...)
	put(t, p, world.Nether, 1, area(1)...)
	check(t, p.Snapshot("a"))
	f := must(SnapshotPath(path, "a"))
	b := must(os.ReadFile(f))
	b[p.groups[0].Offset+100] ^= 1
	check(t, os.WriteFile(f, b, 0o644))
	put(t, p, world.Overworld, 2, area(3)...)
	want := must(p.Hash())
	if err := p.Rollback("a"); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
	if must(p.Hash()) != want {
		t.Fatal("the world changed")
	}
}

// TestPastedTwiceToMCDB pastes a structure with an entity at several places. Leveldb
// worlds store entities by their ID, so each needs its own.
func TestPastedTwiceToMCDB(t *testing.T) {
	path, db := worldPath(t), filepath.Join(t.TempDir(), "db")
	p := open(t, path)
	s := anyStructure(t)
	for i := range 3 {
		check(t, p.In(world.Overworld).paste(s, cube.Pos{i * 100, 0, 0}, -4, 24))
	}
	ids := map[int64]bool{}
	for c, err := range p.In(world.Overworld).Chunks() {
		check(t, err)
		for _, e := range c.Entities {
			ids[e.ID] = true
		}
	}
	if len(ids) != 3 {
		t.Errorf("%d different entities", len(ids))
	}
	// The same ID twice, as in a world that was put together in another way.
	for x := range int32(2) {
		e := format.NewEditor(50+x, 50, -4, 24, p.reg)
		e.AddEntity(77, map[string]any{"identifier": "minecraft:cow", "Pos": []any{float32(800 + 16*x), float32(5), float32(801)}})
		check(t, p.In(world.Overworld).StoreChunk(must(e.Chunk())))
	}
	check(t, p.Close())
	must(ExportMCDB(path, db))
	back := worldPath(t)
	must(ImportMCDB(db, back))
	n := 0
	for c, err := range open(t, back).In(world.Overworld).Chunks() {
		check(t, err)
		n += len(c.Entities)
	}
	if n != 5 {
		t.Errorf("%d of 5 entities are left", n)
	}
}

// TestRotateFence turns blocks that are connected to their sides.
func TestRotateFence(t *testing.T) {
	stone()
	s := must(NewStructure([3]int{1, 1, 1}))
	for name, key := range map[string]string{"minecraft:oak_fence": "minecraft:connection_", "minecraft:glass_pane": "minecraft:connection_", "minecraft:redstone_wire": "redstone_"} {
		def, _ := world.DefaultBlockRegistry.DefaultProperties(name)
		props := maps.Clone(def)
		yes := any(uint8(1))
		if key == "redstone_" {
			yes = "side"
		}
		props[key+"north"] = yes
		r := s.rotateState(must(s.reg.State(name, props, 0)))
		if r.Properties[key+"east"] == def[key+"east"] || r.Properties[key+"north"] != def[key+"north"] || !r.Known() {
			t.Errorf("%s turned to %v", name, r)
		}
	}
}
