package format

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/df-mc/worldupgrader/blockupgrader"
)

// TestTickReferencePastInt64: the reference was compared as an int, so one past
// 2^63 passed the bound and indexed with a negative number, on a worker
// goroutine where no caller could recover.
func TestTickReferencePastInt64(t *testing.T) {
	w := &writer{}
	hostileMetaPrefix(w)
	hostileEmptyPalettes(w)
	w.uvarint(0) // blob table
	w.uvarint(2) // two columns, so the apply phase runs on workers
	for i := range 2 {
		w.svarint(int64(i)) // dx
		w.svarint(0)        // dz
		w.svarint(0)        // minSection
		w.uvarint(1)
		w.u8(0)
		w.u8(0)
		w.uvarint(0) // block entities
		w.uvarint(0) // entities
		w.svarint(0) // column tick
		w.uvarint(1) // one scheduled tick
		w.u8(0)
		w.svarint(0)
		w.uvarint(math.MaxUint64)
		w.svarint(0)
		w.blob(nil)
	}
	_, err := ReadWorld(hostileSeal(KindWorld, w.bytes(), true), testRegistry(t))
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("got %v, want ErrCorrupt", err)
	}
	src := tableBlobSource([]decBlob{{}}, nil, nil)
	ref := &writer{}
	ref.uvarint(math.MaxUint64)
	if _, err := src(&reader{b: ref.bytes()}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("blob reference: got %v, want ErrCorrupt", err)
	}
}

// TestParallelForPanicReachesTheCaller: a worker's panic has to be one the
// caller can recover from.
func TestParallelForPanicReachesTheCaller(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("the panic was swallowed")
		}
	}()
	parallelFor(64, 4, func(i int) {
		if i == 3 {
			panic("boom")
		}
	})
}

// TestUnmatchedPropertiesStayUnresolved: dragonfly answers a known block with
// unknown properties with the block's default state and reports success.
func TestUnmatchedPropertiesStayUnresolved(t *testing.T) {
	reg := testRegistry(t)
	const name = "minecraft:oak_stairs"
	defaults, ok := reg.DefaultProperties(name)
	if !ok {
		t.Fatalf("%s is not registered", name)
	}
	// A state other than the default, so a wrong answer is visible.
	turned := maps.Clone(defaults)
	turned["weirdo_direction"] = (defaults["weirdo_direction"].(int32) + 1) % 4
	resolve := func(props map[string]any) (uint32, bool) {
		return resolveState(parsedState{name: name, props: props}, reg, writeBlockVersion)
	}
	want, ok := resolve(turned)
	if !ok {
		t.Fatal("an exact state did not resolve")
	}
	if _, got, _ := reg.RuntimeIDToState(want); got["weirdo_direction"] != turned["weirdo_direction"] {
		t.Fatalf("resolved to %v", got)
	}

	// One property too many and one missing: filling in the missing one must not
	// reach the map the preserved state is written back from.
	extra := maps.Clone(turned)
	extra["future"] = "x"
	delete(extra, "upside_down_bit")
	before := maps.Clone(extra)
	if _, ok := resolve(extra); ok {
		t.Error("a state with an unknown property resolved")
	}
	if !maps.Equal(extra, before) {
		t.Errorf("resolving changed the preserved properties: %v", extra)
	}
	bad := maps.Clone(turned)
	bad["weirdo_direction"] = int32(99)
	if _, ok := resolve(bad); ok {
		t.Error("a state with an impossible value resolved")
	}

	// A property the file predates takes its default and nothing else moves.
	for k := range turned {
		if k == "weirdo_direction" {
			continue
		}
		missing := maps.Clone(turned)
		delete(missing, k)
		full := maps.Clone(missing)
		full[k] = defaults[k]
		got, ok1 := resolve(missing)
		exp, ok2 := resolve(full)
		if !ok1 || !ok2 || got != exp {
			t.Errorf("without %s: %d %v, want %d %v", k, got, ok1, exp, ok2)
		}
	}
}

