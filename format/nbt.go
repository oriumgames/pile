package format

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"reflect"
	"slices"
)

// Pile stores NBT blobs in little-endian (Bedrock disk) encoding. It produces and
// accepts the same Go types as gophertunnel, but not through gophertunnel's codec:
// the encoder there emits map keys in random order, and the decoder there refuses
// valid blobs with many byte, int or long lists.

// NBT tag types (shared by all NBT encodings).
const (
	tagEnd       = 0
	tagByte      = 1
	tagShort     = 2
	tagInt       = 3
	tagLong      = 4
	tagFloat     = 5
	tagDouble    = 6
	tagByteArray = 7
	tagString    = 8
	tagList      = 9
	tagCompound  = 10
	tagIntArray  = 11
	tagLongArray = 12
)

// MarshalNBT encodes a compound in little-endian NBT with keys in sorted order,
// so identical content yields identical bytes. It accepts the Go types produced
// by UnmarshalNBT, plus bool and int for maps built in code. It returns an
// error for content UnmarshalNBT would refuse.
func MarshalNBT(m map[string]any) ([]byte, error) { return marshalNBT(m) }

// UnmarshalNBT decodes a little-endian NBT compound. It is safe on untrusted
// input and returns an error wrapping ErrCorrupt for a malformed or
// non-canonical blob.
func UnmarshalNBT(b []byte) (map[string]any, error) { return unmarshalNBT(b) }

// marshalNBT encodes a compound in little-endian NBT with an empty root name.
// Decoding and encoding again preserves tag types exactly.
func marshalNBT(m map[string]any) ([]byte, error) {
	w := &writer{b: make([]byte, 0, 128)}
	w.u8(tagCompound)
	w.u16(0) // empty root name
	var n nbtBudget
	if err := nbtCompound(w, m, 0, &n); err != nil {
		return nil, err
	}
	return w.bytes(), nil
}

// nbtBudget counts the containers a value encodes into, so the writer refuses
// what the reader refuses (§8). The accounting must match nbtvalidate.go: every
// nested container is charged one, the root is not.
type nbtBudget struct{ n int }

// scalarList checks the nesting of a list of scalars at depth. The reader walks each
// element one level below the list, so a list on the last level may only be
// empty.
func scalarList(length, depth int) error {
	if length > 0 && depth+1 > maxNBTDepth {
		return fmt.Errorf("pile: nbt nested deeper than %d", maxNBTDepth)
	}
	return nil
}

func (b *nbtBudget) charge(n int) error {
	b.n += n
	if b.n > maxNBTElements {
		return fmt.Errorf("pile: nbt decodes into more than %d containers", maxNBTElements)
	}
	return nil
}

// unmarshalNBT decodes a little-endian NBT compound. It validates the blob
// first, so the decoder can trust every length, tag and nesting level.
func unmarshalNBT(b []byte) (map[string]any, error) {
	if err := validateNBT(b); err != nil {
		return nil, err
	}
	d := &nbtDecoder{b: b[3:]} // root tag and empty name
	return d.compound(), nil
}

// nbtDecoder decodes a blob that validateNBT accepted. It checks nothing itself.
type nbtDecoder struct{ b []byte }

func (d *nbtDecoder) take(n int) []byte {
	v := d.b[:n]
	d.b = d.b[n:]
	return v
}

func (d *nbtDecoder) u8() byte    { return d.take(1)[0] }
func (d *nbtDecoder) u16() uint16 { return binary.LittleEndian.Uint16(d.take(2)) }
func (d *nbtDecoder) u32() uint32 { return binary.LittleEndian.Uint32(d.take(4)) }
func (d *nbtDecoder) u64() uint64 { return binary.LittleEndian.Uint64(d.take(8)) }
func (d *nbtDecoder) str() string { return string(d.take(int(d.u16()))) }

func (d *nbtDecoder) compound() map[string]any {
	m := map[string]any{}
	for {
		t := d.u8()
		if t == tagEnd {
			return m
		}
		k := d.str()
		m[k] = d.payload(t)
	}
}

// payload decodes one value. Lists become slices and arrays become fixed-size Go
// arrays, which is how the encoder tells the two apart.
func (d *nbtDecoder) payload(t byte) any {
	switch t {
	case tagByte:
		return d.u8()
	case tagShort:
		return int16(d.u16())
	case tagInt:
		return int32(d.u32())
	case tagLong:
		return int64(d.u64())
	case tagFloat:
		return math.Float32frombits(d.u32())
	case tagDouble:
		return math.Float64frombits(d.u64())
	case tagString:
		return d.str()
	case tagByteArray:
		return fixedArray(d.take(int(d.u32())))
	case tagIntArray:
		return fixedArray(d.ints())
	case tagLongArray:
		return fixedArray(d.longs())
	case tagList:
		return d.list()
	case tagCompound:
		return d.compound()
	}
	panic(fmt.Sprintf("pile: nbt tag %d passed validation", t))
}

