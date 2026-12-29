package pile

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/google/uuid"
	"github.com/oriumgames/pile/format"
)

func TestSaveAndOpen(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(5)...)
	put(t, p, world.Nether, 2, area(2)...)
	put(t, p, world.End, 3, world.ChunkPos{1 << 26, -1 << 26})
	p.SetUserData([]byte("mine"))
	check(t, p.SetChunkUserData(world.ChunkPos{0, 0}, world.Overworld, []byte("chunk")))
	check(t, SetMarkers(p.In(world.Nether), "portal", []Pos{{1, 2, 3}}))
	s := p.Settings()
	s.Name, s.Spawn, s.Time, s.Raining = "Lobby", cube.Pos{1, 2, 3}, 77, true
	p.SaveSettings(s)

	keep := NewMemory()
	for _, name := range p.Dimensions() {
		for c, err := range p.Dimension(name).Chunks() {
			check(t, err)
			check(t, keep.Dimension(name).StoreChunk(c))
		}
	}
	keep.settings, keep.userData, keep.markers = cloneSettings(s), p.UserData(), p.AllMarkers()

	check(t, p.Save())
	same(t, p, keep) // now from the file
	check(t, p.Close())
	q := open(t, path, ReadOnly())
	same(t, q, keep)
	if got := string(q.ChunkUserData(world.ChunkPos{0, 0}, world.Overworld)); got != "chunk" {
		t.Fatalf("user data of the chunk is %q", got)
	}

	b, err := q.Bytes()
	check(t, err)
	m, err := OpenBytes(b)
	check(t, err)
	same(t, m, keep)
	file, err := os.ReadFile(path)
	check(t, err)
	if !bytes.Equal(b, file) {
		t.Fatal("Bytes differs from the file")
	}

	// What dragonfly gets is what it stored.
	pos := world.ChunkPos{0, 0}
	got, err := q.LoadColumn(pos, world.Nether)
	check(t, err)
	want := column(pos, world.Nether.Range(), 2)
	for x := range uint8(16) {
		for z := range uint8(16) {
			for y := range int16(128) {
				for l := range uint8(3) {
					if g, w := got.Chunk.Block(x, y, z, l), want.Chunk.Block(x, y, z, l); g != w {
						t.Fatalf("block at %d %d %d on %d is %d, want %d", x, y, z, l, g, w)
					}
				}
			}
		}
	}
	if len(got.Entities) != 1 || len(got.BlockEntities) != 1 || len(got.ScheduledBlocks) != 1 || got.ScheduledBlocks[0] != want.ScheduledBlocks[0] {
		t.Fatalf("got %v", got)
	}
}

func TestLoadGivesCopies(t *testing.T) {
	p := NewMemory()
	pos := world.ChunkPos{0, 0}
	put(t, p, world.Overworld, 1, pos)
	a, err := p.LoadColumn(pos, world.Overworld)
	check(t, err)
	a.Chunk.SetBlock(0, 0, 0, 0, dirt())
	a.BlockEntities[0].Data["id"] = "changed"
	b, err := p.LoadColumn(pos, world.Overworld)
	check(t, err)
	if b.Chunk.Block(0, 0, 0, 0) == dirt() || b.BlockEntities[0].Data["id"] != "Chest" {
		t.Fatal("a change to a loaded column reached the world")
	}
}

