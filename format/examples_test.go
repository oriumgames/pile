package format_test

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/klauspost/compress/zstd"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/store"
)

// The files in testdata show programmers who write their own reader what files
// look like and what they hold. go test ./format -run Examples -update makes
// them again.
var update = flag.Bool("update", false, "write the example files")

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// read is what a file holds.
type read struct {
	world  *format.World
	groups []*format.Group
}

// readFile reads all of a file.
func readFile(b []byte, reg *format.Registry) (*read, error) {
	f, err := store.OpenBytes(b, format.Limits{})
	if err != nil {
		return nil, err
	}
	structure := f.Kind == store.Structure
	r := &read{}
	if r.world, err = format.DecodeWorld(f.WorldData, f.Compressed, structure, format.Limits{}); err != nil {
		return nil, err
	}
	for _, g := range f.Groups {
		stored, compressed, err := g.Read()
		if err != nil {
			return nil, err
		}
		d, err := format.DecodeGroup(stored, compressed, structure, reg, format.Limits{})
		if err != nil {
			return nil, err
		}
		for _, c := range d.Chunks {
			for _, e := range c.BlockEntities {
				if _, err := format.UnmarshalNBT(e.NBT); err != nil {
					return nil, err
				}
			}
			for _, e := range c.Entities {
				if _, err := format.UnmarshalNBT(e.NBT); err != nil {
					return nil, err
				}
			}
			if s := r.world.Structure; s != nil && (c.Sections != s.Sections() || c.X<<4 >= s.Size[0] || c.Z<<4 >= s.Size[2]) {
				return nil, fmt.Errorf("%w: a chunk outside of the structure", format.ErrCorrupt)
			}
		}
		if !f.Single {
			var listed [][2]int32
			for _, c := range g.Cells {
				c.Each(func(x, z int32) { listed = append(listed, [2]int32{x, z}) })
			}
			d.Chunks = slices.DeleteFunc(d.Chunks, func(c *format.Chunk) bool { return !slices.Contains(listed, [2]int32{c.X, c.Z}) })
			if len(d.Chunks) != len(listed) || d.Dimension != g.Dimension {
				return nil, fmt.Errorf("%w: a group that does not match the list", format.ErrCorrupt)
			}
		}
		r.groups = append(r.groups, d)
	}
	return r, nil
}

type object = map[string]any

// runs shortens equal values that follow each other to pairs of value and count.
func runs(n int, at func(i int) string) (out []any) {
	for i := 0; i < n; {
		j := i
		for j < n && at(j) == at(i) {
			j++
		}
		out = append(out, []any{at(i), j - i})
		i = j
	}
	return out
}

func stateText(s *format.State, version int32) string {
	if s == format.Nothing {
		return "nothing"
	}
	var props []string
	for _, k := range slices.Sorted(maps.Keys(s.Properties)) {
		switch v := s.Properties[k].(type) {
		case uint8:
			props = append(props, fmt.Sprintf("%s=%db", k, v))
		case string:
			props = append(props, fmt.Sprintf("%s=%q", k, v))
		default:
			props = append(props, fmt.Sprintf("%s=%d", k, v))
		}
	}
	text := s.Name
	if len(props) > 0 {
		text += "[" + strings.Join(props, ",") + "]"
	}
	if s.Version != version && !s.IsAir() {
		text += fmt.Sprintf("@%d", s.Version)
	}
	return text
}

func valueJSON(v any) any {
	switch v := v.(type) {
	case int64:
		return object{"integer": fmt.Sprint(v)}
	case uint64:
		return object{"unsigned": fmt.Sprint(v)}
	case []byte:
		return object{"bytes": hex.EncodeToString(v)}
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = valueJSON(e)
		}
		return out
	case map[string]any:
		out := object{}
		for k, e := range v {
			out[k] = valueJSON(e)
		}
		return object{"map": out}
	case format.Pos:
		return object{"position": v}
	case format.Block:
		return object{"block": v}
	case format.Box:
		return object{"box": []any{v.Min, v.Max}}
	case format.Facing:
		return object{"facing": v}
	case format.Vector:
		return object{"vector": v}
	}
	return v
}

