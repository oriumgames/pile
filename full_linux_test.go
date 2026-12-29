package pile

import (
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
)

// noisy stores a chunk that takes about n bytes in the file.
func noisy(t testing.TB, p *Provider, pos world.ChunkPos, n int) {
	t.Helper()
	e := format.NewEditor(pos[0], pos[1], -4, 24, p.reg)
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.Uint32())
	}
	e.Edited().UserData = b
	check(t, p.In(world.Overworld).StoreChunk(must(e.Chunk())))
}

// TestDiskFull saves until a real, small disk is full. The world must stay as it was
// at the last save that worked, and go on once there is space again.
func TestDiskFull(t *testing.T) {
	dir := os.Getenv("PILE_SMALL_DISK")
	if dir == "" {
		// In a user namespace, everybody may mount a disk.
		script := `mount -t tmpfs -o size=6m none "$PILE_SMALL_DISK" && exec "$0" -test.run='^TestDiskFull$' -test.v`
		cmd := exec.Command("unshare", "-Urm", "sh", "-c", script, os.Args[0])
		cmd.Env = append(os.Environ(), "PILE_SMALL_DISK="+t.TempDir())
		out, err := cmd.CombinedOutput()
		if _, ran := err.(*exec.ExitError); err != nil && (!ran || len(out) < 500 && !strings.Contains(string(out), "FAIL")) {
			t.Skipf("no small disk: %v %s", err, out)
		}
		if err != nil || !strings.Contains(string(out), "saves failed") {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	path, filler := filepath.Join(dir, "maps", "w.pile"), filepath.Join(dir, "filler")
	p := open(t, path, ManualSave())
	saved, failed, worked := must(p.Hash()), 0, 0
	for i := range 60 {
		noisy(t, p, world.ChunkPos{rand.Int32N(6), rand.Int32N(6)}, 40000+rand.IntN(60000))
		now := must(p.Hash())
		if i%6 == 5 { // make some space, but not always enough
			_ = os.Remove(filler)
		} else if i%6 == 0 {
			size := 6 << 20 // all that is left
			if i%12 == 0 {
				size = rand.IntN(4 << 20)
			}
			_ = os.WriteFile(filler, make([]byte, size), 0o644)
		}
		if err := p.Save(); err == nil {
			saved = now
			worked++
		} else {
			failed++
		}
		if b, err := os.ReadFile(path); err == nil {
			q := must(OpenBytes(b))
			if h := must(q.Hash()); h != saved && h != now {
				t.Fatalf("after %d saves, the file holds neither the last save nor this one", i)
			}
		}
	}
	_ = os.Remove(filler)
	if failed == 0 || worked == 0 {
		t.Fatalf("%d saves worked and %d failed", worked, failed)
	}
	want := must(p.Hash())
	if err := p.Close(); err != nil {
		t.Skipf("the world itself is too large now: %v", err)
	}
	if must(open(t, path).Hash()) != want {
		t.Fatal("the world changed")
	}
	t.Logf("%d saves worked, %d saves failed", worked, failed)
}

func contains(b []byte, s string) bool {
	return len(b) >= len(s) && string(b) != "" && indexOf(b, s) >= 0
}

func indexOf(b []byte, s string) int {
	for i := 0; i+len(s) <= len(b); i++ {
		if string(b[i:i+len(s)]) == s {
			return i
		}
	}
	return -1
}

// TestNoMoreFiles saves while the program may open no more files, as on a busy
// server.
func TestNoMoreFiles(t *testing.T) {
	path := worldPath(t)
	p := bigWorld(t, path) // large enough that its file stays open
	var was syscall.Rlimit
	check(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &was))
	defer func() { check(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &was)) }()
	defer func(n int64) { smallFile = n }(smallFile)
	failed := 0
	for i := range 24 {
		smallFile = []int64{0, 1 << 40}[i%2] // add to the file, or write it anew
		noisy(t, p, world.ChunkPos{int32(i % 5), 0}, 5000)
		open := len(must(os.ReadDir("/proc/self/fd")))
		check(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: uint64(open - 1 + i/2), Max: was.Max}))
		err := p.Save()
		check(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &was))
		if err != nil {
			failed++
		}
		for _, pos := range area(14) {
			if _, err := p.LoadColumn(pos, world.Overworld); err != nil {
				t.Fatalf("round %d, after %v: %v", i, err, err)
			}
		}
		if err := p.Save(); err != nil {
			t.Fatalf("round %d: the world cannot be saved any more: %v", i, err)
		}
	}
	if failed == 0 {
		t.Fatal("no save failed")
	}
	want := must(p.Hash())
	check(t, p.Close())
	if must(open(t, path).Hash()) != want {
		t.Fatal("the world changed")
	}
}

// TestNothingIsLeftOpen opens and closes a world many times, as a server does with
// islands.
func TestNothingIsLeftOpen(t *testing.T) {
	path := worldPath(t)
	defer func(n int64) { smallFile = n }(smallFile)
	smallFile = 0
	round := func(i int) {
		p := must(Open(path, KeepSnapshots(0, 2)))
		noisy(t, p, world.ChunkPos{int32(i % 3), 0}, 1000)
		stop := p.AutoSave(1e6)
		must(p.LoadColumn(world.ChunkPos{int32(i % 3), 0}, world.Overworld))
		if i%5 == 0 {
			_ = p.Rollback("none")
			p.Discard()
		} else {
			check(t, p.Close())
		}
		if i%2 == 0 {
			stop()
		}
	}
	files := func() int { return len(must(os.ReadDir("/proc/self/fd"))) }
	for i := range 20 {
		round(i)
	}
	wasFiles := files()
	for i := range 300 {
		round(i)
	}
	runtime.GC()
	for start := time.Now(); runtime.NumGoroutine() > 30; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatalf("%d goroutines run", runtime.NumGoroutine())
		}
	}
	if n := files(); n > wasFiles+3 {
		t.Fatalf("%d files are open, before it were %d", n, wasFiles)
	}
}