func TestNotFound(t *testing.T) {
	p := open(t, worldPath(t))
	if _, err := p.LoadColumn(world.ChunkPos{0, 0}, world.Overworld); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	check(t, p.Close())
	if _, err := os.Stat(p.Path()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("an unused world made a file")
	}
	if _, err := Open(p.Path(), ReadOnly()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestWorldWithoutChunks(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	p.SetUserData([]byte("x"))
	check(t, p.Close())
	if got := open(t, path).UserData(); string(got) != "x" {
		t.Fatalf("got %q", got)
	}
}

func TestReadOnly(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(2)...)
	check(t, p.Snapshot("s"))
	check(t, p.Close())
	before, err := os.ReadFile(path)
	check(t, err)

	q := open(t, path, ReadOnly())
	pos := world.ChunkPos{0, 0}
	put(t, q, world.Overworld, 9, pos)
	q.SetUserData([]byte("x"))
	q.SaveSettings(defaultSettings())
	c, err := q.In(world.Overworld).Chunk(0, 0)
	check(t, err)
	for name, err := range map[string]error{
		"Save":             q.Save(),
		"SetChunkUserData": q.SetChunkUserData(pos, world.Overworld, nil),
		"StoreChunk":       q.In(world.Overworld).StoreChunk(c),
		"DeleteChunk":      q.In(world.Overworld).DeleteChunk(0, 0),
		"SetMarkers":       SetMarkers(q, "x", []int{1}),
		"Snapshot":         q.Snapshot("t"),
		"DeleteSnapshot":   q.DeleteSnapshot("s"),
		"Rollback":         q.Rollback("s"),
	} {
		if !errors.Is(err, ErrReadOnly) {
			t.Errorf("%s: %v", name, err)
		}
	}
	check(t, q.Close())
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("a read-only world changed its file")
	}
}

func TestOptions(t *testing.T) {
	pos, away := world.ChunkPos{0, 0}, world.ChunkPos{5, 5}
	src := NewMemory()
	put(t, src, world.Overworld, 1, pos)
	b, err := src.Bytes()
	check(t, err)
	count := func(c *chunk.Column) [3]int {
		return [3]int{len(c.Entities), len(c.BlockEntities), len(c.ScheduledBlocks)}
	}
	load := func(p *Provider) *chunk.Column {
		c, err := p.LoadColumn(pos, world.Overworld)
		check(t, err)
		return c
	}
	for mask, want := range map[SkipMask][3]int{
		0: {1, 1, 1}, SkipEntities: {0, 1, 1}, SkipBlockEntities: {1, 0, 1}, SkipScheduledTicks: {1, 1, 0},
		SkipEntities | SkipScheduledTicks: {0, 1, 0},
	} {
		p := NewMemory(Skip(mask))
		put(t, p, world.Overworld, 1, pos)
		if got := count(load(p)); got != want {
			t.Errorf("Skip(%d) stores %v, want %v", mask, got, want)
		}
		if got := count(load(must(OpenBytes(b, LoadSkip(mask))))); got != want {
			t.Errorf("LoadSkip(%d) loads %v, want %v", mask, got, want)
		}
	}
	p := NewMemory(Skip(SkipBiomes|SkipChunkUserData),
		FilterEntity(func(e chunk.Entity) bool { return e.ID == 0 }),
		FilterBlockEntity(func(e chunk.BlockEntity) bool { return e.Data["id"] == "Sign" }),
		FilterColumn(func(p world.ChunkPos, _ world.Dimension) bool { return p != away }))
	put(t, p, world.Overworld, 1, pos, away)
	if got := count(load(p)); got != [3]int{0, 0, 1} {
		t.Errorf("the filters kept %v", got)
	}
	if p.ChunkCount(world.Overworld) != 1 {
		t.Error("FilterColumn kept the chunk")
	}
	if c, _ := p.In(world.Overworld).Chunk(0, 0); len(c.Biomes.Sections) != 0 {
		t.Error("SkipBiomes kept biomes")
	}
	if _, err := OpenBytes(b, MaxDecodedBytes(1000)); !errors.Is(err, ErrDecodeBudget) || errors.Is(err, ErrCorrupt) {
		t.Errorf("MaxDecodedBytes: %v", err)
	}
}

type spawns map[uuid.UUID]cube.Pos

func (s spawns) LoadPlayerSpawn(id uuid.UUID) (cube.Pos, bool, error) {
	p, ok := s[id]
	return p, ok, nil
}

func (s spawns) SavePlayerSpawn(id uuid.UUID, pos cube.Pos) error { s[id] = pos; return nil }