func (d *nbtDecoder) list() any {
	switch t := d.u8(); t {
	case tagByte:
		return bytes.Clone(d.take(int(d.u32())))
	case tagInt:
		return d.ints()
	case tagLong:
		return d.longs()
	default:
		s := make([]any, d.u32())
		for i := range s {
			s[i] = d.payload(t)
		}
		return s
	}
}

func (d *nbtDecoder) ints() []int32 {
	s := make([]int32, d.u32())
	for i := range s {
		s[i] = int32(d.u32())
	}
	return s
}

func (d *nbtDecoder) longs() []int64 {
	s := make([]int64, d.u32())
	for i := range s {
		s[i] = int64(d.u64())
	}
	return s
}

// fixedArray copies a slice into a Go array of the same length.
func fixedArray[T any](s []T) any {
	v := reflect.New(reflect.ArrayOf(len(s), reflect.TypeFor[T]())).Elem()
	reflect.Copy(v, reflect.ValueOf(s))
	return v.Interface()
}

// maxNBTStringWrite is the longest NBT string or key, for writing and for
// reading. The length field is a u16, but Bedrock NBT readers take it as a
// signed int16, so a longer one fails to parse (§1).
const maxNBTStringWrite = 1<<15 - 1

// nbtString writes an NBT string: uint16 length + bytes.
func nbtString(w *writer, s string) error {
	if len(s) > maxNBTStringWrite {
		return fmt.Errorf("pile: nbt string is %d bytes, and this release's decoder refuses any past %d", len(s), maxNBTStringWrite)
	}
	w.u16(uint16(len(s)))
	w.raw([]byte(s))
	return nil
}

// nbtTagType returns the tag type a value encodes as.
func nbtTagType(v any) (byte, error) {
	switch v.(type) {
	case byte, int8, bool:
		return tagByte, nil
	case int16, uint16:
		return tagShort, nil
	case int32, uint32:
		return tagInt, nil
	case int64, uint64, int:
		return tagLong, nil
	case float32:
		return tagFloat, nil
	case float64:
		return tagDouble, nil
	case string:
		return tagString, nil
	case map[string]any:
		return tagCompound, nil
	case []any, []string, []float32, []float64, []int16, []map[string]any,
		[]byte, []int32, []int64:
		// Slices encode as lists and fixed-size arrays as NBT arrays, as in
		// gophertunnel, so pile and dragonfly's mcdb provider write identical
		// NBT.
		return tagList, nil
	case nil:
		return 0, fmt.Errorf("pile: cannot encode nil nbt value")
	default:
		// gophertunnel decodes NBT arrays into fixed-size Go arrays; entity
		// UUIDs are [4]int32.
		if t, ok := arrayTagType(v); ok {
			return t, nil
		}
		return 0, fmt.Errorf("pile: cannot encode nbt value of type %T", v)
	}
}

// arrayTagType maps fixed-size Go arrays to NBT array tags.
func arrayTagType(v any) (byte, bool) {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Array {
		return 0, false
	}
	switch rv.Type().Elem().Kind() {
	case reflect.Uint8:
		return tagByteArray, true
	case reflect.Int32:
		return tagIntArray, true
	case reflect.Int64:
		return tagLongArray, true
	}
	return 0, false
}

