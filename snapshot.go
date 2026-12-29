package pile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/staging"
	"github.com/oriumgames/pile/internal/store"
)

// Snapshots are copies of the world's file, kept in a directory next to it:
// maps/lobby.snapshots/before-event.pile belongs to maps/lobby.pile.

const snapshotsExt = ".snapshots"

// SnapshotPath returns the file of a snapshot of the world at path.
func SnapshotPath(path, name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:`) || strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("pile: %q cannot be the name of a snapshot", name)
	}
	return filepath.Join(snapshotsDir(path), name+fileExt), nil
}

func snapshotsDir(path string) string { return strings.TrimSuffix(path, fileExt) + snapshotsExt }

// errMemory reports a snapshot of a world that has no file.
var errMemory = errors.New("pile: the world is only in memory; use SaveAs")

// Snapshot saves the world and keeps a copy of it under a name. It replaces a
// snapshot with the same name.
func (p *Provider) Snapshot(name string) error {
	if p.conf.readOnly {
		return ErrReadOnly
	}
	if p.path == "" {
		return errMemory
	}
	to, err := SnapshotPath(p.path, name)
	if err != nil {
		return err
	}
	p.saveMu.Lock() // no save may change the file while it is copied
	defer p.saveMu.Unlock()
	if err := p.save(); err != nil {
		return err
	}
	p.mu.Lock()
	saved := p.file != nil
	p.mu.Unlock()
	if !saved {
		return fmt.Errorf("pile: snapshot %s: the world is empty", name)
	}
	if err := copyFile(p.path, to); err != nil {
		return fmt.Errorf("pile: snapshot %s: %w", name, err)
	}
	return nil
}

// copyFile copies a file and puts the copy in place once it is complete.
func copyFile(from, to string) error {
	if err := staging.MkdirAll(filepath.Dir(to)); err != nil {
		return err
	}
	tmp := to + ".tmp"
	err := staging.Copy(from, tmp)
	if err == nil {
		err = staging.Rename(tmp, to)
	}
	if err != nil {
		_ = staging.Remove(tmp)
		return err
	}
	return staging.Settle(to)
}

// autoSnapshot is the start of the names of snapshots that KeepSnapshots makes. The
// time follows, so that they sort by age.
const autoSnapshot = "auto-"

const autoSnapshotTime = "20060102-150405"

// keepSnapshots makes the next automatic snapshot if it is time, and deletes those
// that are too many. Callers hold p.saveMu.
func (p *Provider) keepSnapshots() error {
	if p.conf.snapshotKeep < 1 || p.path == "" || p.file == nil {
		return nil
	}
	now := p.conf.now().UTC()
	names, err := p.Snapshots()
	if err != nil {
		return err
	}
	names = slices.DeleteFunc(names, func(name string) bool {
		_, err := time.Parse(autoSnapshotTime, strings.TrimPrefix(name, autoSnapshot))
		return err != nil || !strings.HasPrefix(name, autoSnapshot)
	})
	name := autoSnapshot + now.Format(autoSnapshotTime)
	// A clock that was wrong may have made some in the future, or it is wrong now. They
	// neither count nor are deleted: nobody can tell which clock was right.
	names = slices.DeleteFunc(names, func(n string) bool { return n > name })
	if len(names) > 0 {
		last, _ := time.Parse(autoSnapshotTime, strings.TrimPrefix(names[len(names)-1], autoSnapshot))
		if now.Sub(last) < p.conf.snapshotEvery {
			return nil
		}
	}
	names = slices.DeleteFunc(names, func(n string) bool { return n == name }) // it is replaced
	to, err := SnapshotPath(p.path, name)
	if err != nil {
		return err
	}
	if err := copyFile(p.path, to); err != nil {
		return fmt.Errorf("pile: snapshot %s: %w", name, err)
	}
	// Only a copy that is whole may push out an older one.
	if err := store.Check(to, p.conf.limits); err != nil {
		return errors.Join(fmt.Errorf("pile: the world has damage, so no snapshot of it was kept: %w", err), staging.Remove(to))
	}
	for len(names) >= p.conf.snapshotKeep {
		old, err := SnapshotPath(p.path, names[0])
		if err != nil {
			return err
		}
		if err := staging.Remove(old); err != nil {
			return err
		}
		names = names[1:]
	}
	return nil
}

// KeepSnapshot keeps the world as it is in its file now as a snapshot, without
// opening it. It replaces one with the same name. A program that has the world open
// should use Provider.Snapshot, which saves it before.
func KeepSnapshot(path, name string) error {
	path = followLink(path)
	to, err := SnapshotPath(path, name)
	if err != nil {
		return err
	}
	if err := copyFile(path, to); err != nil {
		return fmt.Errorf("pile: snapshot %s: %w", name, err)
	}
	return nil
}

// RestoreSnapshot puts a snapshot in the place of a world that cannot be opened.
// Use Provider.Rollback for one that can. What is there now is kept: its name gets
// .damaged at the end. No program may have the world open.
func RestoreSnapshot(path, name string) error {
	path = followLink(path)
	from, err := SnapshotPath(path, name)
	if err != nil {
		return err
	}
	lock, err := lockWorld(path)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	fail := func(err error) error { return fmt.Errorf("pile: restore snapshot %s: %w", name, err) }
	if err := store.Check(from, format.Limits{}); err != nil {
		return fail(err)
	}
	tmp := path + ".rollback"
	defer func() { _ = staging.Remove(tmp) }()
	if err := staging.Copy(from, tmp); err != nil {
		return fail(err)
	}
	if _, err := os.Lstat(path); err == nil {
		keep := path + ".damaged"
		for i := 2; ; i++ {
			if _, err := os.Lstat(keep); errors.Is(err, fs.ErrNotExist) {
				break
			}
			keep = fmt.Sprintf("%s.damaged-%d", path, i)
		}
		if err := copyFile(path, keep); err != nil {
			return fail(err)
		}
	}
	if err := staging.PreserveMode(tmp, path); err != nil {
		return fail(err)
	}
	if err := staging.Rename(tmp, path); err != nil {
		return fail(err)
	}
	return staging.Settle(path)
}

// Snapshots returns the names of all snapshots, sorted.
func (p *Provider) Snapshots() ([]string, error) {
	if p.path == "" {
		return nil, nil
	}
	return Snapshots(p.path)
}

// Snapshots returns the names of all snapshots of a world, sorted. It works also if
// the world cannot be opened.
func Snapshots(path string) ([]string, error) {
	entries, err := os.ReadDir(snapshotsDir(followLink(path)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), fileExt); ok && !e.IsDir() && name != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// DeleteSnapshot deletes a snapshot.
func (p *Provider) DeleteSnapshot(name string) error {
	if p.conf.readOnly {
		return ErrReadOnly
	}
	if p.path == "" {
		return errMemory
	}
	path, err := SnapshotPath(p.path, name)
	if err != nil {
		return err
	}
	return os.Remove(path)
}

// Rollback brings the world back to a snapshot. All changes since are lost,
// saved or not; take another snapshot first to keep them. If it fails, the world
// stays as it was.
//
// Do not use it on the world of a running server: dragonfly keeps loaded chunks
// in memory and writes them over the result.
func (p *Provider) Rollback(name string) error {
	if p.conf.readOnly {
		return ErrReadOnly
	}
	if p.path == "" {
		return errMemory
	}
	from, err := SnapshotPath(p.path, name)
	if err != nil {
		return err
	}
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	fail := func(err error) error { return fmt.Errorf("pile: rollback to %s: %w", name, err) }
	tmp := p.path + ".rollback"
	defer func() { _ = staging.Remove(tmp) }()
	if err := staging.Copy(from, tmp); err != nil {
		return fail(err)
	}
	// Make sure that the snapshot can be used before the world is given up.
	if err := store.Check(tmp, p.conf.limits); err != nil {
		return fail(err)
	}
	f, err := openStore(tmp, store.World, p.conf.limits)
	if err != nil {
		return fail(err)
	}
	state, err := p.decode(f)
	if err != nil {
		_ = f.Close()
		return fail(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		_ = f.Close()
		return ErrClosed
	}
	old := p.file
	if err := f.Replaces(old, p.path); err != nil {
		_ = f.Close()
		return fail(err)
	}
	if old != nil {
		_ = old.Close()
	}
	p.take(f, state)
	return staging.Settle(p.path)
}
