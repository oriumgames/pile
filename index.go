package pile

import (
	"fmt"
	"runtime/debug"
	"slices"
	"sync"
	"time"
	"weak"

	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/lru"
	"github.com/oriumgames/pile/internal/store"
)

type chunkPos = [2]int32

// group is a group of chunks in the file.
type group struct {
	store.Group
	dec *decoded
}

// decoded stands for the content of a group. It outlives the group: a save that
// keeps the content makes a new group with the same decoded.
type decoded struct {
	mu sync.Mutex // held while decoding, so that it happens only once
}

// index tells which group every saved chunk of a dimension is in. It is not
// changed after it was made: a save makes a new one.
type index struct {
	areas map[chunkPos]*[64]*group
	count int
}

func (x *index) find(p chunkPos) *group {
	if x == nil {
		return nil
	}
	if a := x.areas[chunkPos{p[0] >> 3, p[1] >> 3}]; a != nil {
		return a[(p[1]&7)<<3|p[0]&7]
	}
	return nil
}

func (x *index) len() int {
	if x == nil {
		return 0
	}
	return x.count
}

// each calls f for every saved chunk.
func (x *index) each(f func(p chunkPos, g *group)) {
	if x == nil {
		return
	}
	for k, a := range x.areas {
		for i, g := range a {
			if g != nil {
				f(chunkPos{k[0]<<3 | int32(i&7), k[1]<<3 | int32(i>>3)}, g)
			}
		}
	}
}

// newIndexes returns the groups of a file, and an index for every dimension.
// contents holds the content of each group if it was known before, else nil.
func newIndexes(f *store.File, contents []*decoded) ([]*group, map[string]*index) {
	groups := make([]*group, len(f.Groups))
	indexes := map[string]*index{}
	for i, g := range f.Groups {
		n := &group{Group: g}
		if i < len(contents) {
			n.dec = contents[i]
		}
		if n.dec == nil {
			n.dec = &decoded{}
		}
		groups[i] = n
		x := indexes[g.Dimension]
		if x == nil {
			x = &index{areas: map[chunkPos]*[64]*group{}}
			indexes[g.Dimension] = x
		}
		for _, c := range g.Cells {
			a := x.areas[chunkPos{c.X, c.Z}]
			if a == nil {
				a = new([64]*group)
				x.areas[chunkPos{c.X, c.Z}] = a
			}
			for bit := range 64 {
				if c.Mask>>bit&1 != 0 {
					a[bit] = n
					x.count++
				}
			}
		}
	}
	return groups, indexes
}

// groupCache keeps decoded groups up to a limit, and until none was used for a
// while. Dragonfly keeps loaded chunks itself, and a server can have thousands of
// worlds open.
type groupCache struct {
	used  bool        // since the timer was started
	timer *time.Timer // nil if there is nothing to forget
	after time.Duration
	limit int64
	mu    sync.Mutex
	cache *lru.Cache[*decoded, *format.Group]
}

// cacheIdle is how long decoded groups are kept that nobody uses.
var cacheIdle = 30 * time.Second // tests change it

// use notes that the cache is in use. Callers hold c.mu.
func (c *groupCache) use() {
	c.used = true
	if c.timer == nil {
		// The timer must not keep the chunks of a world that nobody has any more.
		w := weak.Make(c)
		c.timer = time.AfterFunc(c.after, func() {
			if c := w.Value(); c != nil {
				c.idle()
			}
		})
	}
}

func (c *groupCache) idle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.used {
		c.used = false
		c.timer.Reset(c.after)
		return
	}
	c.timer = nil
	c.cache = newGroupCache(c.limit).cache
}

func newGroupCache(limit int64) *groupCache {
	return &groupCache{after: cacheIdle, limit: limit, cache: lru.New[*decoded](1<<30, int(max(1, limit)), func(g *format.Group) int { return g.Size })}
}

func (c *groupCache) clear() {
	fresh := newGroupCache(c.limit).cache
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cache = fresh
}

func (c *groupCache) get(k *decoded) (*format.Group, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	g, ok := c.cache.Get(k)
	if ok {
		c.use()
	}
	return g, ok
}

func (c *groupCache) put(k *decoded, g *format.Group) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cache.Put(k, g)
	c.use()
}

// read returns the content of a group of the file, decoding it if it is not in
// memory.
func (p *Provider) read(g *group) (*format.Group, error) {
	if d, ok := p.cache.get(g.dec); ok {
		return d, nil
	}
	g.dec.mu.Lock()
	defer g.dec.mu.Unlock()
	if d, ok := p.cache.get(g.dec); ok {
		return d, nil
	}
	d, err := decodeGroup(&g.Group, false, p.reg, p.conf.limits)
	if err != nil {
		return nil, err
	}
	p.cache.put(g.dec, d)
	return d, nil
}

// groupDecoder is replaced by tests.
var groupDecoder = format.DecodeGroup

// recovered turns a panic into an error. A chunk that this version cannot handle must
// not end the server, with all its other worlds.
func recovered(err *error) {
	if x := recover(); x != nil {
		*err = fmt.Errorf("%w: internal error: %v\n%s", ErrUnsupported, x, debug.Stack())
	}
}

// decodeGroup reads a group and compares it with what the chunk list says.
func decodeGroup(g *store.Group, structure bool, reg *format.Registry, lim format.Limits) (_ *format.Group, err error) {
	defer recovered(&err)
	stored, compressed, err := g.Read()
	if err != nil {
		return nil, err
	}
	d, err := groupDecoder(stored, compressed, structure, reg, lim)
	if err != nil {
		return nil, err
	}
	if g.Cells == nil { // there is no chunk list
		return d, nil
	}
	if d.Dimension != g.Dimension {
		return nil, fmt.Errorf("%w: chunks of dimension %q are listed under %q", ErrCorrupt, d.Dimension, g.Dimension)
	}
	if len(d.Chunks) != g.Chunks {
		return nil, fmt.Errorf("%w: a group of %d chunks is listed with %d", ErrCorrupt, len(d.Chunks), g.Chunks)
	}
	return d, nil
}

// describe fills in what a group without a chunk list says itself.
func describe(g *store.Group, d *format.Group) {
	positions := make([]chunkPos, len(d.Chunks))
	for i, c := range d.Chunks {
		positions[i] = chunkPos{c.X, c.Z}
	}
	g.Dimension, g.Chunks, g.Cells = d.Dimension, len(d.Chunks), format.CellsOf(positions)
}

// chunkIn returns a chunk of a group.
func chunkIn(g *format.Group, p chunkPos) (*format.Chunk, error) {
	i, ok := slices.BinarySearchFunc(g.Chunks, p, func(c *format.Chunk, p chunkPos) int {
		return format.Order(c.X, c.Z, p[0], p[1])
	})
	if !ok {
		return nil, fmt.Errorf("%w: a group does not hold the chunk listed in it", ErrCorrupt)
	}
	return g.Chunks[i], nil
}
