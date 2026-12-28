package format

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/oriumgames/pile/internal/staging"
)

// reopenFile opens the file that compaction has just renamed into place.
func (w *IndexedWorld) reopenFile(path string) (indexedFile, error) {
	if w.reopen != nil {
		return w.reopen(path)
	}
	return os.OpenFile(path, os.O_RDWR, 0)
}

// Compact rewrites the live set into a fresh file (atomic rename), removing all
// garbage and canonicalizing palettes, then reopens the world from it. The world
// is locked for the duration, so concurrent Store and Column calls block.
func (w *IndexedWorld) Compact() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.readOnly {
		return ErrReadOnlyFile
	}
	if err := w.checkpointLocked(); err != nil {
		return err
	}
	keys := make([][2]int32, 0, len(w.dir))
	for k := range w.dir {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b [2]int32) int {
		ka, kb := mortonKey(a[0], a[1]), mortonKey(b[0], b[1])
		switch {
		case ka < kb:
			return -1
		case ka > kb:
			return 1
		default:
			return 0
		}
	})
	opts, path := w.opts, w.path

	var trained []byte
	if opts.Compression != CompressionNone && len(keys) >= dictMinSamples {
		stride := dictSampleStride(len(keys))
		samples := make([][]byte, 0, min(len(keys), dictMaxSamples))
		total := 0
		for i := 0; i < len(keys) && total < dictMaxSampleBytes; i += stride {
			e := w.dir[keys[i]]
			body, err := w.readFrame(frameRef{off: e.off, length: e.length})
			if err != nil {
				continue
			}
			if len(body) > dictSampleBytes {
				body = body[:dictSampleBytes]
			}
			samples = append(samples, body)
			total += len(body)
			// A bounded sample is enough for a dictionary of a few kilobytes, and
			// holding every record would exhaust memory on a large world.
			if len(samples) >= dictMaxSamples || total >= dictMaxSampleBytes {
				break
			}
		}
		if len(samples) >= dictMinSamples && total >= dictMinBytes {
			if d, err := buildDictionary(samples, opts.Compression); err == nil {
				trained = d
			}
		}
	}

	tmp := path + ".compact"
	_ = os.Remove(tmp)
	nw, err := CreateIndexed(tmp, w.reg, opts)
	if err != nil {
		return err
	}
	fail := func(err error) error {
		_ = nw.Close()
		_ = os.Remove(tmp)
		return err
	}
	if trained != nil {
		if err := nw.installDict(trained); err != nil {
			return fail(err)
		}
	}
	for _, k := range keys {
		col, err := w.columnHeld(k[0], k[1])
		if err != nil {
			return fail(fmt.Errorf("pile: compact: read (%d,%d): %w", k[0], k[1], err))
		}
		if err := nw.Store(col); err != nil {
			return fail(err)
		}
	}
	if err := nw.SetMeta(w.settings, w.userData); err != nil {
		return fail(err)
	}
	if err := nw.Checkpoint(); err != nil {
		return fail(err)
	}
	if err := nw.closeFile(); err != nil {
		return fail(err)
	}
	// A rename swaps the inode, so carry the world's mode over: compaction must
	// not widen a file an operator closed.
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
		if err := os.Chmod(tmp, fi.Mode().Perm()); err != nil {
			return fail(fmt.Errorf("pile: preserve mode of %s: %w", path, err))
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return fail(err)
	}
	// The old inode is unlinked, so the handle must be replaced before anything
	// else is written through it, whatever the directory sync reports.
	syncErr := staging.SyncDir(filepath.Dir(path))

	_ = w.f.Close()
	f, err := w.reopenFile(path)
	if err != nil {
		w.closed = true // no usable handle; refuse further writes
		return errors.Join(syncErr, err)
	}
	w.f = f
	w.resetLoadedState()
	w.prevFooterOff = 0
	w.footerPending = false
	if err := w.load(); err != nil {
		return errors.Join(syncErr, err)
	}
	return syncErr
}
