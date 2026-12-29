package format

import (
	"fmt"
	"maps"
	"math"
	"slices"
)

// The data of a marker consists of values. A value is one of:
//
//	nil, bool, int64, uint64, float64, string, []byte,
//	[]any and map[string]any, which hold more values,
//	Pos, Block, Box, Facing and Vector.
//
// The last five say what the numbers mean, so that they can be changed along
// with the blocks when a world is moved or a structure is turned.
type (
	// Pos is an exact position. It moves and turns with the blocks. A
	// mgl64.Vec3 converts to it: Pos(v).
	Pos [3]float64
	// Block is the position of one block. It moves and turns with the blocks. A
	// cube.Pos converts to it: Block(p).
	Block [3]int
	// Box is an area of blocks. Both corners are part of it. It moves and turns
	// with the blocks.
	Box struct{ Min, Max Block }
	// Facing is a yaw and a pitch in degrees. It turns with the blocks. A
	// cube.Rotation converts to it: Facing(r).
	Facing [2]float64
	// Vector is a direction with a length, such as a push. It turns with the
	// blocks but does not move. A mgl64.Vec3 converts to it: Vector(v).
	Vector [3]float64
)

// Tags of encoded values.
const (
	valNull   = 0
	valFalse  = 1
	valTrue   = 2
	valInt    = 3
	valUint   = 4
	valFloat  = 5
	valText   = 6
	valBytes  = 7
	valList   = 8
	valMap    = 9
	valPos    = 16
	valBlock  = 17
	valBox    = 18
	valFacing = 19
	valVector = 20
)

// maxBlockCoord bounds the coordinates of blocks in values, so that moving one
// cannot overflow. Every block a world can hold is well inside.
const maxBlockCoord = 1 << 40

// maxValues is the most values the markers of one file hold in total.
const maxValues = 1 << 22

// valueWriter encodes values, counting them.
type valueWriter struct {
	w *writer
	n int
}

func (v *valueWriter) value(x any, depth int) error {
	if v.n++; v.n > maxValues {
		return fmt.Errorf("markers hold more than %d values", maxValues)
	}
	if depth > maxValueDepth {
		return fmt.Errorf("values are nested deeper than %d", maxValueDepth)
	}
	w := v.w
	switch x := x.(type) {
	case nil:
		w.u8(valNull)
	case bool:
		if x {
			w.u8(valTrue)
		} else {
			w.u8(valFalse)
		}
	case int64:
		w.u8(valInt)
		w.svarint(x)
	case uint64:
		w.u8(valUint)
		w.uvarint(x)
	case float64:
		return v.floats(valFloat, x)
	case string:
		if err := checkString(x, "text"); err != nil {
			return err
		}
		w.u8(valText)
		w.str(x)
	case []byte:
		if err := checkBlob(x, "bytes"); err != nil {
			return err
		}
		w.u8(valBytes)
		w.blob(x)
	case []any:
		w.u8(valList)
		w.uvarint(uint64(len(x)))
		for i, e := range x {
			if err := v.value(e, depth+1); err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
		}
	case map[string]any:
		w.u8(valMap)
		w.uvarint(uint64(len(x)))
		for _, k := range slices.Sorted(maps.Keys(x)) {
			if err := checkString(k, "field name"); err != nil {
				return err
			}
			w.str(k)
			if err := v.value(x[k], depth+1); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
		}
	case Pos:
		return v.floats(valPos, x[:]...)
	case Facing:
		return v.floats(valFacing, x[:]...)
	case Vector:
		return v.floats(valVector, x[:]...)
	case Block:
		w.u8(valBlock)
		return v.block(x)
	case Box:
		if x.Min[0] > x.Max[0] || x.Min[1] > x.Max[1] || x.Min[2] > x.Max[2] {
			return fmt.Errorf("box %v to %v: the first corner must be the lower one", x.Min, x.Max)
		}
		w.u8(valBox)
		if err := v.block(x.Min); err != nil {
			return err
		}
		return v.block(x.Max)
	default:
		return fmt.Errorf("a value of type %T cannot be stored", x)
	}
	return nil
}

func (v *valueWriter) floats(tag uint8, fs ...float64) error {
	v.w.u8(tag)
	for _, f := range fs {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("%v is not a number that can be stored", f)
		}
		v.w.f64(f)
	}
	return nil
}

