//go:build !windows

package pile

import (
	"syscall"
	"testing"
)

// umask reads the process umask by setting and restoring it. Tests of
// permission bits subtract it from the mode the code asks for.
func umask(t *testing.T) uint32 {
	t.Helper()
	m := syscall.Umask(0)
	syscall.Umask(m)
	return uint32(m)
}

// mkfifo creates a named pipe. os.Open on one blocks until a writer appears.
func mkfifo(path string) error { return syscall.Mkfifo(path, 0o644) }
