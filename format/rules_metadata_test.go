package format

import (
	"bytes"
	"testing"

	"github.com/df-mc/dragonfly/server/world"
)

// TestSettingsExtraKeysPreserved is the metadata-extensibility rule.
func TestSettingsExtraKeysPreserved(t *testing.T) {
	reg := testRegistry(t)
	settings, err := marshalNBT(map[string]any{
		"name": "x", "futureSetting": int32(7),
	})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := WriteWorld(&buf, &WorldData{Settings: settings}, reg, Options{Compression: CompressionNone}); err != nil {
		t.Fatal(err)
	}
	got, err := ReadMeta(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	m, err := UnmarshalNBT(got.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if m["futureSetting"] != int32(7) {
		t.Fatalf("format dropped an unknown settings key: %v", m)
	}
	_ = world.Overworld
}

// TestRejectsMetaSchemaViolations: §7 fixes the tag of every field it names,
// and a dynamically typed decoder cannot tell afterwards which tag a value came
// from, so the blobs have to be right on the way in.
func TestRejectsMetaSchemaViolations(t *testing.T) {
	reg := testRegistry(t)
	write := func(d *WorldData) error {
		var buf bytes.Buffer
		return WriteWorld(&buf, d, reg, Options{Compression: CompressionNone})
	}

	// time is a long, not an int.
	d := testWorld(t, reg)
	bad, err := marshalNBT(map[string]any{"name": "x", "time": int32(5)})
	if err != nil {
		t.Fatal(err)
	}
	d.Settings = bad
	if err := write(d); err == nil {
		t.Fatal("settings with time as an int were accepted")
	}
}

// TestMetadataFieldsAreOptional: §7 makes presence a convention and spelling a
// rule. A writer that demanded a field made the two halves contradict each
// other, and rejected a compound the specification calls valid.
func TestMetadataFieldsAreOptional(t *testing.T) {
	reg := testRegistry(t)
	empty := []byte{0x0a, 0, 0, 0x00} // an empty canonical compound
	for _, blob := range []struct {
		name string
		set  func(*WorldData)
	}{
		{"settings", func(d *WorldData) { d.Settings = empty }},
	} {
		d := testWorld(t, reg)
		blob.set(d)
		var buf bytes.Buffer
		if err := WriteWorld(&buf, d, reg, Options{Compression: CompressionNone}); err != nil {
			t.Errorf("an empty %s compound was rejected: %v", blob.name, err)
		}
	}

	// Spelling is still a rule: a present field with the wrong tag is invalid.
	// TestRejectsMetaSchemaViolations covers that for the blobs that remain.
}

// TestReaderEnforcesMetadataSchemas: the schema was checked when a file was
// written and not when one was read, so the two halves of this package
// disagreed about what a valid file is.
func TestReaderEnforcesMetadataSchemas(t *testing.T) {
	reg := testRegistry(t)
	file := encode(t, testWorld(t, reg), reg, CompressionNone)

	// Splice a mis-tagged settings blob into the meta block by rewriting the
	// whole body: the blob lengths change, so patching in place will not do.
	d, err := ReadWorld(file, reg)
	if err != nil {
		t.Fatal(err)
	}
	// time is a long (§7.1). An int is a second encoding of the same setting,
	// and no decoder into a dynamically typed map can tell afterwards.
	bad, err := marshalNBT(map[string]any{"time": int32(6000)})
	if err != nil {
		t.Fatal(err)
	}
	// The writer refuses it, which is why the file has to be assembled by
	// hand to test the reader at all.
	d.Settings = bad
	var buf bytes.Buffer
	if err := WriteWorld(&buf, d, reg, Options{Compression: CompressionNone}); err == nil {
		t.Fatal("the writer accepted time as an int")
	}
	// And the reader refuses the same bytes when they arrive from elsewhere.
	if err := checkSettingsBlob(bad); err == nil {
		t.Fatal("the shared schema check accepts time as an int")
	}
	if _, _, _, err := readMetaBlobs(&reader{b: metaBody(t, bad)}, 0); err == nil {
		t.Fatal("the reader accepted time as an int")
	}
}

// TestStatsPreservesUnknownKeys: readers ignore keys they do not know, which a
// test reading only writer-generated stats cannot show.
func TestStatsPreservesUnknownKeys(t *testing.T) {
	reg := testRegistry(t)
	file := encode(t, testWorld(t, reg), reg, CompressionNone)
	m, err := ReadMeta(file)
	if err != nil {
		t.Fatal(err)
	}
	_ = m
	// Assemble a body whose stats compound carries a key this version has
	// never heard of.
	stats, err := marshalNBT(map[string]any{
		"biomes": int64(1), "blockStates": int64(1), "chunks": int64(1),
		"filledSections": int64(1), "future": int32(7), "uniqueBlobs": int64(1),
	})
	if err != nil {
		t.Fatal(err)
	}
	body := &writer{}
	body.blob(nil)
	body.blob(nil)
	body.blob(stats)
	body.uvarint(0) // block palette
	body.uvarint(0) // version overrides
	body.uvarint(0) // biome palette
	body.uvarint(0) // blob table
	body.uvarint(0) // chunk records
	hdr := &writer{}
	hdr.raw(headerMagic[:])
	hdr.u16(Version)
	hdr.u8(KindWorld)
	hdr.u8(ModeSolid)
	hdr.u32(FlagUncompressed | FlagStats)
	hdr.i32(writeBlockVersion)
	tail := &writer{}
	tail.u64(0)
	tail.u64(0)
	tail.u64(0)
	tail.u64(0)
	tail.raw(footerMagic[:])
	ftr := &writer{}
	ftr.u64(checkpointHash(hdr.bytes(), body.bytes(), tail.bytes()))
	ftr.raw(tail.bytes())
	withFuture := append(append(hdr.bytes(), body.bytes()...), ftr.bytes()...)

	got, err := ReadMeta(withFuture)
	if err != nil {
		t.Fatalf("a stats compound with an unknown key was rejected: %v", err)
	}
	if !bytes.Contains(got.Stats, []byte("future")) {
		t.Fatal("the unknown stats key was not preserved")
	}
	if _, err := ReadWorld(withFuture, reg); err != nil {
		t.Fatalf("ReadWorld rejected an unknown stats key: %v", err)
	}
}

// TestStatsMissingKeyAccepted: a stats compound is a summary, so a missing key
// is valid and a wrongly tagged one is not.
func TestStatsMissingKeyAccepted(t *testing.T) {
	reg := testRegistry(t)
	partial, err := marshalNBT(map[string]any{"chunks": int64(1)})
	if err != nil {
		t.Fatal(err)
	}
	body := &writer{}
	body.blob(nil)
	body.blob(nil)
	body.blob(partial)
	body.uvarint(0)
	body.uvarint(0)
	body.uvarint(0)
	body.uvarint(0)
	body.uvarint(0)
	hdr := &writer{}
	hdr.raw(headerMagic[:])
	hdr.u16(Version)
	hdr.u8(KindWorld)
	hdr.u8(ModeSolid)
	hdr.u32(FlagUncompressed | FlagStats)
	hdr.i32(writeBlockVersion)
	tail := &writer{}
	tail.u64(0)
	tail.u64(0)
	tail.u64(0)
	tail.u64(0)
	tail.raw(footerMagic[:])
	ftr := &writer{}
	ftr.u64(checkpointHash(hdr.bytes(), body.bytes(), tail.bytes()))
	ftr.raw(tail.bytes())
	file := append(append(hdr.bytes(), body.bytes()...), ftr.bytes()...)
	if _, err := ReadWorld(file, reg); err != nil {
		t.Fatalf("a stats compound missing keys was rejected: %v", err)
	}
}

// TestRejectsStatsSchemaViolations: §4.2 fixes the tag of every counter, on
// the same split §7 uses. A counter absent is valid; one carried as an int is
// a second encoding of the same number.
func TestRejectsStatsSchemaViolations(t *testing.T) {
	ok, err := marshalNBT(map[string]any{"chunks": int64(1), "biomes": int64(2)})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkStatsBlob(ok); err != nil {
		t.Fatalf("a well-typed stats compound was rejected: %v", err)
	}
	if err := checkStatsBlob(nil); err != nil {
		t.Fatalf("an absent stats compound was rejected: %v", err)
	}
	bad, err := marshalNBT(map[string]any{"chunks": int32(1)})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkStatsBlob(bad); err == nil {
		t.Fatal("a counter carried as an int was accepted")
	}
}
