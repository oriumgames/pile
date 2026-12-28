package pile

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"errors"
	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/df-mc/goleveldb/leveldb"
	"github.com/oriumgames/pile/format"
)

// buildArena creates an in-memory world with a stone platform, a chest
// (block entity) and an entity, for structure tests.
func buildArena(t *testing.T) *Provider {
	t.Helper()
	reg := testRegistry(t)
	b := NewBuilder(reg, cube.Range{-64, 319})
	b.Fill(cube.Pos{0, 0, 0}, cube.Pos{20, 3, 20}, block.Stone{})
	b.SetBlock(cube.Pos{5, 4, 5}, block.NewChest())
	b.AddEntity(map[string]any{
		"identifier": "minecraft:armor_stand",
		"Pos":        []any{float32(7.5), float32(4), float32(7.5)},
	})
	return b.Provider()
}

func TestStructureExtractSaveLoadPaste(t *testing.T) {
	reg := testRegistry(t)
	stone := reg.BlockRuntimeID(block.Stone{})
	p := buildArena(t)
	defer p.Close()

	s, err := ExtractStructure(p, world.Overworld, cube.Pos{0, 0, 0}, cube.Pos{20, 10, 20})
	if err != nil {
		t.Fatal(err)
	}
	if s.Dimensions() != [3]int{21, 11, 21} {
		t.Fatalf("dimensions = %v", s.Dimensions())
	}

	path := filepath.Join(t.TempDir(), "arena.pile")
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadStructure(path)
	if err != nil {
		t.Fatal(err)
	}

	// Canonical stability: re-saving the loaded structure reproduces the file.
	path2 := filepath.Join(t.TempDir(), "arena2.pile")
	if err := loaded.Save(path2); err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(path)
	b, _ := os.ReadFile(path2)
	if !bytes.Equal(a, b) {
		t.Fatalf("structure save→load→save changed bytes: %d vs %d", len(a), len(b))
	}

	// world.Structure surface.
	bl, _ := loaded.At(3, 2, 3, nil)
	if reg.BlockRuntimeID(bl) != stone {
		t.Fatalf("At(3,2,3) = %v, want stone", bl)
	}
	chestBlock, _ := loaded.At(5, 4, 5, nil)
	if _, ok := chestBlock.(block.Chest); !ok {
		t.Fatalf("At(5,4,5) = %T, want block.Chest", chestBlock)
	}
	if len(loaded.Data().Entities) != 1 {
		t.Fatalf("entities = %d, want 1", len(loaded.Data().Entities))
	}

	// Paste at an offset into a fresh world.
	dst := NewMemory()
	defer dst.Close()
	at := cube.Pos{100, 50, -30}
	if err := loaded.PasteInto(dst, world.Overworld, at); err != nil {
		t.Fatal(err)
	}
	col, err := dst.LoadColumn(world.ChunkPos{int32(103 >> 4), int32(-27 >> 4)}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	if rid := col.Chunk.Block(uint8(103&15), 52, uint8(-27&15), 0); rid != stone {
		t.Fatalf("pasted block missing, got rid %d", rid)
	}
	// Block entity moved to the absolute position.
	beCol, err := dst.LoadColumn(world.ChunkPos{int32(105 >> 4), int32(-25 >> 4)}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	foundBE := false
	for _, be := range beCol.BlockEntities {
		if be.Pos == (cube.Pos{105, 54, -25}) {
			foundBE = true
			if be.Data["x"] != int32(105) {
				t.Fatalf("block entity x = %v", be.Data["x"])
			}
		}
	}
	if !foundBE {
		t.Fatal("pasted block entity not found")
	}
	// Entity moved with the paste.
	entCol, err := dst.LoadColumn(world.ChunkPos{int32(107 >> 4), int32(-23 >> 4)}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	if len(entCol.Entities) != 1 {
		t.Fatalf("pasted entities = %d, want 1", len(entCol.Entities))
	}
	pos, _ := entityPos(entCol.Entities[0].Data)
	if pos != [3]float64{107.5, 54, -22.5} {
		t.Fatalf("pasted entity pos = %v", pos)
	}
}

func TestStructureSkipAir(t *testing.T) {
	p := buildArena(t)
	defer p.Close()
	s, err := ExtractStructure(p, world.Overworld, cube.Pos{0, 0, 0}, cube.Pos{8, 8, 8}, SkipAir())
	if err != nil {
		t.Fatal(err)
	}
	if bl, _ := s.At(0, 8, 0, nil); bl != nil {
		t.Fatalf("SkipAir At on air = %v, want nil", bl)
	}
	if bl, _ := s.At(0, 0, 0, nil); bl == nil {
		t.Fatal("At on stone returned nil")
	}
}

func TestTemplateInstancesCOW(t *testing.T) {
	reg := testRegistry(t)
	stone := reg.BlockRuntimeID(block.Stone{})
	dirt := reg.BlockRuntimeID(block.Dirt{})

	dir := t.TempDir()
	src := buildArena(t)
	src.SetUserData([]byte("arena-config"))
	if err := src.SaveAs(dir); err != nil {
		t.Fatal(err)
	}
	_ = src.Close()

	tmpl, err := OpenTemplate(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer tmpl.Close()

	a, b := tmpl.Instance(), tmpl.Instance()
	defer a.Close()
	defer b.Close()

	if got := a.UserData(); !bytes.Equal(got, []byte("arena-config")) {
		t.Fatalf("instance user data = %q", got)
	}
	baseCount := a.ChunkCount(world.Overworld)
	if baseCount == 0 {
		t.Fatal("instance sees no template chunks")
	}

	// Modify a chunk in instance A only.
	col, err := a.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	col.Chunk.SetBlock(1, 1, 1, 0, dirt)
	if err := a.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, col); err != nil {
		t.Fatal(err)
	}
	if a.ChunkCount(world.Overworld) != baseCount {
		t.Fatalf("shadowing changed count: %d != %d", a.ChunkCount(world.Overworld), baseCount)
	}

	aCol, _ := a.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if rid := aCol.Chunk.Block(1, 1, 1, 0); rid != dirt {
		t.Fatal("instance A modification lost")
	}
	bCol, _ := b.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if rid := bCol.Chunk.Block(1, 1, 1, 0); rid != stone {
		t.Fatalf("instance B sees A's modification (rid %d)", rid)
	}
	tCol, _ := tmpl.Provider().LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if rid := tCol.Chunk.Block(1, 1, 1, 0); rid != stone {
		t.Fatal("template sees instance modification")
	}

	// Persist instance A and check the modification survives independently.
	outDir := t.TempDir()
	if err := a.SaveAs(outDir); err != nil {
		t.Fatal(err)
	}
	saved, err := Open(outDir, ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer saved.Close()
	if saved.ChunkCount(world.Overworld) != baseCount {
		t.Fatalf("persisted instance chunk count %d, want %d", saved.ChunkCount(world.Overworld), baseCount)
	}
	sCol, err := saved.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	if rid := sCol.Chunk.Block(1, 1, 1, 0); rid != dirt {
		t.Fatal("persisted instance lost the modification")
	}
	if got := saved.UserData(); !bytes.Equal(got, []byte("arena-config")) {
		t.Fatalf("persisted user data = %q", got)
	}
}

func TestBuilderFill(t *testing.T) {
	reg := testRegistry(t)
	stone := reg.BlockRuntimeID(block.Stone{})

	b := NewBuilder(reg, cube.Range{-64, 319})
	b.Fill(cube.Pos{-20, 0, -20}, cube.Pos{20, 5, 20}, block.Stone{})

	dir := t.TempDir()
	if err := b.Save(dir); err != nil {
		t.Fatal(err)
	}
	p, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	// -20..20 spans chunks -2..1 in both axes: 16 columns.
	if got := p.ChunkCount(world.Overworld); got != 16 {
		t.Fatalf("chunk count = %d, want 16", got)
	}
	col, err := p.LoadColumn(world.ChunkPos{-2, -2}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	if rid := col.Chunk.Block(uint8(-20&15), 3, uint8(-20&15), 0); rid != stone {
		t.Fatalf("fill corner missing, rid %d", rid)
	}
	if rid := col.Chunk.Block(uint8(-21&15), 3, uint8(-21&15), 0); rid == stone {
		t.Fatal("fill overshot the box")
	}
}

// TestPasteAllAirSkipsColumnCreation: an all-air SkipAir paste creates no
// chunks, because they would suppress terrain generation.
func TestPasteAllAirSkipsColumnCreation(t *testing.T) {
	reg := testRegistry(t)
	data, err := format.NewStructureData([3]int32{4, 4, 4})
	if err != nil {
		t.Fatal(err)
	}
	s := newStructure(data, SkipAir(), StructureRegistry(reg))

	p := NewMemory()
	defer p.Close()
	if err := s.PasteInto(p, world.Overworld, cube.Pos{0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.LoadColumn(world.ChunkPos{0, 0}, world.Overworld); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("all-air paste created a column: err = %v", err)
	}
}

// TestPasteClipsEntitiesToRange: a paste drops entities outside the dimension
// range, as it does blocks.
func TestPasteClipsEntitiesToRange(t *testing.T) {
	reg := testRegistry(t)
	data, err := format.NewStructureData([3]int32{1, 1, 1})
	if err != nil {
		t.Fatal(err)
	}
	data.Entities = append(data.Entities, map[string]any{
		"identifier": "minecraft:cow",
		"Pos":        []any{float32(0.5), float32(1000), float32(0.5)},
		"UniqueID":   int64(1),
	})
	s := newStructure(data, StructureRegistry(reg))

	p := NewMemory()
	defer p.Close()
	if err := s.PasteInto(p, world.Overworld, cube.Pos{0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	for _, col := range p.Columns(world.Overworld) {
		if len(col.Entities) != 0 {
			t.Fatalf("entity above the dimension range was pasted at %v", col.Entities[0].Data["Pos"])
		}
	}
}

// TestPastePreservesUpperLayers: a paste keeps layers beyond 1. The structure
// carries a full stack, because dragonfly drops air-only layers and shifts the
// rest down.
func TestPastePreservesUpperLayers(t *testing.T) {
	reg := testRegistry(t)
	stone := reg.BlockRuntimeID(block.Stone{})
	water := reg.BlockRuntimeID(block.Water{Depth: 8, Still: true})
	data, err := format.NewStructureData([3]int32{1, 1, 1})
	if err != nil {
		t.Fatal(err)
	}
	cell := chunk.NewSubChunk(reg.AirRuntimeID())
	cell.SetBlock(0, 0, 0, 0, stone)
	cell.SetBlock(0, 0, 0, 1, water)
	cell.SetBlock(0, 0, 0, 2, stone)
	data.Cells[0] = cell
	s := newStructure(data, StructureRegistry(reg))

	p := NewMemory()
	defer p.Close()
	if err := s.PasteInto(p, world.Overworld, cube.Pos{0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	col, err := p.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	for layer, want := range map[uint8]uint32{0: stone, 1: water, 2: stone} {
		if rid := col.Chunk.Block(0, 0, 0, layer); rid != want {
			t.Fatalf("layer %d lost in paste: rid %d, want %d", layer, rid, want)
		}
	}
}

// TestExtractCarriesEntityID: an entity whose NBT has no UniqueID keeps its ID
// through extraction.
func TestExtractCarriesEntityID(t *testing.T) {
	reg := testRegistry(t)
	p := NewMemory()
	defer p.Close()
	ch := chunk.New(reg, cube.Range{-64, 319})
	ch.SetBlock(0, 0, 0, 0, reg.BlockRuntimeID(block.Stone{}))
	col := &chunk.Column{Chunk: ch, Entities: []chunk.Entity{{
		ID:   42,
		Data: map[string]any{"identifier": "minecraft:cow", "Pos": []any{float32(0.5), float32(0), float32(0.5)}},
	}}}
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, col); err != nil {
		t.Fatal(err)
	}
	s, err := ExtractStructure(p, world.Overworld, cube.Pos{0, 0, 0}, cube.Pos{1, 1, 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Data().Entities) != 1 {
		t.Fatalf("entities = %d", len(s.Data().Entities))
	}
	if id, _ := s.Data().Entities[0]["UniqueID"].(int64); id != 42 {
		t.Fatalf("extraction lost the entity ID: got %v", s.Data().Entities[0]["UniqueID"])
	}
}

// TestExtractKeepsUnknownBlocksWithAirPlaceholder: if the placeholder is air,
// extraction must consult the sidecar before skipping air, because it is the
// only record of the preserved state.
func TestExtractKeepsUnknownBlocksWithAirPlaceholder(t *testing.T) {
	base := testRegistry(t)
	reg := airPlaceholderRegistry{base}
	dir := t.TempDir()

	b := NewBuilder(base, cube.Range{-64, 319})
	b.Fill(cube.Pos{0, 0, 0}, cube.Pos{4, 0, 4}, block.Stone{})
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
		Section: 0, Layer: 0,
		Index: uint16(6)<<8 | uint16(6)<<4, State: 0,
	}}
	if err := wf.Write(dir, reg); err != nil {
		t.Fatal(err)
	}

	q, err := Open(dir, ReadOnly(), Registry(reg))
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	s, err := ExtractStructure(q, world.Overworld, cube.Pos{0, 0, 0}, cube.Pos{8, 0, 8})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, st := range s.Data().UnknownStates {
		if st.Name == "audit:unknown" {
			found = true
		}
	}
	if !found {
		t.Fatal("extraction dropped an unresolved block whose placeholder is air")
	}
}

// TestPasteKeepsUnknownStatesAboveAllocatedLayers: a paste must reach every
// layer the structure's sidecar names, even one no cell allocated.
func TestPasteKeepsUnknownStatesAboveAllocatedLayers(t *testing.T) {
	base := testRegistry(t)
	reg := airPlaceholderRegistry{base}

	data, err := format.NewStructureData([3]int32{4, 1, 4})
	if err != nil {
		t.Fatal(err)
	}
	data.UnknownStates = []format.BlockState{{Name: "audit:pasted", Version: 1}}
	data.Unknown = []format.UnknownBlock{{
		Section: 0, Layer: 1, Index: 0, State: 0,
	}}
	s := newStructure(data)
	s.reg, s.air = reg, reg.AirRuntimeID()

	dir := t.TempDir()
	p, err := Open(dir, Registry(reg))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PasteInto(p, world.Overworld, cube.Pos{0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := p.SaveAs(dir); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()

	wf, err := LoadWorldFiles(dir, reg)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range wf.Dim(world.Overworld).Columns {
		for _, st := range c.UnknownStates {
			if st.Name == "audit:pasted" {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("paste dropped a preserved state living above the allocated layers")
	}
}

// TestRotateKeepsEveryLayer: rotation carries blocks on every storage layer.
func TestRotateKeepsEveryLayer(t *testing.T) {
	reg := testRegistry(t)
	stone := reg.BlockRuntimeID(block.Stone{})
	data, err := format.NewStructureData([3]int32{2, 1, 2})
	if err != nil {
		t.Fatal(err)
	}
	s := newStructure(data, StructureRegistry(reg))
	const layers = 6
	for layer := range uint8(layers) {
		s.setLocal(0, 0, 0, layer, stone)
	}
	r := s.Rotate(1)
	for layer := range uint8(layers) {
		if rid := r.cellRid(1, 0, 0, layer); rid != stone {
			t.Errorf("layer %d: rid %d after rotation, want %d", layer, rid, stone)
		}
	}
}

// TestRotateKeepsUnknownBlocksWithAirPlaceholder: where the placeholder is air,
// the sidecar is the only record of a preserved state, on any layer.
func TestRotateKeepsUnknownBlocksWithAirPlaceholder(t *testing.T) {
	reg := airPlaceholderRegistry{testRegistry(t)}
	data, err := format.NewStructureData([3]int32{4, 1, 4})
	if err != nil {
		t.Fatal(err)
	}
	data.UnknownStates = []format.BlockState{{Name: "audit:rotated", Version: 1}}
	data.Unknown = []format.UnknownBlock{
		{Section: 0, Layer: 0, Index: 0, State: 0},
		{Section: 0, Layer: 5, Index: 0, State: 0},
	}
	s := newStructure(data)
	s.reg, s.air = reg, reg.AirRuntimeID()

	// (0, 0, 0) turns to (3, 0, 0).
	want := map[format.UnknownBlock]bool{
		{Section: 0, Layer: 0, Index: 3 << 8, State: 0}: true,
		{Section: 0, Layer: 5, Index: 3 << 8, State: 0}: true,
	}
	got := s.Rotate(1).Data().Unknown
	for _, u := range got {
		if !want[u] {
			t.Errorf("unexpected entry %+v", u)
		}
	}
	if len(got) != len(want) {
		t.Errorf("rotation kept %d preserved states, want %d", len(got), len(want))
	}
}

// TestSkipAirPasteWritesUnknownBlocksWithAirPlaceholder: a preserved state is
// not air, so a SkipAir paste replaces the block below it.
func TestSkipAirPasteWritesUnknownBlocksWithAirPlaceholder(t *testing.T) {
	base := testRegistry(t)
	reg := airPlaceholderRegistry{base}
	data, err := format.NewStructureData([3]int32{2, 1, 1})
	if err != nil {
		t.Fatal(err)
	}
	data.UnknownStates = []format.BlockState{{Name: "audit:pasted", Version: 1}}
	data.Unknown = []format.UnknownBlock{{Section: 0, Layer: 0, Index: 0, State: 0}}
	s := newStructure(data, SkipAir())
	s.reg, s.air = reg, reg.AirRuntimeID()

	dir := t.TempDir()
	p, err := Open(dir, Registry(reg))
	if err != nil {
		t.Fatal(err)
	}
	stone := reg.BlockRuntimeID(block.Stone{})
	ch := chunk.New(reg, cube.Range{-64, 319})
	ch.SetBlock(0, 0, 0, 0, stone)
	ch.SetBlock(1, 0, 0, 0, stone)
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, &chunk.Column{Chunk: ch}); err != nil {
		t.Fatal(err)
	}
	if err := s.PasteInto(p, world.Overworld, cube.Pos{0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	wf, err := LoadWorldFiles(dir, reg)
	if err != nil {
		t.Fatal(err)
	}
	col := wf.Dim(world.Overworld).Columns[0]
	if len(col.Unknown) != 1 || col.UnknownStates[col.Unknown[0].State].Name != "audit:pasted" {
		t.Errorf("the preserved state was not pasted: %+v", col.Unknown)
	}
	if rid := col.Col.Chunk.Block(1, 0, 0, 0); rid != stone {
		t.Errorf("real air in the structure replaced a block: rid %d", rid)
	}
}
