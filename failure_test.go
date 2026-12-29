package pile

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
)

// TestCloseFails closes a world that cannot be saved. Dragonfly does not pass the
// error on, so somebody has to hear of it, and AutoSave has to go on trying.
func TestCloseFails(t *testing.T) {
	path := worldPath(t)
	var mu sync.Mutex
	reports := 0
	p := open(t, path, OnSaveError(func(error) { mu.Lock(); reports++; mu.Unlock() }))
	put(t, p, world.Overworld, 1, area(1)...)
	check(t, p.Save())
	// No file can be made next to it.
	block := func(on bool) {
		if on {
			check(t, os.Mkdir(path+".tmp", 0o755))
			check(t, os.WriteFile(filepath.Join(path+".tmp", "x"), nil, 0o644))
		} else {
			check(t, os.RemoveAll(path+".tmp"))
		}
	}
	block(true)
	put(t, p, world.Overworld, 2, area(3)...)
	if p.Close() == nil {
		t.Fatal("no error")
	}
	mu.Lock()
	n := reports
	mu.Unlock()
	if n != 1 {
		t.Fatalf("%d reports", n)
	}
	if _, err := Open(path); !errors.Is(err, ErrInUse) {
		t.Fatalf("the world is open, but: %v", err)
	}
	defer p.AutoSave(5 * time.Millisecond)()
	block(false)
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		q, err := Open(path)
		if err == nil {
			if q.ChunkCount(world.Overworld) != 9 {
				t.Fatal("the changes are lost")
			}
			check(t, q.Close())
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("the world was never closed: %v", err)
		}
	}
	check(t, p.Close())
	NewMemory().AutoSave(0)()
}

// TestOneChunkCannotBeSaved has a chunk that cannot be encoded, as a bug of pile could
// make one. All others must be saved, and the old one stay.
func TestOneChunkCannotBeSaved(t *testing.T) {
	bad := world.ChunkPos{1, 0}
	defer func() { encodeGroup = format.EncodeGroup }()
	broken := func(broken bool) {
		encodeGroup = func(dim string, chunks []*format.Chunk, c format.Compression) ([]byte, bool, error) {
			for _, ch := range chunks {
				if broken && ch.X == bad[0] && ch.Z == bad[1] && string(ch.UserData) == "bad" {
					return nil, false, errors.New("oh no")
				}
			}
			return format.EncodeGroup(dim, chunks, c)
		}
	}
	defer func(n int64) { smallFile = n }(smallFile)
	for _, smallFile = range []int64{0, 1 << 30} { // add to the file, and write it anew
		path := worldPath(t)
		p := open(t, path)
		put(t, p, world.Overworld, 1, area(4)...)
		check(t, p.Save())
		old := must(p.In(world.Overworld).Chunk(bad[0], bad[1]))
		broken(true)
		put(t, p, world.Overworld, 2, area(4)...)
		check(t, p.SetChunkUserData(bad, world.Overworld, []byte("bad")))
		if err := p.Save(); err == nil || !strings.Contains(err.Error(), "(1,0)") {
			t.Fatal(err)
		}
		q := open(t, path, ReadOnly())
		for c, err := range q.In(world.Overworld).Chunks() {
			check(t, err)
			want := must(p.In(world.Overworld).Chunk(c.X, c.Z))
			if c.X == bad[0] && c.Z == bad[1] {
				want = old
			}
			if !c.Equal(want) {
				t.Fatalf("chunk (%d,%d) is not what it should be", c.X, c.Z)
			}
		}
		// Now it is in the file, and cannot be written again.
		broken(false)
		check(t, p.Save())
		broken(true)
		put(t, p, world.Overworld, 3, world.ChunkPos{0, 0}, world.ChunkPos{9, 9})
		check(t, p.Save())
		if c := must(open(t, path, ReadOnly()).In(world.Overworld).Chunk(bad[0], bad[1])); string(c.UserData) != "bad" {
			t.Fatal("the chunk is gone")
		}
		check(t, p.SetChunkUserData(bad, world.Overworld, nil))
		check(t, p.SetChunkUserData(bad, world.Overworld, []byte("bad")))
		if p.Close() == nil {
			broken(false)
			continue // it was the same as before
		}
		broken(false)
		check(t, open(t, path).Close()) // it does not stay open for ever
	}
}

