package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/staging"
)

// output is what a Writer writes to. Tests replace it to break it.
type output interface {
	io.WriterAt
	Sync() error
	Truncate(size int64) error
	Close() error
}

// openOutput opens a file for adding to it. Tests replace it.
var openOutput = func(path string) (output, error) { return staging.OpenWrite(path) }

// createOutput creates a new file. Tests replace it.
var createOutput = func(path string) (output, error) { return staging.Create(path) }

// memory is an output that keeps everything.
type memory struct{ b []byte }

func (m *memory) WriteAt(p []byte, off int64) (int, error) {
	if off != int64(len(m.b)) {
		return 0, errors.New("pile: write out of order")
	}
	m.b = append(m.b, p...)
	return len(p), nil
}
func (m *memory) Sync() error          { return nil }
func (m *memory) Truncate(int64) error { return nil }
func (m *memory) Close() error         { return nil }

// Writer writes one save: groups first, then Prepare, then Commit. Until Commit
// the file is as it was. Call Abort if anything fails.
type Writer struct {
	kind   uint8
	out    output
	path   string // where the file ends up, empty for memory
	tmp    string // the new file, empty when adding to the old one
	old    *File
	start  int64 // where this save starts in the file
	off    int64
	groups []Group // src is nil for groups of this save
	check  []bool  // which of the groups to read back
	next   *File
	err    error

	keepAll bool

	// Once says that the file is not going to be saved to again, so it needs no
	// lock.
	Once bool
}

// Create starts a new file. It replaces the one at path when it is committed. An
// empty path makes a file in memory.
func Create(path string, kind uint8) (*Writer, error) {
	w := &Writer{kind: kind, path: path}
	if path == "" {
		w.out = &memory{}
	} else {
		if err := staging.MkdirAll(filepath.Dir(path)); err != nil {
			return nil, err
		}
		w.tmp = path + ".tmp"
		out, err := createOutput(w.tmp)
		if err != nil {
			return nil, err
		}
		w.out = out
	}
	w.write(header(kind))
	return w, w.err
}

// Replace starts a new file that replaces f.
func (f *File) Replace() (*Writer, error) {
	if _, err := os.Stat(f.path); f.path != "" && err == nil {
		if err := f.unchanged(); err != nil {
			return nil, err
		}
	}
	w, err := Create(f.path, f.Kind)
	if w != nil {
		w.old = f
	}
	return w, err
}

// CanAppend reports whether a save can be added at the end of the file. It
// cannot if the file is in memory, or no longer there, or if the disk reported an
// error when the save before was synced: what is in the file is then uncertain, and
// a later sync that succeeds does not change that.
func (f *File) CanAppend() bool {
	if f.path == "" || f.uncertain {
		return false
	}
	_, err := os.Stat(f.path)
	return !errors.Is(err, os.ErrNotExist)
}

// Append starts a save that is added at the end of f.
func (f *File) Append() (*Writer, error) {
	st, err := os.Stat(f.path)
	if err != nil {
		return nil, err
	}
	if err := f.unchanged(); err != nil {
		return nil, err
	}
	out, err := openOutput(f.path)
	if err != nil {
		return nil, err
	}
	if st.Size() > f.size {
		err = out.Truncate(f.size)
	}
	if err == nil {
		// Also if there is nothing to cut off: the save before may have failed and
		// been cut off without a sync. After a crash, its remains could mix with
		// those of this one and look like a finished save that was damaged.
		if err = out.Sync(); err != nil {
			f.uncertain = true
		}
	}
	if err != nil {
		_ = out.Close()
		return nil, err
	}
	return &Writer{kind: f.Kind, path: f.path, out: out, old: f, start: f.size, off: f.size}, nil
}

