// Package staging holds the file operations behind every atomic replace: write
// a temporary file beside the target, then rename it into place.
package staging

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// Create creates a file for writing that must not already exist, after removing
// any stale one a crashed run left at the same path.
//
// Staging names are predictable, so another user of the directory can plant a
// symlink at one. os.Create would write through it; O_EXCL refuses to.
func Create(path string) (*File, error) {
	if err := Remove(path); err != nil {
		return nil, fmt.Errorf("pile: clear stale temporary file: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, fmt.Errorf("pile: create %s: %w", path, err)
	}
	ownerOfParent(path)
	n := &File{f, path}
	if err := trace(Op{Kind: OpCreate, File: n, Path: path}); err != nil {
		_ = f.Close()
		return nil, err
	}
	return n, nil
}

// PreserveMode copies the owner, if possible, and the permission bits of dst onto tmp, the file staged to
// replace it, so a world closed to 0600 is not reopened by its next save. It
// does nothing when dst does not exist or is not a regular file.
func PreserveMode(tmp, dst string) error {
	fi, err := os.Lstat(dst)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("pile: stat %s: %w", dst, err)
	}
	if !fi.Mode().IsRegular() {
		return nil
	}
	preserveOwner(tmp, fi) // before the mode, which it can change
	if err := os.Chmod(tmp, fi.Mode().Perm()); err != nil {
		return fmt.Errorf("pile: preserve mode of %s: %w", dst, err)
	}
	return nil
}

// Copy copies src to dst with its permission bits, and syncs dst. A failed copy
// may leave a partial dst behind.
func Copy(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := Create(dst)
	if err != nil {
		return err
	}
	// Before the first byte, so a private world is never readable meanwhile.
	if err := out.Chmod(fi.Mode().Perm()); err != nil {
		_ = out.Close()
		return err
	}
	if err := copyTo(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func copyTo(out *File, in io.Reader) error {
	if Trace == nil {
		// This lets the system share the data between the files if it can.
		_, err := io.Copy(out.f, in)
		return err
	}
	b, err := io.ReadAll(in)
	if err == nil {
		_, err = out.WriteAt(b, 0)
	}
	return err
}

// SyncDir syncs a directory. A rename into it is not durable until then: a
// crash could bring the previous file back.
func SyncDir(dir string) error {
	n := unsynced.get(dir)
	err := syncDir(dir)
	if err == nil {
		unsynced.done(dir, n)
	}
	return err
}

func syncDir(dir string) error {
	if Trace != nil {
		return trace(Op{Kind: OpSyncDir, Path: filepath.Clean(dir)})
	}
	if runtime.GOOS == "windows" {
		return nil // Windows cannot, and writes renames down by itself
	}
	if dir == "" {
		dir = "."
	}
	d, err := os.Open(dir)
	if noDirSync(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("pile: open directory for sync: %w", err)
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err != nil && !noDirSync(err) {
		return fmt.Errorf("pile: sync directory %s: %w", dir, err)
	}
	return nil
}
