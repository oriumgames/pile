package pile

import (
	"encoding"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/go-gl/mathgl/mgl64"
	"github.com/oriumgames/pile/format"
)

// Markers give names to places in a world or structure, such as spawn points,
// areas or camera paths. A marker is a name with a value of any type of yours:
//
//	type Spawn struct {
//		At   pile.Pos
//		Look pile.Facing
//		Team string
//	}
//	err := pile.SetMarkers(p, "spawn", []Spawn{{At: pile.Pos{0.5, 64, 0.5}, Team: "red"}})
//	spawns, err := pile.Markers[Spawn](p, "spawn")
//
// The types below tell pile what to change when blocks move or turn: when a
// structure is cut out, turned and pasted, or a whole world is moved. They work
// at any depth of a value. Everything else stays as it is.
type (
	// Pos is an exact position, such as pile.Pos(entity.Position()).
	Pos = format.Pos
	// Block is the position of a block, such as pile.Block(pos).
	Block = format.Block
	// Box is an area of blocks, both corners included.
	Box = format.Box
	// Facing is a yaw and pitch, such as pile.Facing(entity.Rotation()). It
	// turns, but does not move.
	Facing = format.Facing
	// Vector is a direction and length, such as a push. It turns, but does not
	// move.
	Vector = format.Vector
	// Marker is a marker as it is stored. Its value consists of the types
	// above, nil, bool, int64, uint64, float64, string, []byte, []any and
	// map[string]any.
	Marker = format.Marker
)

// MarkerHolder is something with markers. A Provider stands for its overworld;
// Provider.In gives the other dimensions.
type MarkerHolder interface {
	// AllMarkers returns the markers as they are stored, in order. They are
	// shared and must not be changed.
	AllMarkers() []Marker

	markerDimension() (string, error)
	editMarkers(func([]Marker) []Marker) error
}

var (
	_ MarkerHolder = (*Provider)(nil)
	_ MarkerHolder = (*Dimension)(nil)
	_ MarkerHolder = (*Structure)(nil)
	_ MarkerHolder = (*Builder)(nil)
)

// SetMarkers replaces all markers with a name by one for each of the values. No
// values remove them. The order of the values is kept.
//
// T is usually a struct. Its exported fields are stored under their names, or as
// a tag says: `pile:"name,omitempty"`, or `pile:"-"` for not at all. Fields may
// be numbers, text, bools, slices, arrays, maps with text as keys, pointers,
// other structs, and types that implement encoding.TextMarshaler.
func SetMarkers[T any](h MarkerHolder, name string, values []T) error {
	dim, err := h.markerDimension()
	if err != nil {
		return err
	}
	markers := make([]Marker, len(values))
	for i, v := range values {
		x, err := encodeValue(reflect.ValueOf(&v).Elem(), 0)
		if err != nil {
			return fmt.Errorf("pile: marker %q: %w", name, err)
		}
		markers[i] = Marker{Name: name, Dimension: dim, Value: x}
	}
	return h.editMarkers(func(old []Marker) []Marker {
		same := func(m Marker) bool { return m.Name == name && m.Dimension == dim }
		at := slices.IndexFunc(old, same)
		if at < 0 {
			at = len(old)
		}
		rest := slices.DeleteFunc(slices.Clone(old[at:]), same)
		return slices.Concat(old[:at], markers, rest)
	})
}

// Markers returns the values of all markers with a name, in order. Data that T
// has no field for is ignored, and fields without data are zero.
func Markers[T any](h MarkerHolder, name string) ([]T, error) {
	dim, err := h.markerDimension()
	if err != nil {
		return nil, err
	}
	var out []T
	for _, m := range h.AllMarkers() {
		if m.Name != name || m.Dimension != dim {
			continue
		}
		var v T
		if err := decodeValue(m.Value, reflect.ValueOf(&v).Elem()); err != nil {
			return nil, fmt.Errorf("pile: marker %q: %w", name, err)
		}
		out = append(out, v)
	}
	return out, nil
}

// AllMarkers returns the markers of all dimensions as they are stored, in order.
// They are shared and must not be changed.
func (p *Provider) AllMarkers() []Marker {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clip(p.markers)
}