// describe returns the content of a file as testdata/readme.md describes it.
func describe(r *read, reg *format.Registry) []byte {
	w := r.world
	out := object{"userData": hex.EncodeToString(w.UserData)}
	if s := w.Structure; s != nil {
		out["structure"] = object{"size": s.Size, "origin": s.Origin}
	} else {
		s, c := w.Settings, w.Clock
		out["settings"] = object{
			"name": s.Name, "spawn": s.Spawn, "timePasses": s.TimeCycle, "weatherChanges": s.WeatherCycle,
			"sleepTicks": s.RequiredSleepTicks, "gameMode": s.GameMode, "difficulty": s.Difficulty, "tickRange": s.TickRange,
		}
		out["clock"] = object{
			"time": c.Time, "tick": c.Tick, "rainTicks": c.RainTime, "thunderTicks": c.ThunderTime,
			"raining": c.Raining, "thundering": c.Thundering,
		}
	}
	name := func(dim string) string {
		if dim == format.Overworld {
			return ""
		}
		return dim
	}
	markers := []any{}
	for _, m := range w.Markers {
		markers = append(markers, object{"name": m.Name, "dimension": name(m.Dimension), "value": valueJSON(m.Value)})
	}
	out["markers"] = markers
	unknown := []any{}
	for _, e := range w.Extra {
		unknown = append(unknown, object{"type": e.Type, "content": hex.EncodeToString(e.Data)})
	}
	out["unknownParts"] = unknown
	type entry struct {
		dim   string
		c     *format.Chunk
		value object
	}
	var entries []entry
	for _, g := range r.groups {
		for _, c := range g.Chunks {
			blocks, biomes, bes, ents, ups := []any{}, []any{}, []any{}, []any{}, []any{}
			for _, s := range c.Blocks.Storages {
				blocks = append(blocks, object{"section": s.Section, "layer": s.Layer, "states": runs(4096, func(i int) string {
					return stateText(c.Block(uint8(i>>8), s.Section<<4|i&15, uint8(i>>4&15), s.Layer, reg), g.BlockVersion)
				})})
			}
			if w.Structure == nil {
				e := must(format.Edit(c, false, reg))
				for s := range c.Sections {
					biomes = append(biomes, runs(4096, func(i int) string {
						if b := e.Biome(uint8(i>>8), (c.MinSection+s)<<4|i&15, uint8(i>>4&15)); b != nil {
							return b.Name
						}
						return "minecraft:plains"
					}))
				}
			}
			for _, e := range c.BlockEntities {
				bes = append(bes, object{"position": []any{e.X, e.Y, e.Z}, "nbt": hex.EncodeToString(e.NBT)})
			}
			for _, e := range c.Entities {
				ents = append(ents, object{"id": fmt.Sprint(e.ID), "nbt": hex.EncodeToString(e.NBT)})
			}
			for _, u := range c.Updates {
				ups = append(ups, object{"position": []any{u.X, u.Y, u.Z}, "state": stateText(u.State, g.BlockVersion), "ticks": u.Tick - c.Tick})
			}
			entries = append(entries, entry{name(g.Dimension), c, object{
				"dimension": name(g.Dimension), "x": c.X, "z": c.Z, "lowestSection": c.MinSection, "sections": c.Sections,
				"blockVersion": g.BlockVersion, "clock": c.Tick, "legacyStates": c.LegacyStates, "userData": hex.EncodeToString(c.UserData),
				"blocks": blocks, "biomes": biomes, "blockEntities": bes, "entities": ents, "updates": ups,
			}})
		}
	}
	slices.SortFunc(entries, func(a, b entry) int {
		if a.dim != b.dim {
			return strings.Compare(a.dim, b.dim)
		}
		if a.c.X != b.c.X {
			return int(a.c.X) - int(b.c.X)
		}
		return int(a.c.Z) - int(b.c.Z)
	})
	chunks := []any{}
	for _, e := range entries {
		chunks = append(chunks, e.value)
	}
	out["chunks"] = chunks
	// Indented down to single chunks, so that changes are easy to see.
	var b bytes.Buffer
	b.WriteString("{\n")
	for i, k := range slices.Sorted(maps.Keys(out)) {
		if i > 0 {
			b.WriteString(",\n")
		}
		if l, ok := out[k].([]any); ok && len(l) > 0 {
			fmt.Fprintf(&b, "%q: [\n", k)
			for j, e := range l {
				if j > 0 {
					b.WriteString(",\n")
				}
				b.Write(must(json.Marshal(e)))
			}
			b.WriteString("\n]")
			continue
		}
		fmt.Fprintf(&b, "%q: %s", k, must(json.Marshal(out[k])))
	}
	b.WriteString("\n}\n")
	return b.Bytes()
}

