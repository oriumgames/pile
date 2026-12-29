package pile

import (
	"math"
	"math/big"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/go-gl/mathgl/mgl64"
)

type team string

type stop struct {
	At   Pos
	Look Facing
	Wait float64 `pile:"wait,omitempty"`
}

type path struct {
	stop          // its fields are part of path
	Name   team   `pile:"name"`
	Stops  []stop `pile:"stops"`
	Area   *Box
	Push   Vector
	Tags   map[string]int8
	Corner [2]Block
	Addr   netip.Addr
	Raw    []byte
	Any    any
	Big    uint64
	None   *stop
	Skip   int `pile:"-"`
	hidden int
}

func examplePath() path {
	return path{
		stop: stop{At: Pos{0.5, 64, 0.5}, Look: Facing{90, 10}}, Name: "red",
		Stops: []stop{{At: Pos{1, 2, 3}, Wait: 1.5}, {At: Pos{4, 5, 6}, Look: Facing{-170, 0}}},
		Area:  &Box{Min: Block{1, 2, 3}, Max: Block{4, 5, 6}}, Push: Vector{1, 0, 2},
		Tags: map[string]int8{"a": -3}, Corner: [2]Block{{1, 1, 1}, {2, 2, 2}},
		Addr: netip.MustParseAddr("10.0.0.1"), Raw: []byte{1, 2}, Any: []any{int64(1), "x"}, Big: math.MaxUint64,
	}
}

func TestMarkers(t *testing.T) {
	file := worldPath(t)
	p := open(t, file)
	want := []path{examplePath(), {}, examplePath()}
	want[1].Addr = netip.MustParseAddr("::1")
	check(t, SetMarkers(p, "path", want))
	check(t, SetMarkers(p, "spawn", []Pos{{3, 2, 1}, {1, 2, 3}}))
	check(t, SetMarkers(p.In(world.Nether), "spawn", []Pos{{7, 7, 7}}))
	check(t, SetMarkers(p, "path", want)) // keeps its place
	check(t, p.Close())
	p = open(t, file)
	got, err := Markers[path](p, "path")
	check(t, err)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got\n%+v, want\n%+v", got, want)
	}
	if got, err := Markers[Pos](p, "spawn"); err != nil || !slices.Equal(got, []Pos{{3, 2, 1}, {1, 2, 3}}) {
		t.Fatal(got, err)
	}
	if got, err := Markers[Pos](p.In(world.Nether), "spawn"); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	if all := p.AllMarkers(); len(all) != 6 || all[0].Name != "path" {
		t.Fatal(all)
	}
	// Another program may read them without knowing the types.
	if m, err := Markers[map[string]any](p, "path"); err != nil || m[0]["name"] != "red" || m[0]["At"] != (Pos{0.5, 64, 0.5}) {
		t.Fatal(m, err)
	}
	if _, err := Markers[[]int](p, "spawn"); err == nil {
		t.Fatal("a position was read as a list of numbers")
	}
	check(t, SetMarkers[Pos](p, "spawn", nil))
	if got, _ := Markers[Pos](p, "spawn"); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestMarkerNumbers(t *testing.T) {
	p := NewMemory()
	check(t, SetMarkers(p, "n", []float64{1, 2.5, 300, -1}))
	if got, err := Markers[float32](p, "n"); err != nil || got[1] != 2.5 {
		t.Fatal(got, err)
	}
	if _, err := Markers[int](p, "n"); err == nil {
		t.Fatal("2.5 became a whole number")
	}
	check(t, SetMarkers(p, "n", []int{1, 300}))
	if got, err := Markers[float64](p, "n"); err != nil || got[1] != 300 {
		t.Fatal(got, err)
	}
	if got, err := Markers[uint16](p, "n"); err != nil || got[1] != 300 {
		t.Fatal(got, err)
	}
	if _, err := Markers[uint8](p, "n"); err == nil {
		t.Fatal("300 fitted in 8 bits")
	}
}

func refuse[T any](t *testing.T, v T, want string) {
	t.Helper()
	if err := SetMarkers(NewMemory(), "x", []T{v}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%T: %v", v, err)
	}
}

