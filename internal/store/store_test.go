package store

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/oriumgames/pile/format"
)

func at(x, z int32) []format.Cell { return format.CellsOf([][2]int32{{x, z}}) }

// save writes a save with the given groups added to what f holds.
func save(t *testing.T, w *Writer, f *File, world string, groups ...string) *File {
	t.Helper()
	next, err := trySave(w, f, world, groups...)
	if err != nil {
		t.Fatal(err)
	}
	return next
}

func trySave(w *Writer, f *File, world string, groups ...string) (*File, error) {
	n := int32(0)
	if f != nil {
		for _, g := range f.Groups {
			cells := g.Cells
			if f.Single {
				cells, g.Chunks = at(0, 0), 1
			}
			if err := w.Keep(g, "overworld", cells); err != nil {
				w.Abort()
				return nil, err
			}
			n++
		}
	}
	for _, g := range groups {
		if err := w.Add([]byte(g), false, "overworld", at(n, 0)); err != nil {
			w.Abort()
			return nil, err
		}
		n++
	}
	if err := w.Prepare([]byte(world), false); err != nil {
		w.Abort()
		return nil, err
	}
	next, err := w.Commit()
	if err != nil {
		w.Abort()
		return nil, err
	}
	return next, w.SyncDir()
}

// content returns the world data and all groups of a file.
func content(f *File) (string, error) {
	s := string(f.WorldData)
	for _, g := range f.Groups {
		b, _, err := g.Read()
		if err != nil {
			return s, err
		}
		s += "|" + string(b)
	}
	return s, nil
}

// twoSaves makes a file with one save and a second one added to it, and returns
// the content after each and the size after the first.
func twoSaves(t *testing.T, path string) (file []byte, first int) {
	t.Helper()
	w, err := Create(path, World)
	if err != nil {
		t.Fatal(err)
	}
	f := save(t, w, nil, "one", "group a", "group b")
	st, _ := os.Stat(path)
	w, err = f.Append()
	if err != nil {
		t.Fatal(err)
	}
	f = save(t, w, f, "two", "group c")
	if got, err := content(f); err != nil || got != "two|group a|group b|group c" {
		t.Fatal(got, err)
	}
	_ = f.Close()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b, int(st.Size())
}

func TestCutAnywhere(t *testing.T) {
	b, first := twoSaves(t, filepath.Join(t.TempDir(), "w.pile"))
	for n := first; n < len(b); n++ {
		f, err := OpenBytes(b[:n:n], format.Limits{})
		if err != nil {
			t.Fatalf("cut to %d of %d: %v", n, len(b), err)
		}
		if got, err := content(f); err != nil || got != "one|group a|group b" {
			t.Fatalf("cut to %d: %q, %v", n, got, err)
		}
		if f.Recovered != (n != first) {
			t.Fatalf("cut to %d: recovered is %v", n, f.Recovered)
		}
	}
	for n := range first {
		if _, err := OpenBytes(b[:n:n], format.Limits{}); !errors.Is(err, format.ErrCorrupt) {
			t.Fatalf("first save cut to %d: %v", n, err)
		}
	}
}

// TestTornEnd covers a crash that leaves the sectors of a save in any state: the
// file has its full length, but some of it was never written.
func TestTornEnd(t *testing.T) {
	b, first := twoSaves(t, filepath.Join(t.TempDir(), "w.pile"))
	for from := first; from < len(b); from++ {
		torn := bytes.Clone(b)
		clear(torn[from:])
		f, err := OpenBytes(torn, format.Limits{})
		if from > len(b)-endSize && (err != nil || bytes.Equal(torn, b)) {
			// Disks write whole sectors, so part of one missing can also count as
			// damage.
			continue
		}
		if err != nil {
			t.Fatalf("zeros from %d: %v", from, err)
		}
		if got, _ := content(f); got != "one|group a|group b" {
			t.Fatal(got)
		}
	}
}

func TestChangeAnyByte(t *testing.T) {
	b, _ := twoSaves(t, filepath.Join(t.TempDir(), "w.pile"))
	for i := range b {
		for _, x := range []byte{1, 0x80, 0xFF} {
			c := bytes.Clone(b)
			c[i] ^= x
			f, err := OpenBytes(c, format.Limits{})
			if err != nil {
				if !errors.Is(err, format.ErrCorrupt) && !errors.Is(err, format.ErrUnsupported) && !errors.Is(err, ErrVersion2) {
					t.Fatalf("byte %d: %v", i, err)
				}
				continue
			}
			if got, err := content(f); err == nil && got != "two|group a|group b|group c" {
				t.Fatalf("byte %d changed by %#x opens as %q", i, x, got)
			}
		}
	}
}

func TestDamagedEndIsNotACrash(t *testing.T) {
	b, _ := twoSaves(t, filepath.Join(t.TempDir(), "w.pile"))
	for i := len(b) - endSize; i < len(b); i++ {
		c := bytes.Clone(b)
		c[i] ^= 4
		if _, err := OpenBytes(c, format.Limits{}); !errors.Is(err, ErrDamaged) {
			t.Fatalf("byte %d of the end record: %v", i-len(b)+endSize, err)
		}
	}
}

