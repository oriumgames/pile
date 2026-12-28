package format

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/cespare/xxhash/v2"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

// These tests pin the wire format. A deliberate change means bumping Version and
// running `go test ./format -run TestGolden -update`.
// The golden world uses fixed inputs, so bytes depend only on the format and the
// Minecraft block version.

var (
	update = flag.Bool("update", false, "rewrite the golden format files")
	// formatChange confirms a wire format change; without it -update refuses changed
	// bytes while format.Version is unchanged.
	formatChange = flag.Bool("format-change", false, "confirm an intentional wire format change when updating goldens")
)

// requireUnfrozen refuses any fixture regeneration while format.Version is the frozen
// version, -format-change included. Call it first in every test that writes one, as
// fixtures are rewritten as they are compared.
// TestSpecRulesPinned is deliberately not locked: re-pinning specification sentences
// moves no byte.
func requireUnfrozen(t *testing.T) {
	t.Helper()
	if !*update || Version != FrozenVersion {
		return
	}
	t.Fatalf("refusing to regenerate: the pile v%d wire format is frozen "+
		"(format.FrozenVersion = %d), so no fixture may move and -format-change does not lift this.\n"+
		"To change the bytes: set format.Version = %d in format/format.go, which lifts this lock; "+
		"re-run with -update; then freeze the new version by setting format.FrozenVersion = %d. "+
		"Then update vecSpecVersion in vectorwalk_test.go and the title of format.md by hand: "+
		"both state the version deliberately rather than deriving it.",
		Version, FrozenVersion, Version+1, Version+1)
}

const manifestPath = goldenDir + "/golden_manifest.txt"

// goldenManifest records the format version the fixtures were generated at
// and a hash per fixture, so -update can tell a regeneration from a change.
func readManifest(t *testing.T) (version int, hashes map[string]uint64) {
	t.Helper()
	hashes = map[string]uint64{}
	b, err := os.ReadFile(manifestPath)
	if err != nil {
		return 0, hashes
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		if f[0] == "version" {
			version, _ = strconv.Atoi(f[1])
			continue
		}
		h, _ := strconv.ParseUint(f[1], 16, 64)
		hashes[f[0]] = h
	}
	return version, hashes
}

