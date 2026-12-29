package pile

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
)

// bigWorld makes a world whose file is larger than smallFile, so that saves add
// to it.
func bigWorld(t testing.TB, path string) *Provider {
	p := open(t, path, Compression(CompressionNone))
	put(t, p, world.Overworld, 1, area(14)...)
	check(t, p.Save())
	if n := fileSize(t, path); n <= smallFile {
		t.Fatalf("the file has only %d bytes", n)
	}
	return p
}

// TestRandomSaves changes a world at random, saves and opens it, and compares it
// with a plain map of what it should hold.
func TestRandomSaves(t *testing.T) {
	t.Run("small", func(t *testing.T) { t.Parallel(); randomSaves(t, false) })
	t.Run("big", func(t *testing.T) { t.Parallel(); randomSaves(t, true) })
}

func randomSaves(t *testing.T, big bool) {
	path := worldPath(t)
	var p *Provider
	size := int32(6)
	want := NewMemory()
	if big {
		p = bigWorld(t, path)
		size = 14
		put(t, want, world.Overworld, 1, area(14)...)
	} else {
		p = open(t, path)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	shrunk, grew := 0, 0
	for i := range 60 {
		for range 1 + rng.IntN(int(size)*2) {
			pos := world.ChunkPos{rng.Int32N(size) - size/2, rng.Int32N(size) - size/2}
			dim := []world.Dimension{world.Overworld, world.Nether}[rng.IntN(2)]
			if rng.IntN(5) == 0 {
				check(t, p.In(dim).DeleteChunk(pos[0], pos[1]))
				check(t, want.In(dim).DeleteChunk(pos[0], pos[1]))
				continue
			}
			seed := rng.Uint64N(50)
			put(t, p, dim, seed, pos)
			put(t, want, dim, seed, pos)
		}
		before := int64(0)
		if st, err := os.Stat(path); err == nil {
			before = st.Size()
		}
		check(t, p.Save())
		if after := fileSize(t, path); after < before {
			shrunk++
		} else {
			grew++
		}
		if i%6 == 0 {
			check(t, p.Close())
			p = open(t, path, Compression(CompressionNone))
		}
		if i%10 == 0 {
			same(t, p, want)
			same(t, open(t, path, ReadOnly()), want)
		}
	}
	if big && (shrunk == 0 || grew < 5) {
		t.Fatalf("the file shrank %d times and grew %d times", shrunk, grew)
	}
	r, err := Verify(path)
	if err != nil || len(r.Problems) > 0 {
		t.Fatal(r, err)
	}
}

func TestSameContentSameFile(t *testing.T) {
	t.Parallel()
	a, b := NewMemory(), NewMemory()
	put(t, a, world.Overworld, 1, area(13)...)
	positions := area(13)
	rand.Shuffle(len(positions), func(i, j int) { positions[i], positions[j] = positions[j], positions[i] })
	put(t, b, world.Overworld, 2, positions[:50]...)
	put(t, b, world.Overworld, 1, positions...)
	if !bytes.Equal(must(a.Bytes()), must(b.Bytes())) {
		t.Fatal("equal worlds give different files")
	}
}

func TestNothingChangedNothingWritten(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(3)...)
	check(t, p.Close())
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	check(t, os.Chtimes(path, old, old))
	p = open(t, path, Compression(CompressionFast)) // does not count as a change
	for pos, col := range p.Columns(world.Overworld) {
		col.Tick += 1000 // time goes on
		for i := range col.ScheduledBlocks {
			col.ScheduledBlocks[i].Tick += 1000
		}
		check(t, p.StoreColumn(pos, world.Overworld, col))
	}
	p.SaveSettings(p.Settings())
	check(t, p.Save())
	check(t, p.Close())
	st, err := os.Stat(path)
	check(t, err)
	if !st.ModTime().Equal(old) {
		t.Fatal("the file was written")
	}
	p = open(t, path)
	p.Settings().Time++
	check(t, p.Close())
	if got := open(t, path).Settings().Time; got != 1 {
		t.Fatal("the time was not saved")
	}
}

