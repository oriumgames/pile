package format

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/df-mc/dragonfly/server/world/chunk"
)

// MaxDecodedBytes is caller policy over §8's validity rules. The default must decode
// what a reader without it does, a policy refusal must not claim the file is invalid,
// and a caller must not raise the ceiling past §8's.

// budgetFiles returns every checked-in golden and conformance vector.
func budgetFiles(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, dir := range []string{goldenDir, filepath.Join(goldenDir, "vectors")} {
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			if strings.HasSuffix(e.Name(), ".pile") {
				out = append(out, filepath.Join(dir, e.Name()))
			}
		}
	}
	if len(out) < 60 {
		t.Fatalf("only %d fixtures found; this test is meant to sweep the whole corpus", len(out))
	}
	return out
}

// TestDecodeBudgetDefaultChangesNothing: every golden and vector gives the same verdict,
// reason and ContentHash with no option and with explicit zero. A budget firing early
// would still satisfy negative tests that only check for an error.
func TestDecodeBudgetDefaultChangesNothing(t *testing.T) {
	reg := testRegistry(t)
	for _, path := range budgetFiles(t) {
		t.Run(filepath.Base(path), func(t *testing.T) {
			file, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// No option, and the value meaning §8's own ceiling.
			for _, opt := range [][]ReadOption{nil, {MaxDecodedBytes(0)}} {
				bare, bareErr := ContentHash(file, reg)
				got, gotErr := ContentHash(file, reg, opt...)
				switch {
				case (bareErr == nil) != (gotErr == nil):
					t.Fatalf("the default ceiling changed the verdict: %v vs %v", bareErr, gotErr)
				case bareErr != nil && bareErr.Error() != gotErr.Error():
					t.Fatalf("the default ceiling changed the reason:\n bare: %v\n opts: %v", bareErr, gotErr)
				case bareErr == nil && bare != got:
					t.Fatalf("the default ceiling changed the content hash: %016x vs %016x", bare, got)
				}
				// No file may ever be refused for the budget at the default.
				if gotErr != nil && errors.Is(gotErr, ErrDecodeBudget) {
					t.Fatalf("the default ceiling refused a file as over budget: %v", gotErr)
				}
			}
		})
	}
}

// TestDecodeBudgetCeilingIsUnreachableByDefault: the default ceiling exceeds the most §8
// permits one decode, with headroom for an indexed handle to charge its directory first.
func TestDecodeBudgetCeilingIsUnreachableByDefault(t *testing.T) {
	worst := int64(maxChunks)*columnBytes + int64(maxDecodedStorages)*storageBytes
	if decodedBytesCeiling <= worst {
		t.Fatalf("the default ceiling is %d and §8 permits a decode to reach %d: the default can refuse a conforming file",
			decodedBytesCeiling, worst)
	}
	// An indexed handle at the directory ceiling must still afford one whole
	// record at §8's own storage limit.
	left := decodedBytesCeiling - int64(maxChunks)*columnBytes
	if oneRecord := int64(columnBytes) + int64(maxDecodedStorages)*storageBytes; left < oneRecord {
		t.Fatalf("a directory at the entry ceiling leaves %d bytes, and §8 lets one record cost %d",
			left, oneRecord)
	}
}

// emptyColumnWorld is a legal file of n records that mark their one section absent, so it
// decodes into columns and no storages. Only a column charge can then refuse it.
func emptyColumnWorld(t *testing.T, n int) []byte {
	t.Helper()
	w := &writer{}
	hostileMetaPrefix(w)
	hostileEmptyPalettes(w)
	w.uvarint(0)         // blob table
	w.uvarint(uint64(n)) // chunk records
	for i := range n {
		if i == 0 {
			w.svarint(0) // dx: the first record is at x = 0
		} else {
			w.svarint(1) // and each later one a step east, so Morton keys ascend
		}
		w.svarint(0) // dz
		w.svarint(0) // minSection
		w.uvarint(1) // one section...
		w.u8(0)      // ...marked absent, so the record carries no storage
		w.u8(0)      // and no biome section either
		w.uvarint(0) // block entities
		w.uvarint(0) // entities
		w.svarint(0) // column tick
		w.uvarint(0) // scheduled ticks
		w.blob(nil)  // user data
	}
	return hostileSeal(KindWorld, w.bytes(), true)
}