func TestSpawnStore(t *testing.T) {
	id := uuid.New()
	p := NewMemory()
	check(t, p.SavePlayerSpawnPosition(id, cube.Pos{1, 2, 3}))
	if _, ok, _ := p.LoadPlayerSpawnPosition(id); ok {
		t.Fatal("a spawn without a store")
	}
	p = NewMemory(WithSpawnStore(spawns{}))
	check(t, p.SavePlayerSpawnPosition(id, cube.Pos{1, 2, 3}))
	if pos, ok, _ := p.LoadPlayerSpawnPosition(id); !ok || pos != (cube.Pos{1, 2, 3}) {
		t.Fatal(pos, ok)
	}
}

func TestDeleteChunk(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(3)...)
	check(t, p.Save())
	d := p.In(world.Overworld)
	check(t, d.DeleteChunk(0, 0))
	check(t, d.DeleteChunk(50, 50))
	for range 2 {
		if _, err := d.Chunk(0, 0); !errors.Is(err, ErrNotFound) || d.Count() != 8 || len(d.Positions()) != 8 {
			t.Fatal(err, d.Count())
		}
		check(t, p.Save())
	}
	check(t, p.Close())
	if n := open(t, path).ChunkCount(world.Overworld); n != 8 {
		t.Fatal(n)
	}
}

// TestUnknownContentIsKept stores a chunk again that has blocks, biomes and
// updates this server does not know, as dragonfly does after loading it.
func TestUnknownContentIsKept(t *testing.T) {
	p := NewMemory()
	reg := p.Registry()
	odd := func(n int32) *format.State {
		return must(reg.State("cube:machine", map[string]any{"mode": n}, 0))
	}
	pos := world.ChunkPos{0, 0}
	e := format.NewEditor(0, 0, -4, 24, reg)
	for i := range 40 {
		e.SetBlock(uint8(i%16), i, 3, 0, odd(int32(i%3)))
		e.SetBiome(uint8(i%16), i, 3, reg.Biome("cube:swamp"))
	}
	e.SetBlock(1, 1, 1, 2, odd(7)) // on a layer of its own
	e.Edited().Updates = []format.Update{{X: 1, Y: 1, Z: 1, Tick: 5, State: odd(7)}}
	c, err := e.Chunk()
	check(t, err)
	d := p.In(world.Overworld)
	check(t, d.StoreChunk(c))

	col, err := p.LoadColumn(pos, world.Overworld)
	check(t, err)
	check(t, p.StoreColumn(pos, world.Overworld, col))
	got, err := d.Chunk(0, 0)
	check(t, err)
	if !got.Equal(c) {
		t.Fatal("storing a loaded chunk changed it")
	}
	// Where a player changes something, the change counts.
	col.Chunk.SetBlock(0, 0, 3, 0, stone())
	col.Chunk.SetBlock(9, 90, 9, 0, stone())
	check(t, p.StoreColumn(pos, world.Overworld, col))
	got, err = d.Chunk(0, 0)
	check(t, err)
	if s := got.Block(0, 0, 3, 0, reg); s.Name != "minecraft:stone" {
		t.Fatalf("the change was undone: %v", s)
	}
	if s := got.Block(1, 1, 3, 0, reg); !s.Same(odd(1)) {
		t.Fatalf("an unknown block became %v", s)
	}
	if s := got.Block(1, 1, 1, 2, reg); !s.Same(odd(7)) {
		t.Fatalf("an unknown block on layer 2 became %v", s)
	}
	if !got.Updates[0].State.Same(odd(7)) {
		t.Fatalf("the update became %v", got.Updates[0].State)
	}
}