func TestExamples(t *testing.T) {
	reg := format.NewRegistry(nil)
	if *update {
		for name, b := range validFiles(t) {
			check(t, os.WriteFile(filepath.Join("testdata", name+".pile"), b, 0o644))
			r, err := readFile(b, reg)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			check(t, os.WriteFile(filepath.Join("testdata", name+".json"), describe(r, reg), 0o644))
		}
		for name, b := range invalidFiles(t) {
			check(t, os.WriteFile(filepath.Join("testdata", "invalid", name+".pile"), b, 0o644))
		}
	}
	files := must(filepath.Glob("testdata/*.pile"))
	if len(files) != len(validFiles(t)) {
		t.Fatalf("%d example files", len(files))
	}
	for _, file := range files {
		r, err := readFile(must(os.ReadFile(file)), reg)
		if err != nil {
			t.Errorf("%s: %v", file, err)
			continue
		}
		if want := must(os.ReadFile(strings.TrimSuffix(file, ".pile") + ".json")); !bytes.Equal(describe(r, reg), want) {
			t.Errorf("%s does not hold what its JSON file says", file)
		}
	}
	bad := must(filepath.Glob("testdata/invalid/*.pile"))
	if len(bad) != len(invalidFiles(t)) {
		t.Fatalf("%d broken files", len(bad))
	}
	for _, file := range bad {
		_, err := readFile(must(os.ReadFile(file)), reg)
		want := format.ErrCorrupt
		if strings.Contains(file, "newer_") {
			want = format.ErrUnsupported
		}
		if !errors.Is(err, want) {
			t.Errorf("%s: %v", file, err)
		} else if testing.Verbose() {
			t.Logf("%s: %v", filepath.Base(file), err)
		}
	}
}

// commit writes a save to memory or to path.
func commit(t testing.TB, w *store.Writer, world *format.World, groups ...[]*format.Chunk) *store.File {
	t.Helper()
	for i, g := range groups {
		dim := format.Overworld
		if world.Structure != nil {
			dim = ""
		} else if i > 0 {
			dim = "nether"
		}
		stored, compressed, err := format.EncodeGroup(dim, g, format.CompressionBest)
		check(t, err)
		var at [][2]int32
		for _, c := range g {
			at = append(at, [2]int32{c.X, c.Z})
		}
		check(t, w.Add(stored, compressed, dim, format.CellsOf(at)))
	}
	stored, compressed, err := format.EncodeWorld(world, format.CompressionBest)
	check(t, err)
	check(t, w.Prepare(stored, compressed))
	f, err := w.Commit()
	check(t, err)
	return f
}

func exampleWorld() *format.World {
	return &format.World{Settings: format.Settings{
		Name: "Example", Spawn: [3]int32{8, 65, -8}, TimeCycle: true, RequiredSleepTicks: 100, GameMode: 1, Difficulty: 2, TickRange: 6,
	}}
}

// exampleChunk returns a chunk with something of everything.
func exampleChunk(x, z int32, min, sections int, reg *format.Registry) *format.Chunk {
	e := format.NewEditor(x, z, min, sections, reg)
	stone, stairs := must(reg.State("minecraft:stone", nil, 0)), must(reg.State("minecraft:oak_stairs", map[string]any{"weirdo_direction": int32(2), "upside_down_bit": uint8(1)}, 0))
	water, wall := must(reg.State("minecraft:water", map[string]any{"liquid_depth": int32(0)}, 0)), must(reg.State("example:wall", map[string]any{"kind": "tall", "at": int32(-1)}, 0))
	lo := min << 4
	for i := range 256 {
		bx, bz := uint8(i>>4), uint8(i&15)
		for y := lo; y < lo+16+max(0, i-250); y++ {
			e.SetBlock(bx, y, bz, 0, stone)
		}
		for y := lo; y < (min+sections)<<4; y++ {
			b := "minecraft:plains"
			if y >= lo+16 && y < lo+48 && (bx > 7 || bx == 3 && y&15 == 2) {
				b = "minecraft:desert"
			}
			e.SetBiome(bx, y, bz, reg.Biome(b))
		}
	}
	e.SetBlock(3, lo+20, 4, 0, stairs)
	e.SetBlock(3, lo+20, 4, 1, water)
	e.SetBlock(5, lo+20, 4, 0, wall)
	e.SetBlockEntity(1, lo+17, 2, map[string]any{"id": "Sign", "Text": "h\u00ed", "list": []any{int16(1), int16(2)}})
	e.SetBlockEntity(0, lo+17, 3, map[string]any{"id": "Chest", "Items": []any{}, "uuid": [4]int32{1, 2, 3, 4}})
	e.AddEntity(-5, map[string]any{"identifier": "minecraft:cow", "Pos": []any{float32(x*16) + 1.5, float32(lo), float32(z*16) + 2.5}})
	e.AddEntity(7, map[string]any{"identifier": "minecraft:pig", "Pos": []any{float32(x*16) + 3, float32(lo), float32(z * 16)}, "ints": []int32{1, 2}})
	c := e.Edited()
	c.Tick, c.UserData = 5000, []byte("note")
	c.Updates = []format.Update{{X: 3, Y: int32(lo + 20), Z: 4, Tick: 5005, State: water}, {X: 9, Y: int32(lo), Z: 9, Tick: 4990, State: must(reg.State("example:only_here", nil, 0))}}
	return must(e.Chunk())
}