// SetAllMarkers replaces the markers of all dimensions. They must not be changed
// afterwards.
func (p *Provider) SetAllMarkers(markers []Marker) error {
	markers = slices.Clone(markers)
	return p.editMarkers(func([]Marker) []Marker { return markers })
}

func (p *Provider) markerDimension() (string, error) { return format.Overworld, nil }

func (p *Provider) editMarkers(f func([]Marker) []Marker) error {
	if p.conf.readOnly {
		return ErrReadOnly
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.changeable(); err != nil {
		return err
	}
	markers := f(p.markers)
	if err := format.CheckMarkers(markers, false); err != nil {
		return fmt.Errorf("pile: %w", err)
	}
	p.markers = markers
	p.metaGen++
	return nil
}

// AllMarkers returns the markers of the dimension as they are stored, in order.
// They are shared and must not be changed.
func (d *Dimension) AllMarkers() []Marker {
	return slices.DeleteFunc(slices.Clone(d.p.AllMarkers()), func(m Marker) bool { return m.Dimension != d.name })
}

func (d *Dimension) markerDimension() (string, error) { return d.name, d.err }

func (d *Dimension) editMarkers(f func([]Marker) []Marker) error {
	if d.err != nil {
		return d.err
	}
	return d.p.editMarkers(f)
}

// misleading lists types that hold a place without saying which kind, and what
// to use for them. As plain numbers they would stay behind when blocks move.
var misleading = map[reflect.Type]string{
	reflect.TypeFor[mgl64.Vec3]():     "pile.Pos for a position or pile.Vector for a direction",
	reflect.TypeFor[cube.Pos]():       "pile.Block",
	reflect.TypeFor[cube.Rotation]():  "pile.Facing",
	reflect.TypeFor[cube.BBox]():      "pile.Box, or two of pile.Pos",
	reflect.TypeFor[cube.Range]():     "pile.Box",
	reflect.TypeFor[cube.Face]():      "pile.Facing or pile.Vector",
	reflect.TypeFor[cube.Direction](): "pile.Facing or pile.Vector",
	reflect.TypeFor[cube.Axis]():      "pile.Vector",
	reflect.TypeFor[world.ChunkPos](): "pile.Block or pile.Box",
}

var (
	marshaler   = reflect.TypeFor[encoding.TextMarshaler]()
	unmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// isText reports whether values of a type are stored as text of their own making.
func isText(t reflect.Type) bool {
	return t.Implements(marshaler) || reflect.PointerTo(t).Implements(marshaler)
}

// maxDepth stops at values that contain themselves.
const maxDepth = 64

// encodeValue turns a Go value into one that can be stored.
func encodeValue(v reflect.Value, depth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("the value is nested deeper than %d", maxDepth)
	}
	if !v.IsValid() {
		return nil, nil
	}
	switch x := v.Interface().(type) {
	case Pos, Block, Facing, Vector:
		return x, nil
	case Box:
		for i := range 3 {
			x.Min[i], x.Max[i] = min(x.Min[i], x.Max[i]), max(x.Min[i], x.Max[i])
		}
		return x, nil
	}
	if use, ok := misleading[v.Type()]; ok {
		return nil, fmt.Errorf("%v does not say how it moves with the blocks; use %s", v.Type(), use)
	}
	if f, ok := borrowsText(v.Type()); ok {
		return nil, fmt.Errorf("%v would be stored as only its field %s, because that is embedded; give the field a name", v.Type(), f)
	}
	if v.Type().Implements(marshaler) && !(v.Kind() == reflect.Pointer && v.IsNil()) {
		b, err := v.Interface().(encoding.TextMarshaler).MarshalText()
		return string(b), err
	}
	if v.Kind() != reflect.Pointer && reflect.PointerTo(v.Type()).Implements(marshaler) {
		c := reflect.New(v.Type())
		c.Elem().Set(v)
		b, err := c.Interface().(encoding.TextMarshaler).MarshalText()
		return string(b), err
	}
	switch v.Kind() {
	case reflect.Bool:
		return v.Bool(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint(), nil
	case reflect.Float32, reflect.Float64:
		return v.Float(), nil
	case reflect.String:
		return v.String(), nil
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return nil, nil
		}
		return encodeValue(v.Elem(), depth+1)
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			return nil, nil
		}
		if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			return append([]byte{}, v.Bytes()...), nil
		}
		out := make([]any, v.Len())
		for i := range out {
			e, err := encodeValue(v.Index(i), depth+1)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = e
		}
		return out, nil
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return nil, fmt.Errorf("%v: the keys of a map must be text", v.Type())
		}
		if v.IsNil() {
			return nil, nil
		}
		out := make(map[string]any, v.Len())
		for it := v.MapRange(); it.Next(); {
			e, err := encodeValue(it.Value(), depth+1)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", it.Key(), err)
			}
			out[it.Key().String()] = e
		}
		return out, nil
	case reflect.Struct:
		out := map[string]any{}
		fields, err := fieldsOf(v.Type())
		if err != nil {
			return nil, err
		}
		for _, f := range fields {
			fv, err := v.FieldByIndexErr(f.index)
			if err != nil || f.omitEmpty && fv.IsZero() {
				continue // inside of a nil pointer, or empty
			}
			e, err := encodeValue(fv, depth+1)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f.name, err)
			}
			out[f.name] = e
		}
		return out, nil
	}
	return nil, fmt.Errorf("a value of type %v cannot be stored", v.Type())
}

