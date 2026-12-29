package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile"
	"github.com/oriumgames/pile/format"
)

// pileRun runs a command and returns its status and everything it printed.
func pileRun(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var b bytes.Buffer
	oldOut, oldErr := stdout, stderr
	stdout, stderr = &b, &b
	defer func() { stdout, stderr = oldOut, oldErr }()
	status := run(args)
	return status, b.String()
}

// ok runs a command that must work and print some texts.
func ok(t *testing.T, args []string, want ...string) string {
	t.Helper()
	status, out := pileRun(t, args...)
	if status != 0 {
		t.Fatalf("pile %v: status %d\n%s", args, status, out)
	}
	wantText(t, args, out, want)
	return out
}

// no runs a command that must end with a status other than 0.
func no(t *testing.T, status int, args []string, want ...string) string {
	t.Helper()
	got, out := pileRun(t, args...)
	if got != status {
		t.Fatalf("pile %v: status %d, want %d\n%s", args, got, status, out)
	}
	wantText(t, args, out, want)
	return out
}

func wantText(t *testing.T, args []string, out string, want []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Fatalf("pile %v did not print %q but\n%s", args, w, out)
		}
	}
}

func args(s string, more ...string) []string { return append(strings.Fields(s), more...) }

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type region struct {
	Area  pile.Box
	Spawn pile.Pos
	View  pile.Facing
	Path  []pile.Block
	Up    pile.Vector
	Tags  map[string]any
}

// makeWorld builds a world of 3 x 2 chunks with an unknown block and returns its
// path.
func makeWorld(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "map.pile")
	b := pile.NewBuilder(nil, world.Overworld.Range())
	b.Fill(cube.Pos{0, 0, 0}, cube.Pos{47, 3, 31}, block.Stone{})
	b.Fill(cube.Pos{4, 4, 4}, cube.Pos{6, 4, 6}, block.Planks{Wood: block.OakWood()})
	b.SetUserData([]byte(`{"name":  "test", "list": [1, 2]}`))
	check(t, pile.SetMarkers(b, "region", []region{{
		Area: pile.Box{Min: pile.Block{1, 2, 3}, Max: pile.Block{10, 5, 12}}, Spawn: pile.Pos{4.5, 4, 5}, View: pile.Facing{90, -10},
		Path: []pile.Block{{20, 4, 20}, {30, 4, 25}}, Up: pile.Vector{0, 1, 0},
		Tags: map[string]any{"$cost": uint64(1 << 63), "raw": []byte{1, 2}, "n": int64(7), "f": 2.0, "on": true, "text": "<a> \"b\""},
	}}))
	check(t, b.Save(path))
	p, err := pile.Open(path)
	check(t, err)
	unknown, err := p.Registry().State("my:block", map[string]any{"level": int32(3)}, 0)
	check(t, err)
	c, err := p.In(world.Overworld).Chunk(1, 1)
	check(t, err)
	e, err := format.Edit(c, false, p.Registry())
	check(t, err)
	e.SetBlock(1, 5, 1, 0, unknown)
	e.SetBlock(2, 5, 1, 0, unknown)
	if c, err = e.Chunk(); err != nil {
		t.Fatal(err)
	}
	check(t, p.In(world.Overworld).StoreChunk(c))
	check(t, p.Close())
	return path
}

func copyOf(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	check(t, err)
	to := filepath.Join(t.TempDir(), "copy.pile")
	check(t, os.WriteFile(to, b, 0o644))
	return to
}