// nbtPayload writes the payload of a value (no tag type, no name).
func nbtPayload(w *writer, v any, depth int, n *nbtBudget) error {
	// Checked here as well as in nbtCompound, because a chain of nested lists
	// never reaches a compound.
	if depth > maxNBTDepth {
		return fmt.Errorf("pile: nbt nested deeper than %d", maxNBTDepth)
	}
	switch x := v.(type) {
	case byte:
		w.u8(x)
	case int8:
		w.u8(uint8(x))
	case bool:
		if x {
			w.u8(1)
		} else {
			w.u8(0)
		}
	case int16:
		w.u16(uint16(x))
	case uint16:
		w.u16(x)
	case int32:
		w.u32(uint32(x))
	case uint32:
		w.u32(x)
	case int64:
		w.u64(uint64(x))
	case uint64:
		w.u64(x)
	case int:
		w.u64(uint64(int64(x)))
	case float32:
		w.f32(x)
	case float64:
		w.f64(x)
	case string:
		return nbtString(w, x)
	case []byte:
		if err := scalarList(len(x), depth); err != nil {
			return err
		}
		w.u8(emptyListType(len(x), tagByte))
		w.i32(int32(len(x)))
		w.raw(x)
	case []int32:
		if err := scalarList(len(x), depth); err != nil {
			return err
		}
		w.u8(emptyListType(len(x), tagInt))
		w.i32(int32(len(x)))
		for _, e := range x {
			w.u32(uint32(e))
		}
	case []int64:
		if err := scalarList(len(x), depth); err != nil {
			return err
		}
		w.u8(emptyListType(len(x), tagLong))
		w.i32(int32(len(x)))
		for _, e := range x {
			w.u64(uint64(e))
		}
	case map[string]any:
		return nbtCompound(w, x, depth, n)
	case []float32:
		if err := scalarList(len(x), depth); err != nil {
			return err
		}
		w.u8(emptyListType(len(x), tagFloat))
		w.i32(int32(len(x)))
		for _, e := range x {
			w.f32(e)
		}
	case []float64:
		if err := scalarList(len(x), depth); err != nil {
			return err
		}
		w.u8(emptyListType(len(x), tagDouble))
		w.i32(int32(len(x)))
		for _, e := range x {
			w.f64(e)
		}
	case []int16:
		if err := scalarList(len(x), depth); err != nil {
			return err
		}
		w.u8(emptyListType(len(x), tagShort))
		w.i32(int32(len(x)))
		for _, e := range x {
			w.u16(uint16(e))
		}
	case []string:
		if err := scalarList(len(x), depth); err != nil {
			return err
		}
		w.u8(emptyListType(len(x), tagString))
		w.i32(int32(len(x)))
		for _, e := range x {
			if err := nbtString(w, e); err != nil {
				return err
			}
		}
	case []map[string]any:
		w.u8(emptyListType(len(x), tagCompound))
		w.i32(int32(len(x)))
		// Every element is a container, as the reader counts them.
		if err := n.charge(len(x)); err != nil {
			return err
		}
		for _, e := range x {
			if err := nbtCompound(w, e, depth+1, n); err != nil {
				return err
			}
		}
	case []any:
		if len(x) == 0 {
			w.u8(tagEnd)
			w.i32(0)
			return nil
		}
		et, err := nbtTagType(x[0])
		if err != nil {
			return err
		}
		if et != tagCompound && et != tagList {
			if err := scalarList(len(x), depth); err != nil {
				return err
			}
		}
		w.u8(et)
		w.i32(int32(len(x)))
		// Each compound or list element is a container; scalars share one
		// slice.
		if et == tagCompound || et == tagList {
			if err := n.charge(len(x)); err != nil {
				return err
			}
		}
		for _, e := range x {
			t, err := nbtTagType(e)
			if err != nil {
				return err
			}
			if t != et {
				return fmt.Errorf("pile: mixed element types in nbt list (%d vs %d)", t, et)
			}
			if err := nbtPayload(w, e, depth+1, n); err != nil {
				return err
			}
		}
	default:
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Array {
			ln := rv.Len()
			switch rv.Type().Elem().Kind() {
			case reflect.Uint8:
				w.i32(int32(ln))
				for i := range ln {
					w.u8(uint8(rv.Index(i).Uint()))
				}
				return nil
			case reflect.Int32:
				w.i32(int32(ln))
				for i := range ln {
					w.u32(uint32(rv.Index(i).Int()))
				}
				return nil
			case reflect.Int64:
				w.i32(int32(ln))
				for i := range ln {
					w.u64(uint64(rv.Index(i).Int()))
				}
				return nil
			}
		}
		return fmt.Errorf("pile: cannot encode nbt value of type %T", v)
	}
	return nil
}

// emptyListType returns the element type byte for a list. An empty list is
// always TAG_End: a decoded one loses its element type, so any other choice
// would not round trip.
func emptyListType(n int, elem byte) byte {
	if n == 0 {
		return tagEnd
	}
	return elem
}

// nbtCompound writes a compound payload with keys in sorted order.
func nbtCompound(w *writer, m map[string]any, depth int, n *nbtBudget) error {
	// The decoder refuses deeper nesting, so this would be unreadable.
	if depth > maxNBTDepth {
		return fmt.Errorf("pile: nbt nested deeper than %d", maxNBTDepth)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		t, err := nbtTagType(m[k])
		if err != nil {
			return fmt.Errorf("%w (key %q)", err, k)
		}
		// A compound or list field is a nested container (§8). The root is not
		// charged.
		if t == tagCompound || t == tagList {
			if err := n.charge(1); err != nil {
				return err
			}
		}
		w.u8(t)
		if err := nbtString(w, k); err != nil {
			return err
		}
		if err := nbtPayload(w, m[k], depth+1, n); err != nil {
			return err
		}
	}
	w.u8(tagEnd)
	return nil
}