// TestSmallChangeSmallWrite checks that a big world gets only what changed.
func TestSmallChangeSmallWrite(t *testing.T) {
	t.Parallel()
	path := worldPath(t)
	p := bigWorld(t, path)
	before := fileSize(t, path)
	put(t, p, world.Overworld, 5, world.ChunkPos{0, 0})
	check(t, p.Save())
	if d := fileSize(t, path) - before; d <= 0 || d > before/20 {
		t.Fatalf("one chunk added %d bytes to %d", d, before)
	}
	before = fileSize(t, path)
	p.SetUserData([]byte("x"))
	check(t, p.Save())
	if d := fileSize(t, path) - before; d <= 0 || d > 1000 {
		t.Fatalf("user data added %d bytes", d)
	}
	same(t, open(t, path, ReadOnly()), p)
}

func TestMemoryLimitSaves(t *testing.T) {
	t.Parallel()
	path := worldPath(t)
	p := open(t, path, MemoryLimit(1), Compression(CompressionFast))
	for i := uint64(0); fileExists(path) == false; i++ {
		if i > 5000 {
			t.Fatal("no save started")
		}
		put(t, p, world.Overworld, 1, world.ChunkPos{int32(i % 100), int32(i / 100)})
	}
	n := p.ChunkCount(world.Overworld)
	check(t, p.Close())
	q := open(t, path, MemoryLimit(1), ReadOnly())
	got := 0
	for range q.Columns(world.Overworld) {
		got++
	}
	check(t, q.IterError())
	if got != n {
		t.Fatalf("%d of %d chunks", got, n)
	}
}

func fileExists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestAutoSave(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(1)...)
	stop := p.AutoSave(5 * time.Millisecond)
	defer stop()
	for i := 0; !fileExists(path); i++ {
		if i > 1000 {
			t.Fatal("no save")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	stop()
}

func TestFailedSaveIsRetried(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(2)...)
	check(t, os.MkdirAll(filepath.Join(path, "x"), 0o755)) // nothing can replace it
	if err := p.Close(); err == nil {
		t.Fatal("saved over a directory")
	}
	p.SaveAsync()
	for p.failed() == nil {
		time.Sleep(time.Millisecond)
	}
	if err := p.Save(); err == nil {
		t.Fatal("the error is gone")
	}
	check(t, os.RemoveAll(path))
	check(t, p.Close())
	if n := open(t, path).ChunkCount(world.Overworld); n != 4 {
		t.Fatal(n)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
}

func (p *Provider) failed() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.saveErr
}

func TestClosed(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(1)...)
	check(t, p.Close())
	check(t, p.Close())
	check(t, p.Save())
	pos := world.ChunkPos{0, 0}
	_, load := p.LoadColumn(pos, world.Overworld)
	for range p.Columns(world.Overworld) {
		t.Error("a closed world has columns")
	}
	p.SetUserData([]byte("x"))
	for name, err := range map[string]error{
		"LoadColumn": load, "Columns": p.IterError(), "Save": p.Save(), "SaveAs": p.SaveAs(worldPath(t)),
		"StoreColumn":      p.StoreColumn(pos, world.Overworld, column(pos, world.Overworld.Range(), 1)),
		"StoreColumn new":  p.StoreColumn(pos, world.End, column(pos, world.End.Range(), 1)),
		"SetChunkUserData": p.SetChunkUserData(pos, world.Overworld, nil),
		"SetMarkers":       SetMarkers(p, "x", []int{1}),
		"Rollback":         p.Rollback("x"),
	} {
		if name == "Rollback" && err != nil {
			continue
		}
		if !errors.Is(err, ErrClosed) || errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	m := NewMemory()
	check(t, m.Close())
	put(t, m, world.Overworld, 1, pos)
}

// TestCloseKeepsConcurrentStores stores without end while the world is closed.
// Every store must be in the file or be refused.
func TestCloseKeepsConcurrentStores(t *testing.T) {
	path := worldPath(t)
	p := open(t, path, Compression(CompressionFast))
	put(t, p, world.Overworld, 1, area(10)...)
	var accepted atomic.Int32
	started, stopped := make(chan struct{}), make(chan error, 1)
	go func() {
		for x := int32(0); ; x++ {
			pos := world.ChunkPos{x, 100}
			if err := p.StoreColumn(pos, world.Overworld, column(pos, world.Overworld.Range(), 1)); err != nil {
				stopped <- err
				return
			}
			if accepted.Add(1) == 1 {
				close(started)
			}
		}
	}()
	<-started
	check(t, p.Close())
	if err := <-stopped; !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if got, want := open(t, path).ChunkCount(world.Overworld), 100+int(accepted.Load()); got != want {
		t.Fatalf("%d of %d stores were saved", got, want)
	}
}

