package format

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/nbt"
)

// TestNBTValidatorRejectsHostileLengths covers the allocation-amplification
// shapes: a list count that cannot fit, oversized arrays, and deep nesting.
func TestNBTValidatorRejectsHostileLengths(t *testing.T) {
	cases := map[string][]byte{
		// compound{ "x": list<compound> with 2147483647 elements }
		"huge compound list": {0x0a, 0, 0, 0x09, 0x01, 0, 'x', 0x0a, 0xff, 0xff, 0xff, 0x7f},
		// list of strings with a huge count
		"huge string list": {0x0a, 0, 0, 0x09, 0x01, 0, 'x', 0x08, 0xff, 0xff, 0xff, 0x7f},
		// int array claiming 2^30 entries
		"huge int array": {0x0a, 0, 0, 0x0b, 0x01, 0, 'x', 0x00, 0x00, 0x00, 0x40},
		// byte array longer than the blob
		"huge byte array": {0x0a, 0, 0, 0x07, 0x01, 0, 'x', 0xff, 0xff, 0xff, 0x7f},
		// negative list length
		"negative list": {0x0a, 0, 0, 0x09, 0x01, 0, 'x', 0x0a, 0xff, 0xff, 0xff, 0xff},
		// truncated string payload
		"truncated string": {0x0a, 0, 0, 0x08, 0x01, 0, 'x', 0xff, 0x00},
	}
	for name, b := range cases {
		if err := validateNBT(b); err == nil {
			t.Errorf("%s: validator accepted hostile blob", name)
		}
		if _, err := unmarshalNBT(b); err == nil {
			t.Errorf("%s: unmarshalNBT accepted hostile blob", name)
		}
	}

	// Deeply nested compounds must be rejected before the recursive
	// decoder sees them.
	deep := []byte{0x0a, 0, 0}
	for range maxNBTDepth + 10 {
		deep = append(deep, 0x0a, 0x01, 0, 'a')
	}
	for range maxNBTDepth + 11 {
		deep = append(deep, 0x00)
	}
	if err := validateNBT(deep); err == nil {
		t.Error("validator accepted excessively nested compound")
	}
}

// TestNBTValidatorAcceptsRealBlobs checks the validator does not reject
// anything the encoder produces.
func TestNBTValidatorAcceptsRealBlobs(t *testing.T) {
	blob, err := marshalNBT(map[string]any{
		"id": "minecraft:chest", "b": byte(1), "s": int16(2), "i": int32(3),
		"l": int64(4), "f": float32(5), "d": float64(6),
		"ba": []byte{1, 2, 3}, "ia": []int32{1, 2}, "la": []int64{9},
		"list":  []any{float32(1), float32(2)},
		"nest":  map[string]any{"deep": map[string]any{"x": int32(1)}},
		"comps": []map[string]any{{"a": int32(1)}, {"b": int32(2)}},
		"empty": []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateNBT(blob); err != nil {
		t.Fatalf("validator rejected an encoder-produced blob: %v", err)
	}
	if _, err := unmarshalNBT(blob); err != nil {
		t.Fatal(err)
	}
}

// TestNBTWriterRefusesWhatTheReaderCannotRead: near the nesting limit the writer and
// the reader must agree, whatever the leaf is. The number of lists is no limit of its own.
func TestNBTWriterRefusesWhatTheReaderCannotRead(t *testing.T) {
	lists := func(n int) map[string]any {
		m := map[string]any{}
		for i := range n {
			switch key := fmt.Sprintf("k%04d", i); i % 4 {
			case 0:
				m[key] = []int32{1}
			case 1:
				m[key] = []byte{1}
			case 2:
				m[key] = []int64{1}
			case 3:
				m[key] = []any{int32(1)}
			}
		}
		return m
	}
	nested := func(depth int, leaf any) map[string]any {
		m := map[string]any{"v": leaf}
		for range depth {
			m = map[string]any{"v": m}
		}
		return m
	}
	refused := 0
	check := func(what string, m map[string]any) {
		t.Helper()
		b, err := MarshalNBT(m)
		if err != nil {
			refused++
			return
		}
		if _, err := UnmarshalNBT(b); err != nil {
			t.Fatalf("%s: written and cannot be read: %v", what, err)
		}
	}
	for _, n := range []int{510, 520, 5000} {
		check(fmt.Sprintf("%d lists", n), lists(n))
	}
	if refused != 0 {
		t.Fatal("a compound with many scalar lists was refused")
	}
	for depth := 58; depth <= 66; depth++ {
		for _, leaf := range []any{[]int32{1}, []byte{1}, []int64{1}, []string{"a"}, []float32{1}, []float64{1}, []int16{1}, []any{int32(1)}, []int32{}} {
			check(fmt.Sprintf("%T at %d", leaf, depth), nested(depth, leaf))
		}
	}
	if refused == 0 {
		t.Fatal("nothing was refused, so the nesting limit is not where this test thinks")
	}
}

// TestNBTDecoderMatchesGophertunnel: dragonfly expects the Go types gophertunnel
// decodes into, so pile's own decoder must produce the same ones.
func TestNBTDecoderMatchesGophertunnel(t *testing.T) {
	compound := map[string]any{
		"byte": byte(200), "short": int16(-2), "int": int32(-3), "long": int64(-4),
		"float": float32(1.5), "double": -2.25, "string": "héllo", "empty string": "",
		"byte array": [3]byte{1, 2, 255}, "int array": [4]int32{1, -2, 3, -4}, "long array": [2]int64{5, -6},
		"no bytes": [0]byte{}, "no ints": [0]int32{}, "no longs": [0]int64{},
		"empty list": []any{}, "bytes": []byte{1, 2, 255}, "ints": []int32{1, -2}, "longs": []int64{3, -4},
		"shorts": []int16{1, -2}, "floats": []float32{1, 2}, "doubles": []float64{3, 4}, "strings": []string{"a", ""},
		"arrays":    []any{[2]int32{1, 2}, [1]int32{3}},
		"lists":     []any{[]any{}, []int32{1}, []any{"x"}},
		"compounds": []any{map[string]any{}, map[string]any{"a": []byte{1}}},
		"compound":  map[string]any{"nested": map[string]any{"x": int32(1)}, "empty": map[string]any{}},
	}
	b, err := MarshalNBT(compound)
	if err != nil {
		t.Fatal(err)
	}
	got, err := UnmarshalNBT(b)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := nbt.UnmarshalEncoding(b, &want, nbt.LittleEndian); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(compound) {
		t.Fatalf("decoded %d fields, want %d", len(want), len(compound))
	}
	for k, w := range want {
		if !reflect.DeepEqual(got[k], w) {
			t.Errorf("%s: got %T %v, gophertunnel gives %T %v", k, got[k], got[k], w, w)
		}
	}
	// Decoded values must not alias the input, which the caller may reuse.
	clear(b)
	if !reflect.DeepEqual(got, want) {
		t.Error("the decoded value changed with the input buffer")
	}
}
