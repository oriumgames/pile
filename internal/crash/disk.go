// Package crash simulates what a disk holds after the power went out. It
// records the changes that pile makes to files and works out what can be left of
// them, so that tests can look at many crashes that are rare in reality.
//
// Only what was synced is sure to be there. Of all other writes, any part may be
// there or not, in any order. A failed sync means that some of what was written
// is gone for good, even if a later sync succeeds, as it is on Linux. A rename,
// a new file and a new directory may be undone until their directory is synced.
package crash

import (
	"errors"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/oriumgames/pile/internal/staging"
)

// ErrFailed is the error of operations that the disk makes fail.
var ErrFailed = errors.New("the simulated disk failed")

const sector = 512

// change is a change to the content of a file.
type change struct {
	truncate bool
	off      int64 // or the new size
	data     []byte
	// sure is set once it is synced, and failed if a sync of it failed.
	sure, failed bool
}

type file struct {
	changes []change
}

// Disk records the changes in one directory.
type Disk struct {
	root string
	open map[*staging.File]*file
	// names holds for every path the files that it may lead to after a crash,
	// oldest first. nil stands for none. The last is what programs see.
	names map[string][]*file
	// dirs holds the directories that were made and are not sure to stay.
	dirs map[string]bool

	// Before is called before every operation, with its number, and may look at
	// what would be left. If it returns an error, the operation fails.
	Before func(n int, op staging.Op) error
	n      int
}

// Watch starts to record all changes below a directory, whose present content is
// taken as safe. Call Stop at the end.
func Watch(root string) (*Disk, error) {
	d := &Disk{root: filepath.Clean(root), open: map[*staging.File]*file{}, names: map[string][]*file{}, dirs: map[string]bool{}}
	err := filepath.Walk(root, func(path string, st os.FileInfo, err error) error {
		if err != nil || st.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		d.names[path] = []*file{{changes: []change{{data: b, sure: true}}}}
		return err
	})
	if err == nil {
		staging.Trace = d.op
	}
	return d, err
}

// Stop stops recording.
func (d *Disk) Stop() { staging.Trace = nil }

// Pause stops recording until the result is called.
func (d *Disk) Pause() (resume func()) {
	staging.Trace = nil
	return func() { staging.Trace = d.op }
}

func (d *Disk) now(path string) *file {
	h := d.names[path]
	if len(h) == 0 {
		return nil
	}
	return h[len(h)-1]
}

func (d *Disk) set(path string, f *file) {
	if len(d.names[path]) == 0 {
		d.names[path] = []*file{nil}
	}
	d.names[path] = append(d.names[path], f)
}

func (d *Disk) op(op staging.Op) error {
	if p := op.Path; p != d.root && !strings.HasPrefix(p, d.root+string(filepath.Separator)) {
		return errors.New("crash: an operation outside of the watched directory: " + p)
	}
	d.n++
	var failed error
	if d.Before != nil {
		failed = d.Before(d.n-1, op)
	}
	f := d.open[op.File]
	switch op.Kind {
	case staging.OpCreate:
		f = &file{}
		d.open[op.File] = f
		d.set(op.Path, f)
	case staging.OpOpen:
		d.open[op.File] = d.now(op.Path)
	case staging.OpWrite:
		data := op.Data
		if failed != nil {
			data = data[:len(data)/2]
		}
		f.changes = append(f.changes, change{off: op.Off, data: append([]byte(nil), data...)})
	case staging.OpSync:
		if f == nil {
			f = d.now(op.Path)
		}
		for i := range f.changes {
			c := &f.changes[i]
			if failed != nil {
				// A new size stays in memory and is written later.
				c.failed = !c.sure && !c.truncate
			} else if !c.failed {
				c.sure = true
			}
		}
	}
	if failed != nil {
		return failed
	}
	switch op.Kind {
	case staging.OpTruncate:
		f.changes = append(f.changes, change{truncate: true, off: op.Off})
	case staging.OpRename:
		d.set(op.To, d.now(op.Path))
		d.set(op.Path, nil)
	case staging.OpRemove:
		d.set(op.Path, nil)
	case staging.OpMkdir:
		d.dirs[op.Path] = true
	case staging.OpSyncDir:
		for path, h := range d.names {
			if filepath.Dir(path) == op.Path {
				d.names[path] = h[len(h)-1:]
			}
		}
		for dir := range d.dirs {
			if filepath.Dir(dir) == op.Path {
				delete(d.dirs, dir)
			}
		}
	}
	return nil
}

