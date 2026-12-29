package pile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/mcdb"
	"github.com/df-mc/goleveldb/leveldb"
	"github.com/df-mc/goleveldb/leveldb/util"
	"github.com/oriumgames/pile/format"
)

type testDim struct{ world.Dimension }

func (testDim) Range() cube.Range { return cube.Range{0, 63} }
func (testDim) String() string    { return "pile test" }

func TestMCDB(t *testing.T) {
	custom := testDim{world.Overworld}
	if _, ok := world.DimensionByID(1077); !ok {
		check(t, world.RegisterDimension(1077, "pile:test", custom))
	}
	src, db, back := worldPath(t), filepath.Join(t.TempDir(), "db"), worldPath(t)
	p := open(t, src)
	put(t, p, world.Overworld, 1, area(3)...)
	put(t, p, world.Nether, 2, area(1)...)
	put(t, p, custom, 3, area(1)...)
	// States the server does not know, one with the name of one it knows.
	d := p.In(world.Overworld)
	e := must(format.Edit(must(d.Chunk(0, 0)), false, p.reg))
	for i, st := range []*format.State{
		must(p.reg.State("cube:thing", map[string]any{"a": int32(1)}, 0)),
		must(p.reg.State("minecraft:stone", map[string]any{"future": "x"}, 0)),
	} {
		e.SetBlock(uint8(i), 0, 0, 0, st)
		e.SetBlock(uint8(i), 16, 0, 2, st)
	}
	check(t, d.StoreChunk(must(e.Chunk())))
	p.Settings().Name = "Test"
	p.Settings().Spawn = cube.Pos{5, 6, 7}
	check(t, p.Save())

	n, err := ExportMCDB(src, db)
	check(t, err)
	if n != 11 || !IsMCDB(db) || IsMCDB(filepath.Dir(src)) {
		t.Fatal(n)
	}
	n, err = ImportMCDB(db, back)
	check(t, err)
	if n != 11 {
		t.Fatal(n)
	}
	q := open(t, back)
	for _, name := range p.Dimensions() {
		for c, err := range p.Dimension(name).Chunks() {
			check(t, err)
			got, err := q.Dimension(name).Chunk(c.X, c.Z)
			check(t, err)
			for y := c.MinSection << 4; y < (c.MinSection+c.Sections)<<4; y++ {
				for i := range 256 {
					for l := range uint8(3) {
						if g, w := got.Block(uint8(i>>4), y, uint8(i&15), l, q.reg), c.Block(uint8(i>>4), y, uint8(i&15), l, p.reg); !g.Same(w) && !strings.Contains(w.Name, "mushroom_block") { // dragonfly turns some of those to stems
							t.Fatalf("%v became %v", w, g)
						}
					}
				}
			}
			if len(got.Entities) != 1 || len(got.BlockEntities) != 1 || len(got.Updates) != 1 || !got.Updates[0].State.Same(c.Updates[0].State) {
				t.Fatalf("%+v", got)
			}
		}
	}
	if s := q.Settings(); s.Name != "Test" || s.Spawn != (cube.Pos{5, 6, 7}) {
		t.Fatalf("%+v", s)
	}
	if _, err := ExportMCDB(src, db); err == nil {
		t.Error("exported into an existing world")
	}
	if _, err := ImportMCDB(db, back); err == nil {
		t.Error("imported over an existing world")
	}
}

// TestFailedConversions checks that nothing is left of a conversion that failed.
func TestFailedConversions(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "db")
	db, err := mcdb.Open(src)
	check(t, err)
	check(t, db.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, column(world.ChunkPos{0, 0}, world.Overworld.Range(), 1)))
	// Its block entity lies in another chunk.
	check(t, db.StoreColumn(world.ChunkPos{9, 9}, world.Overworld, column(world.ChunkPos{0, 0}, world.Overworld.Range(), 1)))
	check(t, db.Close())
	n, err := ImportMCDB(src, filepath.Join(dir, "out.pile"))
	if n != 2 || !errors.Is(err, ErrLeftOut) || !strings.Contains(err.Error(), "Chest") {
		t.Fatalf("imported %d chunks with a block entity outside of its chunk: %v", n, err)
	}
	check(t, os.Remove(filepath.Join(dir, "out.pile")))
	path := filepath.Join(dir, "w.pile")
	p := open(t, path)
	e := format.NewEditor(0, 0, -4, 24, p.reg)
	e.SetBiome(0, 0, 0, p.reg.Biome("cube:swamp"))
	e.SetBlock(0, 0, 0, 0, must(p.reg.ByRuntimeID(stone())))
	check(t, p.In(world.Overworld).StoreChunk(must(e.Chunk())))
	check(t, p.Close())
	if _, err := ExportMCDB(path, filepath.Join(dir, "out")); err == nil || !strings.Contains(err.Error(), "cube:swamp") {
		t.Fatalf("exported a biome without a number: %v", err)
	}
	if entries := must(os.ReadDir(dir)); len(entries) != 2 {
		t.Fatalf("left behind: %v", entries)
	}
}