// TestDecodeBudgetChargesColumnsWithNoStorages isolates the column charge.
func TestDecodeBudgetChargesColumnsWithNoStorages(t *testing.T) {
	reg := testRegistry(t)
	const n = 64
	file := emptyColumnWorld(t, n)
	d, err := ReadWorld(file, reg)
	if err != nil {
		t.Fatalf("the fixture is not a legal file, so it proves nothing: %v", err)
	}
	if len(d.Columns) != n {
		t.Fatalf("the fixture decoded into %d columns, want %d", len(d.Columns), n)
	}
	t.Logf("%d bytes decoding into %d columns and no section storages", len(file), n)

	// A column costs its own objects and the one empty section it declares.
	const cost = n * (columnBytes + sectionBytes)
	// One column short: only a charge counting columns can refuse this.
	if _, err := ReadWorld(file, reg, MaxDecodedBytes(cost-1)); err == nil {
		t.Fatalf("a ceiling of %d bytes decoded %d columns: columns are not being charged",
			int64(cost)-1, n)
	} else if !errors.Is(err, ErrDecodeBudget) {
		t.Fatalf("refused, but not as a budget refusal: %v", err)
	} else if errors.Is(err, ErrCorrupt) {
		t.Fatalf("a policy refusal claimed the file is corrupt: %v", err)
	}
	// Exactly its columns is enough.
	if _, err := ReadWorld(file, reg, MaxDecodedBytes(cost)); err != nil {
		t.Fatalf("a ceiling of exactly %d columns refused them: %v", n, err)
	}
}

