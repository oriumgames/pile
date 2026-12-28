package format

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestRejectsNonMinimalVarints(t *testing.T) {
	r := &reader{b: []byte{0x80, 0x00}} // overlong zero
	if _, err := r.uvarint(); err == nil {
		t.Error("overlong uvarint accepted")
	}
	r = &reader{b: []byte{0x80, 0x00}}
	if _, err := r.svarint(); err == nil {
		t.Error("overlong svarint accepted")
	}
	r = &reader{b: []byte{0x00}}
	if v, err := r.uvarint(); err != nil || v != 0 {
		t.Errorf("minimal zero rejected: %v %v", v, err)
	}
}

// TestRejectsNonUTF8Strings: strings are UTF-8 by rule, or bytewise palette order would
// differ for an implementation that decodes first.
func TestRejectsNonUTF8Strings(t *testing.T) {
	reg := testRegistry(t)
	d := testWorld(t, reg)
	d.Columns[0].UnknownStates = []BlockState{{Name: string([]byte{0xff}), Version: 1}}
	d.Columns[0].Unknown = []UnknownBlock{{Section: -4, Layer: 0, Index: 0, State: 0}}
	d.Columns[0].Col.Chunk.SetBlock(0, -64, 0, 0, placeholderRid(reg))
	var buf bytes.Buffer
	if err := WriteWorld(&buf, d, reg, Options{Compression: CompressionNone}); err == nil {
		t.Fatal("a block state name that is not valid UTF-8 was accepted")
	}
}

// TestReaderRejectsBadStrings is the reader half of the UTF-8 and length rules.
func TestReaderRejectsBadStrings(t *testing.T) {
	w := &writer{}
	w.uvarint(1)
	w.raw([]byte{0xff})
	_, err := (&reader{b: w.bytes()}).str()
	if err == nil {
		t.Fatal("a string that is not valid UTF-8 was accepted")
	}
	if !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("rejected by %v, not by the UTF-8 rule", err)
	}

	w = &writer{}
	w.uvarint(maxStringLen + 1)
	_, err = (&reader{b: w.bytes()}).str()
	if err == nil {
		t.Fatal("a string longer than the ceiling was accepted")
	}
	if !strings.Contains(err.Error(), "exceeds limit") {
		t.Errorf("rejected by %v, not by the ceiling", err)
	}
}

// TestRejectsOversizedBlob: the container's blob length prefix is bounded separately
// from the lengths inside NBT payloads.
func TestRejectsOversizedBlob(t *testing.T) {
	// Reader side: the ceiling must refuse it, not truncation. Only the message tells those
	// errors apart.
	w := &writer{}
	w.uvarint(maxBlobLen + 1)
	_, err := (&reader{b: w.bytes()}).blob()
	if err == nil {
		t.Fatal("a blob length past the ceiling was accepted")
	}
	if !strings.Contains(err.Error(), "exceeds limit") {
		t.Errorf("a length past the ceiling was refused by %v, not by the ceiling", err)
	}
	// The largest legal length passes the ceiling and fails only on input.
	w = &writer{}
	w.uvarint(maxBlobLen)
	_, err = (&reader{b: w.bytes()}).blob()
	if err == nil {
		t.Fatal("a truncated blob was accepted")
	}
	if strings.Contains(err.Error(), "exceeds limit") {
		t.Errorf("the largest legal length hit the ceiling: %v", err)
	}
	// Writer side: opaque user data is bounded too.
	reg := testRegistry(t)
	d := testWorld(t, reg)
	d.UserData = make([]byte, maxBlobLen+1)
	var buf bytes.Buffer
	if err := WriteWorld(&buf, d, reg, Options{Compression: CompressionNone}); err == nil {
		t.Error("an oversized user-data blob was written")
	}
}

