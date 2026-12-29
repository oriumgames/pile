//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd

package staging

import (
	"errors"
	"os"
	"syscall"
)

// Lock marks a file as being in use for writing, until Unlock or until the
// program ends in any way. It fails with ErrLocked if another Lock holds it, in
// this program or another. The lock belongs to the file and not to its name, so a
// file that replaces it needs one of its own.
func Lock(path string) (*FileLock, error) {
	for {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		if err := flock(f); errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, ErrLocked
		}
		// Any other error means that the file system has no locks. Saves still
		// notice when another program changed the file.
		mine, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if now, err := os.Stat(path); err == nil && os.SameFile(now, mine) {
			return &FileLock{release: f.Close}, nil
		}
		_ = f.Close() // it was replaced in the meantime
	}
}

// LockNext locks a file that is about to be renamed over another, which old locks.
// The new file is locked first, so that no other program gets in between.
func LockNext(tmp, _ string, _ *FileLock) (*FileLock, error) { return Lock(tmp) }

func flock(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// preserveOwner gives tmp the owner of a file, if it can. Otherwise a world that
// an administrator changes would belong to them, and the server could not save it
// any more.
func preserveOwner(tmp string, of os.FileInfo) {
	st, ok := of.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	if now, err := os.Lstat(tmp); err == nil {
		if n, ok := now.Sys().(*syscall.Stat_t); ok && n.Uid == st.Uid && n.Gid == st.Gid {
			return
		}
	}
	_ = os.Lchown(tmp, int(st.Uid), int(st.Gid))
}

// noDirSync reports errors that mean that a file system cannot sync directories,
// as some network and shared ones, or that this program may not open them.
func noDirSync(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EBADF)
}