// TestSnapshotFromTheFuture has a snapshot that was made while the clock was wrong.
func TestSnapshotFromTheFuture(t *testing.T) {
	path := worldPath(t)
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	p := open(t, path, KeepSnapshots(6*time.Hour, 4), func(c *config) { c.now = func() time.Time { return now } })
	save := func(i uint64) { put(t, p, world.Overworld, i, area(1)...); check(t, p.Save()) }
	save(0)
	now = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range uint64(3) {
		save(i + 1)
		now = now.Add(7 * time.Hour)
	}
	want := must(p.Snapshots())
	now = now.Add(-6 * time.Hour)
	for i := range uint64(5) {
		now = now.Add(time.Minute)
		save(i + 10)
	}
	if got := must(p.Snapshots()); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// Two saves in the same second.
	p = open(t, worldPath(t), KeepSnapshots(0, 1), func(c *config) { c.now = func() time.Time { return now } })
	save(1)
	save(2)
	if got := must(p.Snapshots()); len(got) != 1 {
		t.Fatalf("%v are left", got)
	}
}

// TestDeleteDamagedChunk gives up a chunk that cannot be read.
func TestDeleteDamagedChunk(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(3)...)
	put(t, p, world.Nether, 1, area(1)...)
	check(t, p.Save())
	at := p.groups[0].Offset
	check(t, p.Close())
	b := must(os.ReadFile(path))
	b[at+100] ^= 1
	check(t, os.WriteFile(path, b, 0o644))
	p = open(t, path)
	pos := world.ChunkPos{0, 0}
	if _, err := p.LoadColumn(pos, world.Overworld); err == nil {
		t.Fatal("no damage")
	}
	check(t, p.In(world.Overworld).DeleteChunk(0, 0))
	check(t, p.In(world.Overworld).DeleteChunk(50, 50)) // there is none
	put(t, p, world.Overworld, 2, pos)
	check(t, p.Close())
	p = open(t, path)
	if n := p.ChunkCount(world.Overworld); n != 9 {
		t.Fatalf("%d chunks", n)
	}
	must(p.LoadColumn(pos, world.Overworld))
	// In a match, the chunk of the map disappears.
	m := NewMemory()
	put(t, m, world.Overworld, 1, area(2)...)
	inst := (&Template{m}).Instance()
	check(t, inst.In(world.Overworld).DeleteChunk(0, 0))
	if inst.ChunkCount(world.Overworld) != 3 || m.ChunkCount(world.Overworld) != 4 {
		t.Fatal(inst.ChunkCount(world.Overworld), m.ChunkCount(world.Overworld))
	}
}

// TestNewWorldHasNoStorm starts a new world.
func TestNewWorldHasNoStorm(t *testing.T) {
	w := world.Config{Provider: NewMemory(), Synchronous: true, SaveInterval: -1}.New()
	defer w.Close()
	for range 5 {
		w.AdvanceTick()
	}
	w.Do(func(tx *world.Tx) {
		if tx.Raining() || tx.Thundering() {
			t.Error("a new world starts with a storm")
		}
	})
}

// TestUpdatesThatBecomeTheSame has two updates of blocks that a later version of
// Minecraft made one.
func TestUpdatesThatBecomeTheSame(t *testing.T) {
	stone()
	raw := format.NewRegistry(nil)
	const old = 17959425
	a, b := must(raw.State("minecraft:grass", nil, old)), must(raw.State("minecraft:grass_block", nil, old))
	e := format.NewEditor(0, 0, -4, 24, raw)
	e.Edited().Updates = []format.Update{{X: 1, Y: 5, Z: 1, Tick: 7, State: a}, {X: 1, Y: 5, Z: 1, Tick: 7, State: b}}
	stored, compressed, err := format.EncodeGroup("overworld", []*format.Chunk{must(e.Chunk())}, 0)
	check(t, err)
	g := must(format.DecodeGroup(stored, compressed, false, format.NewRegistry(world.DefaultBlockRegistry), format.Limits{}))
	if n := len(g.Chunks[0].Updates); n != 1 {
		t.Skipf("the two blocks are still different: %d updates", n)
	}
	_, _, err = format.EncodeGroup("overworld", g.Chunks, 0)
	check(t, err)
}

func TestRestoredFileKeepsItsMode(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(1)...)
	check(t, p.Snapshot("a"))
	check(t, p.Close())
	snapshot := must(SnapshotPath(path, "a"))
	check(t, os.Chmod(snapshot, 0o644))
	check(t, os.WriteFile(path, []byte("PILE"), 0o600))
	check(t, os.Chmod(path, 0o600))
	check(t, RestoreSnapshot(path, "a"))
	if m := must(os.Stat(path)).Mode().Perm(); m != 0o600 && os.PathSeparator == '/' {
		t.Fatalf("the mode is %v", m)
	}
}