type field struct {
	name      string
	index     []int
	omitEmpty bool
}

// fieldsOf returns the fields of a struct that are stored. Fields of embedded
// structs count as its own, unless one closer to the top has the same name.
func fieldsOf(t reflect.Type) (out []field, err error) {
	var twice []string
	at := map[string]int{}
	for _, f := range reflect.VisibleFields(t) {
		tag, opts, _ := strings.Cut(f.Tag.Get("pile"), ",")
		if tag == "-" || !f.IsExported() && !f.Anonymous {
			continue
		}
		if f.Anonymous && tag == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct && ft != reflect.TypeFor[Box]() && !isText(f.Type) {
				for i := range ft.NumField() {
					// Go itself hides fields that two embedded structs have.
					if s := ft.Field(i); s.IsExported() && !strings.HasPrefix(s.Tag.Get("pile"), "-") {
						if _, ok := t.FieldByName(s.Name); !ok {
							return nil, fmt.Errorf("%v has more than one field %s", t, s.Name)
						}
					}
				}
				continue // its fields follow
			}
		}
		if !f.IsExported() || len(f.Index) > 1 && !embedded(t, f.Index) {
			continue
		}
		n := field{name: tag, index: f.Index, omitEmpty: slices.Contains(strings.Split(opts, ","), "omitempty")}
		if tag == "" {
			n.name = f.Name
		}
		if i, ok := at[n.name]; ok {
			switch {
			case len(out[i].index) > len(n.index):
				out[i] = n
				twice = slices.DeleteFunc(twice, func(s string) bool { return s == n.name })
			case len(out[i].index) == len(n.index):
				twice = append(twice, n.name)
			}
			continue
		}
		at[n.name] = len(out)
		out = append(out, n)
	}
	if len(twice) > 0 {
		return nil, fmt.Errorf("%v has more than one field %s", t, twice[0])
	}
	return out, nil
}

// borrowsText reports whether a struct is stored as text only because a type embedded in
// it is, such as time.Time. Its other fields would be lost.
func borrowsText(t reflect.Type) (name string, ok bool) {
	if t.Kind() != reflect.Struct || !isText(t) || t.NumField() < 2 {
		return "", false
	}
	for i := range t.NumField() {
		if f := t.Field(i); f.Anonymous && isText(f.Type) {
			return f.Name, true
		}
	}
	return "", false
}

// embedded reports whether all structs on the way to a field are stored as part
// of the struct around them.
func embedded(t reflect.Type, index []int) bool {
	for i := 1; i < len(index); i++ {
		f := t.FieldByIndex(index[:i])
		if tag, _, _ := strings.Cut(f.Tag.Get("pile"), ","); tag != "" || f.Type == reflect.TypeFor[Box]() || isText(f.Type) {
			return false
		}
		if f.Type.Kind() == reflect.Pointer && !f.IsExported() {
			return false // cannot be set when it is read
		}
	}
	return true
}

