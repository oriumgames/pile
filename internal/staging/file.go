package staging

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// Kind tells what an Op does.
type Kind int

const (
	OpCreate Kind = iota
	OpOpen        // for writing
	OpWrite
	OpTruncate
	OpSync
	OpRename
	OpRemove
	OpMkdir
	OpSyncDir
)

// Op is one change to the disk.
type Op struct {
	Kind     Kind
	File     *File  // of OpCreate, OpOpen, OpWrite, OpTruncate and OpSync
	Path, To string // To is the new name of OpRename
	Off      int64  // of OpWrite, or the size of OpTruncate
	Data     []byte // of OpWrite
}

// Trace is called before every change that this package makes to the disk. If it
// returns an error, the change fails with it, but a write that fails still
// writes its first half. Only tests set it. Nothing is really synced then.
var Trace func(Op) error

func trace(op Op) error {
	if Trace == nil {
		return nil
	}
	return Trace(op)
}

// File is a file that is written.
type File struct {
	f    *os.File
	path string
}

// WriteAt writes b at an offset.
func (f *File) WriteAt(b []byte, off int64) (int, error) {
	if err := trace(Op{Kind: OpWrite, File: f, Path: f.path, Off: off, Data: b}); err != nil {
		n, _ := f.f.WriteAt(b[:len(b)/2], off)
		return n, err
	}
	return f.f.WriteAt(b, off)
}

// Truncate changes the size of the file.
func (f *File) Truncate(size int64) error {
	if err := trace(Op{Kind: OpTruncate, File: f, Path: f.path, Off: size}); err != nil {
		return err
	}
	return f.f.Truncate(size)
}

// Sync returns when all that was written is safely on disk.
func (f *File) Sync() error {
	if Trace != nil {
		return trace(Op{Kind: OpSync, File: f, Path: f.path})
	}
	return f.f.Sync()
}

// Chmod changes the permission bits.
func (f *File) Chmod(mode fs.FileMode) error { return f.f.Chmod(mode) }

// Close closes the file.
func (f *File) Close() error { return f.f.Close() }

// OpenWrite opens an existing file for writing.
func OpenWrite(path string) (*File, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	n := &File{f, path}
	if err := trace(Op{Kind: OpOpen, File: n, Path: path}); err != nil {
		_ = f.Close()
		return nil, err
	}
	return n, nil
}

// Rename renames a file. Call Settle to make it durable.
func Rename(from, to string) error {
	if err := trace(Op{Kind: OpRename, Path: from, To: to}); err != nil {
		return err
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	// Only now, or a sync for another file in between would seem to cover this one.
	unsynced.add(filepath.Dir(to))
	return nil
}

// unsynced holds the directories in which something was renamed or made since
// they were synced. A sync can fail, and then whoever saves next has to do it.
var unsynced dirs

type dirs struct {
	mu sync.Mutex
	m  map[string]int // counts the changes
	n  int
}

func (d *dirs) add(dir string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.m == nil {
		d.m = map[string]int{}
	}
	d.n++
	d.m[filepath.Clean(dir)] = d.n
}

func (d *dirs) get(dir string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.m[filepath.Clean(dir)]
}

// done forgets a directory, unless it changed again since get returned n.
func (d *dirs) done(dir string, n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if dir = filepath.Clean(dir); d.m[dir] == n {
		delete(d.m, dir)
	}
}

// Settle syncs the directories above a file as far as that is still to be done.
// Until then, a crash could undo the rename that put the file there, or take away
// a new directory it is in.
func Settle(path string) error {
	for dir := filepath.Dir(filepath.Clean(path)); ; dir = filepath.Dir(dir) {
		if unsynced.get(dir) != 0 {
			if err := SyncDir(dir); err != nil {
				return err
			}
		}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

// Remove removes a file. It is no error if there is none.
func Remove(path string) error {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := trace(Op{Kind: OpRemove, Path: path}); err != nil {
		return err
	}
	return os.Remove(path)
}

// MkdirAll makes a directory and those above it.
func MkdirAll(dir string) error {
	if dir = filepath.Clean(dir); isDir(dir) {
		return nil
	}
	if up := filepath.Dir(dir); up != dir {
		if err := MkdirAll(up); err != nil {
			return err
		}
	}
	if err := trace(Op{Kind: OpMkdir, Path: dir}); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil && !isDir(dir) {
		return fmt.Errorf("pile: create directory: %w", err)
	}
	unsynced.add(filepath.Dir(dir))
	ownerOfParent(dir)
	return nil
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// ownerOfParent gives a new file or directory that an administrator makes to the owner
// of the directory it is in. That is usually who runs the server, and who could not
// change it otherwise.
func ownerOfParent(path string) {
	if os.Geteuid() != 0 {
		return
	}
	if st, err := os.Stat(filepath.Dir(path)); err == nil {
		preserveOwner(path, st)
	}
}