// TestEveryRegisteredStateResolvesToItself guards the comparison above against
// refusing states that are fine.
func TestEveryRegisteredStateResolvesToItself(t *testing.T) {
	reg := testRegistry(t)
	bad := 0
	for rid := range uint32(len(reg.Blocks())) {
		name, props, ok := reg.RuntimeIDToState(rid)
		if !ok {
			continue
		}
		// Through the wire's own types, as a file would hold them.
		wire := make(map[string]any, len(props))
		for k, v := range props {
			wire[k] = propertyValue(v)
		}
		got, ok := resolveState(parsedState{name: name, props: wire}, reg, writeBlockVersion)
		if !ok {
			if bad++; bad <= 5 {
				t.Errorf("%s%v does not resolve", name, props)
			}
			continue
		}
		up := blockupgrader.Upgrade(blockupgrader.BlockState{Name: name, Properties: maps.Clone(wire), Version: writeBlockVersion})
		if up.Name != name || !sameProperties(up.Properties, wire) {
			continue // the game's own schema renames a few states at this version
		}
		if gotName, gotProps, _ := reg.RuntimeIDToState(got); gotName != name || !sameProperties(props, gotProps) {
			if bad++; bad <= 5 {
				t.Errorf("%s%v resolved to %s%v", name, props, gotName, gotProps)
			}
		}
	}
	if bad > 0 {
		t.Fatalf("%d states affected", bad)
	}
}

// TestNBTWriterRefusesWhatTheReaderCannotRead: gophertunnel's decoder counts
// every byte, int and long list as a level it never leaves.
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
	for n := 440; n <= 520; n++ {
		check(fmt.Sprintf("%d lists", n), lists(n))
	}
	if refused == 0 {
		t.Fatal("nothing was refused, so the limit is not where this test thinks")
	}
	if _, err := MarshalNBT(lists(510)); err != nil {
		t.Fatalf("510 lists are readable and were refused: %v", err)
	}
	for depth := 58; depth <= 66; depth++ {
		for _, leaf := range []any{[]int32{1}, []byte{1}, []int64{1}, []string{"a"}, []float32{1}, []float64{1}, []int16{1}, []any{int32(1)}, []int32{}} {
			check(fmt.Sprintf("%T at %d", leaf, depth), nested(depth, leaf))
		}
	}
}

