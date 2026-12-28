package pile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/staging"
)

// Save synchronously writes all dirty dimensions, or all of them when world
// metadata changed, since every dimension file carries a copy. It also returns,
// and clears, the error of an earlier background save. Encoding and file I/O run
// outside the provider lock, so a save does not stall the world.
func (p *Provider) Save() error {
	if p.conf.readOnly {
		return ErrReadOnly
	}
	err := p.saveNow()
	p.mu.Lock()
	if last := p.lastSaveErr; last != nil {
		p.lastSaveErr = nil
		err = errors.Join(last, err)
	}
	p.mu.Unlock()
	return err
}

// SaveAsync schedules a background save. Multiple calls coalesce; the last
// scheduled save always observes the latest state. No-op when read-only.
//
// A background save that fails is reported by the next Save, and what it did not
// write stays pending, so Close tries it again. Only the most recent failure is
// kept. Call Save when you must know that a save succeeded.
func (p *Provider) SaveAsync() {
	// Redundant today, since every method that sets a dirty flag refuses a
	// read-only provider. Kept as a second line of defence.
	if p.conf.readOnly {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.closing {
		return
	}
	p.savePending = true
	if !p.saveRunning {
		p.saveRunning = true
		go p.runSaver()
	}
}

// runSaver drains coalesced SaveAsync requests.
func (p *Provider) runSaver() {
	for {
		p.mu.Lock()
		if p.closed || p.closing || !p.savePending {
			p.saveRunning = false
			p.mu.Unlock()
			return
		}
		p.savePending = false
		p.mu.Unlock()
		if err := p.saveNow(); err != nil {
			p.mu.Lock()
			p.lastSaveErr = err // surfaced by the next Save
			p.mu.Unlock()
		}
	}
}

// saveJob is one dimension file snapshot to be written outside the lock.
type saveJob struct {
	ds   *dimState
	path string
	data *format.WorldData
}

// saveNow snapshots dirty state under p.mu, then encodes and writes outside it.
// saveMu serializes concurrent saves. A stored column is never changed in place:
// encoding only reads, and a later store replaces the pointer. Copying the
// pointers is therefore safe against concurrent loads and stores.
func (p *Provider) saveNow() error {
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	return p.saveHeld()
}

// saveHeld performs a save. Callers hold saveMu, so they can keep more work
// serialized with the writes, and do not hold p.mu.
func (p *Provider) saveHeld() error {
	if p.dir == "" { // in-memory provider: nothing to persist
		return nil
	}
	settings, err := p.lockWithSettings()
	if err == nil && p.closed {
		if !p.pending() {
			p.mu.Unlock()
			return nil
		}
		err = ErrClosed
	}
	if err != nil {
		p.mu.Unlock()
		return fmt.Errorf("pile: save: %w", err)
	}
	userData := cloneBytes(p.userData)

	if p.conf.appendMode {
		type checkpointJob struct {
			ds *dimState
			iw *format.IndexedWorld
		}
		// Metadata needs a file to live in, so a world without columns gets an
		// overworld file, as in a solid save.
		if p.metaDirty && !p.hasIndexed() {
			if err := p.createIndexed(p.dim(world.Overworld)); err != nil {
				p.mu.Unlock()
				return err
			}
		}
		var jobs []checkpointJob
		var firstErr error
		metaPending := false
		for _, ds := range p.dims {
			if ds.iw == nil || !p.metaDirty && !ds.dirty {
				continue
			}
			if p.metaDirty {
				if err := ds.iw.SetMeta(settings, userData); err != nil {
					// Metadata the format refuses must not hold the columns
					// back: report it, keep it pending, checkpoint the rest.
					metaPending = true
					if firstErr == nil {
						firstErr = err
					}
					if !ds.dirty {
						continue
					}
				}
			}
			jobs = append(jobs, checkpointJob{ds: ds, iw: ds.iw})
			ds.dirty = false
		}
		p.metaDirty = metaPending
		p.mu.Unlock()
		for _, j := range jobs {
			if err := j.iw.Checkpoint(); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				p.mu.Lock()
				j.ds.dirty = true
				p.mu.Unlock()
			}
		}
		return firstErr
	}

	var jobs []saveJob
	metaDirty := p.metaDirty
	for _, ds := range p.dims {
		if len(ds.cols) == 0 && !ds.onDisk {
			continue
		}
		if !ds.dirty && !p.metaDirty && ds.onDisk {
			continue
		}
		cols := make([]format.Column, 0, len(ds.cols))
		for _, c := range ds.cols {
			cols = append(cols, c)
		}
		jobs = append(jobs, saveJob{
			ds:   ds,
			path: p.dimPath(ds.dim),
			data: &format.WorldData{
				Settings: settings, UserData: userData, Columns: cols,
			},
		})
		ds.dirty = false
	}
	// A world with metadata but no columns still needs a file, or the metadata
	// would be dropped without an error.
	if metaDirty && len(jobs) == 0 {
		ds := p.dim(world.Overworld)
		jobs = append(jobs, saveJob{
			ds:   ds,
			path: p.dimPath(world.Overworld),
			data: &format.WorldData{Settings: settings, UserData: userData},
		})
		ds.dirty = false
	}
	p.metaDirty = false
	p.mu.Unlock()

	var firstErr error
	for _, j := range jobs {
		if err := p.writeFile(j.path, j.data); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			p.mu.Lock()
			j.ds.dirty = true // retry on the next save
			if metaDirty {
				// Without columns nothing else brings the next save back here.
				p.metaDirty = true
			}
			p.mu.Unlock()
			continue
		}
		p.mu.Lock()
		j.ds.onDisk = true
		p.mu.Unlock()
	}
	return firstErr
}