// TestUpgrade converts every file that version 2 left for this purpose.
func TestUpgrade(t *testing.T) {
	files := must(filepath.Glob("internal/v2/testdata/golden_*.pile"))
	if len(files) < 10 {
		t.Fatal("no old files")
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".pile")
		b := must(os.ReadFile(file))
		o := UpgradeOptions{Recover: strings.Contains(name, "torn")}
		if strings.Contains(name, "structure") {
			path := filepath.Join(t.TempDir(), "s.pile")
			check(t, os.WriteFile(path, b, 0o644))
			r, err := Upgrade(path, "", o)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			s := must(LoadStructure(path))
			if !r.Structure || r.Chunks != len(s.chunks) || string(must(os.ReadFile(r.Backup))) != string(b) {
				t.Errorf("%s: %+v", name, r)
			}
			if _, err := Upgrade(path, "", o); err == nil {
				t.Errorf("%s was upgraded twice", name)
			}
			continue
		}
		dir := filepath.Join(t.TempDir(), "lobby")
		snap := filepath.Join(dir, "snapshots", "old")
		check(t, os.MkdirAll(snap, 0o755))
		check(t, os.WriteFile(filepath.Join(dir, "overworld.pile"), b, 0o644))
		check(t, os.WriteFile(filepath.Join(dir, "nether.pile"), b, 0o644))
		check(t, os.WriteFile(filepath.Join(snap, "overworld.pile"), b, 0o644))
		r, err := Upgrade(dir, "", o)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		p := open(t, dir+".pile")
		if p.ChunkCount(world.Overworld)*2 != r.Chunks || len(r.Snapshots) != 1 {
			t.Errorf("%s: %+v", name, r)
		}
		if v := must(Verify(dir + ".pile")); len(v.Problems) > 0 {
			t.Errorf("%s: %v", name, v.Problems)
		}
		check(t, p.Rollback("old"))
		if n := p.ChunkCount(world.Nether); n != 0 || p.ChunkCount(world.Overworld)*2 != r.Chunks {
			t.Errorf("%s: %d chunks in the snapshot", name, n)
		}
		check(t, p.Close())
		if _, err := Upgrade(dir, "", o); err == nil {
			t.Errorf("%s was upgraded twice", name)
		}
	}
}

// TestUpgradeAgain interrupts an upgrade after the snapshots.
func TestUpgradeAgain(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lobby")
	b := must(os.ReadFile("internal/v2/testdata/golden_world_plain.pile"))
	for _, d := range []string{dir, filepath.Join(dir, "snapshots", "a"), filepath.Join(dir, "snapshots", "b")} {
		check(t, os.MkdirAll(d, 0o755))
		check(t, os.WriteFile(filepath.Join(d, "overworld.pile"), b, 0o644))
	}
	must(Upgrade(dir, "", UpgradeOptions{}))
	check(t, os.Remove(dir+".pile"))
	check(t, os.Remove(must(SnapshotPath(dir+".pile", "b"))))
	r := must(Upgrade(dir, "", UpgradeOptions{}))
	if len(r.Snapshots) != 2 || len(must(Snapshots(dir+".pile"))) != 2 || !fileExists(dir+".pile") {
		t.Fatalf("%+v", r)
	}
	// A snapshot that is of another world is not touched.
	check(t, os.Remove(dir+".pile"))
	p := open(t, must(SnapshotPath(dir+".pile", "a")))
	put(t, p, world.Overworld, 1, world.ChunkPos{77, 77})
	check(t, p.Close())
	if _, err := Upgrade(dir, "", UpgradeOptions{}); err == nil || !strings.Contains(err.Error(), "something else") {
		t.Fatal(err)
	}
}

func TestUpgradeRefuses(t *testing.T) {
	dir := t.TempDir()
	if _, err := Upgrade(dir, "", UpgradeOptions{}); err == nil {
		t.Error("an empty directory")
	}
	if _, err := Upgrade(filepath.Join(dir, "x"), "", UpgradeOptions{}); !errors.Is(err, fs.ErrNotExist) {
		t.Error(err)
	}
	b := must(os.ReadFile("internal/v2/testdata/golden_world_plain.pile"))
	check(t, os.WriteFile(filepath.Join(dir, "overworld.pile"), b, 0o644))
	check(t, os.WriteFile(filepath.Join(dir, "dim4321.pile"), b, 0o644))
	out := filepath.Join(t.TempDir(), "w.pile")
	if _, err := Upgrade(dir, out, UpgradeOptions{}); err == nil || !strings.Contains(err.Error(), "4321") {
		t.Error(err)
	}
	if _, err := Upgrade(dir, out, UpgradeOptions{Dimensions: map[int]string{4321: "overworld"}}); err == nil {
		t.Error("two dimensions with one name")
	}
	if fileExists(out) {
		t.Error("a failed upgrade left a file")
	}
	_, err := Upgrade(dir, out, UpgradeOptions{Dimensions: map[int]string{4321: "my:dim"}})
	check(t, err)
	if d := open(t, out).Dimensions(); len(d) != 2 || d[1] != "my:dim" {
		t.Error(d)
	}
	cut := filepath.Join(t.TempDir(), "s.pile")
	check(t, os.WriteFile(cut, b[:len(b)/2], 0o644))
	if _, err := Upgrade(cut, "", UpgradeOptions{}); err == nil {
		t.Error("half a file")
	}
}