func exampleMarkers(dim string) []format.Marker {
	return []format.Marker{
		{Name: "spawn", Dimension: dim, Value: map[string]any{"at": format.Pos{0.5, 65, -0.5}, "look": format.Facing{90, -10}, "team": "red"}},
		{Name: "spawn", Dimension: dim, Value: format.Block{1, 2, -3}},
		{Name: "all", Dimension: dim, Value: []any{
			nil, false, true, int64(-300), uint64(1 << 63), 1.25, "", "text", []byte{}, []byte{0, 255}, []any{}, map[string]any{},
			format.Box{Min: format.Block{-1, 0, -1}, Max: format.Block{1, 0, 5}}, format.Vector{0, -0.5, 2},
		}},
	}
}

func validFiles(t testing.TB) map[string][]byte {
	reg := format.NewRegistry(nil)
	files := map[string][]byte{}
	mem := func(kind uint8) *store.Writer { return must(store.Create("", kind)) }

	files["empty"] = commit(t, mem(store.World), exampleWorld()).Bytes()

	w := exampleWorld()
	w.Clock = format.Clock{Time: 6000, Tick: 123456, RainTime: 20, ThunderTime: -1, Thundering: true}
	w.UserData = []byte{0, 1, 2}
	w.Markers = append(exampleMarkers(format.Overworld), format.Marker{Name: "portal", Dimension: "nether", Value: format.Pos{1, 2, 3}})
	files["world"] = commit(t, mem(store.World), w,
		[]*format.Chunk{exampleChunk(-1, -1, -4, 24, reg), exampleChunk(0, 0, -4, 24, reg), must(format.NewEditor(1, 0, -4, 24, reg).Chunk()), exampleChunk(0, 1, -4, 24, reg)},
		[]*format.Chunk{exampleChunk(1<<27-1, -1<<27, 0, 8, reg)}).Bytes()

	// Many states and biomes, on several layers.
	e := format.NewEditor(2, 3, 0, 4, reg)
	for i := range 4096 * 4 {
		x, y, z := uint8(i>>8&15), i>>12<<4|i&15, uint8(i>>4&15)
		e.SetBlock(x, y, z, uint8(i>>13), must(reg.State("example:many", map[string]any{"n": int32(i / 25)}, 0)))
		e.SetBiome(x, y, z, reg.Biome(fmt.Sprintf("example:b%d", int(x)/4)))
	}
	files["many_states"] = commit(t, mem(store.World), exampleWorld(), []*format.Chunk{must(e.Chunk())}).Bytes()

	// Two saves: one chunk changed and one deleted in the second.
	path := filepath.Join(t.TempDir(), "w.pile")
	f := commit(t, must(store.Create(path, store.World)), exampleWorld(), []*format.Chunk{exampleChunk(0, 0, -4, 24, reg), exampleChunk(1, 0, -4, 24, reg), exampleChunk(0, 1, -4, 24, reg)})
	a, err := f.Append()
	check(t, err)
	g := f.Groups[0]
	g.Chunks = 3
	check(t, a.Keep(g, format.Overworld, format.CellsOf([][2]int32{{0, 0}})))
	e = must(format.Edit(exampleChunk(1, 0, -4, 24, reg), false, reg))
	e.SetBlock(0, 0, 0, 0, must(reg.State("minecraft:gold_block", nil, 0)))
	f = commit(t, a, exampleWorld(), []*format.Chunk{must(e.Chunk())})
	check(t, f.Close())
	files["two_saves"] = must(os.ReadFile(path))
	files["unfinished_save"] = slices.Concat(files["two_saves"], files["two_saves"][8:600])

	s := &format.World{Structure: &format.StructureInfo{Size: [3]int32{20, 17, 5}, Origin: [3]int32{-10, 0, -2}}, Markers: exampleMarkers("")}
	left, right := format.NewStructureEditor(0, 0, 2, reg), format.NewStructureEditor(1, 0, 2, reg)
	for x := range 16 {
		for z := range 5 {
			for y := range 17 {
				left.SetBlock(uint8(x), y, uint8(z), 0, []*format.State{format.Nothing, reg.Air(), must(reg.State("minecraft:oak_log", map[string]any{"pillar_axis": "z"}, 0))}[(x+y+z)%3])
			}
		}
	}
	left.SetBlockEntity(1, 0, 1, map[string]any{"id": "Chest"})
	right.SetBlock(3, 16, 4, 0, format.Nothing)
	right.AddEntity(1, map[string]any{"identifier": "minecraft:cow", "Pos": []any{float32(17), float32(1), float32(1)}})
	files["structure"] = commit(t, mem(store.Structure), s, []*format.Chunk{must(left.Chunk()), must(right.Chunk())}).Bytes()

	p := smallest()
	files["smallest"] = p.file()
	// What a later version might write, and what pile itself does not write.
	p = smallest()
	p.world = append(p.world, 50*2, 2, 'h', 'i')
	p.sections = append(p.sections, 60*2, 1, 7)
	p.states = [][]byte{state("minecraft:stone", nil), state("minecraft:stone", nil), state("example:a", nil), state("example:unused", nil)}
	p.versions = []byte{2, 1, 1, 0, 20, 1, 1, 0x21, 0x3c, 20, 1}
	p.blocks[7], p.blocks[8] = 1, 2
	p.compress = func(b []byte) []byte {
		enc := must(zstd.NewWriter(nil, zstd.WithEncoderCRC(true), zstd.WithSingleSegment(true)))
		return enc.EncodeAll(b[10:], enc.EncodeAll(b[:10], nil))
	}
	files["unusual"] = p.file()
	return files
}