// decodeValue stores x, a value of the format, in v.
func decodeValue(x any, v reflect.Value) error {
	mismatch := func() error { return fmt.Errorf("a stored %s does not fit in %v", kindOf(x), v.Type()) }
	if x == nil {
		v.SetZero()
		return nil
	}
	if v.Kind() == reflect.Interface {
		// The marker keeps the original, so a list in it must not be shared.
		c := reflect.ValueOf(format.MapPlaces(x, func(x any) any { return x }))
		if !c.Type().AssignableTo(v.Type()) {
			return mismatch()
		}
		v.Set(c)
		return nil
	}
	if s, ok := x.(string); ok && v.CanAddr() && reflect.PointerTo(v.Type()).Implements(unmarshaler) {
		return v.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(s))
	}
	if v.Kind() == reflect.Pointer {
		n := reflect.New(v.Type().Elem())
		if err := decodeValue(x, n.Elem()); err != nil {
			return err
		}
		v.Set(n)
		return nil
	}
	switch x := x.(type) {
	case Pos, Block, Box, Facing, Vector:
		if reflect.TypeOf(x) != v.Type() {
			return mismatch()
		}
		v.Set(reflect.ValueOf(x))
		return nil
	case bool:
		if v.Kind() != reflect.Bool {
			return mismatch()
		}
		v.SetBool(x)
		return nil
	case string:
		if v.Kind() != reflect.String {
			return mismatch()
		}
		v.SetString(x)
		return nil
	case int64, uint64, float64:
		if !setNumber(x, v) {
			return mismatch()
		}
		return nil
	case []byte:
		if v.Kind() != reflect.Slice || v.Type().Elem().Kind() != reflect.Uint8 {
			return mismatch()
		}
		v.SetBytes(append([]byte{}, x...))
		return nil
	case []any:
		switch {
		case isPlace(v.Type()):
			return mismatch()
		case v.Kind() == reflect.Slice:
			v.Set(reflect.MakeSlice(v.Type(), len(x), len(x)))
		case v.Kind() != reflect.Array || v.Len() != len(x):
			return mismatch()
		}
		for i, e := range x {
			if err := decodeValue(e, v.Index(i)); err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
		}
		return nil
	case map[string]any:
		return decodeMap(x, v, mismatch)
	}
	return mismatch()
}

func decodeMap(x map[string]any, v reflect.Value, mismatch func() error) error {
	switch {
	case isPlace(v.Type()):
		return mismatch()
	case v.Kind() == reflect.Map && v.Type().Key().Kind() == reflect.String:
		v.Set(reflect.MakeMapWithSize(v.Type(), len(x)))
		for k, e := range x {
			n := reflect.New(v.Type().Elem()).Elem()
			if err := decodeValue(e, n); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			v.SetMapIndex(reflect.ValueOf(k).Convert(v.Type().Key()), n)
		}
		return nil
	case v.Kind() == reflect.Struct:
		fields, err := fieldsOf(v.Type())
		if err != nil {
			return err
		}
		for _, f := range fields {
			e, ok := x[f.name]
			if !ok {
				continue
			}
			to := v
			for _, i := range f.index {
				if to.Kind() == reflect.Pointer {
					if to.IsNil() {
						to.Set(reflect.New(to.Type().Elem()))
					}
					to = to.Elem()
				}
				to = to.Field(i)
			}
			if err := decodeValue(e, to); err != nil {
				return fmt.Errorf("%s: %w", f.name, err)
			}
		}
		return nil
	}
	return mismatch()
}

func isPlace(t reflect.Type) bool {
	switch t {
	case reflect.TypeFor[Pos](), reflect.TypeFor[Block](), reflect.TypeFor[Box](), reflect.TypeFor[Facing](), reflect.TypeFor[Vector]():
		return true
	}
	return false
}