// TestRejectsBitsetPadding: set bits above a presence bitset's count are a second
// encoding. Checked through the parsers, which could stop calling the shared helper.
func TestRejectsBitsetPadding(t *testing.T) {
	// A one-section record: bits 1-7 of each presence byte are padding.
	record := func(blockPresence, biomePresence byte) []byte {
		w := &writer{}
		w.svarint(0) // minSection
		w.uvarint(1) // sectionN
		w.u8(blockPresence)
		w.u8(biomePresence)
		w.uvarint(0) // block entities
		w.uvarint(0) // entities
		w.svarint(0) // column tick
		w.uvarint(0) // scheduled ticks
		w.blob(nil)  // user data
		return w.bytes()
	}
	if _, err := parseRecordBody(&reader{b: record(0, 0)}, tableBlobSource(nil, nil, nil), false, 0, 0); err != nil {
		t.Fatalf("a clean record was rejected: %v", err)
	}
	if _, err := parseRecordBody(&reader{b: record(1<<7, 0)}, tableBlobSource(nil, nil, nil), false, 0, 0); err == nil {
		t.Error("block presence padding was accepted")
	}
	if _, err := parseRecordBody(&reader{b: record(0, 1<<7)}, tableBlobSource(nil, nil, nil), false, 0, 0); err == nil {
		t.Error("biome presence padding was accepted")
	}

	// Structure cells use their own parser and their own presence bitset.
	reg := testRegistry(t)
	data, err := NewStructureData([3]int32{1, 1, 1})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := WriteStructure(&buf, data, reg, Options{Compression: CompressionNone}); err != nil {
		t.Fatal(err)
	}
	file := buf.Bytes()
	body := file[headerSize : len(file)-footerSize]
	// The empty structure's body is fixed: four empty metadata blobs, empty block palette
	// with no overrides, empty biome palette, empty blob table, three sizes, three origins,
	// then the cell presence byte.
	const cellPresenceAt = 4 + 2 + 1 + 1 + 3 + 3
	if body[cellPresenceAt] != 0 {
		t.Fatalf("cell presence is not where this test expects it (found 0x%02X)", body[cellPresenceAt])
	}
	bad := bytes.Clone(file)
	bad[headerSize+cellPresenceAt] = 1 << 7
	rehashSolid(bad)
	if _, err := ReadStructure(bad, reg); err == nil {
		t.Error("structure cell presence padding was accepted")
	}
}

// TestRejectsNonCanonicalNBT: compound keys are unique and ascending, and the root is
// unnamed.
func TestRejectsNonCanonicalNBT(t *testing.T) {
	compound := func(root string, keys ...string) []byte {
		w := &writer{}
		w.u8(tagCompound)
		w.b = append(w.b, byte(len(root)), 0)
		w.raw([]byte(root))
		for _, k := range keys {
			w.u8(tagByte)
			w.b = append(w.b, byte(len(k)), 0)
			w.raw([]byte(k))
			w.u8(1)
		}
		w.u8(tagEnd)
		return w.bytes()
	}
	if err := validateNBT(compound("", "a", "b")); err != nil {
		t.Fatalf("a canonical compound was rejected: %v", err)
	}
	if err := validateNBT(compound("", "b", "a")); err == nil {
		t.Error("out-of-order compound keys accepted")
	}
	if err := validateNBT(compound("", "a", "a")); err == nil {
		t.Error("duplicate compound keys accepted")
	}
	if err := validateNBT(compound("named", "a")); err == nil {
		t.Error("a named root compound accepted")
	}
}

// TestOpaqueNBTArraysSurvive: array tags round trip rather than becoming lists, which
// matters for Bedrock fields stored as int arrays.
func TestOpaqueNBTArraysSurvive(t *testing.T) {
	in := map[string]any{
		"ba": [2]byte{1, 2}, "ia": [2]int32{3, 4}, "la": [2]int64{5, 6},
		"list": []int32{7, 8},
	}
	first, err := marshalNBT(in)
	if err != nil {
		t.Fatal(err)
	}
	back, err := unmarshalNBT(first)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"ba": "[2]uint8", "ia": "[2]int32", "la": "[2]int64", "list": "[]int32"} {
		if got := fmt.Sprintf("%T", back[k]); got != want {
			t.Fatalf("%s decoded as %s, want %s: the array/list distinction is lost", k, got, want)
		}
	}
	second, err := marshalNBT(back)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("opaque NBT arrays do not survive a round trip")
	}
}