func TestOldWorldsAreRefused(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lobby")
	check(t, os.MkdirAll(dir, 0o755))
	old, err := os.ReadFile("internal/v2/testdata/" + firstFixture(t))
	check(t, err)
	check(t, os.WriteFile(filepath.Join(dir, "overworld.pile"), old, 0o644))
	for _, path := range []string{dir, dir + ".pile", filepath.Join(dir, "overworld.pile")} {
		_, err := Open(path)
		if !errors.Is(err, ErrOldVersion) || !strings.Contains(err.Error(), "`pile upgrade "+dir+"`") {
			t.Errorf("%s: %v", path, err)
		}
	}
	if _, err := OpenBytes(old); !errors.Is(err, ErrOldVersion) {
		t.Error(err)
	}
	if _, err := Open(t.TempDir()); err == nil || errors.Is(err, ErrOldVersion) {
		t.Error(err)
	}
}

func firstFixture(t testing.TB) string {
	entries, err := os.ReadDir("internal/v2/testdata")
	check(t, err)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".pile") {
			return e.Name()
		}
	}
	t.Skip("no old files")
	return ""
}

func TestWrongKind(t *testing.T) {
	dir := t.TempDir()
	s := must(NewStructure([3]int{2, 2, 2}))
	check(t, s.Save(filepath.Join(dir, "s.pile")))
	p := open(t, filepath.Join(dir, "w.pile"))
	put(t, p, world.Overworld, 1, area(1)...)
	check(t, p.Save())
	if _, err := Open(filepath.Join(dir, "s.pile")); !errors.Is(err, ErrWrongKind) {
		t.Error(err)
	}
	if _, err := LoadStructure(filepath.Join(dir, "w.pile")); !errors.Is(err, ErrWrongKind) {
		t.Error(err)
	}
}

// TestServer runs a real dragonfly world on a file and on a template of it.
func TestServer(t *testing.T) {
	path := worldPath(t)
	pos := cube.Pos{12, 40, -7}
	run := func(p *Provider, f func(tx *world.Tx)) {
		t.Helper()
		w := world.Config{Provider: p, Synchronous: true, SaveInterval: -1}.New()
		w.Do(f)
		check(t, w.Close())
	}
	is := func(tx *world.Tx, want world.Block) {
		t.Helper()
		if got := tx.Block(pos); got != want {
			t.Errorf("the block is %T, want %T", got, want)
		}
	}
	run(open(t, path), func(tx *world.Tx) { tx.SetBlock(pos, block.Dirt{}, nil) })
	run(open(t, path), func(tx *world.Tx) { is(tx, block.Dirt{}) })

	tmpl, err := OpenTemplate(path)
	check(t, err)
	defer tmpl.Close()
	a, b := tmpl.Instance(), tmpl.Instance()
	run(a, func(tx *world.Tx) { is(tx, block.Dirt{}); tx.SetBlock(pos, block.Stone{}, nil) })
	run(a, func(tx *world.Tx) { is(tx, block.Stone{}) })
	run(b, func(tx *world.Tx) { is(tx, block.Dirt{}) })
}

func TestTemplate(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(4)...)
	p.SetUserData([]byte("map"))
	check(t, SetMarkers(p, "spawn", []Pos{{1, 2, 3}}))
	check(t, p.Close())
	tmpl, err := OpenTemplate(path)
	check(t, err)
	inst := tmpl.Instance()
	same(t, inst, tmpl.Provider())

	pos := world.ChunkPos{0, 0}
	col, err := inst.LoadColumn(pos, world.Overworld)
	check(t, err)
	check(t, inst.StoreColumn(pos, world.Overworld, col))
	if len(inst.dims) > 0 && len(inst.dims[format.Overworld].changed) > 0 {
		t.Fatal("storing a chunk that did not change made a copy")
	}
	put(t, inst, world.Overworld, 2, pos, world.ChunkPos{40, 40})
	put(t, inst, world.Nether, 2, pos)
	check(t, inst.In(world.Overworld).DeleteChunk(1, 1))
	check(t, SetMarkers(inst, "spawn", []Pos{{4, 5, 6}}))
	if n := inst.ChunkCount(world.Overworld); n != 16 {
		t.Fatal(n)
	}
	if _, err := inst.LoadColumn(world.ChunkPos{1, 1}, world.Overworld); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	same(t, tmpl.Provider(), open(t, path, ReadOnly()))
	other := worldPath(t)
	check(t, inst.SaveAs(other))
	same(t, open(t, other), inst)

	check(t, tmpl.Close())
	if _, err := inst.LoadColumn(world.ChunkPos{-1, -1}, world.Overworld); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if _, err := inst.LoadColumn(pos, world.Overworld); err != nil {
		t.Fatal(err)
	}
}