// view opens a world to look at it.
func view(t *testing.T, path string) *pile.Provider {
	t.Helper()
	p, err := pile.Open(path, pile.ReadOnly())
	check(t, err)
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestCommandLine(t *testing.T) {
	w := makeWorld(t)
	no(t, 2, nil, "usage: pile")
	no(t, 2, args("frob"), `no command "frob"`)
	no(t, 2, args("inspect"), "wrong number of arguments", "usage: pile inspect")
	no(t, 2, args("inspect --what", w), "-what")
	ok(t, args("help"), "Structures", "render")
	ok(t, args("move --help"), "--spawn-to")
	ok(t, args("version"), "format     3")
	ok(t, args("--version"), "dragonfly")
	// Flags may stand after the path.
	ok(t, []string{"blocks", w, "--custom", "--quiet"}, "my:block\n")
	missing := filepath.Join(t.TempDir(), "missing.pile")
	for _, c := range commands {
		if c.name == "" || c.name == "version" {
			continue
		}
		if status, out := pileRun(t, c.name, missing, missing); status == 0 {
			t.Errorf("pile %s of missing files worked:\n%s", c.name, out)
		}
		if c.run == nil || c.help == "" {
			t.Errorf("%s has no help", c.name)
		}
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("a command made a world at a mistyped path")
	}
	no(t, 1, []string{"stats", "--max-decoded", "1KiB", w}, "memory")
	no(t, 2, []string{"stats", "--max-decoded", "1 lot", w}, "is not a size")
}

func TestLook(t *testing.T) {
	w := makeWorld(t)
	ok(t, args("inspect", w), "world", "overworld: 6 chunks", "region: 1", "33 bytes")
	ok(t, args("verify", w), "6 chunks in 1 group", "no damage")
	ok(t, args("stats", w), "chunks                   6")
	ok(t, args("blocks", w), "minecraft:stone", "level=3")
	no(t, 1, args("check", w), "1 block state not known", "my:block")
	ok(t, args("check --allow my", w), "all blocks are known")

	b, err := os.ReadFile(w)
	check(t, err)
	b[len(b)/3] ^= 1
	bad := filepath.Join(t.TempDir(), "bad.pile")
	check(t, os.WriteFile(bad, b, 0o644))
	no(t, 1, args("verify", bad), "damaged", "pile repair")
}

func TestRepairCommand(t *testing.T) {
	w, s := makeWorld(t), filepath.Join(t.TempDir(), "s.pile")
	ok(t, args("extract --min 0,0,0 --max 15,5,15", w, s))
	ok(t, args("paste --dim nether --at 0,0,0", s, w))
	b, err := os.ReadFile(w)
	check(t, err)
	b[100] ^= 1 // in the overworld, which comes first
	check(t, os.WriteFile(w, b, 0o644))
	no(t, 1, args("verify", w), "6 chunks cannot be read", "pile repair")
	no(t, 1, args("compact", w), "corrupt")
	fixed := filepath.Join(t.TempDir(), "fixed.pile")
	ok(t, args("repair", w, fixed), "saved 1 chunk", "6 chunks lost", "(2,1) overworld")
	ok(t, args("verify", fixed), "no damage")
	ok(t, args("inspect", fixed), "nether: 1 chunk", "region: 1")
	no(t, 1, args("repair", w, fixed), "exists")

	// The settings and markers are damaged.
	w, fixed = makeWorld(t), filepath.Join(t.TempDir(), "fixed.pile")
	b, err = os.ReadFile(w)
	check(t, err)
	b[len(b)-60] ^= 1
	check(t, os.WriteFile(w, b, 0o644))
	ok(t, args("repair", w, fixed), "lost: the name, spawn")
}

// TestSomethingIsMissing has commands that cannot do all they are asked for. They must
// say so.
func TestSomethingIsMissing(t *testing.T) {
	w, s, dir := makeWorld(t), filepath.Join(t.TempDir(), "s.pile"), filepath.Join(t.TempDir(), "out")
	ok(t, args("extract --min 0,0,0 --max 15,9,15", w, s))
	no(t, 1, args("paste --at 0,900,0", s, w), "nothing of the structure")
	ok(t, args("paste --at 0,315,0", s, w), "cut off above: the highest 5 layers")
	ok(t, args("paste --at 0,-66,0", s, w), "cut off below: the lowest 2 layers")
	text := filepath.Join(t.TempDir(), "notes.txt")
	check(t, os.WriteFile(text, []byte("my notes"), 0o644))
	no(t, 1, args("extract --min 0,0,0 --max 1,1,1", w, text), "not a structure")
	ok(t, args("extract --min 0,0,0 --max 1,1,1", w, s))

	p, err := pile.Open(w)
	check(t, err)
	e := format.NewEditor(9, 9, -4, 24, p.Registry())
	e.AddEntity(1, map[string]any{"identifier": "a:text", "Pos": []any{float32(150), float32(200), float32(150)}})
	c, err := e.Chunk()
	check(t, err)
	check(t, p.In(world.Overworld).StoreChunk(c))
	check(t, p.Dimension("nether").StoreChunk(c))
	check(t, p.Close())
	ok(t, args("export", w, dir), "1 entities outside", "1 chunk in nether")
}

// TestEditMeanwhile changes the world while the text is edited.
func TestEditMeanwhile(t *testing.T) {
	w := makeWorld(t)
	script := filepath.Join(t.TempDir(), "editor.sh")
	exe, err := exec.LookPath("sh")
	if err != nil {
		t.Skip(err)
	}
	other := makeWorld(t)
	p, err := pile.Open(other)
	check(t, err)
	p.SetUserData([]byte("other"))
	check(t, p.Close())
	check(t, os.WriteFile(script, []byte("cp '"+other+"' '"+w+"' && sed -i 's/\"raining\": false/\"raining\": true/' \"$1\""), 0o755))
	t.Setenv("VISUAL", exe+" "+script)
	want, err := os.ReadFile(other)
	check(t, err)
	no(t, 1, args("edit", w), "in the meantime")
	if got, err := os.ReadFile(w); err != nil || !bytes.Equal(got, want) {
		t.Fatal("the change of the other program is gone")
	}
}

// TestReplaceWater replaces water, some of which is in the same place as other blocks.
func TestReplaceWater(t *testing.T) {
	w := makeWorld(t)
	p, err := pile.Open(w)
	check(t, err)
	reg := p.Registry()
	water, err := reg.State("minecraft:water", map[string]any{"liquid_depth": int32(0)}, 0)
	check(t, err)
	c, err := p.In(world.Overworld).Chunk(0, 0)
	check(t, err)
	e, err := format.Edit(c, false, reg)
	check(t, err)
	e.SetBlock(1, 20, 1, 0, water)
	e.SetBlock(1, 1, 1, 1, water) // in stone
	c, err = e.Chunk()
	check(t, err)
	check(t, p.In(world.Overworld).StoreChunk(c))
	check(t, p.Close())
	ok(t, args("replace --from water --to sand", w), "2 blocks")
	c, err = view(t, w).In(world.Overworld).Chunk(0, 0)
	check(t, err)
	if a, b := c.Block(1, 20, 1, 0, reg), c.Block(1, 1, 1, 1, reg); a.Name != "minecraft:sand" || !b.IsAir() {
		t.Fatalf("got %v and %v", a, b)
	}
}

func TestConvertCommand(t *testing.T) {
	w := makeWorld(t)
	db, back := filepath.Join(t.TempDir(), "db"), filepath.Join(t.TempDir(), "back.pile")
	ok(t, args("convert", w, db), "converted 6 chunks", "user data and markers")
	ok(t, args("blocks --custom", db), "my:block")
	ok(t, args("convert", db, back), "converted 6 chunks", "1 block state not known")
	no(t, 1, args("diff", w, back), "deleted marker region", "user data")
	no(t, 1, args("convert", db, back), "exists")
	no(t, 1, args("convert", t.TempDir(), back), "no level.dat")
}

func TestUpgradeCommand(t *testing.T) {
	golden := filepath.Join("..", "..", "internal", "v2", "testdata")
	files, err := filepath.Glob(filepath.Join(golden, "*", "*.pile"))
	check(t, err)
	more, err := filepath.Glob(filepath.Join(golden, "*.pile"))
	check(t, err)
	n := 0
	for _, f := range append(files, more...) {
		b, err := os.ReadFile(f)
		check(t, err)
		dir := filepath.Join(t.TempDir(), "old")
		check(t, os.Mkdir(dir, 0o755))
		check(t, os.WriteFile(filepath.Join(dir, "overworld.pile"), b, 0o644))
		if status, _ := pileRun(t, "upgrade", dir); status != 0 {
			continue // a structure, or a file that is broken on purpose
		}
		n++
		no(t, 1, args("inspect", dir), "pile upgrade")
		ok(t, args("verify", dir+".pile"), "no damage")
	}
	if n == 0 {
		t.Fatal("no example of version 2 could be upgraded")
	}
	no(t, 2, args("upgrade --dim x", "y"), "1000=my:dimension")
}

func TestEditText(t *testing.T) {
	w := makeWorld(t)
	dir := t.TempDir()
	text := ok(t, args("edit --print", w), `{"$pos": [4.5, 4, 5]}`, `"spawn": [0, `, `"$$cost"`)
	file := filepath.Join(dir, "a.json")

	// The text as it is changes nothing, and its values come back exactly.
	check(t, os.WriteFile(file, []byte(text), 0o644))
	ok(t, args("edit", w, "--apply", file), "nothing changed")
	var data worldData
	check(t, decodeJSON([]byte(text), &data))
	p := view(t, w)
	m := p.AllMarkers()[0]
	if !reflect.DeepEqual(data.Markers[0].Value.v, m.Value) {
		t.Fatalf("marker changed:\n%#v\n%#v", data.Markers[0].Value.v, m.Value)
	}

	edited := strings.Replace(text, `"$pos": [4.5,`, `"$pos": [7.5,`, 1)
	edited = strings.Replace(edited, `"name": "World"`, `"name": "Edited"`, 1)
	if edited == text {
		t.Fatal("the test did not change the text")
	}
	check(t, os.WriteFile(file, []byte(edited), 0o644))
	ok(t, args("edit", w, "--apply", file), "changed")
	after := view(t, w)
	regions, err := pile.Markers[region](after, "region")
	check(t, err)
	if len(regions) != 1 || regions[0].Spawn != (pile.Pos{7.5, 4, 5}) || regions[0].Tags["f"] != 2.0 {
		t.Fatalf("got %+v", regions)
	}
	if string(after.UserData()) != string(p.UserData()) {
		t.Fatalf("user data that was not edited changed to %q", after.UserData())
	}
	ok(t, args("snapshots", w), "pre-edit")

	before, err := os.ReadFile(w)
	check(t, err)
	for text, want := range map[string]string{
		`{`:                        "unexpected",
		"{\n\n x}":                 "line 3",
		`{"settings": {"nme": 1}}`: "nme",
		`{"markers": []}`:          "has no name, spawn",
		strings.Replace(edited, `"tickRange": 6`, `"difficulty": 2`, 1): "has no tickRange",
		strings.Replace(edited, `"$pos"`, `"$place"`, 1):                "$place is not a kind",
		strings.Replace(edited, `"$pos": [7.5,`, `"$pos": [`, 1):        "list of 3 numbers",
		strings.Replace(edited, `"userData": {`, `"userDatum": {`, 1):   "userDatum",
		strings.Replace(edited, `"difficulty": `, `"difficulty": 9`, 1): "difficulty",
	} {
		check(t, os.WriteFile(file, []byte(text), 0o644))
		no(t, 1, args("edit --no-backup", w, "--apply", file), want)
	}
	now, err := os.ReadFile(w)
	check(t, err)
	if !bytes.Equal(before, now) {
		t.Error("a refused edit changed the world")
	}
}

func TestEditBinaryUserData(t *testing.T) {
	w := makeWorld(t)
	for _, data := range [][]byte{nil, {0, 1, 2}, []byte("null"), []byte(" 5 "), []byte("{")} {
		p, err := pile.Open(w)
		check(t, err)
		p.SetUserData(data)
		check(t, p.Close())
		text := ok(t, args("edit --print", w))
		file := filepath.Join(t.TempDir(), "a.json")
		check(t, os.WriteFile(file, []byte(strings.Replace(text, `"time": `, `"time": 1`, 1)), 0o644))
		ok(t, args("edit", w, "--apply", file), "changed")
		if got := view(t, w).UserData(); !bytes.Equal(got, data) {
			t.Errorf("user data %q became %q", data, got)
		}
	}
}

func TestShortLists(t *testing.T) {
	for _, v := range []any{
		map[string]any{"a": []int{1, 2}, "b": map[string]any{"$box": [2][3]int{{1, 2, 3}, {4, 5, 6}}}, "c": "x [ { \" ] }"},
		[]any{[]any{}, map[string]any{}, []any{"[1,\n 2]"}, map[string]any{"$bytes": "aGk="}, map[string]any{"$$x": map[string]any{"$pos": []int{1, 2, 3}}}},
		map[string]any{"$$note": "a   b [ 1 ]"}, map[string]any{"$note": "two  spaces [ x ]", "$n": "[[[[{"}, map[string]any{"$n": "[[[[[["}, map[string]any{"$x\"]": 1, "$y": map[string]any{"$z": "}"}},
	} {
		want, err := json.Marshal(v)
		check(t, err)
		text, err := encodeJSON(v)
		check(t, err)
		if !sameJSON(text, bytes.TrimSpace(want)) {
			t.Errorf("%s became\n%s", want, text)
		}
	}
}

func TestMoveCommand(t *testing.T) {
	w := makeWorld(t)
	no(t, 2, args("move", w), "needs one of")
	no(t, 1, args("move --by 1,0,0", w), "--keep-user-data")
	no(t, 1, args("move --keep-user-data --by 0,400,0", w), "--clip")
	ok(t, args("move --dry-run --keep-user-data --by 1,0,0", w), "would move")
	ok(t, args("move --keep-user-data --by 1,2,3", w), "1 marker", "pre-move")
	regions, err := pile.Markers[region](view(t, w), "region")
	check(t, err)
	if regions[0].Spawn != (pile.Pos{5.5, 6, 8}) {
		t.Fatalf("marker is at %v", regions[0].Spawn)
	}
	ok(t, args("move --keep-user-data --spawn-to 8,8,8", w))
	if s := view(t, w).Settings().Spawn; s != (cube.Pos{8, 8, 8}) {
		t.Fatalf("spawn is at %v", s)
	}
	ok(t, args("move --keep-user-data --by 1600,0,160", w))
	ok(t, args("move --keep-user-data --center", w))
	lo, hi, _, err := bounds(view(t, w).In(world.Overworld))
	check(t, err)
	if lo[0]+hi[0] > 32 || lo[0]+hi[0] < -32 || lo[2]+hi[2] > 32 || lo[2]+hi[2] < -32 {
		t.Fatalf("the middle of %v and %v is not near 0,0", lo, hi)
	}
}

func TestReplaceCommand(t *testing.T) {
	w := makeWorld(t)
	no(t, 2, args("replace", w), "either --from or --unknown")
	no(t, 1, args("replace --from stone --to nonsense", w), "there is no block nonsense")
	no(t, 1, args("replace --from stone --to oak_log", w), "pillar_axis")
	no(t, 2, args("replace --from stone[a", w), "closing bracket")
	ok(t, args("replace --from stone[a=b]", w), "nothing changed")
	ok(t, args("replace --dry-run --unknown", w), "2 blocks")
	no(t, 1, args("check", w))
	ok(t, args("replace --unknown --to stone", w), "2 blocks", "pre-replace")
	ok(t, args("check", w))
	ok(t, args("replace --from oak_planks --to oak_log[pillar_axis=y] --no-backup", w), "9 blocks")
	ok(t, args("blocks", w), "pillar_axis=y")
}

// TestLargeWorldStaysUntouched runs commands that must not write on a world with
// more chunks than the provider keeps in memory.
func TestLargeWorldStaysUntouched(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.pile")
	p, err := pile.Open(path, pile.Compression(pile.CompressionFast))
	check(t, err)
	stone, err := p.Registry().State("minecraft:stone", nil, 0)
	check(t, err)
	d := p.In(world.Overworld)
	for i := range int32(40 * 40) {
		e := format.NewEditor(i%40, i/40, -4, 24, p.Registry())
		for s := range 24 {
			check(t, e.SetSection(format.Storage{Section: s - 4}, []*format.State{stone}, nil))
		}
		e.Edited().UserData = []byte{byte(i), byte(i >> 8)}
		c, err := e.Chunk()
		check(t, err)
		check(t, d.StoreChunk(c))
	}
	check(t, p.Close())
	before, err := os.ReadFile(path)
	check(t, err)
	untouched := func(what string) {
		t.Helper()
		now, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(now, before) {
			t.Fatalf("%s changed the file", what)
		}
	}
	ok(t, args("replace --dry-run --from stone --to glass", path), "to replace")
	untouched("a dry run")
	no(t, 1, args("replace --from stone --to nosuch", path))
	if out := ok(t, args("snapshots", path)); out != "" {
		t.Fatalf("a command that failed left snapshots: %s", out)
	}
	// One chunk that cannot be read makes the rest fail halfway.
	bad := bytes.Clone(before)
	bad[len(bad)/2] ^= 1
	check(t, os.WriteFile(path, bad, 0o644))
	before = bad
	s := filepath.Join(t.TempDir(), "s.pile")
	ok(t, args("extract --min 0,0,0 --max 15,15,15", makeWorld(t), s))
	no(t, 1, args("replace --from stone --to glass", path), "corrupt")
	untouched("replace")
	for at := range 40 { // some of these hit the damaged chunks
		if status, _ := pileRun(t, "paste", "--at", fmt.Sprintf("0,0,%d", at*16), s, path); status == 0 {
			check(t, os.WriteFile(path, before, 0o644))
			continue
		}
		untouched("paste")
	}
}

func TestPruneCommand(t *testing.T) {
	w := makeWorld(t)
	no(t, 2, args("prune", w))
	no(t, 2, args("prune --bounds 1,2,3", w), "4 numbers")
	no(t, 1, args("prune --bounds 9000,9000,9001,9001", w), "every chunk")
	ok(t, args("prune --dry-run --bounds 0,0,15,15", w), "5 chunks to delete, 1 stay")
	ok(t, args("prune --empty", w), "nothing changed")
	ok(t, args("prune --bounds 31,31,0,0", w), "2 chunks to delete, 4 stay")
	if n := view(t, w).ChunkCount(world.Overworld); n != 4 {
		t.Fatalf("%d chunks left", n)
	}
}

func TestStructureCommands(t *testing.T) {
	w := makeWorld(t)
	s := filepath.Join(t.TempDir(), "s.pile")
	no(t, 2, args("extract", w, s), "--min")
	no(t, 1, args("extract --min 0,0,0 --max 1,1,1 --dim nether", w, s), "no chunks in nether")
	ok(t, args("extract --min 31,5,31 --max 0,0,0", w, s), "32 x 6 x 32", "1 marker")
	ok(t, args("inspect", s), "structure", "32 x 6 x 32", "region: 1")
	ok(t, args("hash", s))
	ok(t, args("stats", s))
	ok(t, args("verify", s), "no damage")
	no(t, 1, args("check", s), "my:block")
	no(t, 2, args("origin", s))
	ok(t, args("origin --center", s), "-16,0,-16")
	other := copyOf(t, w)
	no(t, 2, args("paste", s, other), "--at")
	no(t, 1, args("paste --at 0,0,0 --dim nowhere", s, other), "nowhere")
	ok(t, args("paste --at 100,0,100 --dim nether", s, other))
	if n := view(t, other).ChunkCount(world.Nether); n == 0 {
		t.Fatal("nothing was pasted")
	}
	no(t, 1, args("paste --at 0,0,0", w, s), "it is a world, not a structure")

	// A structure without its air leaves what is there.
	ok(t, args("extract --skip-air --min 0,4,0 --max 15,15,15", w, s))
	ok(t, args("paste --at 0,0,0", s, other))
	c, err := view(t, other).In(world.Overworld).Chunk(0, 0)
	check(t, err)
	reg := format.NewRegistry(world.DefaultBlockRegistry)
	if a, b := c.Block(4, 0, 4, 0, reg).Name, c.Block(0, 0, 0, 0, reg).Name; a != "minecraft:oak_planks" || b != "minecraft:stone" {
		t.Fatalf("got %s and %s", a, b)
	}
}

// TestBadFiles runs every command on files that are not what they should be. It
// must fail without a crash and leave them alone.
func TestBadFiles(t *testing.T) {
	good, err := os.ReadFile(makeWorld(t))
	check(t, err)
	flags := map[string]string{
		"move": "--by 1,0,0", "replace": "--from stone", "prune": "--empty", "extract": "--min 0,0,0 --max 1,1,1",
		"paste": "--at 0,0,0", "origin": "--zero", "patch": "-o " + filepath.Join(t.TempDir(), "p"),
	}
	for name, data := range map[string][]byte{
		"empty": nil, "text": []byte("hello"), "header": good[:8], "half": good[:len(good)/2], "other version": append([]byte("PILE\x04"), good[5:]...),
	} {
		for _, c := range commands {
			switch c.name {
			case "", "version", "convert", "import":
				continue
			case "repair":
				if len(data) > 8 && name != "text" {
					continue // there is something to save
				}
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "x.pile")
			check(t, os.WriteFile(path, data, 0o644))
			line := append(append([]string{c.name}, strings.Fields(flags[c.name])...), path)
			if n := strings.Count(c.args, "<"); n > 1 {
				line = append(line, filepath.Join(dir, "x"+c.name))
			}
			if status, out := pileRun(t, line...); status == 0 || !strings.Contains(out, "pile: ") {
				t.Errorf("pile %v on a file of kind %s: status %d\n%s", line, name, status, out)
			}
			now, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(now, data) {
				t.Errorf("pile %s changed a file of kind %s", c.name, name)
			}
		}
	}
}

// TestFarAway works on a world that has chunks at both ends of what is possible.
func TestFarAway(t *testing.T) {
	w := makeWorld(t)
	s := filepath.Join(t.TempDir(), "s.pile")
	ok(t, args("extract --min 0,0,0 --max 15,5,15", w, s))
	const lowest, highest = "-34359738368", "34359738352"
	ok(t, args("paste --at "+lowest+",0,"+lowest, s, w))
	ok(t, args("paste --at "+highest+",0,"+highest, s, w))
	no(t, 1, args("paste --at 34359738360,0,0", s, w))
	no(t, 1, args("render", w), "--bounds "+highest)
	ok(t, args("move --center --keep-user-data", w), "already there")
	no(t, 1, args("move --by 1,0,0 --keep-user-data", w))
	no(t, 1, args("extract --min "+lowest+",0,0 --max "+highest+",0,0", w, s))
	no(t, 1, args("export", w, t.TempDir()))
	ok(t, args("prune --bounds "+highest+",0,34359738367,34359738367", w), "1 stay")
	ok(t, args("render -o", filepath.Join(t.TempDir(), "a.png"), w), "16 x 16")
}

func TestSnapshotCommands(t *testing.T) {
	w := makeWorld(t)
	first := ok(t, args("hash", w))
	ok(t, args("snapshot", w, "one"))
	ok(t, args("replace --from stone --no-backup", w))
	no(t, 1, args("rollback", w, "two"), "no snapshot two")
	if out := ok(t, args("snapshots", w)); out != "one\n" {
		t.Fatalf("snapshots: %q", out)
	}
	ok(t, args("rollback", w, "one"), "pre-rollback")
	if ok(t, args("hash", w)) != first {
		t.Fatal("the rollback did not bring the world back")
	}
	ok(t, args("rollback", w, "pre-rollback"), "pre-rollback-2")
	if ok(t, args("hash", w)) == first {
		t.Fatal("pre-rollback was replaced before it was used")
	}
	// A world that cannot be opened.
	b, err := os.ReadFile(w)
	check(t, err)
	check(t, os.WriteFile(w, b[:60], 0o644))
	no(t, 1, args("inspect", w), "damaged")
	ok(t, args("snapshots", w), "one\n")
	ok(t, args("rollback", w, "one"), ".damaged")
	if ok(t, args("hash", w)) != first {
		t.Fatal("the damaged world was not replaced")
	}
	ok(t, args("replace --from stone --no-backup", w))
	ok(t, args("unsnapshot", w, "one"))
	no(t, 1, args("unsnapshot", w, "one"))
	no(t, 1, args("snapshot", w, "../x"))
}

func TestPatchCommands(t *testing.T) {
	w := makeWorld(t)
	changed, patch := copyOf(t, w), filepath.Join(t.TempDir(), "p.pilepatch")
	ok(t, args("prune --bounds 0,0,31,31", changed))
	ok(t, args("replace --from my:block --to dirt", changed))
	s := filepath.Join(t.TempDir(), "s.pile")
	ok(t, args("extract --min 0,0,0 --max 31,5,31", w, s))
	ok(t, args("paste --dim nether --at 0,0,0", s, changed))
	ok(t, args("diff", w, w), "no difference")
	no(t, 1, args("diff", w, changed), "deleted chunk (2,0) overworld", "changed chunk (1,1) overworld: 2 blocks",
		"new chunk (0,0) nether", "new marker region in nether", "4 chunks new, 2 deleted, 1 changed")
	ok(t, args("patch -o", patch, w, changed), "5 chunks to store, 2 to delete")

	target := copyOf(t, w)
	ok(t, args("apply", target, patch), "changed")
	ok(t, args("diff", target, changed), "no difference")
	ok(t, args("hash --quiet", target, changed))
	ok(t, args("apply", target, patch), "already has")
	other := copyOf(t, w)
	ok(t, args("prune --bounds 0,0,15,15", other))
	no(t, 1, args("apply", other, patch), "--force")
	ok(t, args("apply --force", other, patch))

	b, err := os.ReadFile(patch)
	check(t, err)
	bad := filepath.Join(t.TempDir(), "bad")
	target = copyOf(t, w)
	before, err := os.ReadFile(target)
	check(t, err)
	for i := 0; i < len(b); i += 1 + len(b)/200 {
		c := bytes.Clone(b)
		c[i] ^= 0x10
		check(t, os.WriteFile(bad, c, 0o644))
		no(t, 1, args("apply", target, bad))
		check(t, os.WriteFile(bad, b[:i], 0o644))
		no(t, 1, args("apply", target, bad))
	}
	after, err := os.ReadFile(target)
	check(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("a damaged patch changed the world")
	}
}

func TestExportCommand(t *testing.T) {
	w := makeWorld(t)
	dir, back := filepath.Join(t.TempDir(), "out"), filepath.Join(t.TempDir(), "back.pile")
	ok(t, args("export", w, dir), "48 x 16 x 32")
	ok(t, args("import", dir, back))
	// User data that is JSON may come back with other spaces.
	out := no(t, 1, args("diff", w, back), "user data")
	if strings.Count(out, "\n") != 1 {
		t.Fatalf("more changed:\n%s", out)
	}
	no(t, 1, args("import", dir, back), "exists")

	// A dimension that this program does not know.
	p, err := pile.Open(w)
	check(t, err)
	e := format.NewEditor(-3, 2, -2, 5, p.Registry())
	state, err := p.Registry().State("minecraft:stone", nil, 0)
	check(t, err)
	e.SetBlock(1, 40, 1, 0, state)
	c, err := e.Chunk()
	check(t, err)
	check(t, p.Dimension("my:dim").StoreChunk(c))
	check(t, p.Close())
	dir, back = filepath.Join(t.TempDir(), "out"), filepath.Join(t.TempDir(), "back.pile")
	ok(t, args("export --dim my:dim", w, dir))
	ok(t, args("import", dir, back))
	got, err := view(t, back).Dimension("my:dim").Chunk(-3, 2)
	check(t, err)
	if got.MinSection != -2 || got.Sections != 5 || got.Block(1, 40, 1, 0, p.Registry()).Name != "minecraft:stone" {
		t.Fatalf("got %d sections from %d", got.Sections, got.MinSection)
	}
}

func TestRenderCommand(t *testing.T) {
	w := makeWorld(t)
	out := filepath.Join(t.TempDir(), "map.png")
	ok(t, args("render -o", out, w), "48 x 32", "region")
	colors := func() (image map[string]int, wide int) {
		f, err := os.Open(out)
		check(t, err)
		defer f.Close()
		img, err := png.Decode(f)
		check(t, err)
		image = map[string]int{}
		for x := range img.Bounds().Dx() {
			for y := range img.Bounds().Dy() {
				r, g, b, a := img.At(x, y).RGBA()
				image[string([]byte{byte(r >> 8), byte(g >> 8), byte(b >> 8), byte(a >> 8)})]++
			}
		}
		return image, img.Bounds().Dx()
	}
	all, _ := colors()
	ok(t, args("render --no-markers -o", out, w))
	plain, _ := colors()
	if len(plain) != 3 || len(all) != 4 {
		t.Fatalf("%d colors without and %d with markers, want 3 and 4", len(plain), len(all))
	}
	ok(t, args("render --bounds 0,0,15,31 --bg #102030 -o", out, w))
	if _, wide := colors(); wide != 16 {
		t.Fatalf("the image is %d wide", wide)
	}
	no(t, 1, args("render --bg red -o", out, w), "#rrggbb")
	no(t, 1, args("render -o", w, w), "is not replaced")
	no(t, 1, args("patch -o", w, w, w), "is not replaced")
	ok(t, args("verify", w), "no damage")

	// Two places far apart do not fit in one image.
	s := filepath.Join(t.TempDir(), "s.pile")
	ok(t, args("extract --min 0,0,0 --max 5,5,5", w, s))
	ok(t, args("paste --at 100000,0,0", s, w))
	no(t, 1, args("render -o", out, w), "--bounds 0,0,47,31", "6 chunks", "--bounds 100000,0,100015,15")
	ok(t, args("render --bounds 100000,0,100015,15 -o", out, w), "16 x 16")
}

func TestCompactCommand(t *testing.T) {
	w := makeWorld(t)
	before := ok(t, args("hash", w))
	ok(t, args("compact", w), "bytes, before")
	if ok(t, args("hash", w)) != before {
		t.Fatal("compact changed the world")
	}
}

func TestParseSize(t *testing.T) {
	for s, want := range map[string]int64{"0": 0, "12": 12, "4KiB": 4096, "4 kb": 4000, "2G": 2 << 30, "1MiB": 1 << 20} {
		if n, err := parseSize(s); err != nil || n != want {
			t.Errorf("%q: %d, %v", s, n, err)
		}
	}
	for _, s := range []string{"", "x", "-1", "9223372036854775807K", "1.5M"} {
		if _, err := parseSize(s); err == nil {
			t.Errorf("%q was accepted", s)
		}
	}
}