func (v *valueWriter) block(b Block) error {
	for _, c := range b {
		if int64(c) < -maxBlockCoord || int64(c) > maxBlockCoord {
			return fmt.Errorf("block position %v is out of range", b)
		}
		v.w.svarint(int64(c))
	}
	return nil
}

// valueReader decodes values, counting them.
type valueReader struct {
	r      *reader
	n      int
	budget *budget
}

func (v *valueReader) value(depth int) (any, error) {
	if v.n++; v.n > maxValues {
		return nil, corruptf("markers hold more than %d values", maxValues)
	}
	if depth > maxValueDepth {
		return nil, corruptf("values are nested deeper than %d", maxValueDepth)
	}
	if err := v.budget.charge(48); err != nil {
		return nil, err
	}
	r := v.r
	tag, err := r.u8()
	if err != nil {
		return nil, err
	}
	switch tag {
	case valNull:
		return nil, nil
	case valFalse:
		return false, nil
	case valTrue:
		return true, nil
	case valInt:
		return r.svarint()
	case valUint:
		return r.uvarint()
	case valFloat:
		var f [1]float64
		err := v.floats(f[:])
		return f[0], err
	case valText:
		return r.str()
	case valBytes:
		p, err := r.blob()
		return bytesClone(p), err
	case valList:
		n, err := r.count(uint64(r.remaining()), "list")
		if err != nil {
			return nil, err
		}
		l := make([]any, 0, min(n, maxPrealloc))
		for range n {
			e, err := v.value(depth + 1)
			if err != nil {
				return nil, err
			}
			l = append(l, e)
		}
		return l, nil
	case valMap:
		n, err := r.count(uint64(r.remaining()), "map")
		if err != nil {
			return nil, err
		}
		m := make(map[string]any, min(n, maxPrealloc))
		prev := ""
		for i := range n {
			k, err := r.str()
			if err != nil {
				return nil, err
			}
			if i > 0 && k <= prev {
				return nil, corruptf("map keys are out of order")
			}
			prev = k
			if err := v.budget.charge(64 + int64(len(k))); err != nil {
				return nil, err
			}
			if m[k], err = v.value(depth + 1); err != nil {
				return nil, err
			}
		}
		return m, nil
	case valPos:
		var p Pos
		err := v.floats(p[:])
		return p, err
	case valFacing:
		var f Facing
		err := v.floats(f[:])
		return f, err
	case valVector:
		var p Vector
		err := v.floats(p[:])
		return p, err
	case valBlock:
		return v.block()
	case valBox:
		var b Box
		if b.Min, err = v.block(); err != nil {
			return nil, err
		}
		if b.Max, err = v.block(); err != nil {
			return nil, err
		}
		if b.Min[0] > b.Max[0] || b.Min[1] > b.Max[1] || b.Min[2] > b.Max[2] {
			return nil, corruptf("a box whose first corner is not the lower one")
		}
		return b, nil
	}
	return nil, corruptf("a value of type %d", tag)
}

func (v *valueReader) floats(out []float64) error {
	for i := range out {
		b, err := v.r.u64()
		if err != nil {
			return err
		}
		if out[i] = math.Float64frombits(b); math.IsNaN(out[i]) || math.IsInf(out[i], 0) {
			return corruptf("a value is not a finite number")
		}
	}
	return nil
}

func (v *valueReader) block() (b Block, err error) {
	for i := range b {
		c, err := v.r.svarint()
		if err != nil {
			return b, err
		}
		if int64(c) < -maxBlockCoord || int64(c) > maxBlockCoord {
			return b, corruptf("a block position out of range")
		}
		b[i] = int(c)
	}
	return b, nil
}

// bytesClone copies p. An empty result is not nil, so that it stays a value.
func bytesClone(p []byte) []byte { return append([]byte{}, p...) }

// MapPlaces returns a copy of a value in which f replaced every Pos, Block, Box,
// Facing and Vector, however deep.
func MapPlaces(v any, f func(any) any) any {
	switch v := v.(type) {
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = MapPlaces(e, f)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = MapPlaces(e, f)
		}
		return out
	case Pos, Block, Box, Facing, Vector:
		return f(v)
	case []byte:
		return bytesClone(v)
	}
	return v
}