// TestDecodeBudgetRefusesByPolicyNotValidity: a tight ceiling on a conforming file.
func TestDecodeBudgetRefusesByPolicyNotValidity(t *testing.T) {
	reg := testRegistry(t)
	file, err := os.ReadFile(filepath.Join(goldenDir, "golden_world_plain.pile"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadWorld(file, reg); err != nil {
		t.Fatalf("the fixture is not a conforming file: %v", err)
	}
	_, err = ReadWorld(file, reg, MaxDecodedBytes(1))
	if err == nil {
		t.Fatal("a one-byte ceiling decoded a two-column world")
	}
	if !errors.Is(err, ErrDecodeBudget) {
		t.Fatalf("refused, but not as a budget refusal: %v", err)
	}
	// A caller that quarantines files on ErrCorrupt must not quarantine this one.
	if errors.Is(err, ErrCorrupt) {
		t.Fatalf("a policy refusal claimed the file is corrupt: %v", err)
	}
	// The same file decodes under a ceiling that fits.
	if _, err := ReadWorld(file, reg, MaxDecodedBytes(decodedBytesCeiling)); err != nil {
		t.Fatalf("a conforming file was refused at the widest ceiling: %v", err)
	}
}

// TestDecodeBudgetReachesEveryReader: every decoding entry point honours the ceiling,
// including ContentHash, which decodes internally.
func TestDecodeBudgetReachesEveryReader(t *testing.T) {
	reg := testRegistry(t)
	worldFile, err := os.ReadFile(filepath.Join(goldenDir, "golden_world_plain.pile"))
	if err != nil {
		t.Fatal(err)
	}
	structFile, err := os.ReadFile(filepath.Join(goldenDir, "golden_structure.pile"))
	if err != nil {
		t.Fatal(err)
	}
	indexedFile, err := os.ReadFile(filepath.Join(goldenDir, "golden_indexed.pile"))
	if err != nil {
		t.Fatal(err)
	}
	indexedPath := filepath.Join(t.TempDir(), "indexed.pile")
	if err := os.WriteFile(indexedPath, indexedFile, 0o644); err != nil {
		t.Fatal(err)
	}

	// Each call must succeed by default and fail with ErrDecodeBudget at one byte.
	for _, c := range []struct {
		name string
		call func(opts ...ReadOption) error
	}{
		{"ReadWorld", func(o ...ReadOption) error { _, err := ReadWorld(worldFile, reg, o...); return err }},
		{"ReadStructure", func(o ...ReadOption) error { _, err := ReadStructure(structFile, reg, o...); return err }},
		{"ContentHash/world", func(o ...ReadOption) error { _, err := ContentHash(worldFile, reg, o...); return err }},
		{"ContentHash/structure", func(o ...ReadOption) error { _, err := ContentHash(structFile, reg, o...); return err }},
		{"OpenIndexed", func(o ...ReadOption) error {
			w, err := OpenIndexed(indexedPath, reg, true, o...)
			if err != nil {
				return err
			}
			defer func() { _ = w.Close() }()
			for _, k := range w.Positions() {
				if _, err := w.Column(k[0], k[1]); err != nil {
					return err
				}
			}
			return nil
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := c.call(); err != nil {
				t.Fatalf("the fixture does not decode at the default ceiling: %v", err)
			}
			err := c.call(MaxDecodedBytes(1))
			if err == nil {
				t.Fatal("a one-byte ceiling decoded the whole fixture: this reader ignores the option")
			}
			if !errors.Is(err, ErrDecodeBudget) {
				t.Fatalf("refused, but not as a budget refusal: %v", err)
			}
			if errors.Is(err, ErrCorrupt) {
				t.Fatalf("a policy refusal claimed the file is corrupt: %v", err)
			}
		})
	}

	// ReadMeta takes the option but decodes no columns or storages, so it cannot bind.
	if _, err := ReadMeta(worldFile, MaxDecodedBytes(1)); err != nil {
		t.Fatalf("ReadMeta refused under a ceiling it decodes nothing against: %v", err)
	}
}

// TestDecodeBudgetClampsUpwardOnly: a caller may tighten the ceiling, not loosen it.
// Asserted on the resolver, as §8's count ceilings bind first and no file exists that a
// raised byte ceiling would admit.
func TestDecodeBudgetClampsUpwardOnly(t *testing.T) {
	for _, n := range []int64{math.MaxInt64, decodedBytesCeiling + 1, 1 << 62} {
		if got := (readConfig{maxDecodedBytes: n}).decodedByteCeiling(); got != decodedBytesCeiling {
			t.Fatalf("a caller asking for %d got a ceiling of %d, above §8's %d", n, got, decodedBytesCeiling)
		}
	}
	// Below the ceiling, the caller's number is taken as given.
	for _, n := range []int64{1, 1 << 20, decodedBytesCeiling - 1} {
		if got := (readConfig{maxDecodedBytes: n}).decodedByteCeiling(); got != n {
			t.Fatalf("a caller asking for %d got %d", n, got)
		}
	}
	// Non-positive means the default budget, deliberately below §8's ceiling so raising
	// maxChunks does not cheapen attacks on unconfigured readers.
	for _, n := range []int64{0, -1, math.MinInt64} {
		if got := (readConfig{maxDecodedBytes: n}).decodedByteCeiling(); got != defaultDecodedBytes {
			t.Fatalf("a ceiling of %d resolved to %d, not to the default %d", n, got, defaultDecodedBytes)
		}
	}
	// A caller holding a world larger than the default admits must be able to raise it.
	if defaultDecodedBytes >= decodedBytesCeiling {
		t.Fatalf("the default budget %d is not below §8's ceiling %d, so the option cannot be raised",
			defaultDecodedBytes, decodedBytesCeiling)
	}
	if got := (readConfig{maxDecodedBytes: defaultDecodedBytes * 4}).decodedByteCeiling(); got != defaultDecodedBytes*4 {
		t.Fatalf("a caller raising the budget to %d got %d", defaultDecodedBytes*4, got)
	}

	// One column more than §8 allows is refused however wide the caller's ceiling.
	reg := testRegistry(t)
	w := &writer{}
	hostileMetaPrefix(w)
	hostileEmptyPalettes(w)
	w.uvarint(0) // blob table
	w.uvarint(maxChunks + 1)
	w.raw(make([]byte, 64))
	over := hostileSeal(KindWorld, w.bytes(), true)
	_, err := ReadWorld(over, reg, MaxDecodedBytes(math.MaxInt64))
	if err == nil {
		t.Fatalf("a body declaring %d columns was accepted under a raised ceiling", maxChunks+1)
	}
	if !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("refused, but not for §8's column ceiling: %v", err)
	}
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("a §8 refusal stopped being a validity error: %v", err)
	}
}