// unchanged returns ErrChanged if another program, or another part of this one,
// saved to the file since f was opened. Going on would delete what it saved.
func (f *File) unchanged() error {
	st, err := os.Stat(f.path)
	if err != nil {
		return err
	}
	same := f.stat != nil && os.SameFile(st, f.stat)
	if same && st.Size() == f.stat.Size() && st.ModTime().Equal(f.stat.ModTime()) {
		return nil
	}
	if same && f.leftover > 0 && st.Size() >= f.size && st.Size() <= f.leftover {
		return nil // what a save of f left behind when it failed
	}
	changed := fmt.Errorf("%w: %s", ErrChanged, f.path)
	now, err := Open(f.path, format.Limits{})
	if err != nil {
		return errors.Join(changed, err)
	}
	defer now.Close()
	if now.size != f.size || now.list != f.list || len(now.Groups) != len(f.Groups) || !bytes.Equal(now.WorldData, f.WorldData) {
		return changed
	}
	// The header of a frame has the checksum of its content.
	for i, g := range now.Groups {
		a, err := g.src.bytes(g.Offset, frameSize)
		if err != nil {
			return err
		}
		if b, err := f.src.bytes(f.Groups[i].Offset, frameSize); err != nil || !bytes.Equal(a, b) {
			return errors.Join(changed, err)
		}
	}
	return nil
}

func (w *Writer) write(parts ...[]byte) {
	for _, p := range parts {
		if w.err != nil {
			return
		}
		var n int
		n, w.err = w.out.WriteAt(p, w.off)
		w.off += int64(n)
	}
}

func (w *Writer) frame(typ uint8, body []byte, compressed bool) (off int64) {
	off = w.off
	if uint64(len(body)) > 1<<32-1 {
		w.err = errors.Join(w.err, fmt.Errorf("pile: %d bytes of data in one piece", len(body)))
		return off
	}
	w.write(appendFrameHeader(nil, typ, compressed, body), body)
	return off
}

// KeepAll takes over all chunks as they are when adding a save in which only the
// world data changed. It replaces Keep and Add.
func (w *Writer) KeepAll() { w.keepAll = true }

// Add writes a new group. cells names the chunks in it.
func (w *Writer) Add(stored []byte, compressed bool, dimension string, cells []format.Cell) error {
	off := w.frame(typeGroup, stored, compressed)
	w.groups = append(w.groups, Group{ListGroup: format.ListGroup{
		Offset: off, Length: uint32(len(stored)), Dimension: dimension, Cells: cells,
	}})
	g := &w.groups[len(w.groups)-1]
	g.Chunks = g.Live()
	w.check = append(w.check, true)
	return w.err
}

// Keep takes over a group of the file as it is, damaged or not. cells names the
// chunks that are still read from it. All groups that are kept must come before
// those that are added, in the order of the file. g.Chunks must be set even if the
// file has no chunk list.
func (w *Writer) Keep(g Group, dimension string, cells []format.Cell) error {
	if w.err != nil {
		return w.err
	}
	kept := Group{ListGroup: format.ListGroup{Offset: g.Offset, Length: g.Length, Dimension: dimension, Chunks: g.Chunks, Cells: cells}}
	check := false
	if w.start == 0 { // a new file
		b, err := g.src.bytes(g.Offset, frameSize+int64(g.Length))
		if err != nil {
			w.err = err
			return err
		}
		kept.Offset = w.off
		// A copy of a damaged group cannot be better than the original.
		_, err = parseFrame(b)
		check = err == nil
		w.write(b)
	}
	w.groups = append(w.groups, kept)
	w.check = append(w.check, check)
	return w.err
}

// Prepare writes the rest of the save, makes sure all of it is on disk and
// reads it back.
func (w *Writer) Prepare(world []byte, compressed bool) error {
	// A new file with one group needs no list: the group follows the header and
	// says itself which chunks it holds. Not if it is damaged, because then only
	// the list tells.
	single := w.start == 0 && len(w.groups) == 1 && w.check[0] && w.groups[0].Chunks == w.groups[0].Live()
	var list int64
	if w.keepAll {
		list = w.old.list
		w.groups, w.check = w.old.Groups, make([]bool, len(w.old.Groups))
	} else if !single && w.err == nil {
		groups := make([]format.ListGroup, len(w.groups))
		for i, g := range w.groups {
			groups[i] = g.ListGroup
		}
		b, c, err := format.EncodeList(groups, w.kind == Structure)
		if err != nil {
			w.err = err
			return err
		}
		list = w.frame(typeList, b, c)
	}
	data := w.frame(typeWorld, world, compressed)
	if w.err == nil {
		// Before the end record, or it could reach the disk before what it
		// declares complete.
		w.sync()
	}
	body := binary.LittleEndian.AppendUint64(nil, uint64(w.off))
	body = binary.LittleEndian.AppendUint64(body, uint64(list))
	body = binary.LittleEndian.AppendUint64(body, uint64(data))
	w.write(append(appendFrameHeader(nil, typeEnd, false, body), body...))
	if w.err == nil {
		w.sync()
	}
	if w.err == nil {
		w.next, w.err = w.readBack()
	}
	return w.err
}