// TestConcurrentUse does everything at once while saves rewrite the file. Run it
// with the race detector.
func TestConcurrentUse(t *testing.T) {
	t.Parallel()
	path := worldPath(t)
	p := bigWorld(t, path)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	loop := func(f func(rng *rand.Rand)) {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(rand.Uint64(), 0))
			for {
				select {
				case <-stop:
					return
				default:
					f(rng)
				}
			}
		})
	}
	at := func(rng *rand.Rand) world.ChunkPos { return world.ChunkPos{rng.Int32N(14) - 7, rng.Int32N(14) - 7} }
	for range 2 {
		loop(func(rng *rand.Rand) {
			col, err := p.LoadColumn(at(rng), world.Overworld)
			if err != nil {
				t.Error(err)
				return
			}
			col.Chunk.SetBlock(0, 0, 0, 0, dirt())
		})
		loop(func(rng *rand.Rand) {
			pos := at(rng)
			if err := p.StoreColumn(pos, world.Overworld, column(pos, world.Overworld.Range(), rng.Uint64N(9))); err != nil {
				t.Error(err)
			}
		})
	}
	loop(func(rng *rand.Rand) {
		if err := p.Save(); err != nil {
			t.Error(err)
		}
	})
	loop(func(rng *rand.Rand) {
		for c, err := range p.In(world.Overworld).Chunks() {
			if err != nil || c == nil {
				t.Error(err)
			}
		}
		_, _ = p.ChunkCount(world.Overworld), p.Dimensions()
	})
	loop(func(rng *rand.Rand) {
		if err := errors.Join(SetMarkers(p, "m", []int{rng.Int()}), p.SetChunkUserData(at(rng), world.Overworld, []byte{1})); err != nil {
			t.Error(err)
		}
		p.SaveSettings(p.Settings())
		if _, err := p.Bytes(); err != nil {
			t.Error(err)
		}
	})
	time.Sleep(1500 * time.Millisecond)
	close(stop)
	wg.Wait()
	check(t, p.Close())
	r, err := Verify(path)
	if err != nil || len(r.Problems) > 0 || r.Chunks != 14*14 {
		t.Fatal(r, err)
	}
}

func TestFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows has no permission bits")
	}
	path := worldPath(t)
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(1)...)
	check(t, p.Save())
	mode := func() os.FileMode { return must(os.Stat(path)).Mode().Perm() }
	if want := os.FileMode(0o644 &^ umask(t)); mode() != want {
		t.Fatalf("a new file has mode %v, want %v", mode(), want)
	}
	check(t, os.Chmod(path, 0o600))
	put(t, p, world.Overworld, 2, area(1)...)
	check(t, p.Snapshot("s"))
	put(t, p, world.Overworld, 3, area(1)...)
	check(t, p.Rollback("s"))
	if mode() != 0o600 {
		t.Fatalf("the mode became %v", mode())
	}
}

// TestPlantedLinks puts symlinks where temporary files go. Nothing may be
// written through them.
func TestPlantedLinks(t *testing.T) {
	path := worldPath(t)
	victim := filepath.Join(t.TempDir(), "victim")
	check(t, os.WriteFile(victim, []byte("untouched"), 0o600))
	plant := func() {
		for _, ext := range []string{".tmp", ".rollback", ".new", ".new.tmp"} {
			_ = os.Remove(path + ext)
			if err := os.Symlink(victim, path+ext); err != nil {
				t.Skip(err)
			}
		}
	}
	plant()
	p := open(t, path)
	put(t, p, world.Overworld, 1, area(1)...)
	check(t, p.Save())
	plant()
	check(t, p.Snapshot("s"))
	check(t, p.Rollback("s"))
	check(t, p.Close())
	plant()
	_, err := MoveWorld(path, MoveOptions{Offset: [3]int{16, 0, 0}})
	check(t, err)
	if b, _ := os.ReadFile(victim); string(b) != "untouched" {
		t.Fatal("a file was written through a planted link")
	}
}

