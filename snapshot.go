package pile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// snapshotsDirName is the directory inside a world holding its snapshots.
const snapshotsDirName = "snapshots"

// Prefixes of the directories publishSnapshot works in. They sit inside the
// snapshots directory so that every step is a rename within one filesystem.
const (
	stagingPrefix  = ".staging-"
	replacedPrefix = ".replaced-"
)

// ErrNoWorldFiles is returned by Snapshot when the world has no files on disk
// to copy, and by Rollback when the snapshot holds none. Restoring nothing
// would delete the world and call it a success.
var ErrNoWorldFiles = errors.New("pile: no world files")

// validateSnapshotName rejects names that would escape the snapshots
// directory or collide with dimension files.
func validateSnapshotName(name string) error {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." ||
		strings.HasPrefix(name, stagingPrefix) || strings.HasPrefix(name, replacedPrefix) {
		return fmt.Errorf("pile: invalid snapshot name %q", name)
	}
	return nil
}

// Snapshot saves the current state and copies the world's files into
// snapshots/<name>, replacing any snapshot of the same name. Not supported on
// read-only or in-memory providers.
func (p *Provider) Snapshot(name string) error {
	if p.conf.readOnly {
		return ErrReadOnly
	}
	if p.dir == "" {
		return errors.New("pile: in-memory provider cannot snapshot; use SaveAs")
	}
	if err := validateSnapshotName(name); err != nil {
		return err
	}
	// Hold saveMu across both the save and the copies: a concurrent save
	// writes files outside p.mu, so copying without it could mix dimensions
	// from different generations into one snapshot.
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	if err := p.saveHeld(); err != nil {
		return err
	}
	p.mu.Lock()
	if last := p.lastSaveErr; last != nil {
		p.lastSaveErr = nil
		p.mu.Unlock()
		return last
	}
	p.mu.Unlock()

	p.mu.Lock()
	defer p.mu.Unlock()
	var files []string
	for _, ds := range p.dims {
		if !ds.onDisk {
			continue
		}
		src := p.dimPath(ds.dim)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		files = append(files, src)
	}
	if err := publishSnapshot(p.dir, name, files); err != nil {
		return fmt.Errorf("pile: snapshot %s: %w", name, err)
	}
	return nil
}