// leveldbWorld makes a leveldb world with n by n chunks.
func leveldbWorld(t *testing.T, dir string, n int32) {
	db, err := mcdb.Open(dir)
	check(t, err)
	for _, pos := range area(n) {
		check(t, db.StoreColumn(pos, world.Overworld, column(pos, world.Overworld.Range(), 1)))
	}
	check(t, db.Close())
}

// TestDamagedMCDB converts leveldb worlds with a changed byte. Dragonfly reads those
// without an error, but with fewer chunks.
func TestDamagedMCDB(t *testing.T) {
	src := filepath.Join(t.TempDir(), "db")
	leveldbWorld(t, src, 8)
	before := must(os.ReadFile(filepath.Join(src, "level.dat")))
	n, err := ImportMCDB(src, worldPath(t))
	check(t, err)
	if n != 64 {
		t.Fatalf("%d chunks", n)
	}
	if !slices.Equal(before, must(os.ReadFile(filepath.Join(src, "level.dat")))) {
		t.Error("the world that was converted changed")
	}
	// Once with all in the journal, and once with all in tables.
	for _, compacted := range []bool{false, true} {
		if compacted {
			db, err := leveldb.OpenFile(filepath.Join(src, "db"), nil)
			check(t, err)
			check(t, db.CompactRange(util.Range{}))
			check(t, db.Close())
		}
		files := append(must(filepath.Glob(filepath.Join(src, "db", "*.log"))), must(filepath.Glob(filepath.Join(src, "db", "*.ldb")))...)
		silent, tried := 0, 0
		for _, f := range files {
			b := must(os.ReadFile(f))
			if len(b) < 10000 {
				continue
			}
			for i := range 12 {
				d := slices.Clone(b)
				d[len(d)/13*(i+1)] ^= 1
				check(t, os.WriteFile(f, d, 0o644))
				tried++
				if n, err := ImportMCDB(src, worldPath(t)); err == nil && n != 64 {
					silent++
				}
			}
			check(t, os.WriteFile(f, b, 0o644))
		}
		if silent > 0 || tried == 0 {
			t.Errorf("%d of %d damaged worlds were converted in part without an error", silent, tried)
		}
	}
}

// TestDamagedEndOfVersion2 changes bytes at the end of an old file.
func TestDamagedEndOfVersion2(t *testing.T) {
	b := must(os.ReadFile("internal/v2/testdata/golden_indexed.pile"))
	for at := len(b) - 60; at < len(b); at++ {
		dir := filepath.Join(t.TempDir(), "w")
		check(t, os.Mkdir(dir, 0o755))
		d := slices.Clone(b)
		d[at] ^= 0x10
		check(t, os.WriteFile(filepath.Join(dir, "overworld.pile"), d, 0o644))
		if r, err := Upgrade(dir, "", UpgradeOptions{}); err == nil {
			t.Errorf("byte %d from the end is damaged, but: %+v", len(b)-at, r)
		}
	}
}

// TestPairsOfOldStructures finds the halves of double chests of a structure that names
// them by their old place in the world.
func TestPairsOfOldStructures(t *testing.T) {
	s := must(NewStructure([3]int{40, 4, 40}))
	s.reg = format.NewRegistry(world.DefaultBlockRegistry)
	const wx, wz = 1000, -500
	put := func(x, z, px, pz int) {
		pos := chunkPos{int32(x >> 4), int32(z >> 4)}
		var e *format.Editor
		if c := s.chunks[pos]; c != nil {
			e = must(format.Edit(c, true, s.reg))
		} else {
			e = format.NewStructureEditor(pos[0], pos[1], 1, s.reg)
		}
		e.SetBlockEntity(uint8(x&15), 1, uint8(z&15), map[string]any{"id": "Chest", "pairx": int32(wx + px), "pairz": int32(wz + pz)})
		s.chunks[pos] = must(e.Chunk())
	}
	put(15, 3, 16, 3) // over the edge of a chunk
	put(16, 3, 15, 3)
	put(17, 3, 18, 3) // next to the ones above
	put(18, 3, 17, 3)
	put(30, 30, 31, 30) // the other half was not cut out
	check(t, pairInside(s))
	for x, want := range map[int]any{15: int32(16), 16: int32(15), 17: int32(18), 18: int32(17)} {
		if got := s.blockEntity(x, 1, 3)["pairx"]; got != want {
			t.Errorf("the chest at %d belongs to %v, want %v", x, got, want)
		}
	}
	if got, ok := s.blockEntity(30, 1, 30)["pairx"]; ok {
		t.Errorf("half a chest belongs to %v", got)
	}
}
