// Package staging holds the file operations behind every atomic replace: write
// a temporary file beside the target, then rename it into place.
package staging

import (
	"fmt"
	"io"
	"os"
)

// Create creates a file for writing that must not already exist, after removing
// any stale one a crashed run left at the same path.
//
// Staging names are predictable, so another user of the directory can plant a
// symlink at one. os.Create would write through it; O_EXCL refuses to.
func Create(path string) (*os.File, error) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("pile: clear stale temporary file: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, fmt.Errorf("pile: create %s: %w", path, err)
	}
	return f, nil
}

// PreserveMode copies the permission bits of dst onto tmp, the file staged to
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
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// KeepDamaged copies a damaged file to <path>.damaged before it is rewritten,
// and returns that path. An existing copy is left alone: the first one is the
// closest to the original.
func KeepDamaged(path string) (string, error) {
	keep := path + ".damaged"
	if _, err := os.Lstat(keep); err == nil {
		return keep, nil
	}
	if err := Copy(path, keep); err != nil {
		_ = os.Remove(keep)
		return "", err
	}
	return keep, nil
}

// SyncDir syncs a directory. A rename into it is not durable until then: a
// crash could bring the previous file back.
func SyncDir(dir string) error {
	if dir == "" {
		dir = "."
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("pile: open directory for sync: %w", err)
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("pile: sync directory %s: %w", dir, err)
	}
	return nil
}