// TestLoadSkipAgain stores a chunk many times that has broken data, and one in a
// dimension that became higher.
func TestLoadSkipAgain(t *testing.T) {
	src := NewMemory()
	pos := world.ChunkPos{0, 0}
	e := format.NewEditor(0, 0, 0, 4, src.reg)
	for y := range 64 {
		e.SetBiome(3, y, 3, src.reg.Biome("minecraft:desert"))
	}
	c := *must(e.Chunk())
	c.Entities = []format.Entity{{ID: 5, NBT: []byte{10, 0, 0, 9}}}
	check(t, src.In(world.Overworld).StoreChunk(&c))
	p := must(OpenBytes(must(src.Bytes()), LoadSkip(SkipEntities|SkipBiomes)))
	for i := range 6 {
		col := must(p.LoadColumn(pos, world.Overworld))
		col.Chunk.SetBlock(uint8(i), 100, 0, 0, stone())
		check(t, p.StoreColumn(pos, world.Overworld, col))
	}
	got := must(p.In(world.Overworld).Chunk(0, 0))
	if len(got.Entities) != 1 {
		t.Errorf("%d entities", len(got.Entities))
	}
	ed := must(format.Edit(got, false, p.reg))
	if b := ed.Biome(3, 10, 3); b == nil || b.Name != "minecraft:desert" || got.Sections != 24 {
		t.Errorf("the biome is %v in %d sections", b, got.Sections)
	}
}

func TestMoreLinks(t *testing.T) {
	dir := t.TempDir()
	real, link := filepath.Join(dir, "real.pile"), filepath.Join(dir, "link.pile")
	p := NewMemory()
	put(t, p, world.Overworld, 1, area(1)...)
	check(t, p.SaveAs(real))
	if err := os.Symlink(real, link); err != nil {
		t.Skip(err)
	}
	put(t, p, world.Overworld, 2, area(3)...)
	check(t, p.SaveAs(link))
	if n := open(t, real, ReadOnly()).ChunkCount(world.Overworld); n != 9 {
		t.Fatalf("%d chunks", n)
	}
	// Options of a world do not apply to the file it is made in.
	_, err := MoveWorld(real, MoveOptions{Offset: cube.Pos{16, 0, 0}}, KeepSnapshots(0, 3))
	check(t, err)
	if entries := must(os.ReadDir(dir)); len(entries) != 2 {
		t.Fatalf("left behind: %v", entries)
	}
	odd := filepath.Join(dir, "[odd]")
	check(t, os.Mkdir(odd, 0o755))
	check(t, must(NewStructure([3]int{1, 1, 1})).Save(filepath.Join(odd, "s.pile")))
	if l := must(LoadStructureLibrary(odd)); l.Len() != 1 {
		t.Fatalf("%d structures", l.Len())
	}
	if _, err := LoadStructureLibrary(filepath.Join(dir, "none")); err == nil {
		t.Fatal("a library in a directory that does not exist")
	}
}

// TestLinkToNothing opens a link whose file does not exist yet.
func TestLinkToNothing(t *testing.T) {
	dir := t.TempDir()
	link, circle := filepath.Join(dir, "link.pile"), filepath.Join(dir, "circle.pile")
	if err := os.Symlink("real.pile", link); err != nil {
		t.Skip(err)
	}
	check(t, os.Symlink("circle.pile", circle))
	p := open(t, link)
	put(t, p, world.Overworld, 1, area(1)...)
	check(t, p.Close())
	if n := open(t, filepath.Join(dir, "real.pile"), ReadOnly()).ChunkCount(world.Overworld); n != 1 {
		t.Fatalf("%d chunks", n)
	}
	if p, err := Open(circle); err == nil {
		put(t, p, world.Overworld, 1, area(1)...)
		if p.Save() == nil {
			t.Fatal("saved to a link that leads to itself")
		}
		p.Discard()
	}
}

// TestClosedWorldsAreForgotten closes many worlds one after the other, and drops some
// without that. Their chunks must not stay in memory.
func TestClosedWorldsAreForgotten(t *testing.T) {
	src := NewMemory()
	put(t, src, world.Overworld, 1, area(12)...)
	path := worldPath(t)
	check(t, src.SaveAs(path))
	b := must(os.ReadFile(path))
	used := func() int64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	load := func(p *Provider) {
		for _, err := range p.In(world.Overworld).Chunks() {
			check(t, err)
		}
	}
	load(must(OpenBytes(b)))
	before := used()
	keep := make([]*Provider, 0, 60)
	for i := range 60 {
		p := must(Open(path))
		load(p)
		if i%2 == 0 {
			check(t, p.Close())
		} else {
			p.Discard()
		}
		keep = append(keep, p) // as dragonfly or a plugin might
		load(must(OpenBytes(b)))
	}
	if n := used() - before; n > 40<<20 {
		t.Fatalf("%d MB stay in memory", n>>20)
	}
	runtime.KeepAlive(keep)
}