// setNumber stores a number if v can hold it without changing it. Whole numbers
// fit in fractional types, but not the reverse.
func setNumber(x any, v reflect.Value) bool {
	i, isInt := x.(int64)
	u, isUint := x.(uint64)
	if isInt && i >= 0 {
		u, isUint = uint64(i), true
	} else if isUint && u <= math.MaxInt64 {
		i, isInt = int64(u), true
	}
	switch {
	case v.CanInt() && isInt && !v.OverflowInt(i):
		v.SetInt(i)
	case v.CanUint() && isUint && !v.OverflowUint(u):
		v.SetUint(u)
	case v.CanFloat() && (isInt || isUint):
		if isInt {
			v.SetFloat(float64(i))
		} else {
			v.SetFloat(float64(u))
		}
		f := v.Float()
		return isInt && f < 1<<63 && int64(f) == i || !isInt && f < 1<<64 && uint64(f) == u
	case v.CanFloat() && !v.OverflowFloat(x2f(x)):
		v.SetFloat(x2f(x))
	default:
		return false
	}
	return true
}

func x2f(x any) float64 { f, _ := x.(float64); return f }

func kindOf(x any) string {
	switch x.(type) {
	case bool:
		return "bool"
	case string:
		return "text"
	case int64, uint64:
		return "whole number"
	case float64:
		return "number"
	case []byte:
		return "byte slice"
	case []any:
		return "list"
	case map[string]any:
		return "map"
	}
	return strings.TrimPrefix(fmt.Sprintf("%T", x), "format.")
}

// movePlace moves a place of a marker by whole blocks.
func movePlace(v any, by cube.Pos) any {
	switch v := v.(type) {
	case Pos:
		return Pos{v[0] + float64(by[0]), v[1] + float64(by[1]), v[2] + float64(by[2])}
	case Block:
		return addBlock(v, by)
	case Box:
		return Box{Min: addBlock(v.Min, by), Max: addBlock(v.Max, by)}
	}
	return v
}

func addBlock(b Block, by cube.Pos) Block { return Block{b[0] + by[0], b[1] + by[1], b[2] + by[2]} }

// turnPlace turns a place a quarter clockwise, seen from above, in an area that
// is sizeZ blocks long.
func turnPlace(v any, sizeZ int) any {
	block := func(b Block) Block { return Block{sizeZ - 1 - b[2], b[1], b[0]} }
	switch v := v.(type) {
	case Pos:
		return Pos{float64(sizeZ) - v[2], v[1], v[0]}
	case Vector:
		return Vector{0 - v[2], v[1], v[0]} // 0-x and not -x, which could be -0
	case Facing:
		return Facing{turnYaw(v[0]), v[1]}
	case Block:
		return block(v)
	case Box:
		a, b := block(v.Min), block(v.Max)
		return Box{
			Min: Block{min(a[0], b[0]), a[1], min(a[2], b[2])},
			Max: Block{max(a[0], b[0]), b[1], max(a[2], b[2])},
		}
	}
	return v
}

// turnYaw adds a quarter turn to a yaw, which counts clockwise in degrees. The
// result stays in the range -180 to 180 if yaw is.
func turnYaw(yaw float64) float64 {
	if yaw += 90; yaw > 180 {
		yaw -= 360
	}
	return yaw
}

// placesInside reports whether every position in a value lies in an area of
// blocks. A value without any position is not in it.
func placesInside(v any, lo, hi cube.Pos) bool {
	any1, all := false, true
	inside := func(b Block) bool {
		return b[0] >= lo[0] && b[0] <= hi[0] && b[1] >= lo[1] && b[1] <= hi[1] && b[2] >= lo[2] && b[2] <= hi[2]
	}
	format.MapPlaces(v, func(v any) any {
		in := true
		switch v := v.(type) {
		case Pos:
			// The upper side belongs to the area: a point may lie on top of it.
			for i := range 3 {
				in = in && v[i] >= float64(lo[i]) && v[i] <= float64(hi[i]+1)
			}
		case Block:
			in = inside(v)
		case Box:
			in = inside(v.Min) && inside(v.Max)
		default:
			return v
		}
		any1, all = true, all && in
		return v
	})
	return any1 && all
}

func mapMarkers(markers []Marker, f func(any) any) []Marker {
	out := make([]Marker, len(markers))
	for i, m := range markers {
		out[i] = Marker{Name: m.Name, Dimension: m.Dimension, Value: format.MapPlaces(m.Value, f)}
	}
	return out
}
