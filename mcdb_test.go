package pile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/df-mc/dragonfly/server/world/mcdb"
	"github.com/oriumgames/pile/format"
)

// TestMCDBRoundTrip drives the conversion both ways through the library API.
//
// It exists because the conversion used to live in package main, where the
// library's own suite could not reach it: the CLI had a test, and the code a
// caller would use had none because there was no code a caller could use.
func TestMCDBRoundTrip(t *testing.T) {
	reg := testRegistry(t)

	// A pile world to start from.
	src := t.TempDir()
	p, err := Open(src, Registry(reg))
	if err != nil {
		t.Fatal(err)
	}
	want := map[world.ChunkPos]bool{}
	for _, pos := range []world.ChunkPos{{0, 0}, {1, 2}, {-3, 5}} {
		if err := p.StoreColumn(pos, world.Overworld, testColumn(t, reg, pos)); err != nil {
			t.Fatal(err)
		}
		want[pos] = true
	}
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Nether, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	// pile -> mcdb -> pile.
	db := filepath.Join(t.TempDir(), "db")
	n, err := ExportMCDB(src, db, Registry(reg))
	if err != nil {
		t.Fatal(err)
	}
	if n != len(want)+1 {
		t.Fatalf("exported %d columns, want %d", n, len(want)+1)
	}
	if !IsMCDB(db) {
		t.Error("the exported directory is not recognised as an mcdb world")
	}

	back := filepath.Join(t.TempDir(), "back")
	m, err := ImportMCDB(db, back, Registry(reg))
	if err != nil {
		t.Fatal(err)
	}
	if m != n {
		t.Fatalf("imported %d columns, exported %d", m, n)
	}
	if !IsPile(back) {
		t.Error("the imported directory is not recognised as a pile world")
	}

	q, err := Open(back, Registry(reg), ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	got := map[world.ChunkPos]bool{}
	for pos := range q.Columns(world.Overworld) {
		got[pos] = true
	}
	if err := q.IterError(); err != nil {
		t.Fatal(err)
	}
	_ = q.Close()
	if len(got) != len(want) {
		t.Fatalf("overworld came back with %d columns, want %d", len(got), len(want))
	}
	for pos := range want {
		if !got[pos] {
			t.Errorf("column %v did not survive the round trip", pos)
		}
	}

	// Both directions refuse to write into an existing world of their own kind,
	// because a conversion that merged two worlds would leave no way to tell
	// which columns came from where.
	if _, err := ExportMCDB(src, db, Registry(reg)); err == nil {
		t.Error("ExportMCDB wrote into an existing mcdb world")
	}
	if _, err := ImportMCDB(db, back, Registry(reg)); err == nil {
		t.Error("ImportMCDB wrote into an existing pile world")
	}
}

// TestImportMCDBLeavesNothingOnFailure: a conversion that fails part way must
// leave no world at all.
//
// It used to leave a partial one. The error paths closed the provider to
// release it, Provider.Close saves, and so a source that failed on its fifth
// chunk produced a four-chunk pile world -- which opens, renders and reports
// its chunk count exactly like a finished one. The only sign anything was
// wrong was the error text, and by then the file on disk looked fine.
func TestImportMCDBLeavesNothingOnFailure(t *testing.T) {
	reg := testRegistry(t)

	// A source whose columns are fine to leveldb and refused by pile's writer:
	// a block entity outside the column it is stored in, which folds onto a
	// different position on the wire. Several columns import before the bad one
	// is reached, so the partial world is real rather than empty.
	src := t.TempDir()
	db, err := mcdb.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range []world.ChunkPos{{0, 0}, {1, 0}, {2, 0}} {
		if err := db.StoreColumn(pos, world.Overworld, testColumn(t, reg, pos)); err != nil {
			t.Fatal(err)
		}
	}
	// This column's block entity belongs to chunk (0,0) and is stored at (9,9).
	if err := db.StoreColumn(world.ChunkPos{9, 9}, world.Overworld, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(t.TempDir(), "out")
	if n, err := ImportMCDB(src, dst, Registry(reg)); err == nil {
		t.Fatalf("importing a world pile's writer refuses succeeded with %d columns", n)
	}
	if IsPile(dst) {
		t.Error("a failed import left a pile world behind")
	}
	if _, err := os.Stat(dst); err == nil {
		t.Error("a failed import left its destination directory behind")
	}
}

// TestImportFailureLeavesTheDestinationAlone: a failed import used to remove
// the whole destination, whatever else was in it.
func TestImportFailureLeavesTheDestinationAlone(t *testing.T) {
	reg := testRegistry(t)
	src := t.TempDir()
	db, err := mcdb.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	// Stored in a chunk its block entity does not belong to, which pile's
	// writer refuses.
	if err := db.StoreColumn(world.ChunkPos{9, 9}, world.Overworld, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	dst := filepath.Join(parent, "out")
	if err := os.Mkdir(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(dst, "notes.txt")
	if err := os.WriteFile(notes, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportMCDB(src, dst, Registry(reg)); err == nil {
		t.Fatal("the import succeeded")
	}
	if got, err := os.ReadFile(notes); err != nil || string(got) != "keep" {
		t.Fatalf("the destination's own file is gone: %v", err)
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 1 {
		t.Fatalf("staging was left behind: %v", entries)
	}

	link := filepath.Join(parent, "link")
	if err := os.Symlink(src, link); err != nil {
		link = src
	}
	for _, d := range []string{src, filepath.Join(src, "a", "b"), link, filepath.Join(link, "a")} {
		if _, err := ImportMCDB(src, d, Registry(reg)); err == nil {
			t.Fatalf("importing into %s succeeded", d)
		}
	}
	if !IsMCDB(src) {
		t.Fatal("the source world is gone")
	}
}

// TestImportIntoAnExistingDirectory: the finished world joins what is there.
func TestImportIntoAnExistingDirectory(t *testing.T) {
	reg := testRegistry(t)
	src, dst := t.TempDir(), t.TempDir()
	db, err := mcdb.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "notes.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if n, err := ImportMCDB(src, dst, Registry(reg)); err != nil || n != 1 {
		t.Fatalf("got %d, %v", n, err)
	}
	if got := mustOpen(t, dst, ReadOnly()).ChunkCount(world.Overworld); got != 1 {
		t.Fatalf("got %d columns, want 1", got)
	}
}

// exportDim is a dimension of a server's own.
type exportDim struct{ world.Dimension }

func (exportDim) Range() cube.Range { return cube.Range{0, 63} }

func (exportDim) String() string { return "pile export test" }

// TestExportKeepsUnknownStatesAndDimensions: states the registry does not know
// used to be exported as info_update, and custom dimensions not at all, both
// with a nil error.
func TestExportKeepsUnknownStatesAndDimensions(t *testing.T) {
	reg := testRegistry(t)
	custom := exportDim{world.Overworld}
	if err := world.RegisterDimension(1077, "pile:export_test", custom); err != nil {
		t.Fatal(err)
	}
	pos := world.ChunkPos{0, 0}
	placeholder, ok := reg.StateToRuntimeID("minecraft:info_update", map[string]any{})
	if !ok {
		t.Fatal("no placeholder")
	}
	states := []format.BlockState{
		{Name: "cube:thing", Properties: map[string]any{"a": int32(1)}, Version: chunk.CurrentBlockVersion},
		{Name: "cube:thing", Properties: map[string]any{"a": int32(2)}, Version: chunk.CurrentBlockVersion},
		// Known to dragonfly by name, which then answers with plain stone.
		{Name: "minecraft:stone", Properties: map[string]any{"future": "x"}, Version: chunk.CurrentBlockVersion},
	}
	for name, opts := range map[string][]Option{"solid": nil, "append": {AppendMode()}} {
		t.Run(name, func(t *testing.T) {
			src, dst := t.TempDir(), filepath.Join(t.TempDir(), "out")
			p := mustOpen(t, src, opts...)
			ch := chunk.New(reg, custom.Range())
			side := &sidecar{states: states}
			for i := range states {
				ch.SetBlock(uint8(i), 0, 0, 0, placeholder)
				// Sections index x, z, y from the high bits down.
				side.unknown = append(side.unknown, format.UnknownBlock{Index: uint16(i) << 8, State: uint32(i)})
			}
			tick := chunk.ScheduledBlockUpdate{Pos: cube.Pos{1, 0, 0}, Block: placeholder, Tick: 9}
			side.ticks = []format.UnknownTick{{Pos: [3]int32{1, 0, 0}, At: 9, State: 1}}
			col := &chunk.Column{Chunk: ch, ScheduledBlocks: []chunk.ScheduledBlockUpdate{tick}}
			if err := p.storeColumn(pos, custom, col, side); err != nil {
				t.Fatal(err)
			}
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
			if n, err := ExportMCDB(src, dst, append(opts, Registry(reg))...); err != nil || n != 1 {
				t.Fatalf("got %d, %v", n, err)
			}

			back := newExportRegistry(reg)
			db, err := mcdb.Config{Blocks: back}.Open(dst)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			got, err := db.LoadColumn(pos, custom)
			if err != nil {
				t.Fatal(err)
			}
			check := func(what string, rid uint32, want format.BlockState) {
				t.Helper()
				name, props, _ := back.RuntimeIDToState(rid)
				if name != want.Name || exportKey(props) != exportKey(want.Properties) {
					t.Errorf("%s came back as %s%v, want %s%v", what, name, props, want.Name, want.Properties)
				}
			}
			for i, want := range states {
				check("block", got.Chunk.Block(uint8(i), 0, 0, 0), want)
			}
			if len(got.ScheduledBlocks) != 1 {
				t.Fatalf("got %d scheduled updates", len(got.ScheduledBlocks))
			}
			check("scheduled update", got.ScheduledBlocks[0].Block, states[1])
		})
	}
}

// TestExportRefusesAnUnknownBiome: there is no number to write for it, and a
// failed export leaves nothing behind that looks like a world.
func TestExportRefusesAnUnknownBiome(t *testing.T) {
	reg := testRegistry(t)
	src, parent := t.TempDir(), t.TempDir()
	p := mustOpen(t, src)
	pos := world.ChunkPos{0, 0}
	side := &sidecar{
		bioUnknown: []format.UnknownBlock{{Section: 0, Index: format.WholeStorage}},
		bioNames:   []string{"cube:swamp"},
	}
	col := testColumn(t, reg, pos)
	for i := range 4096 {
		// Plains, which an unknown biome loads as.
		col.Chunk.SetBiome(uint8(i&15), int16(i>>4&15), uint8(i>>8), 1)
	}
	if err := p.storeColumn(pos, world.Overworld, col, side); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := ExportMCDB(src, filepath.Join(parent, "out"), Registry(reg)); err == nil {
		t.Fatalf("exported %d columns without the biome", n)
	} else {
		t.Log(err)
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Fatalf("a failed export left %v", entries)
	}
}