// TestSameAfterDelete compares a world that never had some chunks with one that lost
// them.
func TestSameAfterDelete(t *testing.T) {
	make := func(more bool) []byte {
		b := NewBuilder(nil, world.Overworld.Range())
		b.Fill(cube.Pos{0, 0, 0}, cube.Pos{31, 0, 15}, block.Stone{})
		p := must(b.Provider())
		d := p.In(world.Overworld)
		biomes := []string{"minecraft:desert", "minecraft:jungle", "minecraft:swamp"}
		for x := range int32(3) {
			if x > 0 && !more {
				break
			}
			e := format.NewEditor(x, 0, -4, 24, p.reg)
			for y := -64; y < 320; y++ {
				e.SetBiome(uint8(x), y, 3, p.reg.Biome(biomes[x]))
			}
			check(t, d.StoreChunk(must(e.Chunk())))
		}
		p = must(OpenBytes(must(p.Bytes())))
		for x := int32(1); x < 3; x++ {
			check(t, p.In(world.Overworld).DeleteChunk(x, 0))
		}
		return must(p.Bytes())
	}
	if a, b := make(false), make(true); !slices.Equal(a, b) {
		t.Fatalf("%d and %d bytes for the same content", len(a), len(b))
	}
}

// TestUnknownGameMode opens a world of a server with a game mode of its own.
func TestUnknownGameMode(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(1)...)
	p.loaded.GameMode, p.loaded.Difficulty = 77, 78
	check(t, p.Close())
	p = open(t, path)
	put(t, p, world.Overworld, 2, area(1)...)
	check(t, p.Close())
	p = open(t, path)
	if p.loaded.GameMode != 77 || p.loaded.Difficulty != 78 {
		t.Fatalf("%+v", p.loaded)
	}
	p.Settings().DefaultGameMode = world.GameModeCreative
	p.SaveSettings(p.Settings())
	check(t, p.Close())
	if m := open(t, path, ReadOnly()).loaded.GameMode; m != 1 {
		t.Fatalf("the new game mode is %d", m)
	}
}

// TestTimeAlone does not write a file because time passed, but keeps the time.
func TestTimeAlone(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(1)...)
	check(t, p.Save())
	was := must(os.Stat(path)).ModTime()
	p.Settings().Time += 1000
	p.SaveSettings(p.Settings())
	p.saveNow()
	if !must(os.Stat(path)).ModTime().Equal(was) {
		t.Error("the file was written for nothing")
	}
	want := p.Settings().Time
	check(t, p.Close())
	if got := open(t, path, ReadOnly()).Settings().Time; got != want {
		t.Errorf("the time is %d, want %d", got, want)
	}
}

// cannotEncode makes chunk (1,0) fail until the result is called.
func cannotEncode(f func()) (undo func()) {
	encodeGroup = func(dim string, chunks []*format.Chunk, c format.Compression) ([]byte, bool, error) {
		for _, ch := range chunks {
			if ch.X == 1 && ch.Z == 0 {
				f()
				return nil, false, errors.New("oh no")
			}
		}
		return format.EncodeGroup(dim, chunks, c)
	}
	return func() { encodeGroup = format.EncodeGroup }
}

// TestChunkThatFailsEverywhere has a chunk that cannot be encoded in all places where
// a world is written. Nothing may be missing without an error.
func TestChunkThatFailsEverywhere(t *testing.T) {
	m := NewMemory()
	put(t, m, world.Overworld, 1, area(4)...)
	undo := cannotEncode(func() {})
	if m.SaveAs(worldPath(t)) == nil {
		t.Error("SaveAs left a chunk out")
	}
	if _, err := m.Bytes(); err == nil {
		t.Error("Bytes left a chunk out")
	}
	undo()
	defer func(n int64) { smallFile = n }(smallFile)
	for _, smallFile = range []int64{0, 1 << 30} {
		path := worldPath(t)
		p := open(t, path)
		put(t, p, world.Overworld, 1, area(4)...)
		check(t, p.Save())
		put(t, p, world.Overworld, 2, area(4)...)
		// Neither the new nor the old one can be encoded, it panics, and something else
		// is stored while Close runs.
		var once sync.Once
		undo := cannotEncode(func() {
			once.Do(func() { put(t, p, world.Overworld, 5, world.ChunkPos{50, 50}) })
			panic("a bug")
		})
		if p.Close() == nil {
			t.Error("no error")
		}
		undo()
		q := open(t, path, ReadOnly())
		if n := q.ChunkCount(world.Overworld); n != 17 {
			t.Errorf("%d chunks, want 17", n)
		}
		want := must(format.NewChunk(1, 0, column(world.ChunkPos{1, 0}, world.Overworld.Range(), 1), q.reg, nil))
		if c := must(q.In(world.Overworld).Chunk(1, 0)); !c.Equal(want) {
			t.Error("the chunk before is gone")
		}
	}
}

