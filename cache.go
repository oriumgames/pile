package pile

import (
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/oriumgames/pile/internal/lru"
)

// cacheEntry is a decoded column together with the per-chunk data stored
// alongside it in the same record.
type cacheEntry struct {
	col  *chunk.Column
	ud   []byte
	side sidecar
}

// columnCache is a bounded LRU of decoded columns for append-mode
// dimensions, where every load otherwise pays a frame decode.
type columnCache = lru.Cache[[2]int32, cacheEntry]

// chunkMeta is the user data and preserved-state sidecar a store carries across
// an overwrite without re-reading the previous record.
type chunkMeta struct {
	ud   []byte
	side sidecar
}

// metaCache is a bounded LRU of chunkMeta. It must be bounded: user data may be
// 16 MiB per chunk, a sidecar has an entry per unresolved position, and
// append-mode worlds stream any number of chunks through.
type metaCache = lru.Cache[[2]int32, chunkMeta]

// Bounds for metaCache. An evicted entry costs one extra record decode on the
// next overwrite. The byte budget covers a few very large entries.
const (
	metaCacheColumns = 128
	metaCacheBytes   = 64 << 20
)

func newMetaCache(cacheColumns int) *metaCache {
	return lru.New[[2]int32](max(metaCacheColumns, cacheColumns), metaCacheBytes, chunkMetaSize)
}

// columnCacheBytes is the weight budget of the decoded-column LRU. An entry
// count alone does not bound memory: one legal column may carry 1,048,576
// entities (§8), about 400 MiB decoded.
const columnCacheBytes = 256 << 20

// newColumnCache builds the decoded-column LRU, bounded by entry count and by
// total weight.
func newColumnCache(capacity int) *columnCache {
	return lru.New[[2]int32](capacity, columnCacheBytes, cacheEntrySize)
}

// cacheEntrySize approximates a cached column's retained bytes. It charges the
// parts an input controls, plus a fixed allowance for the chunk itself, whose
// section count §8 bounds. The per-element figures are deliberately coarse.
func cacheEntrySize(e cacheEntry) int {
	n := chunkMetaSize(chunkMeta{ud: e.ud, side: e.side})
	if e.col != nil {
		n += 4096
		n += len(e.col.Entities) * 128
		n += len(e.col.BlockEntities) * 128
		n += len(e.col.ScheduledBlocks) * 40
	}
	return n
}

// chunkMetaSize approximates an entry's retained bytes: its blobs plus a fixed
// allowance for the entry itself.
func chunkMetaSize(m chunkMeta) int {
	n := len(m.ud) + 356
	n += len(m.side.unknown) * 12
	n += len(m.side.ticks) * 24
	n += len(m.side.bioUnknown) * 12
	for _, s := range m.side.states {
		n += len(s.Name) + 32
	}
	for _, s := range m.side.bioNames {
		n += len(s) + 16
	}
	return n
}

// readahead prefetches the four axis neighbours of pos into the cache in the
// background. It is best effort, so errors are ignored.
func (p *Provider) readahead(dim world.Dimension, pos world.ChunkPos) {
	neighbours := [4]world.ChunkPos{
		{pos[0] + 1, pos[1]}, {pos[0] - 1, pos[1]},
		{pos[0], pos[1] + 1}, {pos[0], pos[1] - 1},
	}
	go func() {
		for _, n := range neighbours {
			key := [2]int32{n[0], n[1]}
			p.mu.Lock()
			ds := p.dim(dim)
			iw, cache := ds.iw, ds.cache
			cached := cache.Has(key)
			closed := p.closed
			p.mu.Unlock()
			if iw == nil || cache == nil || cached || closed {
				continue
			}
			// Capture the record's identity before decoding, so a StoreColumn
			// that lands meanwhile is not overwritten by this stale result.
			id, ok := iw.RecordID(n[0], n[1])
			if !ok {
				continue
			}
			fc, err := iw.Column(n[0], n[1])
			if err != nil {
				continue
			}
			p.mu.Lock()
			// StoreColumn holds p.mu for its whole store, so checking the
			// identity again under p.mu is enough.
			if now, still := iw.RecordID(n[0], n[1]); still && now == id && !p.closed && ds.cache != nil {
				// Cache the full sidecar, as a direct load does, or cache timing would
				// decide whether an unresolved biome survives the next store.
				ds.cache.Put(key, cacheEntry{col: fc.Col, ud: fc.UserData, side: sidecarOf(fc)})
			}
			p.mu.Unlock()
		}
	}()
}
