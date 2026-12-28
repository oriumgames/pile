package pile

import (
	"fmt"
	"os"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/oriumgames/pile/format"
)

// createIndexed creates a dimension's indexed file. Callers hold p.mu.
//
// The new file has no metadata and the provider may have saved its own long
// ago, so the metadata is marked dirty again: every dimension file carries a
// copy, and an overworld file created without one would hide the copy the
// other files have.
func (p *Provider) createIndexed(ds *dimState) error {
	if err := os.MkdirAll(p.dir, 0o755); err != nil {
		return fmt.Errorf("pile: create world directory: %w", err)
	}
	iw, err := format.CreateIndexed(p.dimPath(ds.dim), p.conf.registry,
		format.Options{
			Compression: p.conf.compression,
			SkipBiomes:  p.conf.skip&SkipBiomes != 0,
			StoreLight:  p.conf.storeLight,
		})
	if err != nil {
		return err
	}
	ds.iw = iw
	ds.onDisk = true
	p.metaDirty = true
	return nil
}

// storeAppend appends a column to the dimension's indexed file, creating the
// file on first store and preserving per-chunk user data across overwrites.
func (p *Provider) storeAppend(pos world.ChunkPos, dim world.Dimension, c *chunk.Column, side *sidecar) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.storable(); err != nil {
		return err
	}
	ds := p.dim(dim)
	if ds.iw == nil {
		if err := p.createIndexed(ds); err != nil {
			return err
		}
	}
	key := [2]int32{pos[0], pos[1]}
	m, cached := ds.meta.Get(key)
	userData, cur := m.ud, m.side
	if side != nil {
		cur = *side
	} else if !cached {
		// First touch of this position this session: recover user data and
		// the preserved-state sidecar from the previous record, if any.
		if old, err := ds.iw.Column(pos[0], pos[1]); err == nil {
			userData = old.UserData
			cur = sidecarOf(old)
		}
	}
	if p.conf.skip&SkipChunkUserData != 0 {
		userData = nil
	}
	// Publish only once the store has succeeded. The indexed writer winds its
	// palettes back when a store fails, and the provider has to match that: a
	// rejected call that left an explicit sidecar in the cache would hand it to
	// the next ordinary store, whose nil sidecar should have inherited what is
	// actually on disk. Two providers with identical files and identical
	// successful calls would then write different bytes because one saw a
	// rejected call in between.
	if err := ds.iw.Store(format.Column{
		X: pos[0], Z: pos[1], Col: c, UserData: userData,
		Unknown: cur.unknown, UnknownTicks: cur.ticks, UnknownStates: cur.states,
		UnknownBiomes: cur.bioUnknown, UnknownBiomeNames: cur.bioNames,
	}); err != nil {
		return err
	}
	ds.meta.Put(key, chunkMeta{ud: userData, side: cur})
	ds.cache.Drop(key)
	ds.dirty = true
	return nil
}
