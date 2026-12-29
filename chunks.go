package pile

import (
	"errors"
	"iter"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/oriumgames/pile/format"
)

// Dimension gives access to the chunks of one dimension in pile's own form,
// where nothing is lost if the server does not know a block. Programs that only
// run a world do not need it.
type Dimension struct {
	p    *Provider
	name string
	err  error // the dimension cannot be stored
}

// In returns a dimension of the world.
func (p *Provider) In(dim world.Dimension) *Dimension {
	name, err := dimensionName(dim)
	return &Dimension{p: p, name: name, err: err}
}

// Dimension returns a dimension by the name it is stored under: overworld,
// nether, end, or the name a custom one was registered with. It does not need to
// be registered.
func (p *Provider) Dimension(name string) *Dimension {
	d := &Dimension{p: p, name: name}
	if name == "" {
		d.err = errors.New("pile: a dimension without a name")
	}
	return d
}

// Dimensions returns the names of all dimensions that have chunks, overworld
// first.
func (p *Provider) Dimensions() []string {
	var names []string
	if p.base != nil {
		names = p.base.Dimensions()
	}
	p.mu.Lock()
	for name := range p.dims {
		names = append(names, name)
	}
	p.mu.Unlock()
	slices.SortFunc(names, compareDimensions)
	names = slices.Compact(names)
	return slices.DeleteFunc(names, func(n string) bool { return p.count(n) == 0 })
}

func compareDimensions(a, b string) int {
	switch {
	case a == b:
		return 0
	case a == format.Overworld:
		return -1
	case b == format.Overworld || a > b:
		return 1
	}
	return -1
}

// Name returns the name the dimension is stored under.
func (d *Dimension) Name() string { return d.name }

// Count returns how many chunks are stored.
func (d *Dimension) Count() int { return d.p.count(d.name) }

// Positions returns the positions of all chunks, in the order they are stored.
func (d *Dimension) Positions() []world.ChunkPos {
	positions := d.p.positions(d.name)
	out := make([]world.ChunkPos, len(positions))
	for i, p := range positions {
		out[i] = p
	}
	return out
}

// Chunk returns the chunk at a position. It is shared and must not be changed;
// format.Edit makes a copy to change. The error matches ErrNotFound if there is
// no chunk.
func (d *Dimension) Chunk(x, z int32) (*format.Chunk, error) {
	if d.err != nil {
		return nil, d.err
	}
	c, _, err := d.p.chunkAt(d.name, chunkPos{x, z})
	return c, err
}

// StoreChunk stores a chunk as it is, at its own position. The chunk must not be
// changed afterwards.
func (d *Dimension) StoreChunk(c *format.Chunk) error {
	if d.err != nil {
		return d.err
	}
	if d.p.conf.readOnly {
		return ErrReadOnly
	}
	if err := c.Check(false); err != nil {
		return err
	}
	return d.p.change(d.name, chunkPos{c.X, c.Z}, func(*format.Chunk) (*format.Chunk, error) { return c, nil })
}

// DeleteChunk removes a chunk, also one that is damaged. Dragonfly then generates it
// anew.
func (d *Dimension) DeleteChunk(x, z int32) error {
	if d.err != nil {
		return d.err
	}
	if d.p.conf.readOnly {
		return ErrReadOnly
	}
	p, pos := d.p, chunkPos{x, z}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.changeable(); err != nil {
		return err
	}
	delete(p.unread, place{d.name, pos})
	if r, g := p.find(d.name, pos); r.chunk == nil && g == nil && (p.base == nil || r.gone) {
		return nil // there is none
	}
	p.put(d.name, pos, nil)
	return nil
}

// Chunks returns all chunks, in the order they are stored. A chunk that cannot
// be read comes as an error, and the others follow. Chunks stored or deleted in
// the meantime may or may not be seen.
func (d *Dimension) Chunks() iter.Seq2[*format.Chunk, error] {
	return func(yield func(*format.Chunk, error) bool) {
		if d.err != nil {
			yield(nil, d.err)
			return
		}
		d.p.eachChunk(d.name, func(_ chunkPos, c *format.Chunk, err error) bool { return yield(c, err) })
	}
}

// Registry returns the registry that the states of all chunks belong to.
func (p *Provider) Registry() *format.Registry { return p.reg }

