package pile

import (
	"fmt"

	"github.com/oriumgames/pile/internal/staging"
)

// Rewrite replaces a world by a new version of itself. f gets the world, which it
// cannot change, and an empty one with the same settings, user data and markers,
// to which it adds the chunks to keep, changed or not. If f or anything else
// fails, the world stays as it was.
//
// If snapshot is not empty, the world as it was is kept as a snapshot with that
// name. No program may have the world open.
func Rewrite(path, snapshot string, f func(from, to *Provider) error, opts ...Option) error {
	path = followLink(path)
	lock, err := lockWorld(path)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	from, err := Open(path, append(opts[:len(opts):len(opts)], ReadOnly())...)
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	tmp := path + ".new"
	if err := staging.Remove(tmp); err != nil {
		return err
	}
	to := newProvider(opts)
	to.path, to.reg = tmp, from.reg
	to.conf.snapshotKeep = 0 // it is not a world yet
	to.loaded = from.loaded
	to.settings, to.userData, to.markers, to.extra = cloneSettings(from.settings), from.userData, from.markers, from.extra
	to.metaGen++
	defer func() {
		_ = staging.Remove(tmp)
		_ = staging.Remove(tmp + ".tmp")
	}()
	if err := f(from, to); err != nil {
		to.Discard()
		return err
	}
	if err := to.finish(); err != nil {
		to.Discard()
		return err
	}
	if err := from.Close(); err != nil {
		return err
	}
	if snapshot != "" {
		keep, err := SnapshotPath(path, snapshot)
		if err != nil {
			return err
		}
		if err := copyFile(path, keep); err != nil {
			return fmt.Errorf("pile: snapshot %s: %w", snapshot, err)
		}
	}
	if err := staging.PreserveMode(tmp, path); err != nil {
		return err
	}
	if err := staging.Rename(tmp, path); err != nil {
		return err
	}
	return staging.Settle(path)
}