// Evict takes a file out of the memory of the system, so that programs see what is
// really on the disk. After a failed sync, Linux believes that the data was written,
// and any part of it can be missing once it is read from the disk again.
func (d *Disk) Evict(path string, r *rand.Rand) error {
	f := d.now(path)
	if f == nil || !slices.ContainsFunc(f.changes, func(c change) bool { return c.failed }) {
		return nil
	}
	keep := r.Float64()
	var b []byte
	for i, c := range f.changes {
		if c.failed {
			// Now it is certain what became of it.
			one := file{changes: []change{{data: b, sure: true}, c}}
			b = one.after(r, keep)
			continue
		}
		f.changes[i].sure = c.sure
		c.sure = true
		b = (&file{changes: []change{{data: b, sure: true}, c}}).after(r, 1)
	}
	var later []change // what was written, but not synced yet, still can get lost
	for _, c := range f.changes {
		if !c.sure && !c.failed {
			later = append(later, c)
		}
	}
	f.changes = append([]change{{data: b, sure: true}}, later...)
	return os.WriteFile(path, b, 0o644)
}

// After returns the files that are left if the power goes out now. Every call
// may give another possible result.
func (d *Disk) After(r *rand.Rand) map[string][]byte {
	// How likely it is that something not synced is there. The extremes are the
	// most common in reality.
	keep := []float64{0, 1, 0.5, 0.9, 0.1}[r.IntN(5)]
	gone := map[string]bool{}
	for _, dir := range slices.Sorted(maps.Keys(d.dirs)) {
		gone[dir] = r.Float64() >= keep
	}
	out := map[string][]byte{}
paths:
	for _, path := range slices.Sorted(maps.Keys(d.names)) {
		h := d.names[path]
		for dir := filepath.Dir(path); len(dir) >= len(d.root); dir = filepath.Dir(dir) {
			if gone[dir] {
				continue paths
			}
			if dir == d.root {
				break
			}
		}
		f := h[len(h)-1]
		if r.Float64() >= keep {
			f = h[r.IntN(len(h))]
		}
		if f != nil {
			out[path] = f.after(r, keep)
		}
	}
	return out
}

func (f *file) after(r *rand.Rand, keep float64) []byte {
	var b []byte
	grow := func(n int64) {
		if n > int64(len(b)) {
			b = append(b, make([]byte, n-int64(len(b)))...)
		}
	}
	for _, c := range f.changes {
		if c.truncate {
			if c.sure || r.Float64() < keep {
				grow(c.off)
				b = b[:c.off]
			}
			continue
		}
		if c.sure {
			grow(c.off + int64(len(c.data)))
			copy(b[c.off:], c.data)
			continue
		}
		// The new size can be there without the data.
		if r.IntN(3) == 0 {
			grow(c.off + int64(len(c.data)))
		}
		for at := int64(0); at < int64(len(c.data)); {
			end := min(int64(len(c.data)), (c.off+at)/sector*sector+sector-c.off)
			if r.Float64() < keep {
				grow(c.off + end)
				copy(b[c.off+at:], c.data[at:end])
			}
			at = end
		}
	}
	return b
}

// Restore replaces all below a directory by files as After returns them. It is
// what a program finds after the restart.
func Restore(root string, files map[string][]byte) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
			return err
		}
	}
	for path, b := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, b, 0o644); err != nil {
			return err
		}
	}
	return nil
}