// count returns the number of chunks in a dimension.
func (p *Provider) count(name string) int {
	if p.base != nil {
		return len(p.positions(name))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.dims[name]
	if d == nil {
		return 0
	}
	n := d.saved.len()
	for pos, c := range d.changed {
		had, has := d.saved.find(pos) != nil, c != nil
		if has && !had {
			n++
		} else if had && !has {
			n--
		}
	}
	return n
}

// positions returns the positions of all chunks of a dimension in order.
func (p *Provider) positions(name string) []chunkPos {
	var below []chunkPos
	if p.base != nil {
		below = p.base.positions(name)
	}
	p.mu.Lock()
	var out []chunkPos
	if d := p.dims[name]; d != nil {
		out = make([]chunkPos, 0, d.saved.len()+len(d.changed))
		d.saved.each(func(pos chunkPos, _ *group) {
			if _, ok := d.changed[pos]; !ok {
				out = append(out, pos)
			}
		})
		for pos, c := range d.changed {
			if c != nil {
				out = append(out, pos)
			}
		}
		for _, pos := range below {
			if _, ok := d.changed[pos]; !ok {
				out = append(out, pos)
			}
		}
	} else {
		out = below
	}
	p.mu.Unlock()
	slices.SortFunc(out, func(a, b chunkPos) int { return format.Order(a[0], a[1], b[0], b[1]) })
	return out
}

// errStop ends a loop over chunks early.
var errStop = errors.New("stop")

// eachChunk calls f for all chunks of a dimension, in order, until it returns
// false.
func (p *Provider) eachChunk(name string, f func(chunkPos, *format.Chunk, error) bool) {
	eachChunk(p, name, func(c *format.Chunk, err error) (*format.Chunk, error) { return c, err }, f)
}

// eachChunk calls work for all chunks of a dimension on all cores, and then emit
// with the results, in order, until it returns false.
func eachChunk[R any](p *Provider, name string, work func(*format.Chunk, error) (R, error), emit func(chunkPos, R, error) bool) {
	owner := p
	if p.base != nil {
		owner = p.base
	}
	// Handing over single chunks would cost more than the work on small ones.
	const batch = 8
	type job struct {
		i         int
		positions []chunkPos
	}
	type result struct {
		pos chunkPos
		r   R
		err error
	}
	positions := p.positions(name)
	var jobs []job
	for some := range slices.Chunk(positions, batch) {
		jobs = append(jobs, job{len(jobs) * batch, some})
	}
	ahead := &readAhead{p: owner, name: name, positions: positions, wake: make(chan struct{}, 1), stop: make(chan struct{})}
	if p.conf.memoryLimit >= defaultMemoryLimit/2 {
		ahead.wg.Go(ahead.run)
	}
	defer ahead.wg.Wait()
	defer close(ahead.stop)
	_ = inOrder(jobs, func(j job) ([]result, error) {
		ahead.reached(j.i)
		out := make([]result, 0, batch)
		for _, pos := range j.positions {
			c, _, err := p.chunkAt(name, pos)
			if errors.Is(err, ErrNotFound) {
				continue // deleted in the meantime
			}
			r, err := work(c, err)
			out = append(out, result{pos, r, err})
		}
		return out, nil
	}, func(results []result) error {
		for _, r := range results {
			if !emit(r.pos, r.r, r.err) {
				return errStop
			}
		}
		return nil
	})
}

// readAhead decodes the next few groups of a dimension while its chunks are
// used in order.
type readAhead struct {
	p         *Provider
	name      string
	positions []chunkPos
	at        atomic.Int64 // the position in use
	wake      chan struct{}
	stop      chan struct{}
	wg        sync.WaitGroup
}

func (r *readAhead) reached(i int) {
	r.at.Store(int64(i))
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *readAhead) run() {
	var started []int // where the groups begin that are read but not in use yet
	seen := map[*group]bool{}
	for i, pos := range r.positions {
		r.p.mu.Lock()
		_, g := r.p.find(r.name, pos)
		r.p.mu.Unlock()
		if g == nil || seen[g] {
			continue
		}
		seen[g] = true
		for len(started) >= runtime.GOMAXPROCS(0) {
			if int64(started[0]) <= r.at.Load() {
				started = started[1:]
				continue
			}
			select {
			case <-r.wake:
			case <-r.stop:
				return
			}
		}
		select {
		case <-r.stop:
			return
		default:
		}
		started = append(started, i)
		r.wg.Go(func() { _, _ = r.p.read(g) }) // an error shows when a chunk is needed
	}
}

// ChunkCount returns how many chunks of a dimension are stored.
func (p *Provider) ChunkCount(dim world.Dimension) int { return p.In(dim).Count() }

// Columns returns copies of all chunks of a dimension for dragonfly. Chunks
// stored or deleted in the meantime may or may not be seen.
//
// It ends early if a chunk cannot be read. Call IterError afterwards to know.
func (p *Provider) Columns(dim world.Dimension) iter.Seq2[world.ChunkPos, *chunk.Column] {
	return func(yield func(world.ChunkPos, *chunk.Column) bool) {
		fail := func(err error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.iterErr == nil {
				p.iterErr = err
			}
		}
		name, err := dimensionName(dim)
		if err != nil {
			fail(err)
			return
		}
		eachChunk(p, name, func(c *format.Chunk, err error) (*chunk.Column, error) {
			if err != nil {
				return nil, err
			}
			return p.column(c, dim)
		}, func(pos chunkPos, col *chunk.Column, err error) bool {
			if err != nil {
				fail(err)
				return false
			}
			return yield(pos, col)
		})
	}
}

// IterError returns the first error that ended a Columns loop early, and forgets
// it.
func (p *Provider) IterError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	err := p.iterErr
	p.iterErr = nil
	return err
}