func TestSnapshots(t *testing.T) {
	path := worldPath(t)
	p := open(t, path)
	if err := p.Snapshot("early"); err == nil {
		t.Fatal("a snapshot of nothing")
	}
	put(t, p, world.Overworld, 1, area(3)...)
	check(t, SetMarkers(p, "m", []int{1}))
	check(t, p.Snapshot("a"))
	was := must(OpenBytes(must(p.Bytes())))
	put(t, p, world.Overworld, 2, area(4)...)
	put(t, p, world.Nether, 2, area(1)...)
	check(t, SetMarkers(p, "m", []int{2}))
	check(t, p.Snapshot("b"))
	put(t, p, world.Overworld, 3, area(2)...) // not saved
	if names, err := p.Snapshots(); err != nil || len(names) != 2 || names[0] != "a" {
		t.Fatal(names, err)
	}
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "../x", ".x"} {
		if p.Snapshot(name) == nil || p.Rollback(name) == nil || p.DeleteSnapshot(name) == nil {
			t.Errorf("the name %q was accepted", name)
		}
	}
	// A snapshot that cannot be used changes nothing.
	now := must(OpenBytes(must(p.Bytes())))
	bad, _ := SnapshotPath(path, "bad")
	check(t, os.WriteFile(bad, []byte("PILE junk"), 0o644))
	if err := p.Rollback("bad"); err == nil {
		t.Fatal("rolled back to junk")
	}
	if err := p.Rollback("none"); err == nil {
		t.Fatal("rolled back to nothing")
	}
	same(t, p, now)
	check(t, p.Rollback("a"))
	same(t, p, was)
	put(t, p, world.Overworld, 4, area(1)...)
	check(t, p.Close())
	p = open(t, path)
	check(t, p.Rollback("a"))
	same(t, p, was)
	check(t, p.DeleteSnapshot("a"))
	if err := p.Rollback("a"); err == nil {
		t.Fatal("rolled back to a deleted snapshot")
	}
	same(t, p, was)
}

// TestDamagedGroup damages one group of a big world. Only its chunks are lost,
// and nothing writes over them.
func TestDamagedGroup(t *testing.T) {
	t.Parallel()
	path := worldPath(t)
	p := bigWorld(t, path)
	bad := p.groups[1].Group
	check(t, p.Close())
	b := must(os.ReadFile(path))
	b[bad.Offset+500] ^= 1
	check(t, os.WriteFile(path, b, 0o644))

	r, err := Verify(path)
	check(t, err)
	if len(r.Problems) != 1 || len(r.Damaged) != bad.Live() || r.Chunks != 196-bad.Live() {
		t.Fatalf("%+v", r)
	}
	p = open(t, path, Compression(CompressionNone))
	pos := world.ChunkPos{r.Damaged[0].X, r.Damaged[0].Z}
	if _, err := p.LoadColumn(pos, world.Overworld); !errors.Is(err, ErrCorrupt) || errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := p.StoreColumn(pos, world.Overworld, column(pos, world.Overworld.Range(), 9)); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("a damaged chunk was replaced: %v", err)
	}
	// Change everything else, until the file is written anew.
	for seed := range uint64(4) {
		for _, pos := range area(14) {
			if err := p.StoreColumn(pos, world.Overworld, column(pos, world.Overworld.Range(), 10+seed)); err != nil && !errors.Is(err, ErrCorrupt) {
				t.Fatal(err)
			}
		}
		check(t, p.Save())
	}
	check(t, p.Close())
	again := must(os.ReadFile(path))
	if !bytes.Contains(again, b[bad.Offset:bad.Offset+16+int64(bad.Length)]) {
		t.Fatal("the damaged group is gone")
	}
	if r2, err := Verify(path); err != nil || len(r2.Damaged) != len(r.Damaged) || r2.Chunks != r.Chunks {
		t.Fatalf("%+v %v", r2, err)
	}
	fixed := worldPath(t)
	rep, err := Repair(path, fixed)
	check(t, err)
	if rep.Chunks != r.Chunks || len(rep.Lost) != len(r.Damaged) || len(rep.Older) != 0 {
		t.Fatalf("%+v", rep)
	}
	if r, err := Verify(fixed); err != nil || len(r.Problems) != 0 || r.Chunks != rep.Chunks {
		t.Fatal(r, err)
	}
}