// TestWriterRejectsDeepNBTLists: the writer applies the depth limit to nested lists, not
// only to compounds.
func TestWriterRejectsDeepNBTLists(t *testing.T) {
	var deep any = byte(1)
	for range maxNBTDepth + 2 {
		deep = []any{deep}
	}
	if _, err := marshalNBT(map[string]any{"deep": deep}); err == nil {
		t.Fatal("a list nested past the depth limit was written")
	}

	// A chain just inside the limit still encodes and reads back.
	var ok any = byte(1)
	for range maxNBTDepth - 4 {
		ok = []any{ok}
	}
	b, err := marshalNBT(map[string]any{"deep": ok})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateNBT(b); err != nil {
		t.Fatalf("a list within the limit does not read back: %v", err)
	}
}

// TestBoundsDecodedNBTContainers: bounding declared lengths by remaining bytes is not
// enough for a list of compounds, where a one-byte element allocates a map.
func TestBoundsDecodedNBTContainers(t *testing.T) {
	// A list of empty compounds: one byte each on the wire, one map each decoded.
	blob := func(n int32) []byte {
		w := &writer{}
		w.u8(tagCompound)
		w.b = append(w.b, 0, 0) // unnamed root
		w.u8(tagList)
		w.b = append(w.b, 1, 0, 'a')
		w.u8(tagCompound)
		w.i32(n)
		for range n {
			w.u8(tagEnd)
		}
		w.u8(tagEnd)
		return w.bytes()
	}
	if err := validateNBT(blob(16)); err != nil {
		t.Fatalf("a small list of compounds was rejected: %v", err)
	}
	if err := validateNBT(blob(maxNBTElements + 1)); err == nil {
		t.Fatal("a list of more compounds than the ceiling was accepted")
	}
	// A list of scalars is one slice however long, so the ceiling must not
	// reject a legal one.
	scalars := &writer{}
	scalars.u8(tagCompound)
	scalars.b = append(scalars.b, 0, 0)
	scalars.u8(tagList)
	scalars.b = append(scalars.b, 1, 0, 'a')
	scalars.u8(tagByte)
	scalars.i32(maxNBTElements + 1)
	scalars.b = append(scalars.b, make([]byte, maxNBTElements+1)...)
	scalars.u8(tagEnd)
	if err := validateNBT(scalars.bytes()); err != nil {
		t.Fatalf("a long list of scalars was rejected: %v", err)
	}
}

// TestRejectsOversizedNBTString drives §1's NBT string ceiling of 32,767, above which
// Bedrock NBT readers see a negative int16. Values and compound keys are read by
// different functions, so both are tested.
func TestRejectsOversizedNBTString(t *testing.T) {
	// Built by hand because marshalNBT refuses these lengths.
	blob := func(key string, valueLen int) []byte {
		w := &writer{}
		w.raw([]byte{tagCompound})
		w.u16(0) // unnamed root
		w.raw([]byte{tagString})
		w.u16(uint16(len(key)))
		w.raw([]byte(key))
		w.u16(uint16(valueLen))
		w.raw(bytes.Repeat([]byte("a"), valueLen))
		w.raw([]byte{tagEnd})
		return w.bytes()
	}
	for _, c := range []struct {
		name string
		blob []byte
		want string
	}{
		{"value at the ceiling", blob("k", maxNBTStringWrite), ""},
		{"value one past it", blob("k", maxNBTStringWrite+1), "string of"},
		{"key one past it", blob(strings.Repeat("k", maxNBTStringWrite+1), 1), "compound key of"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := validateNBT(c.blob)
			if c.want == "" {
				if err != nil {
					t.Fatalf("a blob at the ceiling was refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("an oversized NBT string was accepted")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("refused for the wrong reason: %v", err)
			}
		})
	}
}