func (w *Writer) sync() {
	if w.err = w.out.Sync(); w.err != nil && w.tmp == "" && w.old != nil {
		w.old.uncertain = true
	}
}

// readBack opens the save that was just written and compares it.
func (w *Writer) readBack() (*File, error) {
	var f *File
	if m, ok := w.out.(*memory); ok {
		f, err := OpenBytes(m.b, format.Limits{})
		if err == nil && f.Single && len(w.groups) == 1 {
			f.Groups[0].ListGroup = w.groups[0].ListGroup
		}
		return f, err
	}
	path := w.path
	if w.tmp != "" {
		path = w.tmp
	}
	f, err := Open(path, format.Limits{})
	if err != nil {
		return nil, fmt.Errorf("pile: read back what was written: %w", err)
	}
	fail := func(err error) (*File, error) {
		_ = f.Close()
		return nil, fmt.Errorf("pile: read back what was written: %w", err)
	}
	if f.Single && len(w.groups) == 1 {
		// The file leaves out what the group says itself.
		f.Groups[0].ListGroup = w.groups[0].ListGroup
	}
	if f.size != w.off || len(f.Groups) != len(w.groups) {
		return fail(corruptf("the file holds another save"))
	}
	for i, g := range f.Groups {
		want := w.groups[i]
		if g.Offset != want.Offset || g.Length != want.Length || g.Dimension != want.Dimension || g.Chunks != want.Chunks || !slices.Equal(g.Cells, want.Cells) {
			return fail(corruptf("the file holds another save"))
		}
		if w.check[i] {
			if _, _, err := g.Read(); err != nil {
				return fail(err)
			}
		}
	}
	return f, nil
}

// Commit makes the save the current one and returns it. The File it replaces
// must no longer be used: its groups fail with ErrStale.
func (w *Writer) Commit() (*File, error) {
	if w.err != nil {
		return nil, w.err
	}
	if w.next == nil {
		return nil, errors.New("pile: commit of a save that was not prepared")
	}
	next := w.next
	if err := w.out.Close(); err != nil {
		w.err = err
		return nil, err
	}
	switch {
	case w.tmp != "" && w.Once:
		if err := staging.PreserveMode(w.tmp, w.path); err != nil {
			w.err = err
			return nil, err
		}
		if err := rename(next, w.old, w.path); err != nil {
			w.err = err
			return nil, err
		}
		next.path = w.path
	case w.tmp != "":
		if err := next.Replaces(w.old, w.path); err != nil {
			w.err = err
			return nil, err
		}
	case w.old != nil:
		next.lock, w.old.lock = w.old.lock, nil
	}
	w.next = nil
	if w.old != nil {
		_ = w.old.Close()
	}
	return next, nil
}

// SyncDir makes sure that the file has its name after a crash. A save is finished
// only after that, also one that was added to the file: the save before may have
// put the file in place and failed here.
func (w *Writer) SyncDir() error {
	if w.path == "" {
		return nil
	}
	return staging.Settle(w.path)
}

// Abort gives up the save and leaves the file as it was.
func (w *Writer) Abort() {
	if w.next != nil {
		_ = w.next.Close()
	}
	if w.tmp == "" && w.start > 0 {
		w.old.leftover = max(w.old.leftover, w.off)
		// If this fails, the rest of the save is ignored when the file is opened
		// and removed by the next one.
		_ = w.out.Truncate(w.start)
	}
	_ = w.out.Close()
	if w.tmp != "" {
		_ = staging.Remove(w.tmp)
	}
}

// Bytes returns the content of a file in memory.
func (f *File) Bytes() []byte { return f.src.data }