func TestRepair(t *testing.T) {
	t.Parallel()
	path := worldPath(t)
	p := bigWorld(t, path)
	check(t, SetMarkers(p, "m", []int{1}))
	was := must(p.In(world.Overworld).Chunk(0, 0))
	put(t, p, world.Overworld, 2, world.ChunkPos{0, 0})
	check(t, p.In(world.Overworld).DeleteChunk(1, 1))
	check(t, p.Save())
	newest := p.groups[len(p.groups)-1].Group
	check(t, p.Close())
	good := must(os.ReadFile(path))
	repair := func(change func(b []byte)) (*RepairReport, *Provider) {
		t.Helper()
		b := bytes.Clone(good)
		change(b)
		check(t, os.WriteFile(path, b, 0o644))
		to := worldPath(t)
		r, err := Repair(path, to)
		check(t, err)
		if _, err := Repair(path, to); err == nil {
			t.Fatal("an existing file was replaced")
		}
		return r, open(t, to)
	}
	r, q := repair(func([]byte) {})
	if r.Chunks != 195 || len(r.Lost)+len(r.Older) != 0 || r.ListDamaged {
		t.Fatalf("%+v", r)
	}
	if m, err := Markers[int](q, "m"); err != nil || len(m) != 1 {
		t.Fatal(m, err)
	}
	// The newest copy of a chunk is damaged: the one before it is used.
	r, q = repair(func(b []byte) { b[newest.Offset+100] ^= 1 })
	if r.Chunks != 195 || len(r.Lost) != 0 || len(r.Older) != 1 {
		t.Fatalf("%+v", r)
	}
	if c := must(q.In(world.Overworld).Chunk(0, 0)); !c.Equal(was) {
		t.Fatal("not the copy before")
	}
	// The end is damaged: the world does not open, but nothing is lost.
	r, q = repair(func(b []byte) { b[len(b)-1] ^= 1 })
	if _, err := Open(path); !errors.Is(err, ErrDamaged) {
		t.Fatal(err)
	}
	if r.Chunks != 196 || !r.ListDamaged { // the deleted chunk is back
		t.Fatalf("%+v", r)
	}
	if c := must(q.In(world.Overworld).Chunk(0, 0)); c.Equal(was) {
		t.Fatal("not the newest copy")
	}
	r, _ = repair(func(b []byte) { copy(b, "XXXXXXXX") })
	if r.Chunks != 196 || r.Structure {
		t.Fatalf("%+v", r)
	}
	// A structure.
	s := must(ExtractStructure(p2(t, good), world.Overworld, [3]int{-40, 0, -40}, [3]int{40, 40, 40}))
	check(t, os.WriteFile(path, must(s.Bytes()), 0o644))
	to := worldPath(t)
	r, err := Repair(path, to)
	check(t, err)
	if got := must(LoadStructure(to)); !r.Structure || len(got.chunks) != len(s.chunks) || got.info != s.info {
		t.Fatalf("%+v", r)
	}
}

func p2(t testing.TB, b []byte) *Provider {
	p, err := OpenBytes(b)
	check(t, err)
	return p
}

// TestChangedByte changes single bytes of a world. It must not open, or a chunk
// must fail, or everything must be as before.
func TestChangedByte(t *testing.T) {
	t.Parallel()
	p := NewMemory()
	put(t, p, world.Overworld, 1, area(3)...)
	put(t, p, world.Nether, 1, area(1)...)
	check(t, SetMarkers(p, "m", []Pos{{1, 2, 3}}))
	good := must(p.Bytes())
	for i := 0; i < len(good); i += 1 + rand.IntN(len(good)/500) {
		b := bytes.Clone(good)
		b[i] ^= byte(1 + i%255)
		q, err := OpenBytes(b)
		if err != nil {
			continue
		}
		ok := true
		for _, name := range []string{format.Overworld, "nether"} {
			for _, err := range q.Dimension(name).Chunks() {
				ok = ok && err == nil
			}
		}
		if ok {
			same(t, q, p)
		}
	}
}