// hasIndexed reports whether any dimension has an open indexed file. Callers
// hold p.mu.
func (p *Provider) hasIndexed() bool {
	for _, ds := range p.dims {
		if ds.iw != nil {
			return true
		}
	}
	return false
}

// SaveAs writes the provider's complete current state, template columns
// included, as a fresh world at dir. The provider itself is unchanged, so this
// also works on read-only and in-memory ones.
func (p *Provider) SaveAs(dir string) error {
	settings, err := p.lockWithSettings()
	if err != nil {
		p.mu.Unlock()
		return fmt.Errorf("pile: encode settings: %w", err)
	}
	userData := cloneBytes(p.userData)
	dims := make([]world.Dimension, 0, len(p.dims))
	for _, ds := range p.dims {
		dims = append(dims, ds.dim)
	}
	p.mu.Unlock()
	if p.base != nil {
		p.base.mu.Lock()
		for _, ds := range p.base.dims {
			if !containsDim(dims, ds.dim) {
				dims = append(dims, ds.dim)
			}
		}
		p.base.mu.Unlock()
	}

	wrote := false
	for _, dim := range dims {
		cols, err := p.snapshotDim(dim)
		if err != nil {
			return err
		}
		if len(cols) == 0 {
			continue
		}
		wrote = true
		d := &format.WorldData{
			Settings: settings, UserData: userData, Columns: cols,
		}
		id, _ := world.DimensionID(dim)
		name := fmt.Sprintf("dim%d.pile", id)
		switch id {
		case 0:
			name = "overworld.pile"
		case 1:
			name = "nether.pile"
		case 2:
			name = "end.pile"
		}
		if err := p.writeFile(filepath.Join(dir, name), d); err != nil {
			return err
		}
	}
	if !wrote {
		// Without a file the metadata would be dropped without an error.
		return p.writeFile(filepath.Join(dir, "overworld.pile"), &format.WorldData{
			Settings: settings, UserData: userData})
	}
	return nil
}

func containsDim(dims []world.Dimension, dim world.Dimension) bool {
	return slices.Contains(dims, dim)
}

// writeFile writes one dimension file atomically: temp file, fsync, rename.
func (p *Provider) writeFile(path string, d *format.WorldData) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("pile: create world directory: %w", err)
	}
	tmp := path + ".tmp"
	f, err := staging.Create(tmp)
	if err != nil {
		return fmt.Errorf("pile: create %s: %w", tmp, err)
	}
	opts := format.Options{
		Compression:     p.conf.compression,
		SkipBiomes:      p.conf.skip&SkipBiomes != 0,
		StoreLight:      p.conf.storeLight,
		Stats:           true,
		FastCompression: p.conf.fastSave,
	}
	if err := format.WriteWorld(f, d, p.conf.registry, opts); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("pile: sync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("pile: close %s: %w", tmp, err)
	}
	if err := staging.PreserveMode(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("pile: rename %s: %w", tmp, err)
	}
	return staging.SyncDir(filepath.Dir(path))
}

// compactThreshold is the garbage ratio past which Close compacts an
// append-mode dimension file automatically.
const compactThreshold = 0.5

// Close saves pending changes (unless read-only) and closes the provider, after
// waiting for a running save. Append-mode files past the garbage threshold are
// compacted.
//
// A store that returned nil is saved by Close; a later one returns ErrClosed.
// Worlds sharing a provider must therefore be closed before the one that closes
// it, which in dragonfly is the one created first.
//
// If the save fails, the provider stays open with its changes pending, and Close
// may be retried. An error from compacting or closing a file is returned with
// the provider closed.
func (p *Provider) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	if p.closing {
		p.mu.Unlock()
		return errors.New("pile: Close already in progress")
	}
	p.closing = true // no more background saves
	p.mu.Unlock()

	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	err := p.saveUntilClean()
	defer p.mu.Unlock()
	p.closing, p.refusing = false, false
	if err != nil {
		return err // still open, so the failure is recoverable
	}
	p.closed = true
	p.lastSaveErr = nil // what that save missed has been saved now

	var firstErr error
	for _, ds := range p.dims {
		if ds.iw == nil {
			continue
		}
		// Never compact after falling back past a damaged checkpoint: most of
		// the garbage there is the lost columns.
		if !p.conf.readOnly && ds.iw.Damage() == nil && ds.iw.GarbageRatio() > compactThreshold {
			if cerr := ds.iw.Compact(); cerr != nil && firstErr == nil {
				firstErr = cerr
			}
		}
		if cerr := ds.iw.Close(); cerr != nil && firstErr == nil {
			firstErr = cerr
		}
		ds.iw = nil
	}
	return firstErr
}

// closeSaves is how many saves Close makes before it stops accepting stores.
const closeSaves = 3

// saveUntilClean saves until nothing is pending and returns with p.mu held, so
// the caller can close the provider before another store gets in. Stores are
// accepted while a save writes outside p.mu, so one save is not enough; if they
// keep coming, the last save refuses them. Callers hold saveMu.
func (p *Provider) saveUntilClean() error {
	for n := 1; !p.conf.readOnly && p.dir != ""; n++ {
		err := p.saveHeld()
		p.mu.Lock()
		if err != nil || p.refusing || !p.pending() {
			return err
		}
		p.refusing = n+1 >= closeSaves
		p.mu.Unlock()
	}
	p.mu.Lock()
	return nil
}
