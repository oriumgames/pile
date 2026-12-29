package staging

import "errors"

// ErrLocked reports a file that something else has open for writing.
var ErrLocked = errors.New("the file is in use")

// FileLock is held by whoever writes a file.
type FileLock struct{ release func() error }

// Unlock gives the lock back. It may be called on nil.
func (l *FileLock) Unlock() {
	if l != nil && l.release != nil {
		_ = l.release()
		l.release = nil
	}
}