// TestSettingsLock loads a chunk while another goroutine that needs the settings
// waits for them. Dragonfly does that on every tick.
func TestSettingsLock(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(1)...)
	check(t, p.Save())
	tmpl, err := OpenTemplate(path)
	check(t, err)
	defer tmpl.Close()
	for name, c := range map[string]struct {
		p   *Provider
		run func() error
	}{
		"Save":     {p, func() error { p.SetUserData([]byte("x")); return p.Save() }},
		"SaveAs":   {p, func() error { return p.SaveAs(worldPath(t)) }},
		"Instance": {tmpl.Provider(), func() error { tmpl.Instance(); return nil }},
	} {
		set := c.p.Settings()
		set.Lock()
		done, loaded := make(chan error, 1), make(chan error, 1)
		go func() { done <- c.run() }()
		time.Sleep(30 * time.Millisecond) // until it waits for the settings
		go func() {
			_, err := c.p.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
			loaded <- err
		}()
		select {
		case err := <-loaded:
			check(t, err)
		case <-time.After(5 * time.Second):
			t.Errorf("%s blocks loading", name)
		}
		set.Unlock()
		check(t, <-done)
	}
}

func TestColumnsStopsEarly(t *testing.T) {
	p := NewMemory()
	put(t, p, world.Overworld, 1, area(6)...)
	n := 0
	for range p.Columns(world.Overworld) {
		if n++; n == 5 {
			break
		}
	}
	if n != 5 || p.IterError() != nil {
		t.Fatal(n)
	}
}

func TestBuilder(t *testing.T) {
	b := NewBuilder(nil, world.Overworld.Range())
	b.Fill(cube.Pos{-20, 60, -20}, cube.Pos{20, 63, 20}, block.Stone{})
	b.SetBlock(cube.Pos{0, 64, 0}, block.Dirt{})
	b.SetBlock(cube.Pos{0, 5000, 0}, block.Dirt{})
	b.AddEntity(map[string]any{"identifier": "a:b", "Pos": []any{float32(-0.5), float32(64), float32(3)}})
	b.AddEntity(map[string]any{"identifier": "a:b", "Pos": []any{float32(-0.5), float32(64), float32(3)}, "UniqueID": int64(1)})
	b.AddBlockEntity(cube.Pos{1, 64, 1}, map[string]any{"id": "Sign"})
	b.SetUserData([]byte("x"))
	check(t, SetMarkers(b, "spawn", []Pos{{0, 65, 0}}))
	path := worldPath(t)
	check(t, b.Save(path))
	p := open(t, path)
	c, err := p.LoadColumn(world.ChunkPos{-1, 0}, world.Overworld)
	check(t, err)
	if len(c.Entities) != 2 || c.Entities[0].ID == c.Entities[1].ID || c.Chunk.Block(15, 62, 3, 0) != stone() {
		t.Fatalf("got %+v", c.Entities)
	}
	if m, err := Markers[Pos](p, "spawn"); err != nil || len(m) != 1 || string(p.UserData()) != "x" || p.ChunkCount(world.Overworld) != 16 {
		t.Fatal(m, err, p.ChunkCount(world.Overworld))
	}
	if q := must(b.Provider()); len(q.Dimensions()) != 0 {
		t.Fatal("the builder kept its content")
	}
	if _, err := NewBuilder(nil, cube.Range{0, 20}).Provider(); err == nil {
		t.Fatal("a range that is not whole sections")
	}
}