func writeManifest(t *testing.T, hashes map[string]uint64) {
	t.Helper()
	names := make([]string, 0, len(hashes))
	for n := range hashes {
		names = append(names, n)
	}
	sort.Strings(names)
	var sb strings.Builder
	fmt.Fprintf(&sb, "version %d\n", Version)
	for _, n := range names {
		fmt.Fprintf(&sb, "%s %016x\n", n, hashes[n])
	}
	if err := os.WriteFile(manifestPath, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestManifestsAgreeWithVersion checks that every byte-locked manifest was generated
// at the current format.Version.
func TestManifestsAgreeWithVersion(t *testing.T) {
	if FrozenVersion > Version {
		t.Errorf("format.FrozenVersion is %d, which is ahead of format.Version %d: "+
			"a version that was never written cannot be frozen", FrozenVersion, Version)
	}
	gv, _ := readManifest(t)
	if gv != Version {
		t.Errorf("%s declares version %d, format.Version is %d", manifestPath, gv, Version)
	}
	for _, path := range []string{vectorManifest, negManifest} {
		if v, _ := readVectorManifest(t, path); v != Version {
			t.Errorf("%s declares version %d, format.Version is %d", path, v, Version)
		}
	}
	// The specification title states the version too.
	spec, err := os.ReadFile("format.md")
	if err != nil {
		t.Fatalf("read format.md: %v", err)
	}
	title, _, _ := strings.Cut(string(spec), "\n")
	if want := fmt.Sprintf("Version %d", Version); !strings.Contains(title, want) {
		t.Errorf("format.md is titled %q, which does not say %q", title, want)
	}
}

// TestWalkerVersionMatchesFormat keeps vectorwalk_test.go's literal version in step
// with format.Version without deriving it, so the walker stays independent.
func TestWalkerVersionMatchesFormat(t *testing.T) {
	if vecSpecVersion != Version {
		t.Fatalf("the independent vector walker parses version %d and format.Version is %d.\n"+
			"Edit vecSpecVersion in format/vectorwalk_test.go by hand — it is deliberately not\n"+
			"derived from format.Version, because a walker that follows the decoder cannot\n"+
			"contradict it.",
			vecSpecVersion, Version)
	}
}

const goldenDir = "testdata"

// goldenVariants pins one file per distinct encoding path; add new options here.
var goldenVariants = []struct {
	name  string
	opts  Options
	world func(*testing.T, world.BlockRegistry) *WorldData // nil = goldenWorld
}{
	{name: "world_plain", opts: Options{Compression: CompressionNone}},
	{name: "world_zstd", opts: Options{Compression: CompressionBest}},
	{name: "world_zstd_fast", opts: Options{Compression: CompressionFast}},
	{name: "world_light", opts: Options{Compression: CompressionNone, StoreLight: true}, world: goldenLitWorld},
	{name: "world_stats", opts: Options{Compression: CompressionNone, Stats: true}},
	{name: "world_nobiomes", opts: Options{Compression: CompressionNone, SkipBiomes: true}},
	{name: "world_all", opts: Options{Compression: CompressionBest, StoreLight: true, Stats: true}, world: goldenLitWorld},
	// Preserved unresolved block and biome states travel as ordinary palette
	// entries, so their encoding needs its own lock.
	{name: "world_unknown", opts: Options{Compression: CompressionNone}, world: goldenUnknownWorld},
	// States carrying two or more properties, which nothing else here has.
	{name: "world_props", opts: Options{Compression: CompressionNone}, world: goldenPropsWorld},
	// Wide palettes, deep layers, full height and int32-extreme coordinates.
	{name: "world_dense", opts: Options{Compression: CompressionNone}, world: goldenDenseWorld},
	{name: "world_dense_zstd", opts: Options{Compression: CompressionBest}, world: goldenDenseWorld},
}

// goldenWorld builds the reference world: two columns exercising blocks,
// two storage layers, biomes, block entities, entities, scheduled ticks and
// metadata.
func goldenWorld(t *testing.T, reg world.BlockRegistry) *WorldData {
	t.Helper()
	settings, err := marshalNBT(map[string]any{
		"name": "golden", "time": int64(1234), "difficulty": int32(2),
	})
	if err != nil {
		t.Fatal(err)
	}
	d := &WorldData{
		Settings: settings, UserData: []byte("golden-user-data"),
	}
	for _, pos := range [][2]int32{{0, 0}, {-1, 2}} {
		ch := chunk.New(reg, cube.Range{-64, 319})
		stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
		water, _ := reg.StateToRuntimeID("minecraft:water", map[string]any{"liquid_depth": int32(0)})
		for x := range uint8(16) {
			for z := range uint8(16) {
				for y := int16(-64); y < -60; y++ {
					ch.SetBlock(x, y, z, 0, stone)
				}
			}
		}
		ch.SetBlock(3, -60, 4, 0, stone)
		ch.SetBlock(3, -60, 4, 1, water)
		d.Columns = append(d.Columns, Column{
			X: pos[0], Z: pos[1],
			Col: &chunk.Column{
				Chunk: ch,
				// Several of each, so the golden bytes also pin the
				// canonical ordering the encoder imposes.
				BlockEntities: []chunk.BlockEntity{{
					Pos: cube.Pos{int(pos[0])*16 + 5, -59, int(pos[1])*16 + 6},
					// x/y/z are stripped on encode and reinjected on decode.
					Data: map[string]any{
						"id": "minecraft:furnace",
						"x":  int32(pos[0])*16 + 5, "y": int32(-59), "z": int32(pos[1])*16 + 6,
					},
				}, {
					Pos: cube.Pos{int(pos[0])*16 + 1, -60, int(pos[1])*16 + 2},
					Data: map[string]any{
						"id": "minecraft:chest", "CustomName": "golden",
						"x": int32(pos[0])*16 + 1, "y": int32(-60), "z": int32(pos[1])*16 + 2,
					},
				}},
				Entities: []chunk.Entity{{ID: 9, Data: map[string]any{
					"identifier": "minecraft:pig", "UniqueID": int64(9),
					"Pos": []any{float32(3.5), float32(-60), float32(4.5)},
				}}, {ID: 7, Data: map[string]any{
					"identifier": "minecraft:cow", "UniqueID": int64(7),
					"Pos": []any{float32(1.5), float32(-60), float32(2.5)},
				}}},
				ScheduledBlocks: []chunk.ScheduledBlockUpdate{{
					Pos: cube.Pos{int(pos[0])*16 + 2, -59, int(pos[1])*16 + 3}, Block: water, Tick: 120,
				}, {
					Pos: cube.Pos{int(pos[0]) * 16, -60, int(pos[1]) * 16}, Block: stone, Tick: 99,
				}},
				Tick: 4242,
			},
			UserData: []byte("chunk-user-data"),
		})
	}
	return d
}

// goldenLitWorld is the reference world with light baked in, since StoreLight must
// agree with the content.
// content have to agree.
func goldenLitWorld(t *testing.T, reg world.BlockRegistry) *WorldData {
	t.Helper()
	d := goldenWorld(t, reg)
	for _, c := range d.Columns {
		chunk.LightArea([]*chunk.Chunk{c.Col.Chunk}, int(c.X), int(c.Z)).Fill()
	}
	return d
}

// goldenUnknownWorld builds a world whose column carries preserved block
// states that no registry resolves, exercising the sidecar re-emission path.
func goldenUnknownWorld(t *testing.T, reg world.BlockRegistry) *WorldData {
	t.Helper()
	d := goldenWorld(t, reg)
	c := &d.Columns[0]
	placeholder := placeholderRid(reg)
	// Put the placeholder where the sidecar says an unresolved state lives.
	c.Col.Chunk.SetBlock(1, -64, 1, 0, placeholder)
	c.UnknownStates = []BlockState{
		{Name: "audit:missing", Properties: map[string]any{"variant": "a"}, Version: 17825806},
		{Name: "audit:other", Properties: map[string]any{"n": int32(3)}, Version: 18040335},
	}
	c.Unknown = []UnknownBlock{{
		Section: -4, Layer: 0,
		Index: uint16(1)<<8 | uint16(1)<<4, State: 0,
	}}
	c.UnknownTicks = []UnknownTick{{
		Pos: [3]int32{0, -60, 0}, At: 99, State: 1,
	}}
	return d
}

// goldenPropsWorld byte-locks §3.1's property order: keys ascend bytewise, each with
// its type byte. props_a mixes three types; props_b's keys "a", "aa", "b" tell
// bytewise order apart from length-then-bytes.
func goldenPropsWorld(t *testing.T, reg world.BlockRegistry) *WorldData {
	t.Helper()
	d := goldenWorld(t, reg)
	c := &d.Columns[0]
	placeholder := placeholderRid(reg)
	c.Col.Chunk.SetBlock(1, -64, 1, 0, placeholder)
	c.Col.Chunk.SetBlock(2, -64, 2, 0, placeholder)
	// Listed out of order: the writer must impose it.
	c.UnknownStates = []BlockState{
		{Name: "audit:props_a", Properties: map[string]any{
			"gamma": uint8(3), "alpha": int32(1), "delta": int32(4), "beta": "two",
		}, Version: 17825806},
		{Name: "audit:props_b", Properties: map[string]any{
			"b": "x", "a": int32(0), "aa": int32(1),
		}, Version: 18040335},
	}
	c.Unknown = []UnknownBlock{
		{Section: -4, Layer: 0, Index: uint16(1)<<8 | uint16(1)<<4, State: 0},
		{Section: -4, Layer: 0, Index: uint16(2)<<8 | uint16(2)<<4, State: 1},
	}
	return d
}

// denseRange spans 128 sections, so section bitsets cover several words.
var denseRange = cube.Range{-1024, 1023}

// denseStates exceeds 256, forcing two-byte palette indices.
const denseStates = 300

// goldenDenseWorld pins what goldenWorld cannot reach: wide palettes, deep layers,
// full height, int32-extreme coordinates and tied biome counts. Preserved states
// keep it independent of the registry's numbering.
func goldenDenseWorld(t *testing.T, reg world.BlockRegistry) *WorldData {
	t.Helper()
	settings, err := marshalNBT(map[string]any{"name": "golden-dense", "time": int64(-1)})
	if err != nil {
		t.Fatal(err)
	}
	d := &WorldData{Settings: settings, UserData: []byte("golden-user-data")}

	states := make([]BlockState, denseStates)
	for i := range states {
		states[i] = BlockState{
			Name:       fmt.Sprintf("audit:dense_%03d", i),
			Properties: map[string]any{"n": int32(i)},
			// Alternating versions, so per-entry version overrides are covered
			// at width too, not just in the two-entry unknown fixture.
			Version: 17825806 + int32(i%2),
		}
	}

	placeholder := placeholderRid(reg)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	water, _ := reg.StateToRuntimeID("minecraft:water", map[string]any{"liquid_depth": int32(0)})
	dirt, _ := reg.StateToRuntimeID("minecraft:dirt", map[string]any{})
	glass, _ := reg.StateToRuntimeID("minecraft:glass", map[string]any{})
	layers := [4]uint32{stone, water, dirt, glass}

	// Both int32 extremes, so the Morton key and the zigzag coordinate deltas
	// are pinned at the ends of their domain rather than near zero.
	for _, pos := range [][2]int32{{math.MaxInt32, math.MinInt32}, {math.MinInt32, math.MaxInt32}} {
		ch := chunk.New(reg, denseRange)
		unknown := make([]UnknownBlock, 0, denseStates)
		for i := range denseStates {
			// x and z alone wrap after 256 blocks, so y carries the overflow
			// and every state lands on a distinct cell of the same section.
			x, z := uint8(i%16), uint8((i/16)%16)
			y := int16(denseRange[0]) + int16(i/256)
			ch.SetBlock(x, y, z, 0, placeholder)
			unknown = append(unknown, UnknownBlock{
				Section: int32(denseRange[0] >> 4), Layer: 0,
				Index: uint16(x)<<8 | uint16(z)<<4 | uint16(y&15), State: uint32(i),
			})
		}
		// A four-deep layer stack. Layers are dense, so writing layer 3 forces
		// 0..2 into existence as well.
		for l, rid := range layers {
			ch.SetBlock(3, 0, 3, uint8(l), rid)
		}
		// Blocks at the very top and bottom of the range, so the section span
		// the encoder stores is the widest one it can.
		ch.SetBlock(15, int16(denseRange[1]), 15, 0, stone)

		// Two biomes covering exactly half the column each: the counts tie, and
		// only the tiebreak keeps the palette order stable.
		for x := range uint8(16) {
			for z := range uint8(16) {
				for y := int16(denseRange[0]); y <= int16(denseRange[1]); y++ {
					if y < 0 {
						ch.SetBiome(x, y, z, 1)
					} else {
						ch.SetBiome(x, y, z, 2)
					}
				}
			}
		}

		d.Columns = append(d.Columns, Column{
			X: pos[0], Z: pos[1],
			// Widest tick varint. No collections: goldenWorld covers them.
			Col:           &chunk.Column{Chunk: ch, Tick: math.MaxInt64},
			UnknownStates: states,
			Unknown:       unknown,
		})
	}
	return d
}

// TestGoldenFormatStability fails when the encoder's output for fixed content
// changes, which is exactly when the wire format has changed.
func TestGoldenFormatStability(t *testing.T) {
	requireUnfrozen(t)
	reg := testRegistry(t)
	prevVersion, prevHashes := readManifest(t)
	newHashes := map[string]uint64{}
	t.Cleanup(func() {
		if !*update {
			return
		}
		var changed []string
		for name, h := range newHashes {
			if old, ok := prevHashes[name]; ok && old != h {
				changed = append(changed, name)
			}
		}
		sort.Strings(changed)
		if len(changed) > 0 && prevVersion == Version && !*formatChange {
			t.Fatalf("refusing to bless a wire format change: %v changed while format.Version is still %d.\n"+
				"v%d is not the frozen version (format.FrozenVersion = %d), so re-run with -format-change "+
				"if the change is deliberate, or bump format.Version if v%d has been released.",
				changed, Version, Version, FrozenVersion, Version)
		}
		writeManifest(t, newHashes)
	})
	for _, v := range goldenVariants {
		t.Run(v.name, func(t *testing.T) {
			var buf bytes.Buffer
			build := v.world
			if build == nil {
				build = goldenWorld
			}
			if err := WriteWorld(&buf, build(t, reg), reg, v.opts); err != nil {
				t.Fatal(err)
			}
			newHashes[v.name] = xxhash.Sum64(buf.Bytes())
			compareGolden(t, filepath.Join(goldenDir, "golden_"+v.name+".pile"), buf.Bytes())
		})
	}

	t.Run("structure", func(t *testing.T) {
		var buf bytes.Buffer
		if err := WriteStructure(&buf, goldenStructure(t, reg), reg, Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		newHashes["structure"] = xxhash.Sum64(buf.Bytes())
		compareGolden(t, filepath.Join(goldenDir, "golden_structure.pile"), buf.Bytes())
	})

	t.Run("structure_zstd", func(t *testing.T) {
		var buf bytes.Buffer
		if err := WriteStructure(&buf, goldenStructure(t, reg), reg, Options{Compression: CompressionBest}); err != nil {
			t.Fatal(err)
		}
		newHashes["structure_zstd"] = xxhash.Sum64(buf.Bytes())
		compareGolden(t, filepath.Join(goldenDir, "golden_structure_zstd.pile"), buf.Bytes())
	})

	t.Run("structure_collections", func(t *testing.T) {
		var buf bytes.Buffer
		if err := WriteStructure(&buf, goldenStructureCollections(t, reg), reg, Options{Compression: CompressionNone}); err != nil {
			t.Fatal(err)
		}
		newHashes["structure_collections"] = xxhash.Sum64(buf.Bytes())
		compareGolden(t, filepath.Join(goldenDir, "golden_structure_collections.pile"), buf.Bytes())
	})

	t.Run("indexed", func(t *testing.T) {
		b := buildGoldenIndexed(t, reg)
		newHashes["indexed"] = xxhash.Sum64(b)
		compareGolden(t, filepath.Join(goldenDir, "golden_indexed.pile"), b)
	})

	// Single-threaded zstd is deterministic, so it can be byte-locked without compaction.
	t.Run("indexed_zstd", func(t *testing.T) {
		b := buildGoldenIndexedZstd(t, reg)
		newHashes["indexed_zstd"] = xxhash.Sum64(b)
		compareGolden(t, filepath.Join(goldenDir, "golden_indexed_zstd.pile"), b)
	})

	t.Run("indexed_torn", func(t *testing.T) {
		b := buildGoldenIndexedTorn(t, reg)
		newHashes["indexed_torn"] = xxhash.Sum64(b)
		compareGolden(t, filepath.Join(goldenDir, "golden_indexed_torn.pile"), b)
	})

	// Compacted files are not byte-locked because dictionary training is not
	// reproducible; TestGoldenFormatReadable locks their structure.
	t.Run("indexed_compact", func(t *testing.T) {
		if !*update {
			t.Skip("compacted indexed files are not byte-reproducible; structure is checked in TestGoldenFormatReadable")
		}
		b := buildGoldenIndexedCompact(t, reg)
		if err := os.WriteFile(filepath.Join(goldenDir, "golden_indexed_compact.pile"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	})
}

// compareGolden checks bytes against a stored file, or rewrites it under
// -update.
func compareGolden(t *testing.T, path string, got []byte) {
	t.Helper()
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s rewritten: %d bytes", path, len(got))
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (regenerate with -update if the format changed deliberately)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("encoder output no longer matches %s: the wire format changed.\n"+
			"If deliberate, bump format.Version and re-run with -update.\ngot  %d bytes: %s...\nwant %d bytes: %s...",
			path, len(got), hex.EncodeToString(got[:min(48, len(got))]),
			len(want), hex.EncodeToString(want[:min(48, len(want))]))
	}
}

// buildGoldenIndexedCompact pins compressed frames, dictionary training and compaction.
func buildGoldenIndexedCompact(t *testing.T, reg world.BlockRegistry) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "compact.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionDefault})
	if err != nil {
		t.Fatal(err)
	}
	d := goldenWorld(t, reg)
	// Varied records: identical samples make dictionary training decline or panic.
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	dirt, _ := reg.StateToRuntimeID("minecraft:dirt", map[string]any{})
	for i := range int32(24) {
		c := d.Columns[int(i)%len(d.Columns)]
		c.X, c.Z = i, i%3
		// A block entity must lie inside its column, so move it with the column.
		c.Col.BlockEntities = reanchorBEs(c.Col.BlockEntities, i, i%3)
		c.Col.ScheduledBlocks = reanchorTicks(c.Col.ScheduledBlocks, i, i%3)
		ch := c.Col.Chunk.Clone()
		for y := int16(-64); y < -64+int16(i%12); y++ {
			ch.SetBlock(uint8(i%16), y, uint8((i*7)%16), 0, dirt)
		}
		ch.SetBlock(uint8((i*3)%16), -58, uint8(i%16), 0, stone)
		c.Col = &chunk.Column{
			Chunk: ch, BlockEntities: c.Col.BlockEntities,
			Entities: c.Col.Entities, ScheduledBlocks: c.Col.ScheduledBlocks, Tick: int64(i),
		}
		if err := w.Store(c); err != nil {
			t.Fatal(err)
		}
	}
	for i := range int32(8) {
		c := d.Columns[0]
		c.X, c.Z = i, i%3
		c.Col.BlockEntities = reanchorBEs(c.Col.BlockEntities, i, i%3)
		c.Col.ScheduledBlocks = reanchorTicks(c.Col.ScheduledBlocks, i, i%3)
		if err := w.Store(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.SetMeta(d.Settings, d.UserData); err != nil {
		t.Fatal(err)
	}
	if err := w.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// buildGoldenIndexed writes a fixed uncompressed indexed world and returns its bytes.
func buildGoldenIndexed(t *testing.T, reg world.BlockRegistry) []byte {
	return buildGoldenIndexedWith(t, reg, Options{Compression: CompressionNone})
}

// buildGoldenIndexedZstd pins compressed data and directory frames, which the
// uncompressed fixture never produces and the compacted one cannot lock.
func buildGoldenIndexedZstd(t *testing.T, reg world.BlockRegistry) []byte {
	return buildGoldenIndexedWith(t, reg, Options{Compression: CompressionBest})
}

func buildGoldenIndexedWith(t *testing.T, reg world.BlockRegistry, opts Options) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "indexed.pile")
	w, err := CreateIndexed(path, reg, opts)
	if err != nil {
		t.Fatal(err)
	}
	d := goldenWorld(t, reg)
	for _, c := range d.Columns {
		if err := w.Store(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	// A second generation, so the footer chain and directory deltas are
	// covered as well.
	if err := w.Store(d.Columns[0]); err != nil {
		t.Fatal(err)
	}
	if err := w.SetMeta(d.Settings, d.UserData); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// buildGoldenIndexedTorn destroys the newest checkpoint so opening must walk the
// previous-footer chain (§5.6).
func buildGoldenIndexedTorn(t *testing.T, reg world.BlockRegistry) []byte {
	t.Helper()
	b := bytes.Clone(buildGoldenIndexed(t, reg))
	// Corrupt the final footer, as a torn write would.
	tail := b[len(b)-footerSize:]
	for i := range tail {
		tail[i] ^= 0xff
	}
	return b
}

// goldenStructure is the reference structure: two cells, two layers, a block
// entity and an entity.
func goldenStructure(t *testing.T, reg world.BlockRegistry) *StructureData {
	t.Helper()
	data, err := NewStructureData([3]int32{20, 5, 18})
	if err != nil {
		t.Fatal(err)
	}
	stone, _ := reg.StateToRuntimeID("minecraft:stone", map[string]any{})
	water, _ := reg.StateToRuntimeID("minecraft:water", map[string]any{"liquid_depth": int32(0)})
	air := reg.AirRuntimeID()
	for _, cell := range []struct{ cx, cy, cz int32 }{{0, 0, 0}, {1, 0, 1}} {
		sub := chunk.NewSubChunk(air)
		sub.SetBlock(1, 2, 3, 0, stone)
		sub.SetBlock(1, 2, 3, 1, water)
		sub.SetBlock(4, 0, 5, 0, stone)
		data.Cells[CellIndex(data.Size, cell.cx, cell.cy, cell.cz)] = sub
	}
	// A non-zero origin, so the svarint paste anchor is byte-locked too.
	data.Origin = [3]int32{-3, 1, 7}
	data.UserData = []byte("golden-structure")
	data.BlockEntities = append(data.BlockEntities, StructureBlockEntity{
		Pos:  [3]int32{1, 2, 3},
		Data: map[string]any{"id": "minecraft:chest", "CustomName": "golden"},
	})
	data.Entities = append(data.Entities, map[string]any{
		"identifier": "minecraft:cow", "UniqueID": int64(11),
		"Pos": []any{float32(1.5), float32(2), float32(3.5)},
	})
	return data
}

// goldenStructureCollections byte-locks §6's ordering (block entities by y, z, x;
// entities by encoded NBT). Block entities are supplied reversed, and three distinct
// entities suffice, so a writer that does not impose the order fails.
func goldenStructureCollections(t *testing.T, reg world.BlockRegistry) *StructureData {
	t.Helper()
	data := goldenStructure(t, reg)
	data.UserData = []byte("golden-structure-collections")
	// Order is (y, z, x), and each key decides one adjacent pair.
	data.BlockEntities = []StructureBlockEntity{
		{Pos: [3]int32{4, 2, 5}, Data: map[string]any{"id": "minecraft:hopper"}},
		{Pos: [3]int32{1, 2, 5}, Data: map[string]any{"id": "minecraft:barrel"}},
		{Pos: [3]int32{1, 2, 3}, Data: map[string]any{"id": "minecraft:chest", "CustomName": "golden"}},
		{Pos: [3]int32{1, 0, 3}, Data: map[string]any{"id": "minecraft:furnace"}},
	}
	data.Entities = []map[string]any{
		{"identifier": "minecraft:zombie", "UniqueID": int64(13),
			"Pos": []any{float32(9.5), float32(1), float32(2.5)}},
		{"identifier": "minecraft:pig", "UniqueID": int64(12),
			"Pos": []any{float32(5.5), float32(0), float32(6.5)}},
		{"identifier": "minecraft:cow", "UniqueID": int64(11),
			"Pos": []any{float32(1.5), float32(2), float32(3.5)}},
	}
	return data
}

// TestGoldenFormatReadable checks that the current decoder still reads the
// stored files: the direction that matters for worlds already on disk.
func TestGoldenFormatReadable(t *testing.T) {
	reg := testRegistry(t)
	for _, v := range goldenVariants {
		t.Run(v.name, func(t *testing.T) {
			path := filepath.Join(goldenDir, "golden_"+v.name+".pile")
			file, err := os.ReadFile(path)
			if err != nil {
				t.Skipf("no golden file yet: %v", err)
			}
			d, err := ReadWorld(file, reg)
			if err != nil {
				t.Fatalf("the current decoder cannot read %s: %v", path, err)
			}
			if len(d.Columns) != 2 {
				t.Fatalf("golden columns = %d, want 2", len(d.Columns))
			}
			if string(d.UserData) != "golden-user-data" {
				t.Fatalf("golden user data = %q", d.UserData)
			}
			build := v.world
			if build == nil {
				build = goldenWorld
			}
			want := build(t, reg)
			if !bytes.Equal(d.Settings, want.Settings) {
				t.Fatalf("golden metadata changed: settings %x, want %x", d.Settings, want.Settings)
			}
			if v.opts.SkipBiomes {
				return // biome comparison would fail by design
			}
			canonicaliseColumns(want)
			byPos := map[[2]int32]Column{}
			for _, c := range d.Columns {
				byPos[[2]int32{c.X, c.Z}] = c
			}
			for _, w := range want.Columns {
				g, ok := byPos[[2]int32{w.X, w.Z}]
				if !ok {
					t.Fatalf("golden file lost column (%d,%d)", w.X, w.Z)
				}
				compareColumns(t, w, g)
			}
		})
	}

	// The dense fixture must still reach the paths it exists for.
	t.Run("dense_still_dense", func(t *testing.T) {
		file, err := os.ReadFile(filepath.Join(goldenDir, "golden_world_dense.pile"))
		if err != nil {
			t.Skipf("no dense golden yet: %v", err)
		}
		d, err := ReadWorld(file, reg)
		if err != nil {
			t.Fatal(err)
		}
		c := d.Columns[0]
		if got := c.Col.Chunk.Range(); got != denseRange {
			t.Fatalf("dense range = %v, want %v", got, denseRange)
		}
		if len(c.UnknownStates) != denseStates {
			t.Fatalf("dense preserved states = %d, want %d", len(c.UnknownStates), denseStates)
		}
		wide, deep := 0, 0
		for _, sub := range c.Col.Chunk.Sub() {
			for _, st := range sub.Layers() {
				if st.Palette().Len() > 256 {
					wide++
				}
			}
			if len(sub.Layers()) > 2 {
				deep++
			}
		}
		if wide == 0 {
			t.Fatal("dense golden no longer has a section palette past 256 entries: the two-byte index path is uncovered")
		}
		if deep == 0 {
			t.Fatal("dense golden no longer has a section past two layers")
		}
	})

	// The property fixture is the only golden with two properties on one state.
	t.Run("props_still_multi", func(t *testing.T) {
		file, err := os.ReadFile(filepath.Join(goldenDir, "golden_world_props.pile"))
		if err != nil {
			t.Skipf("no property golden yet: %v", err)
		}
		d, err := ReadWorld(file, reg)
		if err != nil {
			t.Fatal(err)
		}
		multi, widest := 0, 0
		for _, c := range d.Columns {
			for _, st := range c.UnknownStates {
				if len(st.Properties) >= 2 {
					multi++
				}
				widest = max(widest, len(st.Properties))
			}
		}
		if multi < 2 || widest < 4 {
			t.Fatalf("property golden has %d states with two or more properties (widest %d): "+
				"the canonical order of property keys is no longer byte-locked by any golden",
				multi, widest)
		}
	})

	t.Run("structure", func(t *testing.T) {
		file, err := os.ReadFile(filepath.Join(goldenDir, "golden_structure.pile"))
		if err != nil {
			t.Skipf("no golden structure yet: %v", err)
		}
		s, err := ReadStructure(file, reg)
		if err != nil {
			t.Fatalf("the current decoder cannot read the golden structure: %v", err)
		}
		if s.Size != [3]int32{20, 5, 18} || string(s.UserData) != "golden-structure" {
			t.Fatalf("golden structure changed: %v %q", s.Size, s.UserData)
		}
		if s.Origin != [3]int32{-3, 1, 7} {
			t.Fatalf("golden structure origin = %v", s.Origin)
		}
		if len(s.BlockEntities) != 1 || len(s.Entities) != 1 {
			t.Fatalf("golden structure contents: %d block entities, %d entities",
				len(s.BlockEntities), len(s.Entities))
		}
	})

	// The collection fixture needs several of each to have an order.
	t.Run("structure_collections", func(t *testing.T) {
		file, err := os.ReadFile(filepath.Join(goldenDir, "golden_structure_collections.pile"))
		if err != nil {
			t.Skipf("no collection structure golden yet: %v", err)
		}
		s, err := ReadStructure(file, reg)
		if err != nil {
			t.Fatalf("the current decoder cannot read the collection structure: %v", err)
		}
		if len(s.BlockEntities) < 4 || len(s.Entities) < 3 {
			t.Fatalf("collection structure holds %d block entities and %d entities: "+
				"§6's collection order is no longer byte-locked by any golden",
				len(s.BlockEntities), len(s.Entities))
		}
		// The order the file was written in, read back: y, then z, then x.
		for i := 1; i < len(s.BlockEntities); i++ {
			a, b := s.BlockEntities[i-1].Pos, s.BlockEntities[i].Pos
			if !(a[1] < b[1] ||
				(a[1] == b[1] && a[2] < b[2]) ||
				(a[1] == b[1] && a[2] == b[2] && a[0] < b[0])) {
				t.Fatalf("collection structure block entities are not in (y,z,x) order: %v then %v", a, b)
			}
		}
	})

	t.Run("indexed_compact", func(t *testing.T) {
		src := filepath.Join(goldenDir, "golden_indexed_compact.pile")
		file, err := os.ReadFile(src)
		if err != nil {
			t.Skipf("no compacted golden yet: %v", err)
		}
		path := filepath.Join(t.TempDir(), "compact.pile")
		if err := os.WriteFile(path, file, 0o644); err != nil {
			t.Fatal(err)
		}
		w, err := OpenIndexed(path, reg, true)
		if err != nil {
			t.Fatalf("the current decoder cannot read the compacted golden: %v", err)
		}
		defer w.Close()
		if w.Recovered() {
			t.Fatal("compacted golden reports recovery")
		}
		if !w.HasDict() {
			t.Fatal("compacted golden lost its shared dictionary")
		}
		if w.ChunkCount() != 24 {
			t.Fatalf("compacted golden holds %d chunks, want 24", w.ChunkCount())
		}
		for _, k := range w.Positions() {
			if _, err := w.Column(k[0], k[1]); err != nil {
				t.Fatalf("compacted golden column (%d,%d): %v", k[0], k[1], err)
			}
		}
	})

	t.Run("structure_zstd", func(t *testing.T) {
		file, err := os.ReadFile(filepath.Join(goldenDir, "golden_structure_zstd.pile"))
		if err != nil {
			t.Skipf("no compressed structure golden yet: %v", err)
		}
		if _, err := ReadStructure(file, reg); err != nil {
			t.Fatalf("the current decoder cannot read the compressed structure golden: %v", err)
		}
	})

	for _, name := range []string{"indexed", "indexed_zstd"} {
		t.Run(name, func(t *testing.T) {
			file, err := os.ReadFile(filepath.Join(goldenDir, "golden_"+name+".pile"))
			if err != nil {
				t.Skipf("no golden indexed world yet: %v", err)
			}
			path := filepath.Join(t.TempDir(), "indexed.pile")
			if err := os.WriteFile(path, file, 0o644); err != nil {
				t.Fatal(err)
			}
			w, err := OpenIndexed(path, reg, true)
			if err != nil {
				t.Fatalf("the current decoder cannot read the golden indexed world: %v", err)
			}
			defer w.Close()
			if w.Recovered() {
				t.Fatal("golden indexed world reports recovery: its newest checkpoint is not intact")
			}
			if w.ChunkCount() != 2 {
				t.Fatalf("golden indexed chunks = %d, want 2", w.ChunkCount())
			}
			want := goldenWorld(t, reg)
			canonicaliseColumns(want)
			_, userData := w.Meta()
			if !bytes.Equal(userData, want.UserData) {
				t.Fatal("golden indexed world lost its metadata")
			}
			for _, c := range want.Columns {
				got, err := w.Column(c.X, c.Z)
				if err != nil {
					t.Fatalf("golden indexed column (%d,%d): %v", c.X, c.Z, err)
				}
				compareColumns(t, c, got)
			}
		})
	}

	// The torn fixture must fall back to the previous generation on open.
	t.Run("indexed_torn", func(t *testing.T) {
		file, err := os.ReadFile(filepath.Join(goldenDir, "golden_indexed_torn.pile"))
		if err != nil {
			t.Skipf("no torn golden yet: %v", err)
		}
		path := filepath.Join(t.TempDir(), "torn.pile")
		if err := os.WriteFile(path, file, 0o644); err != nil {
			t.Fatal(err)
		}
		w, err := OpenIndexed(path, reg, true)
		if err != nil {
			t.Fatalf("a torn indexed world must recover, not fail: %v", err)
		}
		defer w.Close()
		if !w.Recovered() {
			t.Fatal("torn golden opened without reporting recovery: the damaged checkpoint was accepted")
		}
		if w.ChunkCount() != 2 {
			t.Fatalf("recovered chunks = %d, want 2", w.ChunkCount())
		}
		want := goldenWorld(t, reg)
		canonicaliseColumns(want)
		for _, c := range want.Columns {
			got, err := w.Column(c.X, c.Z)
			if err != nil {
				t.Fatalf("recovered column (%d,%d): %v", c.X, c.Z, err)
			}
			compareColumns(t, c, got)
		}
	})
}

// canonicaliseColumns applies the encoder's collection ordering to reference
// content so it can be compared with decoded output.
func canonicaliseColumns(d *WorldData) {
	for _, c := range d.Columns {
		slices.SortStableFunc(c.Col.BlockEntities, func(a, b chunk.BlockEntity) int {
			return comparePos(a.Pos, b.Pos)
		})
		slices.SortStableFunc(c.Col.Entities, func(a, b chunk.Entity) int {
			return cmp.Compare(a.ID, b.ID)
		})
		slices.SortStableFunc(c.Col.ScheduledBlocks, func(a, b chunk.ScheduledBlockUpdate) int {
			if v := comparePos(a.Pos, b.Pos); v != 0 {
				return v
			}
			return cmp.Compare(a.Tick, b.Tick)
		})
	}
}

// TestUncoveredOptionPaths locks what cannot be golden: worker count must not move a
// byte, and multi-threaded zstd may move bytes but not content.
func TestUncoveredOptionPaths(t *testing.T) {
	reg := testRegistry(t)
	write := func(o Options) []byte {
		var buf bytes.Buffer
		if err := WriteWorld(&buf, goldenWorld(t, reg), reg, o); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	// Worker count is a scheduling detail, never a content one.
	base := write(Options{Compression: CompressionBest})
	if serial := write(Options{Compression: CompressionBest, Workers: 1}); !bytes.Equal(base, serial) {
		t.Fatalf("Workers=1 produced %d bytes, parallel produced %d: worker count must not affect output",
			len(serial), len(base))
	}

	// Multi-threaded zstd frames legitimately differ, so only the decoded
	// content is pinned.
	fast := write(Options{Compression: CompressionBest, FastCompression: true})
	wantHash, err := ContentHash(base, reg)
	if err != nil {
		t.Fatal(err)
	}
	gotHash, err := ContentHash(fast, reg)
	if err != nil {
		t.Fatal(err)
	}
	if gotHash != wantHash {
		t.Fatalf("FastCompression changed content hash: %016x, want %016x", gotHash, wantHash)
	}
	d, err := ReadWorld(fast, reg)
	if err != nil {
		t.Fatalf("FastCompression output does not decode: %v", err)
	}
	want := goldenWorld(t, reg)
	canonicaliseColumns(want)
	byPos := map[[2]int32]Column{}
	for _, c := range d.Columns {
		byPos[[2]int32{c.X, c.Z}] = c
	}
	for _, w := range want.Columns {
		g, ok := byPos[[2]int32{w.X, w.Z}]
		if !ok {
			t.Fatalf("FastCompression output lost column (%d,%d)", w.X, w.Z)
		}
		compareColumns(t, w, g)
	}
}

// reanchorBEs moves block entities into the column at (cx, cz), which the writer
// requires.
func reanchorBEs(bes []chunk.BlockEntity, cx, cz int32) []chunk.BlockEntity {
	if len(bes) == 0 {
		return bes
	}
	out := make([]chunk.BlockEntity, len(bes))
	for i, be := range bes {
		p := be.Pos
		out[i] = chunk.BlockEntity{
			Pos:  cube.Pos{int(cx)*16 + (p.X() & 15), p.Y(), int(cz)*16 + (p.Z() & 15)},
			Data: be.Data,
		}
	}
	return out
}

// reanchorTicks does for scheduled updates what reanchorBEs does for block
// entities: their positions are packed the same way and refused the same way.
func reanchorTicks(ts []chunk.ScheduledBlockUpdate, cx, cz int32) []chunk.ScheduledBlockUpdate {
	if len(ts) == 0 {
		return ts
	}
	out := make([]chunk.ScheduledBlockUpdate, len(ts))
	for i, t := range ts {
		p := t.Pos
		out[i] = t
		out[i].Pos = cube.Pos{int(cx)*16 + (p.X() & 15), p.Y(), int(cz)*16 + (p.Z() & 15)}
	}
	return out
}