// parts are the pieces of a small file put together by hand, without the code
// under test.
type parts struct {
	header   []byte
	world    []byte
	head     []byte // of the group, up to the block palette
	states   [][]byte
	versions []byte
	biomes   []byte
	storages []byte
	tags     []byte
	sections []byte
	blocks   []byte
	list     []byte // body; nil for none
	group    []byte // instead of the pieces above
	compress func([]byte) []byte
	frame    func(typ byte, frame []byte) // changes a finished frame
}

func uv(v uint64) []byte { return binary.AppendUvarint(nil, v) }
func text(s string) []byte {
	return append(uv(uint64(len(s))), s...)
}

func state(name string, props []byte) []byte {
	if props == nil {
		props = []byte{0}
	}
	return append(text(name), props...)
}

var settings = slices.Concat([]byte{1 * 2, 9}, text(""), []byte{0, 0, 0, 0, 0, 0, 0, 0})

// smallest is a world of one chunk with one section of stone and one block of
// air in it.
func smallest() *parts {
	p := &parts{
		header:   []byte{'P', 'I', 'L', 'E', 3, 0, 0, 0},
		world:    slices.Clone(settings),
		head:     []byte{0x21, 0x3c, 21, 1, 0, 0, 1, 1, 0, 0},
		states:   [][]byte{state("minecraft:stone", nil), state("minecraft:air", nil)},
		versions: []byte{0},
		biomes:   []byte{0},
		storages: []byte{1, 1},
		blocks:   make([]byte, 4096),
	}
	p.blocks[4095] = 1
	return p
}

func (p *parts) body() []byte {
	if p.group != nil {
		return p.group
	}
	return slices.Concat(p.head, uv(uint64(len(p.states))), slices.Concat(p.states...), p.versions, p.biomes, p.storages, p.tags, p.sections, p.blocks)
}

func (p *parts) file() []byte {
	b := slices.Clone(p.header)
	frame := func(typ byte, body []byte, compress bool) uint64 {
		at := len(b)
		f := []byte{0xAB, 0x50, typ, 0}
		if compress && p.compress != nil {
			f[3] = 1
			body = p.compress(body)
		}
		f = binary.LittleEndian.AppendUint32(f, uint32(len(body)))
		f = binary.LittleEndian.AppendUint64(f, xxhash.Sum64(slices.Concat(f, body)))
		f = append(f, body...)
		if p.frame != nil {
			p.frame(typ, f)
		}
		b = append(b, f...)
		return uint64(at)
	}
	frame(1, p.body(), true)
	list := uint64(0)
	if p.list != nil {
		list = frame(3, p.list, false)
	}
	world := frame(2, p.world, false)
	end := binary.LittleEndian.AppendUint64(nil, uint64(len(b)))
	end = binary.LittleEndian.AppendUint64(end, list)
	frame(4, binary.LittleEndian.AppendUint64(end, world), false)
	return b
}