func TestMarkersRefused(t *testing.T) {
	refuse(t, mgl64.Vec3{}, "pile.Pos")
	refuse(t, struct{ Deep []cube.Pos }{[]cube.Pos{{}}}, "Deep: [0]: cube.Pos does not say how it moves with the blocks; use pile.Block")
	refuse(t, cube.Rotation{}, "pile.Facing")
	refuse(t, func() {}, "cannot be stored")
	refuse(t, map[int]int{1: 1}, "keys")
	refuse(t, Pos{math.NaN(), 0, 0}, "")
	type loop struct{ Next *loop }
	l := &loop{}
	l.Next = l
	refuse(t, l, "nested")
}

func TestMarkersMove(t *testing.T) {
	s := must(NewStructure([3]int{10, 80, 20}))
	want := examplePath()
	check(t, SetMarkers(s, "path", []path{want}))
	turned := must(s.Rotate(1))
	got, err := Markers[path](turned, "path")
	check(t, err)
	g := got[0]
	if g.At != (Pos{19.5, 64, 0.5}) || g.Look != (Facing{180, 10}) || g.Push != (Vector{-2, 0, 1}) ||
		*g.Area != (Box{Min: Block{13, 2, 1}, Max: Block{16, 5, 4}}) || g.Corner[1] != (Block{17, 2, 2}) || g.Stops[1].Look != (Facing{-80, 0}) {
		t.Fatalf("got %+v", g)
	}
	back, err := Markers[path](must(turned.Rotate(3)), "path")
	check(t, err)
	if !reflect.DeepEqual(back[0], want) {
		t.Fatalf("after four turns %+v", back[0])
	}

	p := NewMemory()
	check(t, s.PasteInto(p, world.Nether, cube.Pos{100, 5, -100}))
	got, err = Markers[path](p.In(world.Nether), "path")
	check(t, err)
	g = got[0]
	if g.At != (Pos{100.5, 69, -99.5}) || g.Look != want.Look || g.Push != want.Push || g.Area.Min != (Block{101, 7, -97}) {
		t.Fatalf("got %+v", g)
	}
	// Only what lies in the area as a whole is cut out.
	check(t, SetMarkers(p.In(world.Nether), "info", []string{"no place"}))
	in := must(ExtractStructure(p, world.Nether, cube.Pos{100, 5, -100}, cube.Pos{109, 84, -81}))
	back, err = Markers[path](in, "path")
	if err != nil || len(back) != 1 || !reflect.DeepEqual(back[0], want) || len(in.AllMarkers()) != 1 {
		t.Fatalf("got %+v %v", back, err)
	}
	if out := must(ExtractStructure(p, world.Nether, cube.Pos{101, 5, -100}, cube.Pos{109, 84, -81})); len(out.AllMarkers()) != 0 {
		t.Fatal("a marker was cut in two")
	}
}

// TestMarkerOwnText stores a type that turns itself into text through a pointer.
func TestMarkerOwnText(t *testing.T) {
	type price struct{ N big.Int }
	p := NewMemory()
	check(t, SetMarkers(p, "m", []price{{*big.NewInt(42)}}))
	if got := must(Markers[price](p, "m")); got[0].N.Int64() != 42 {
		t.Fatalf("got %v", got[0].N.Int64())
	}
}

// TestMarkersThatLoseSomething has types of which a part would silently be lost.
func TestMarkersThatLoseSomething(t *testing.T) {
	p := NewMemory()
	type when struct {
		time.Time
		Name string
	}
	type twice struct {
		A int `pile:"v"`
		B int `pile:"v"`
	}
	type left struct{ N int }
	type right struct{ N int }
	type both struct {
		left
		right
	}
	if SetMarkers(p, "m", []when{{Name: "x"}}) == nil {
		t.Error("the name next to an embedded time was lost")
	}
	if SetMarkers(p, "m", []twice{{1, 2}}) == nil {
		t.Error("one of two fields with the same name was lost")
	}
	if SetMarkers(p, "m", []both{{left{1}, right{2}}}) == nil {
		t.Error("a field of two embedded structs was lost")
	}
	check(t, SetMarkers(p, "m", []int64{1<<53 + 1}))
	if got, err := Markers[float64](p, "m"); err == nil {
		t.Errorf("read as %f", got[0])
	}
	check(t, SetMarkers(p, "m", []int64{1 << 53, -5}))
	if got := must(Markers[float64](p, "m")); got[0] != 1<<53 || got[1] != -5 {
		t.Error(got)
	}
}