// TestIndexedDecodeBudgetIsPerHandle: the ceiling covers the retained directory plus one
// record. A per-call ceiling would let a hostile file spend it once per column.
func TestIndexedDecodeBudgetIsPerHandle(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "indexed.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	const entries = 16
	for i := range int32(entries) {
		if err := w.Store(buildTestColumn(t, reg, i, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// Any explicit limit turns the palette charge on, so probe with room to spare.
	probe, err := OpenIndexed(path, reg, true, MaxDecodedBytes(1<<30))
	if err != nil {
		t.Fatal(err)
	}
	if probe.paletteBytes == 0 {
		t.Fatal("the fixture's palettes cost nothing, so the palette charge is not exercised")
	}
	dirCost := int64(entries)*columnBytes + probe.paletteBytes
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}

	open := func(ceiling int64) (*IndexedWorld, error) {
		return OpenIndexed(path, reg, true, MaxDecodedBytes(ceiling))
	}

	// One byte short of the directory is refused at open, when the caller can still decline.
	if iw, err := open(dirCost - 1); err == nil {
		_ = iw.Close()
		t.Fatalf("a ceiling of %d opened a directory of %d entries costing %d", dirCost-1, entries, dirCost)
	} else if !errors.Is(err, ErrDecodeBudget) {
		t.Fatalf("refused at open, but not as a budget refusal: %v", err)
	} else if errors.Is(err, ErrCorrupt) {
		t.Fatalf("a policy refusal at open claimed the file is corrupt: %v", err)
	}

	// Exactly the directory: open succeeds and every column read fails. This separates per
	// handle from per call.
	iw, err := open(dirCost)
	if err != nil {
		t.Fatalf("a ceiling of exactly the directory refused to open it: %v", err)
	}
	if _, err := iw.Column(0, 0); err == nil {
		t.Fatal("a column decoded with the whole ceiling already spent on the directory")
	} else if !errors.Is(err, ErrDecodeBudget) {
		t.Fatalf("the column was refused, but not as a budget refusal: %v", err)
	}
	if err := iw.Close(); err != nil {
		t.Fatal(err)
	}

	// Room for directory and record: the budget resets per record, so a second read works.
	iw, err = open(dirCost + 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		for _, k := range iw.Positions() {
			if _, err := iw.Column(k[0], k[1]); err != nil {
				t.Fatalf("pass %d: column (%d,%d): %v", pass, k[0], k[1], err)
			}
		}
	}
	if err := iw.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestIndexedDecodeBudgetChargesTheRecordColumn: a record with no storages proves a
// decoded column is charged.
func TestIndexedDecodeBudgetChargesTheRecordColumn(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "empty.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	// An untouched chunk is all air, so the record decodes into no storages.
	if err := w.Store(Column{X: 0, Z: 0, Col: &chunk.Column{Chunk: chunk.New(reg, overworldRange)}}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// One directory entry, and a record whose only cost is its column.
	const dirCost = 1*columnBytes + paletteEntryBytes    // one entry, one biome
	const recordCost = columnBytes + 24*(sectionBytes+4) // 24 sections, each with a one-entry biome palette
	iw, err := OpenIndexed(path, reg, true, MaxDecodedBytes(dirCost+recordCost-1))
	if err != nil {
		t.Fatalf("a ceiling of the directory plus almost a column would not open: %v", err)
	}
	if _, err := iw.Column(0, 0); err == nil {
		t.Fatal("a record with no storages decoded one byte under a column's worth of ceiling: the record's column is not charged")
	} else if !errors.Is(err, ErrDecodeBudget) {
		t.Fatalf("refused, but not as a budget refusal: %v", err)
	} else if errors.Is(err, ErrCorrupt) {
		t.Fatalf("a policy refusal claimed the record is corrupt: %v", err)
	}
	if err := iw.Close(); err != nil {
		t.Fatal(err)
	}

	// One byte more is enough, so the charge is one column and not more.
	iw, err = OpenIndexed(path, reg, true, MaxDecodedBytes(dirCost+recordCost))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := iw.Column(0, 0); err != nil {
		t.Fatalf("a ceiling of exactly the directory and one column refused the record: %v", err)
	}
	if err := iw.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestIndexedDecodeBudgetDoesNotFallBack: a checkpoint over the caller's ceiling is not
// damaged; adopting an older one would lose data and report success.
func TestIndexedDecodeBudgetDoesNotFallBack(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "indexed.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	// A small first checkpoint and a much larger second, so a cheap older candidate exists.
	if err := w.Store(buildTestColumn(t, reg, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := w.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	for i := int32(1); i < 32; i++ {
		if err := w.Store(buildTestColumn(t, reg, i, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// Fits the first checkpoint's one entry, not the last one's thirty-two.
	iw, err := OpenIndexed(path, reg, true, MaxDecodedBytes(4*columnBytes))
	if err == nil {
		n := len(iw.Positions())
		_ = iw.Close()
		t.Fatalf("the open succeeded with %d columns: it fell back to an older checkpoint rather than reporting the ceiling", n)
	}
	if !errors.Is(err, ErrDecodeBudget) {
		t.Fatalf("refused, but not as a budget refusal: %v", err)
	}
	// The same file opens fully when the ceiling allows.
	iw, err = OpenIndexed(path, reg, true)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(iw.Positions()); n != 32 {
		t.Fatalf("the file holds %d columns, want 32", n)
	}
	if err := iw.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestDecodeBudgetSentinelIsNotCorrupt pins the exception to §8's "decode errors wrap
// ErrCorrupt".
func TestDecodeBudgetSentinelIsNotCorrupt(t *testing.T) {
	if errors.Is(ErrDecodeBudget, ErrCorrupt) {
		t.Fatal("ErrDecodeBudget wraps ErrCorrupt: a policy refusal now claims the file is invalid")
	}
	b := &storageBudget{limit: maxDecodedStorages, byteLimit: 1}
	err := b.chargeColumns(1)
	if err == nil {
		t.Fatal("a one-byte budget accepted a whole column")
	}
	if !errors.Is(err, ErrDecodeBudget) || errors.Is(err, ErrCorrupt) {
		t.Fatalf("the budget's own error is wrong: %v", err)
	}
	// §8's storage ceiling in the same type is a validity rule and still says so.
	c := &storageBudget{limit: 1, byteLimit: decodedBytesCeiling}
	err = c.charge(2)
	if err == nil {
		t.Fatal("the §8 storage ceiling stopped rejecting")
	}
	if !errors.Is(err, ErrCorrupt) || errors.Is(err, ErrDecodeBudget) {
		t.Fatalf("§8's storage ceiling is no longer a validity error: %v", err)
	}
}

// TestIndexedColumnDecodesOutsideTheLockSafely drives Column against Store. Column
// decodes after releasing w.mu, so palettes and record budget must be snapshotted under
// the lock. Only meaningful with -race.
func TestIndexedColumnDecodesOutsideTheLockSafely(t *testing.T) {
	reg := testRegistry(t)
	path := filepath.Join(t.TempDir(), "race.pile")
	w, err := CreateIndexed(path, reg, Options{Compression: CompressionNone})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	const seeded = 8
	for i := range int32(seeded) {
		if err := w.Store(buildTestColumn(t, reg, i, 0)); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	// Writers, growing the directory the readers' budget is derived from.
	wg.Go(func() {
		for i := int32(seeded); i < seeded+64; i++ {
			if err := w.Store(buildTestColumn(t, reg, i, 1)); err != nil {
				t.Errorf("store (%d,1): %v", i, err)
				return
			}
		}
	})
	// Readers, decoding outside the lock while it happens.
	for range 4 {
		wg.Go(func() {
			for range 64 {
				for i := range int32(seeded) {
					if _, err := w.Column(i, 0); err != nil {
						t.Errorf("column (%d,0): %v", i, err)
						return
					}
				}
			}
		})
	}
	wg.Wait()
}

// TestExplicitLimitBoundsRealMemory holds retained memory to an explicit limit, as a
// storage costs kilobytes.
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

// TestExplicitLimitBoundsTheBody: an explicit limit applies before the body is inflated.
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