// failing breaks an output at the nth operation. A write that breaks still
// writes half.
type failing struct {
	output
	left *int
}

var errBroken = errors.New("broken")

func (f failing) step() bool { *f.left--; return *f.left < 0 }

func (f failing) WriteAt(b []byte, off int64) (int, error) {
	if f.step() {
		n, _ := f.output.WriteAt(b[:len(b)/2], off)
		return n, errBroken
	}
	return f.output.WriteAt(b, off)
}

func (f failing) Sync() error {
	if f.step() {
		return errBroken
	}
	return f.output.Sync()
}

func (f failing) Truncate(n int64) error {
	if *f.left < 0 {
		return errBroken // a broken disk stays broken
	}
	return f.output.Truncate(n)
}

func TestFailedSaves(t *testing.T) {
	dir := t.TempDir()
	open, create := openOutput, createOutput
	defer func() { openOutput, createOutput = open, create }()
	for _, replace := range []bool{false, true} {
		for n := 0; ; n++ {
			path := filepath.Join(dir, fmt.Sprintf("%v%d.pile", replace, n))
			openOutput, createOutput = open, create
			w, err := Create(path, World)
			if err != nil {
				t.Fatal(err)
			}
			f := save(t, w, nil, "one", "group a", "group b")
			left := n
			openOutput = func(p string) (output, error) { o, err := open(p); return failing{o, &left}, err }
			createOutput = func(p string) (output, error) { o, err := create(p); return failing{o, &left}, err }
			start := f.Append
			if replace {
				start = f.Replace
			}
			w, err = start()
			var next *File
			if err == nil {
				next, err = trySave(w, f, "two", "group c")
			} else if w != nil {
				w.Abort()
			}
			if err == nil {
				if got, err := content(next); err != nil || got != "two|group a|group b|group c" {
					t.Fatal(got, err)
				}
				if n < 5 {
					t.Fatal("nothing failed")
				}
				break
			}
			if !errors.Is(err, errBroken) {
				t.Fatal(err)
			}
			// The old state is still there, open and on disk.
			if got, err := content(f); err != nil || got != "one|group a|group b" {
				t.Fatal(n, got, err)
			}
			again, err := Open(path, format.Limits{})
			if err != nil {
				t.Fatalf("after a failure at %d: %v", n, err)
			}
			got, err := content(again)
			if got != "one|group a|group b" && got != "two|group a|group b|group c" || err != nil {
				t.Fatal(n, got, err)
			}
			_ = again.Close()
			// And the next save works, unless the whole one arrived after all.
			openOutput, createOutput = open, create
			if got[:3] == "one" {
				w, err = start()
				if err != nil {
					t.Fatal(n, err)
				}
				f = save(t, w, f, "three", "group d")
				if got, err := content(f); err != nil || got != "three|group a|group b|group d" {
					t.Fatal(got, err)
				}
			}
			_ = f.Close()
		}
	}
}

func TestAppendRefusesOtherWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.pile")
	twoSaves(t, path)
	a, err := Open(path, format.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(path, format.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := a.Append()
	if err != nil {
		t.Fatal(err)
	}
	save(t, w, a, "three", "group d")
	if _, err := b.Append(); !errors.Is(err, ErrChanged) {
		t.Fatal(err)
	}
}

func TestSalvage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.pile")
	b, _ := twoSaves(t, path)
	i := bytes.Index(b, []byte("group b"))
	b[i]++
	b[0] = 'X'
	b[len(b)-1]++
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := OpenSalvage(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := string(s.WorldData)
	for _, g := range s.Groups {
		p, _, err := g.Read()
		if err != nil {
			t.Fatal(err)
		}
		got += "|" + string(p)
	}
	if got != "two|group a|group c" {
		t.Fatal(got)
	}
}

func TestSingleGroupHasNoList(t *testing.T) {
	w, err := Create("", World)
	if err != nil {
		t.Fatal(err)
	}
	f := save(t, w, nil, "one", "group a")
	if !f.Single || len(f.Groups) != 1 || int64(len(f.Bytes())) != f.size {
		t.Fatal(f.Single, len(f.Groups))
	}
	if total, garbage := f.Size(); garbage != 0 || total != headerSize+3*frameSize+endBody+3+7 {
		t.Fatal(total, garbage)
	}
}

func TestKeepAll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.pile")
	twoSaves(t, path)
	f, err := Open(path, format.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := f.Size()
	w, err := f.Append()
	if err != nil {
		t.Fatal(err)
	}
	w.KeepAll()
	f = save(t, w, nil, "three")
	if got, err := content(f); err != nil || got != "three|group a|group b|group c" {
		t.Fatal(got, err)
	}
	after, _ := f.Size()
	if after-before != 2*frameSize+endBody+int64(len("three")) {
		t.Fatal(after - before)
	}
}