// publishSnapshot copies files into snapshots/<name>, replacing a snapshot of
// that name.
//
// The copies are made in a staging directory and renamed into place once all of
// them are durable. A snapshot under its own name is therefore always complete,
// and a copy that fails, on a full disk say, leaves the previous one as it was.
func publishSnapshot(dir, name string, files []string) error {
	if len(files) == 0 {
		return ErrNoWorldFiles
	}
	root := filepath.Join(dir, snapshotsDirName)
	dst := filepath.Join(root, name)
	staging := filepath.Join(root, stagingPrefix+name)
	aside := filepath.Join(root, replacedPrefix+name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	if err := healSnapshot(dir, name); err != nil {
		return err
	}
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	if err := os.Mkdir(staging, 0o755); err != nil {
		return err
	}
	fail := func(err error) error {
		_ = os.RemoveAll(staging)
		return err
	}
	for _, src := range files {
		if err := copyFile(src, filepath.Join(staging, filepath.Base(src))); err != nil {
			return fail(err)
		}
	}
	if err := syncDir(staging); err != nil {
		return fail(err)
	}
	if err := os.RemoveAll(aside); err != nil {
		return fail(err)
	}
	replaced := true
	if err := os.Rename(dst, aside); errors.Is(err, os.ErrNotExist) {
		replaced = false
	} else if err != nil {
		return fail(err)
	}
	if err := os.Rename(staging, dst); err != nil {
		if replaced {
			err = errors.Join(err, os.Rename(aside, dst))
		}
		return fail(err)
	}
	if err := syncDir(root); err != nil {
		return err
	}
	if err := os.RemoveAll(aside); err != nil {
		return err
	}
	return syncDir(dir)
}

// healSnapshot finishes a replacement that a crash stopped between its two
// renames, when the previous snapshot exists only under its aside name.
func healSnapshot(dir, name string) error {
	dst := filepath.Join(dir, snapshotsDirName, name)
	aside := filepath.Join(dir, snapshotsDirName, replacedPrefix+name)
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := os.Rename(aside, dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Snapshots lists the world's snapshot names.
func (p *Provider) Snapshots() ([]string, error) {
	if p.dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(filepath.Join(p.dir, snapshotsDirName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), stagingPrefix) {
			continue
		}
		// An aside whose snapshot is missing is that snapshot; see
		// healSnapshot. Otherwise it is a duplicate, dropped by Compact.
		names = append(names, strings.TrimPrefix(e.Name(), replacedPrefix))
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// DeleteSnapshot removes a snapshot.
func (p *Provider) DeleteSnapshot(name string) error {
	if p.conf.readOnly {
		return ErrReadOnly
	}
	if err := validateSnapshotName(name); err != nil {
		return err
	}
	if p.dir == "" {
		return errors.New("pile: in-memory provider has no snapshots")
	}
	// Not while a rollback is reading it.
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	root := filepath.Join(p.dir, snapshotsDirName)
	if err := os.RemoveAll(filepath.Join(root, replacedPrefix+name)); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(root, name))
}

// isDimensionFile reports whether name is one DimPath produces.
func isDimensionFile(name string) bool {
	switch name {
	case "overworld.pile", "nether.pile", "end.pile":
		return true
	}
	var id int
	if _, err := fmt.Sscanf(name, "dim%d.pile", &id); err != nil {
		return false
	}
	return id > 2 && name == fmt.Sprintf("dim%d.pile", id)
}

// rollbackOldSuffix marks a dimension file Rollback moved aside.
const rollbackOldSuffix = ".rollbackold"

// checkInterruptedRollback refuses a directory where a crash during Rollback
// left a dimension only under its aside name. Opening it anyway would start
// that dimension empty.
func checkInterruptedRollback(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil // a missing directory is a new world; loading reports the rest
	}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), rollbackOldSuffix)
		if !ok || !isDimensionFile(name) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("pile: an interrupted rollback left %s without its %s; rename it back to %s to keep that state, or remove it if the restored snapshot has no such dimension",
				filepath.Join(dir, e.Name()), name, name)
		}
	}
	return nil
}