// TestGroupThatIsSplit adds a chunk to a full group of which one cannot be encoded
// again.
func TestGroupThatIsSplit(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	store := func(x, z int32) {
		check(t, p.In(world.Overworld).StoreChunk(must(format.NewEditor(x, z, -4, 24, p.reg).Chunk())))
	}
	for i := range int32(128) {
		store(i/8, i%8)
	}
	check(t, p.Save())
	defer cannotEncode(func() {})()
	store(20, 0)
	check(t, p.Save())
	if n := open(t, path, ReadOnly()).ChunkCount(world.Overworld); n != 129 {
		t.Fatalf("%d chunks", n)
	}
}

// TestOpenDuringFirstSave opens new worlds while another provider makes the file.
func TestOpenDuringFirstSave(t *testing.T) {
	dir := t.TempDir()
	for i := range 150 {
		path := filepath.Join(dir, strconv.Itoa(i)+".pile")
		p := must(Open(path))
		check(t, p.In(world.Overworld).StoreChunk(must(format.NewEditor(0, 0, -4, 24, p.reg).Chunk())))
		got := make(chan *Provider)
		go func() {
			for {
				if q, err := Open(path); err == nil {
					got <- q
					return
				}
			}
		}()
		check(t, p.Close())
		q := <-got
		if r, err := Open(path); !errors.Is(err, ErrInUse) {
			if err == nil {
				r.Discard()
			}
			t.Fatalf("round %d: a new world is open for writing twice: %v", i, err)
		}
		if q.ChunkCount(world.Overworld) != 1 {
			t.Fatal("the world is empty")
		}
		q.Discard()
	}
	path := filepath.Join(dir, "new.pile")
	open(t, path)
	if err := NewMemory().SaveAs(path); !errors.Is(err, ErrInUse) {
		t.Fatalf("SaveAs over a new world that is open: %v", err)
	}
}

// TestUsedAgainAfterFailedClose gives a provider to a new world after its Close failed.
func TestUsedAgainAfterFailedClose(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	block := path + ".tmp"
	check(t, os.Mkdir(block, 0o755))
	check(t, os.WriteFile(filepath.Join(block, "x"), nil, 0o644))
	put(t, p, world.Overworld, 1, area(1)...)
	if p.Close() == nil {
		t.Fatal("no error")
	}
	w := world.Config{Provider: p}.New()
	check(t, os.RemoveAll(block))
	defer p.AutoSave(5 * time.Millisecond)()
	time.Sleep(100 * time.Millisecond)
	put(t, p, world.Overworld, 2, area(2)...)
	check(t, w.Close())
	if n := open(t, path).ChunkCount(world.Overworld); n != 4 {
		t.Fatalf("%d chunks", n)
	}
}

// TestPanicWhileLoading has chunks that make the decoder panic, as a new version of
// Minecraft could. The rest of the server must go on, and the chunks must stay.
func TestPanicWhileLoading(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Nether, 1, area(2)...)
	put(t, p, world.Overworld, 1, area(2)...)
	check(t, p.Close())
	p = open(t, path, MemoryLimit(0))
	groupDecoder = func(b []byte, compressed, structure bool, reg *format.Registry, lim format.Limits) (*format.Group, error) {
		g, err := format.DecodeGroup(b, compressed, structure, reg, lim)
		if err == nil && g.Dimension != format.Overworld {
			panic("a bug")
		}
		return g, err
	}
	pos := world.ChunkPos{0, 0}
	_, err := p.LoadColumn(pos, world.Nether)
	if !errors.Is(err, ErrUnsupported) {
		t.Error(err)
	}
	if err := p.StoreColumn(pos, world.Nether, column(pos, world.Nether.Range(), 9)); err == nil {
		t.Error("a chunk that could not be loaded was replaced")
	}
	put(t, p, world.Overworld, 2, area(3)...)
	err = p.Close()
	groupDecoder = format.DecodeGroup
	check(t, err)
	want := NewMemory()
	put(t, want, world.Nether, 1, area(2)...)
	put(t, want, world.Overworld, 1, area(2)...)
	put(t, want, world.Overworld, 2, area(3)...)
	same(t, open(t, path), want)
}