// list returns a chunk list for the smallest world. change gets its numbers:
// dimensions, name, groups, gap, length (2 bytes), dimension, cells, chunks, x, z.
func (p *parts) withList(change func(l []byte) []byte) *parts {
	l := slices.Concat([]byte{1, 0, 1, 0}, uv(uint64(len(p.body()))), []byte{0, 1, 1, 0, 0}, []byte{1, 0, 0, 0, 0, 0, 0, 0})
	p.list = change(l)
	return p
}

func invalidFiles(t testing.TB) map[string][]byte {
	files := map[string][]byte{}
	add := func(name string, change func(p *parts)) {
		p := smallest()
		change(p)
		files[name] = p.file()
	}
	good := smallest().file()
	edit := func(name string, change func(b []byte) []byte) { files[name] = change(slices.Clone(good)) }

	edit("header_magic", func(b []byte) []byte { b[0] = 'p'; return b })
	edit("newer_version", func(b []byte) []byte { b[4] = 4; return b })
	edit("newer_kind", func(b []byte) []byte { b[6] = 2; return b })
	edit("only_header", func(b []byte) []byte { return b[:8] })
	edit("no_end_record", func(b []byte) []byte { return b[:len(b)-40] })
	edit("end_record_damaged", func(b []byte) []byte { b[len(b)-1] ^= 1; return b })
	later := validFiles(t)["two_saves"]
	later[len(later)-1] ^= 1
	files["end_record_of_a_later_save_damaged"] = later
	edit("newer_header_byte_7", func(b []byte) []byte { b[7] = 1; return b })
	add("frame_compression", func(p *parts) {
		p.compress = func(b []byte) []byte { return b }
		p.frame = func(typ byte, f []byte) {
			if typ == 1 {
				f[3] = 2
				binary.LittleEndian.PutUint64(f[8:], xxhash.Sum64(slices.Concat(f[:8], f[16:])))
			}
		}
	})
	add("compressed_skippable_frame", func(p *parts) {
		p.compress = func(b []byte) []byte {
			return append(must(zstd.NewWriter(nil)).EncodeAll(b, nil), 0x50, 0x2a, 0x4d, 0x18, 1, 0, 0, 0, 0)
		}
	})
	add("compressed_window", func(p *parts) {
		p.compress = func(b []byte) []byte {
			// The window descriptor says 16 MiB.
			out := append([]byte{0x28, 0xb5, 0x2f, 0xfd, 0x80, 14 << 3}, binary.LittleEndian.AppendUint32(nil, uint32(len(b)))...)
			return append(append(out, byte(len(b)<<3|1), byte(len(b)>>5), byte(len(b)>>13)), b...)
		}
	})
	edit("end_record_moved", func(b []byte) []byte {
		return append(b[:len(b)-40:len(b)-40], append(make([]byte, 3), b[len(b)-40:]...)...)
	})
	add("world_data_checksum", func(p *parts) {
		p.frame = func(typ byte, f []byte) {
			if typ == 2 {
				f[16] ^= 1
			}
		}
	})
	add("group_checksum", func(p *parts) {
		p.frame = func(typ byte, f []byte) {
			if typ == 1 {
				f[100] ^= 1
			}
		}
	})
	add("compressed_without_size", func(p *parts) {
		p.compress = func(b []byte) []byte {
			var out bytes.Buffer
			w := must(zstd.NewWriter(&out))
			_, _ = w.Write(b)
			_ = w.Flush()
			_ = w.Close()
			return out.Bytes()
		}
	})
	add("compressed_cut", func(p *parts) {
		p.compress = func(b []byte) []byte {
			b = must(zstd.NewWriter(nil)).EncodeAll(b, nil)
			return b[:len(b)-1]
		}
	})

	add("uvarint_too_long", func(p *parts) { p.versions = []byte{0x80, 0} })
	add("string_not_utf8", func(p *parts) { p.states[0] = state("a\xff", nil) })
	add("block_version_0", func(p *parts) { copy(p.head, []byte{0, 0, 0, 0}) })
	add("dimension_overworld", func(p *parts) { p.head = slices.Concat(p.head[:4], text("overworld"), p.head[5:]) })
	add("sections_0", func(p *parts) { p.head[6] = 0; p.storages = []byte{0}; p.blocks = nil })
	add("sections_too_low", func(p *parts) { p.head = slices.Concat(p.head[:5], uv(4097), p.head[6:]) })
	add("chunks_0", func(p *parts) { p.head = append(p.head[:7], 0); p.storages, p.blocks = nil, nil })
	add("chunks_out_of_order", func(p *parts) { p.head = append(p.head[:7], 2, 2, 0, 1, 0); p.storages = []byte{1, 1, 0} })
	add("chunk_twice", func(p *parts) { p.head = append(p.head[:7], 2, 0, 0, 0, 0); p.storages = []byte{1, 1, 0} })
	add("property_order", func(p *parts) { p.states[0] = state("a:b", []byte{2, 1, 'b', 0, 1, 1, 'a', 0, 1}) })
	add("property_type", func(p *parts) { p.states[0] = state("a:b", []byte{1, 1, 'a', 3, 1}) })
	add("state_twice", func(p *parts) { p.states[0] = state("minecraft:air", nil) })
	add("nothing_in_a_world", func(p *parts) { p.states[0] = state("", nil) })
	add("own_version_of_the_group", func(p *parts) { p.versions = []byte{1, 0, 0x21, 0x3c, 21, 1} })
	add("own_version_index", func(p *parts) { p.versions = []byte{1, 2, 0x21, 0x3c, 20, 1} })
	add("biome_without_namespace", func(p *parts) { p.biomes = append([]byte{1}, text("plains")...) })
	add("biome_twice", func(p *parts) {
		p.biomes = slices.Concat([]byte{2}, text("a:b"), text("a:b"))
		p.tags = []byte{0}
	})
	two := func(p *parts) { p.biomes = slices.Concat([]byte{2}, text("a:b"), text("a:c")) }
	add("biome_tag", func(p *parts) { two(p); p.tags = []byte{2} })
	add("biome_below_the_lowest", func(p *parts) { two(p); p.tags = []byte{254} })
	add("biome_index", func(p *parts) { two(p); p.tags = append([]byte{255}, make([]byte, 4096)...); p.tags[9] = 2 })
	add("highest_layer_empty", func(p *parts) { p.storages = []byte{2, 1, 0} })
	add("storage_padding", func(p *parts) { p.storages = []byte{1, 3} })
	add("block_index", func(p *parts) { p.blocks[77] = 2 })
	add("blocks_missing", func(p *parts) { p.blocks = p.blocks[:4000] })

	section := func(name string, typ byte, body ...byte) {
		add(name, func(p *parts) { p.sections = slices.Concat([]byte{typ}, uv(uint64(len(body))), body) })
	}
	section("newer_group_part", 7*2+1, 1)
	section("group_part_required", 5*2+1, 1, 'x')
	section("group_part_too_long", 5*2, 1, 'x', 'y')
	add("group_part_order", func(p *parts) { p.sections = []byte{8, 1, 2, 6, 1, 0} })
	nbt := []byte{10, 0, 0, 0}
	section("block_entity_outside", 1*2, append([]byte{1, 0, 32, 4}, nbt...)...)
	section("block_entity_order", 1*2, slices.Concat([]byte{2, 0x10, 0, 0x01, 0, 4, 4}, nbt, nbt)...)
	section("block_entity_twice", 1*2, slices.Concat([]byte{2, 0, 0, 0, 0, 4, 4}, nbt, nbt)...)
	section("entity_order", 2*2, slices.Concat([]byte{2}, []byte{1, 0, 0, 0, 0, 0, 0, 0}, bytes.Repeat([]byte{255}, 8), []byte{4, 4}, nbt, nbt)...)
	entity := func(name string, nbt ...byte) {
		section(name, 2*2, slices.Concat([]byte{1}, make([]byte, 8), uv(uint64(len(nbt))), nbt)...)
	}
	entity("nbt_root_name", 10, 1, 0, 'a', 0)
	entity("nbt_left_over", 10, 0, 0, 0, 0)
	entity("nbt_field_order", 10, 0, 0, 1, 1, 0, 'b', 0, 1, 1, 0, 'a', 0, 0)
	entity("nbt_field_twice", 10, 0, 0, 1, 1, 0, 'a', 0, 1, 1, 0, 'a', 0, 0)
	entity("nbt_empty_list", 10, 0, 0, 9, 1, 0, 'a', 3, 0, 0, 0, 0, 0)
	entity("nbt_list_of_end", 10, 0, 0, 9, 1, 0, 'a', 0, 1, 0, 0, 0, 0)
	entity("nbt_negative_count", 10, 0, 0, 7, 1, 0, 'a', 255, 255, 255, 255, 0)
	entity("nbt_tag", 10, 0, 0, 13, 1, 0, 'a', 0, 0)
	deep := bytes.Repeat([]byte{10, 0, 0}, 66)
	entity("nbt_level_65", append(deep, make([]byte, 66)...)...)
	section("update_state", 3*2, 1, 0, 0, 2, 0)
	section("update_twice", 3*2, 2, 0, 0, 0, 0, 0, 0, 0, 0)

	world := func(name string, body ...byte) { add(name, func(p *parts) { p.world = append(p.world, body...) }) }
	add("no_settings", func(p *parts) { p.world = nil })
	add("settings_flags", func(p *parts) { p.world[6] = 4 })
	world("world_part_order", 3*2, 1, 0, 2*2, 5, 0, 0, 0, 0, 1)
	world("newer_world_part", 9*2+1, 0)
	world("size_in_a_world", 5*2, 6, 1, 1, 1, 0, 0, 0)
	marker := func(name string, value ...byte) {
		b := append([]byte{1, 1, 'm', 0}, value...)
		world(name, slices.Concat([]byte{4 * 2}, uv(uint64(len(b))), b)...)
	}
	marker("marker_level_65", append(bytes.Repeat([]byte{8, 1}, 65), 0)...)
	marker("marker_value_type", 10)
	marker("marker_nan", 5, 0, 0, 0, 0, 0, 0, 0xf8, 0x7f)
	marker("marker_map_order", 9, 2, 1, 'b', 0, 1, 'a', 0)
	marker("marker_box", 18, 2, 0, 0, 0, 0, 0)
	world("marker_overworld", slices.Concat([]byte{4 * 2, 14, 1, 1, 'm'}, text("overworld"), []byte{0, 0})[:16]...)

	list := func(name string, change func(l []byte) []byte) { add(name, func(p *parts) { p.withList(change) }) }
	list("list_group_outside", func(l []byte) []byte { l[5]++; return l })
	list("list_length", func(l []byte) []byte { l[4]--; return l })
	list("list_dimension", func(l []byte) []byte { l[6] = 1; return l })
	list("list_no_cells", func(l []byte) []byte { l[7] = 0; return l[:9] })
	list("list_empty_cell", func(l []byte) []byte { l[11] = 0; return l })
	list("list_more_than_the_group", func(l []byte) []byte { l[11] = 3; return l })
	list("list_other_chunk", func(l []byte) []byte { l[11] = 2; return l })
	list("list_chunk_in_two_groups", func(l []byte) []byte {
		return slices.Concat([]byte{1, 0, 2, 0, 0}, l[4:6], []byte{1, 0, 0, 1, 1, 1, 1, 0, 0, 0, 0}, l[11:], l[11:])
	})
	list("list_cell_order", func(l []byte) []byte {
		return slices.Concat(l[:7], []byte{2, 2, 2, 0, 1, 0}, l[11:], l[11:])
	})
	list("list_left_over", func(l []byte) []byte { return append(l, 0) })
	list("list_other_dimension", func(l []byte) []byte { return slices.Concat([]byte{1}, text("nether"), l[2:]) })
	list("list_unused_dimension", func(l []byte) []byte { return slices.Concat([]byte{2, 0}, text("nether"), l[2:]) })

	add("structure_without_size", func(p *parts) { p.header[6], p.world = 1, nil })
	size := func(name string, change func(p *parts), size ...byte) {
		add(name, func(p *parts) {
			p.header[6] = 1
			p.world = slices.Concat([]byte{5 * 2, byte(len(size))}, size)
			change(p)
		})
	}
	size("structure_size_0", func(*parts) {}, 16, 0, 16, 0, 0, 0)
	size("structure_height", func(*parts) {}, 16, 17, 16, 0, 0, 0)
	size("structure_chunk_outside", func(p *parts) { p.head[8] = 2 }, 16, 16, 16, 0, 0, 0)
	size("structure_with_biomes", func(p *parts) { p.biomes = append([]byte{1}, text("a:b")...) }, 16, 16, 16, 0, 0, 0)
	size("structure_with_updates", func(p *parts) { p.sections = []byte{3 * 2, 5, 1, 0, 0, 0, 0} }, 16, 16, 16, 0, 0, 0)
	return files
}