// Rollback replaces the world's current state with a snapshot. All unsaved
// and saved changes since the snapshot are discarded; the provider reloads
// from the restored files. When it fails, the world is as it was before,
// unsaved changes included.
//
// Do not call it while a dragonfly World is running on the provider. The World
// keeps its own copy of loaded chunks and writes them back on its next save,
// which undoes the rollback for those chunks.
func (p *Provider) Rollback(name string) error {
	if p.conf.readOnly {
		return ErrReadOnly
	}
	if p.dir == "" {
		return errors.New("pile: in-memory provider has no snapshots")
	}
	if err := validateSnapshotName(name); err != nil {
		return err
	}

	// Serialize with any in-flight save: a save writing the old files while
	// rollback replaces them would corrupt the restored state.
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("pile: provider is closed")
	}
	if err := healSnapshot(p.dir, name); err != nil {
		return fmt.Errorf("pile: snapshot %q: %w", name, err)
	}
	src := filepath.Join(p.dir, snapshotsDirName, name)
	entries, err := os.ReadDir(src)
	if err != nil {
		return fmt.Errorf("pile: snapshot %q: %w", name, err)
	}

	// Stage every snapshot file beside its destination first, while the world
	// is still open and untouched, so a failure to copy costs nothing.
	type staged struct{ tmp, dst string }
	var files []staged
	cleanup := func() {
		for _, f := range files {
			_ = os.Remove(f.tmp)
		}
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !isDimensionFile(e.Name()) {
			// Not a regular file: a directory, a device node, or a FIFO, which
			// copyFile's os.Open would block on until somebody wrote to it. A
			// snapshots directory arrives with the world it belongs to and is
			// not necessarily something this process produced.
			continue
		}
		f := staged{dst: filepath.Join(p.dir, e.Name())}
		f.tmp = f.dst + ".rollback"
		if err := copyFile(filepath.Join(src, e.Name()), f.tmp); err != nil {
			_ = os.Remove(f.tmp)
			cleanup()
			return fmt.Errorf("pile: rollback %s: %w", name, err)
		}
		files = append(files, f)
		// Before the original moves aside, or there is no mode left to copy.
		if err := preserveMode(f.tmp, f.dst); err != nil {
			cleanup()
			return fmt.Errorf("pile: rollback %s: %w", name, err)
		}
	}
	if len(files) == 0 {
		return fmt.Errorf("pile: snapshot %q: %w", name, ErrNoWorldFiles)
	}

	// Move the current dimension files aside rather than deleting them, and
	// keep them until the restored world has been read back.
	//
	// This used to remove the files the snapshot does not contain, rename the
	// snapshot's copies over the rest, and then reload — so a snapshot
	// directory holding a file that is not a world (or a dimension file this
	// build cannot open, or one whose chunk data is broken) replaced a working
	// world with it, the reload failed, and the world was gone: not only from
	// the provider but from the directory, permanently. `snapshots/` travels
	// inside a world somebody hands you, and Rollback is the operator-facing
	// grief-recovery command, so the two meet.
	type parked struct{ path, aside string }
	var park []parked
	var placed []string
	dims, settings, extra := p.dims, p.settings, p.settingsExtra
	userData, metaDirty := p.userData, p.metaDirty
	// fail puts the directory and the provider back the way they were.
	fail := func(err error) error {
		err = fmt.Errorf("pile: rollback %s: %w", name, err)
		_ = p.closeIndexed()
		var undoErr error
		for _, path := range slices.Backward(placed) {
			undoErr = errors.Join(undoErr, os.Remove(path))
		}
		for _, pk := range slices.Backward(park) {
			undoErr = errors.Join(undoErr, os.Rename(pk.aside, pk.path))
		}
		cleanup()
		undoErr = errors.Join(undoErr, syncDir(p.dir))
		if p.conf.appendMode {
			// The handles were closed, which checkpointed them, so the files
			// hold every column that was stored.
			undoErr = errors.Join(undoErr, p.loadFromDisk())
		} else {
			// Columns not saved yet exist only here.
			p.dims = dims
		}
		p.settings, p.settingsExtra, p.userData, p.metaDirty = settings, extra, userData, metaDirty
		if undoErr != nil {
			return errors.Join(err, fmt.Errorf("pile: restoring the world after the failed rollback also failed: %w", undoErr))
		}
		return fmt.Errorf("%w (the world is unchanged)", err)
	}
	// Release any open indexed files before replacing them.
	if err := p.closeIndexed(); err != nil {
		return fail(err)
	}
	for _, ds := range dims {
		path := p.dimPath(ds.dim)
		aside := path + rollbackOldSuffix
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		_ = os.Remove(aside)
		if err := os.Rename(path, aside); err != nil {
			return fail(err)
		}
		park = append(park, parked{path: path, aside: aside})
	}
	for _, f := range files {
		if err := os.Rename(f.tmp, f.dst); err != nil {
			return fail(err)
		}
		placed = append(placed, f.dst)
	}
	if err := syncDir(p.dir); err != nil {
		return fail(err)
	}
	if err := p.loadFromDisk(); err != nil {
		return fail(fmt.Errorf("snapshot does not load: %w", err))
	}
	p.metaDirty = false
	for _, pk := range park {
		_ = os.Remove(pk.aside)
	}
	return syncDir(p.dir)
}

// copyFile copies src to dst, fsyncing the destination.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := createExclusive(dst)
	if err != nil {
		return err
	}
	// A copy of a world the operator closed to others stays closed.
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
