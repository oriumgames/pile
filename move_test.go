package pile

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/oriumgames/pile/format"
)

// buildMoveWorld creates a small on-disk world with a platform, block entity,
// entity and spawn for move tests.
func buildMoveWorld(t *testing.T, dir string) {
	t.Helper()
	reg := testRegistry(t)
	b := NewBuilder(reg, cube.Range{-64, 319})
	b.Fill(cube.Pos{0, 0, 0}, cube.Pos{12, 3, 12}, block.Stone{})
	b.AddBlockEntity(cube.Pos{4, 4, 4}, map[string]any{"id": "minecraft:chest"})
	b.AddEntity(map[string]any{
		"identifier": "minecraft:armor_stand",
		"Pos":        []any{float32(6.5), float32(4), float32(6.5)},
	})
	b.Settings(&world.Settings{Name: "move-test", Spawn: cube.Pos{6, 4, 6}, TickRange: 6})
	if err := b.Save(dir); err != nil {
		t.Fatal(err)
	}
}

func TestMoveFastPath(t *testing.T) {
	reg := testRegistry(t)
	stone := reg.BlockRuntimeID(block.Stone{})
	dir := t.TempDir()
	buildMoveWorld(t, dir)

	report, err := MoveWorld(dir, MoveOptions{Offset: cube.Pos{32, 0, -16}, Backup: true})
	if err != nil {
		t.Fatal(err)
	}
	if !report.FastPath {
		t.Fatal("expected fast path for chunk-aligned offset")
	}
	if report.ClippedTotal() != 0 {
		t.Fatalf("unexpected clipping: %+v", report)
	}

	p, err := Open(dir, ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	col, err := p.LoadColumn(world.ChunkPos{2, -1}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	if rid := col.Chunk.Block(uint8(35&15), 2, uint8(-13&15), 0); rid != stone {
		t.Fatalf("block not at translated position, rid %d", rid)
	}
	foundBE := false
	for _, be := range col.BlockEntities {
		if be.Pos == (cube.Pos{36, 4, -12}) && be.Data["x"] == int32(36) {
			foundBE = true
		}
	}
	if !foundBE {
		t.Fatalf("block entity not translated: %+v", col.BlockEntities)
	}
	if got := p.Settings().Spawn; got != (cube.Pos{38, 4, -10}) {
		t.Fatalf("spawn not translated: %v", got)
	}
	// Backup exists and holds the pre-move world.
	if _, err := os.Stat(filepath.Join(dir, "snapshots", "pre-move", "overworld.pile")); err != nil {
		t.Fatal("pre-move backup missing")
	}
}

func TestMoveUnaligned(t *testing.T) {
	reg := testRegistry(t)
	stone := reg.BlockRuntimeID(block.Stone{})
	dir := t.TempDir()
	buildMoveWorld(t, dir)

	report, err := MoveWorld(dir, MoveOptions{Offset: cube.Pos{5, 7, -3}, Backup: false})
	if err != nil {
		t.Fatal(err)
	}
	if report.FastPath {
		t.Fatal("unaligned offset must not take the fast path")
	}
	p, err := Open(dir, ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	// Block (12,3,12) -> (17,10,9), in chunk (1,0).
	col, err := p.LoadColumn(world.ChunkPos{1, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	if rid := col.Chunk.Block(uint8(17&15), 10, uint8(9&15), 0); rid != stone {
		t.Fatalf("block not at translated position, rid %d", rid)
	}
	// Old position must be empty now: (0,0,0) -> air after the move.
	col0, err := p.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	if rid := col0.Chunk.Block(0, 0, 0, 0); rid == stone {
		t.Fatal("source block still present after move")
	}
	if got := p.Settings().Spawn; got != (cube.Pos{11, 11, 3}) {
		t.Fatalf("spawn not translated: %v", got)
	}
}

func TestMoveClipRefusalAndForce(t *testing.T) {
	dir := t.TempDir()
	buildMoveWorld(t, dir)
	before, _ := os.ReadFile(filepath.Join(dir, "overworld.pile"))

	// Platform sits at Y 0..3; moving down 70 pushes it below -64.
	report, err := MoveWorld(dir, MoveOptions{Offset: cube.Pos{0, -70, 0}})
	if !errors.Is(err, ErrWouldClip) {
		t.Fatalf("err = %v, want ErrWouldClip", err)
	}
	if report.ClippedBlocks == 0 {
		t.Fatal("clip report empty")
	}
	after, _ := os.ReadFile(filepath.Join(dir, "overworld.pile"))
	if !bytes.Equal(before, after) {
		t.Fatal("refused move modified the file")
	}

	// Dry run of a lossless move also leaves the file untouched.
	if _, err := MoveWorld(dir, MoveOptions{Offset: cube.Pos{16, 0, 0}, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	after, _ = os.ReadFile(filepath.Join(dir, "overworld.pile"))
	if !bytes.Equal(before, after) {
		t.Fatal("dry run modified the file")
	}

	// Offset -66 puts Y 2 and 3 at -64 and -63, which survive; everything lower
	// is cut.
	report, err = MoveWorld(dir, MoveOptions{Offset: cube.Pos{0, -66, 0}, Clip: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.ClippedBlocks == 0 {
		t.Fatal("expected clipped blocks")
	}
	p, err := Open(dir, ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	reg := testRegistry(t)
	stone := reg.BlockRuntimeID(block.Stone{})
	col, err := p.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	if rid := col.Chunk.Block(4, -64, 4, 0); rid != stone {
		t.Fatal("surviving row missing after clipped move")
	}
	if rid := col.Chunk.Block(4, -63, 4, 0); rid != stone {
		t.Fatal("surviving top row missing after clipped move")
	}
}

// TestMovePreservesAllLayers: a non-aligned move keeps the waterlogging layer.
func TestMovePreservesAllLayers(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	stone := reg.BlockRuntimeID(block.Stone{})
	water := reg.BlockRuntimeID(block.Water{Depth: 8, Still: true})

	b := NewBuilder(reg, cube.Range{-64, 319})
	b.Fill(cube.Pos{0, 0, 0}, cube.Pos{4, 1, 4}, block.Stone{})
	p := b.Provider()
	col, err := p.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	col.Chunk.SetBlock(2, 1, 2, 1, water) // waterlogging layer
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, col); err != nil {
		t.Fatal(err)
	}
	if err := p.SaveAs(dir); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()

	if _, err := MoveWorld(dir, MoveOptions{Offset: cube.Pos{1, 0, 0}, Backup: false}); err != nil {
		t.Fatal(err)
	}
	q, err := Open(dir, ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	moved, err := q.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	if rid := moved.Chunk.Block(3, 1, 2, 0); rid != stone {
		t.Fatalf("layer 0 lost in move, rid %d", rid)
	}
	if rid := moved.Chunk.Block(3, 1, 2, 1); rid != water {
		t.Fatalf("layer 1 lost in move, rid %d", rid)
	}
}

// TestMoveKeepsUnreadableEntities: a move keeps an entity whose Pos cannot be
// parsed.
func TestMoveKeepsUnreadableEntities(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	b := NewBuilder(reg, cube.Range{-64, 319})
	b.Fill(cube.Pos{0, 0, 0}, cube.Pos{4, 1, 4}, block.Stone{})
	p := b.Provider()
	col, err := p.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	// No usable Pos: the mover cannot translate it.
	col.Entities = append(col.Entities, chunk.Entity{ID: 77, Data: map[string]any{
		"identifier": "minecraft:zombie", "UniqueID": int64(77),
	}})
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, col); err != nil {
		t.Fatal(err)
	}
	if err := p.SaveAs(dir); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()

	if _, err := MoveWorld(dir, MoveOptions{Offset: cube.Pos{3, 0, 3}, Backup: false}); err != nil {
		t.Fatal(err)
	}
	q, err := Open(dir, ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	found := false
	for _, c := range q.Columns(world.Overworld) {
		for _, e := range c.Entities {
			if e.ID == 77 {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("move dropped an entity whose Pos could not be parsed")
	}
}

// TestMoveFastPathKeepsSidecars: the fast path only re-keys columns, so it has
// to carry the sidecars itself. Unknown ticks are keyed by absolute position
// and must move; unknown biomes are keyed by section and must stay as they are.
func TestMoveFastPathKeepsSidecars(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	p, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	col := buildSidecarColumn(t, reg)
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, col.Col); err != nil {
		t.Fatal(err)
	}
	if err := p.SaveAs(dir); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()

	moved, err := translateColumns([]format.Column{col}, reg, cube.Pos{16, 0, 0}, &MoveReport{})
	if err != nil {
		t.Fatal(err)
	}
	got := moved[0]
	if len(got.UnknownBiomes) != len(col.UnknownBiomes) || len(got.UnknownBiomeNames) == 0 {
		t.Fatalf("move dropped the unknown biome sidecar: %d entries, %d names",
			len(got.UnknownBiomes), len(got.UnknownBiomeNames))
	}
	if len(got.UnknownTicks) != 1 {
		t.Fatalf("move dropped the unknown tick sidecar: %d entries", len(got.UnknownTicks))
	}
	want := col.UnknownTicks[0].Pos
	want[0] += 16
	if got.UnknownTicks[0].Pos != want {
		t.Fatalf("unknown tick position = %v, want %v: the sidecar key did not move with the update",
			got.UnknownTicks[0].Pos, want)
	}
}

// buildSidecarColumn makes a column carrying every preservation sidecar and one
// entry of each positioned collection.
func buildSidecarColumn(t *testing.T, reg world.BlockRegistry) format.Column {
	t.Helper()
	ch := chunk.New(reg, cube.Range{-64, 319})
	stone := reg.BlockRuntimeID(block.Stone{})
	ch.SetBlock(0, -64, 0, 0, stone)
	return format.Column{
		X: 0, Z: 0,
		Col: &chunk.Column{
			Chunk: ch,
			BlockEntities: []chunk.BlockEntity{{
				Pos:  cube.Pos{4, -60, 5},
				Data: map[string]any{"id": "minecraft:chest", "x": int32(4), "y": int32(-60), "z": int32(5)},
			}},
			Entities: []chunk.Entity{{ID: 5, Data: map[string]any{
				"identifier": "minecraft:armor_stand",
				"Pos":        []any{float32(4.5), float32(-60), float32(5.5)},
			}}},
			ScheduledBlocks: []chunk.ScheduledBlockUpdate{
				{Pos: cube.Pos{2, -60, 3}, Block: stone, Tick: 40},
			},
		},
		UnknownStates:     []format.BlockState{{Name: "audit:missing", Version: 1}},
		UnknownTicks:      []format.UnknownTick{{Pos: [3]int32{2, -60, 3}, At: 40, State: 0}},
		UnknownBiomeNames: []string{"audit:biome"},
		UnknownBiomes:     []format.UnknownBlock{{Section: -4, Index: format.WholeStorage, State: 0}},
	}
}

// TestMoveFastPathTranslatesEveryPosition: the fast path must translate every
// position held outside the block data. The column is checked directly, because
// a file would not show an untranslated block entity: its x/y/z are stripped on
// encode and rebuilt from nibbles and a Y that a chunk-aligned horizontal move
// does not change.
func TestMoveFastPathTranslatesEveryPosition(t *testing.T) {
	reg := testRegistry(t)
	col := buildSidecarColumn(t, reg)
	moved, err := translateColumns([]format.Column{col}, reg, cube.Pos{16, 0, -32}, &MoveReport{})
	if err != nil {
		t.Fatal(err)
	}
	got := moved[0]
	if len(got.Col.BlockEntities) != 1 || got.Col.BlockEntities[0].Pos != (cube.Pos{20, -60, -27}) {
		t.Fatalf("block entity not translated: %+v", got.Col.BlockEntities)
	}
	if x := got.Col.BlockEntities[0].Data["x"]; x != int32(20) {
		t.Fatalf(`block entity data["x"] = %v, want 20`, x)
	}
	if len(got.Col.Entities) != 1 {
		t.Fatalf("entity lost: %+v", got.Col.Entities)
	}
	if pos, ok := entityPos(got.Col.Entities[0].Data); !ok || pos != [3]float64{20.5, -60, -26.5} {
		t.Fatalf("entity not translated: %v (readable %v)", pos, ok)
	}
	if len(got.Col.ScheduledBlocks) != 1 || got.Col.ScheduledBlocks[0].Pos != (cube.Pos{18, -60, -29}) {
		t.Fatalf("scheduled update not translated: %+v", got.Col.ScheduledBlocks)
	}
	// The encoder matches a preserved tick state to its update by absolute
	// position, so the next write drops it unless both move.
	st := got.Col.ScheduledBlocks[0].Pos
	if got.UnknownTicks[0].Pos != ([3]int32{int32(st.X()), int32(st.Y()), int32(st.Z())}) {
		t.Fatalf("preserved tick key %v no longer names its update at %v", got.UnknownTicks[0].Pos, st)
	}
}

// TestMoveKeepsUniformUnknownBlocks: a preserved state can cover a whole
// storage instead of a single index. The slow path has to consult the table for
// that form too.
func TestMoveKeepsUniformUnknownBlocks(t *testing.T) {
	reg := testRegistry(t)
	col := format.Column{
		X: 0, Z: 0,
		Col:           &chunk.Column{Chunk: chunk.New(reg, cube.Range{-64, 319})},
		UnknownStates: []format.BlockState{{Name: "audit:uniform", Version: 1}},
		Unknown: []format.UnknownBlock{
			{Section: -4, Layer: 0, Index: format.WholeStorage, State: 0},
		},
	}
	// An unaligned offset takes the slow path and splits the column over two
	// destinations, so the state references also have to be rebased.
	moved, err := translateColumns([]format.Column{col}, reg, cube.Pos{1, 0, 0}, &MoveReport{})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range moved {
		for _, u := range c.Unknown {
			if int(u.State) >= len(c.UnknownStates) {
				t.Fatalf("state reference %d past the %d-entry table", u.State, len(c.UnknownStates))
			}
			if name := c.UnknownStates[u.State].Name; name != "audit:uniform" {
				t.Fatalf("preserved state resolved to %q, want audit:uniform", name)
			}
			n++
		}
	}
	if n != 16*16*16 {
		t.Fatalf("uniform preserved state covered %d positions, want %d: the whole-storage table was not consulted", n, 16*16*16)
	}
}

// TestMoveClipsCollections: block entities, entities and scheduled updates each
// clip on their own Y and have their own counter in the report.
func TestMoveClipsCollections(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	stone := reg.BlockRuntimeID(block.Stone{})

	b := NewBuilder(reg, cube.Range{-64, 319})
	b.Fill(cube.Pos{0, 0, 0}, cube.Pos{2, 10, 2}, block.Stone{})
	b.AddBlockEntity(cube.Pos{1, 2, 1}, map[string]any{"id": "minecraft:chest"})
	b.AddEntity(map[string]any{
		"identifier": "minecraft:armor_stand",
		"Pos":        []any{float32(1.5), float32(2), float32(1.5)},
	})
	p := b.Provider()
	col, err := p.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	col.ScheduledBlocks = append(col.ScheduledBlocks, chunk.ScheduledBlockUpdate{
		Pos: cube.Pos{1, 2, 1}, Block: stone, Tick: 7,
	})
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, col); err != nil {
		t.Fatal(err)
	}
	if err := p.SaveAs(dir); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()

	// All three sit at Y 2, which -70 puts below the range floor. Blocks from Y
	// 6 up survive, so the column itself still exists.
	report, err := MoveWorld(dir, MoveOptions{Offset: cube.Pos{0, -70, 0}, Clip: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.ClippedBlockEntities != 1 {
		t.Fatalf("ClippedBlockEntities = %d, want 1", report.ClippedBlockEntities)
	}
	if report.ClippedEntities != 1 {
		t.Fatalf("ClippedEntities = %d, want 1", report.ClippedEntities)
	}
	if report.ClippedTicks != 1 {
		t.Fatalf("ClippedTicks = %d, want 1", report.ClippedTicks)
	}

	if _, err := MoveWorld(dir, MoveOptions{Offset: cube.Pos{0, -70, 0}, Clip: true}); err != nil {
		t.Fatal(err)
	}
	q, err := Open(dir, ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	cols := 0
	for pos, c := range q.Columns(world.Overworld) {
		cols++
		if len(c.BlockEntities) != 0 || len(c.Entities) != 0 || len(c.ScheduledBlocks) != 0 {
			t.Fatalf("clipped content survived at %v: %d block entities, %d entities, %d ticks",
				pos, len(c.BlockEntities), len(c.Entities), len(c.ScheduledBlocks))
		}
	}
	if cols == 0 {
		t.Fatal("the surviving blocks were clipped too; the fixture proves nothing")
	}
}

// TestMoveCarriesChunkMetadata: a column's user data and tick have no position,
// so the slow path, which builds new destination columns, has to copy them
// explicitly.
func TestMoveCarriesChunkMetadata(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	b := NewBuilder(reg, cube.Range{-64, 319})
	b.Fill(cube.Pos{0, 0, 0}, cube.Pos{2, 0, 2}, block.Stone{})
	p := b.Provider()
	col, err := p.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	col.Tick = 4321
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, col); err != nil {
		t.Fatal(err)
	}
	if err := p.SetChunkUserData(world.ChunkPos{0, 0}, world.Overworld, []byte("meta")); err != nil {
		t.Fatal(err)
	}
	if err := p.SaveAs(dir); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()

	// Unaligned, so the slow path runs; blocks at X 0..2 all land in chunk 1.
	// Without KeepUserData the move would refuse the chunk's user data.
	if _, err := MoveWorld(dir, MoveOptions{
		Offset: cube.Pos{20, 0, 0}, Backup: false, KeepUserData: true,
	}); err != nil {
		t.Fatal(err)
	}
	q, err := Open(dir, ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	moved, err := q.LoadColumn(world.ChunkPos{1, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	if moved.Tick != 4321 {
		t.Fatalf("column tick = %d, want 4321: the move dropped it", moved.Tick)
	}
	if got := q.ChunkUserData(world.ChunkPos{1, 0}, world.Overworld); !bytes.Equal(got, []byte("meta")) {
		t.Fatalf("chunk user data = %q, want %q: the move dropped it", got, "meta")
	}
}

// TestMovePreservesDeepLayers: a move must carry all 255 layers the format
// allows.
func TestMovePreservesDeepLayers(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	stone := reg.BlockRuntimeID(block.Stone{})
	dirt := reg.BlockRuntimeID(block.Dirt{})

	b := NewBuilder(reg, cube.Range{-64, 319})
	b.Fill(cube.Pos{0, 0, 0}, cube.Pos{2, 0, 2}, block.Stone{})
	p := b.Provider()
	col, err := p.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	col.Chunk.SetBlock(1, 0, 1, 7, dirt) // layer 7, well past the old cap of 4
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, col); err != nil {
		t.Fatal(err)
	}
	if err := p.SaveAs(dir); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()

	// An unaligned offset forces the slow path, which walks layers explicitly.
	if _, err := MoveWorld(dir, MoveOptions{Offset: cube.Pos{1, 0, 0}, Backup: false}); err != nil {
		t.Fatal(err)
	}
	q, err := Open(dir, ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	moved, err := q.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	if rid := moved.Chunk.Block(2, 0, 1, 0); rid != stone {
		t.Fatalf("layer 0 lost in the move, rid %d", rid)
	}
	if rid := moved.Chunk.Block(2, 0, 1, 7); rid != dirt {
		t.Fatalf("layer 7 lost in the move, rid %d: deep layers are being dropped", rid)
	}
}

// TestMovePreservesUnknownBiomes: a move carries the biome sidecar, so an
// unresolved biome does not turn into the runtime's fallback.
func TestMovePreservesUnknownBiomes(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	b := NewBuilder(reg, cube.Range{-64, 319})
	b.Fill(cube.Pos{0, 0, 0}, cube.Pos{2, 0, 2}, block.Stone{})
	p := b.Provider()
	if err := p.SaveAs(dir); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()

	// Plant the biome in the file directly: the provider has no API for
	// creating one.
	wf, err := LoadWorldFiles(dir, reg)
	if err != nil {
		t.Fatal(err)
	}
	df := wf.Dim(world.Overworld)
	if df == nil || len(df.Columns) == 0 {
		t.Fatal("no columns loaded")
	}
	// A preserved biome is only written back where the section still holds the
	// fallback.
	plains := uint32(1)
	if b, ok := world.BiomeByName("plains"); ok {
		plains = uint32(b.EncodeBiome())
	}
	pr := df.Columns[0].Col.Chunk.Range()
	for x := range uint8(16) {
		for z := range uint8(16) {
			for y := int16(pr[0]); y <= int16(pr[1]); y++ {
				df.Columns[0].Col.Chunk.SetBiome(x, y, z, plains)
			}
		}
	}
	df.Columns[0].UnknownBiomeNames = []string{"audit:unknown"}
	df.Columns[0].UnknownBiomes = []format.UnknownBlock{
		{Section: -4, Index: format.WholeStorage, State: 0},
	}
	if err := wf.Write(dir, reg); err != nil {
		t.Fatal(err)
	}

	if _, err := MoveWorld(dir, MoveOptions{Offset: cube.Pos{1, 0, 0}, Backup: false}); err != nil {
		t.Fatal(err)
	}
	after, err := LoadWorldFiles(dir, reg)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range after.Dim(world.Overworld).Columns {
		for _, n := range c.UnknownBiomeNames {
			if n == "audit:unknown" {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("the move renamed an unresolved biome to the runtime fallback")
	}
}

// airPlaceholderRegistry hides minecraft:info_update, so an unresolved block
// state decodes as air and only its sidecar entry marks it.
type airPlaceholderRegistry struct {
	world.BlockRegistry
}

func (r airPlaceholderRegistry) StateToRuntimeID(name string, props map[string]any) (uint32, bool) {
	if name == "minecraft:info_update" {
		return 0, false
	}
	return r.BlockRegistry.StateToRuntimeID(name, props)
}

// TestMoveKeepsUnknownBlocksWithAirPlaceholder: the mover must consult the
// sidecar before skipping air, because it is the only record of the preserved
// state.
func TestMoveKeepsUnknownBlocksWithAirPlaceholder(t *testing.T) {
	base := testRegistry(t)
	reg := airPlaceholderRegistry{base}
	dir := t.TempDir()

	b := NewBuilder(base, cube.Range{-64, 319})
	b.Fill(cube.Pos{0, 0, 0}, cube.Pos{2, 0, 2}, block.Stone{})
	p := b.Provider()
	if err := p.SaveAs(dir); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()

	wf, err := LoadWorldFiles(dir, reg)
	if err != nil {
		t.Fatal(err)
	}
	df := wf.Dim(world.Overworld)
	df.Columns[0].UnknownStates = []format.BlockState{{Name: "audit:unknown", Version: 1}}
	df.Columns[0].Unknown = []format.UnknownBlock{{
		Section: -4, Layer: 0,
		Index: uint16(3)<<8 | uint16(3)<<4, State: 0,
	}}
	if err := wf.Write(dir, reg); err != nil {
		t.Fatal(err)
	}

	if _, err := MoveWorld(dir, MoveOptions{
		Offset: cube.Pos{1, 0, 0}, Backup: false, Registry: reg,
	}); err != nil {
		t.Fatal(err)
	}
	after, err := LoadWorldFiles(dir, reg)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range after.Dim(world.Overworld).Columns {
		for _, s := range c.UnknownStates {
			if s.Name == "audit:unknown" {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("the move dropped an unresolved block whose placeholder is air")
	}
}

// TestMoveRefusesUserData: user data is opaque, so pile cannot translate
// coordinates inside it. A move refuses it unless KeepUserData is set, rather
// than leave them pointing at the old positions.
func TestMoveRefusesUserData(t *testing.T) {
	reg := testRegistry(t)
	for _, c := range []struct {
		name string
		set  func(t *testing.T, dir string)
	}{
		{"world user data", func(t *testing.T, dir string) {
			p, err := Open(dir, Registry(reg))
			if err != nil {
				t.Fatal(err)
			}
			p.SetUserData([]byte(`{"spawn":[6,4,6]}`))
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
		}},
		{"chunk user data", func(t *testing.T, dir string) {
			p, err := Open(dir, Registry(reg))
			if err != nil {
				t.Fatal(err)
			}
			if err := p.SetChunkUserData(world.ChunkPos{0, 0}, world.Overworld, []byte("cud")); err != nil {
				t.Fatal(err)
			}
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			buildMoveWorld(t, dir)
			c.set(t, dir)
			before := worldFingerprint(t, dir)

			opt := MoveOptions{Offset: cube.Pos{32, 0, -16}, Registry: reg}
			if _, err := MoveWorld(dir, opt); !errors.Is(err, ErrUnmovableUserData) {
				t.Fatalf("MoveWorld = %v, want ErrUnmovableUserData", err)
			}
			if got := worldFingerprint(t, dir); !maps.Equal(got, before) {
				t.Fatal("a refused move changed the world")
			}
			// A dry run has to report the refusal too.
			dry := opt
			dry.DryRun = true
			if _, err := MoveWorld(dir, dry); !errors.Is(err, ErrUnmovableUserData) {
				t.Fatalf("a dry run reported %v, want ErrUnmovableUserData", err)
			}

			keep := opt
			keep.KeepUserData = true
			if _, err := MoveWorld(dir, keep); err != nil {
				t.Fatalf("KeepUserData did not permit the move: %v", err)
			}
			if got := worldFingerprint(t, dir); maps.Equal(got, before) {
				t.Fatal("the permitted move changed nothing")
			}
		})
	}
}