// oneBlobWorld is a single column of sections sections that all share one
// two-entry blob. With unknown set the entries resolve to nothing.
func oneBlobWorld(t *testing.T, sections int, unknown bool) []byte {
	t.Helper()
	reg := testRegistry(t)
	stone, _ := reg.StateToRuntimeID("minecraft:stone", nil)
	dirt, _ := reg.StateToRuntimeID("minecraft:dirt", nil)
	r := [2]int{0, sections*16 - 1}
	ch := chunk.New(reg, r)
	col := Column{Col: &chunk.Column{Chunk: ch}}
	for i := range ch.Sub() {
		idx := [4096]uint16{0: 1}
		subSetLayer(ch.Sub()[i], 0, makeStorage([]uint32{stone, dirt}, &idx))
	}
	if unknown {
		ph := placeholderRid(reg)
		col.UnknownStates = []BlockState{{Name: "x:a", Properties: map[string]any{}, Version: writeBlockVersion}}
		for i := range ch.Sub() {
			idx := [4096]uint16{0: 1}
			subSetLayer(ch.Sub()[i], 0, makeStorage([]uint32{ph, stone}, &idx))
			for p := 1; p < 4096; p++ {
				col.Unknown = append(col.Unknown, UnknownBlock{Section: int32(i), Index: uint16(p)})
			}
		}
	}
	var buf bytes.Buffer
	if err := WriteWorld(&buf, &WorldData{Columns: []Column{col}}, reg, Options{Compression: CompressionBest}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestExplicitLimitBoundsRealMemory measures what a decode retains and holds an
// explicit limit to it. The flat model charged 128 bytes for a storage that
// costs kilobytes, so small files passed small limits and cost hundreds of
// megabytes.
func TestExplicitLimitBoundsRealMemory(t *testing.T) {
	reg := testRegistry(t)
	empty := &writer{}
	hostileMetaPrefix(empty)
	hostileEmptyPalettes(empty)
	empty.uvarint(0)
	empty.uvarint(8)
	for i := range 8 {
		empty.svarint(int64(min(i, 1)))
		empty.svarint(0)
		empty.svarint(0)
		empty.uvarint(2048)
		empty.raw(make([]byte, 512)) // both presence bitsets
		empty.uvarint(0)
		empty.uvarint(0)
		empty.svarint(0)
		empty.uvarint(0)
		empty.blob(nil)
	}
	for _, c := range []struct {
		name string
		file []byte
	}{
		{"shared blob", oneBlobWorld(t, 2000, false)},
		{"unknown sidecar", oneBlobWorld(t, 512, true)},
		{"empty sections", hostileSeal(KindWorld, empty.bytes(), true)},
	} {
		t.Run(c.name, func(t *testing.T) {
			// sync.Pool keeps idle decoders through two collections.
			settle := func(m *runtime.MemStats) {
				for range 3 {
					runtime.GC()
				}
				runtime.ReadMemStats(m)
			}
			var before, after runtime.MemStats
			settle(&before)
			d, err := ReadWorld(c.file, reg)
			if err != nil {
				t.Fatalf("not a legal file: %v", err)
			}
			settle(&after)
			live := int64(after.HeapAlloc) - int64(before.HeapAlloc)
			runtime.KeepAlive(d)
			t.Logf("%d bytes on disk, %d live", len(c.file), live)
			if live < 1<<20 {
				t.Fatalf("the fixture costs only %d bytes, so it proves nothing", live)
			}
			if _, err := ReadWorld(c.file, reg, MaxDecodedBytes(live/2)); !errors.Is(err, ErrDecodeBudget) {
				t.Fatalf("a limit of half the real cost: %v", err)
			}
			if _, err := ReadWorld(c.file, reg, MaxDecodedBytes(live*4)); err != nil {
				t.Fatalf("a limit of four times the real cost: %v", err)
			}
		})
	}
}

// TestExplicitLimitBoundsTheBody: the body was inflated in full before any
// limit applied, and check ignored its limit altogether.
func TestExplicitLimitBoundsTheBody(t *testing.T) {
	reg := testRegistry(t)
	file := oneBlobWorld(t, 1, false)
	const limit = 1 << 10
	for name, err := range map[string]error{
		"ReadWorld":        func() error { _, err := ReadWorld(file, reg, MaxDecodedBytes(limit)); return err }(),
		"UnresolvedStates": func() error { _, err := UnresolvedStates(file, reg, MaxDecodedBytes(limit)); return err }(),
		"BlockStates":      func() error { _, err := BlockStates(file, MaxDecodedBytes(limit)); return err }(),
	} {
		if !errors.Is(err, ErrDecodeBudget) || errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: got %v, want a budget refusal", name, err)
		}
	}
}

// TestDictionaryCacheComparesBytes: the cache key is a keyless hash of bytes a
// file supplies.
func TestDictionaryCacheComparesBytes(t *testing.T) {
	samples := make([][]byte, 64)
	for i := range samples {
		samples[i] = []byte(fmt.Sprintf("record %d with some shared content and a tail %d", i, i*i*7919))
	}
	d, err := buildDictionary(samples, CompressionDefault)
	if err != nil {
		t.Skipf("no dictionary: %v", err)
	}
	c, err := sharedDictCodec(d, CompressionDefault)
	if err != nil {
		t.Fatal(err)
	}
	// Stand in for a collision: same key, different bytes behind it.
	forged := append([]byte(nil), d...)
	forged[len(forged)-1] ^= 1
	saved := c.dec.dict
	c.dec.dict = forged
	defer func() { c.dec.dict = saved }()
	got, err := sharedDictCodec(d, CompressionDefault)
	if err != nil {
		t.Fatal(err)
	}
	if got == c {
		t.Fatal("a colliding entry was returned for different bytes")
	}
}

// flakyFile fails reads that start at one offset, as a disk does and a damaged
// file does not.
type flakyFile struct {
	indexedFile
	off int64
}

var errFlaky = errors.New("input/output error")

func (f flakyFile) ReadAt(b []byte, off int64) (int, error) {
	if off == f.off {
		return 0, errFlaky
	}
	return f.indexedFile.ReadAt(b, off)
}

// TestReadErrorIsNotDamage: stepping back to an older checkpoint because one
// read failed loses columns from a file with nothing wrong with it.
func TestReadErrorIsNotDamage(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "w.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionDefault})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Store(buildTestColumn(t, reg, 0, 0)); err != nil {
		t.Fatal(err)
	}
	off := w.dir[[2]int32{0, 0}].off
	f, err := w.reopenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if r, err := openIndexedOn(flakyFile{f, off}, path, reg, true); err == nil {
		n := r.ChunkCount()
		_ = r.Close()
		t.Fatalf("opened with %d columns", n)
	} else if !errors.Is(err, errFlaky) {
		t.Fatalf("got %v, want the read error", err)
	}
	if !damagedContent(io.ErrUnexpectedEOF) {
		t.Error("a truncated file is damage")
	}
}
