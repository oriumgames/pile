//go:build !(aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package staging

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var (
	lockMu sync.Mutex
	locked = map[string]bool{}
)

// Lock marks a file as being in use for writing. On this system it works only
// within the program. Saves still notice when another one changed the file.
func Lock(path string) (*FileLock, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	return lockName(path)
}

// LockNext locks a file that is about to be renamed over another, which old locks.
func LockNext(_, path string, old *FileLock) (*FileLock, error) {
	if old != nil {
		return old, nil // it is for the name here
	}
	return lockName(path)
}

func lockName(path string) (*FileLock, error) {
	key, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	key = strings.ToLower(key)
	lockMu.Lock()
	defer lockMu.Unlock()
	if locked[key] {
		return nil, ErrLocked
	}
	locked[key] = true
	return &FileLock{release: func() error {
		lockMu.Lock()
		defer lockMu.Unlock()
		delete(locked, key)
		return nil
	}}, nil
}

func preserveOwner(string, os.FileInfo) {}

func noDirSync(error) bool { return false }
