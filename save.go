package pile

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"time"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/staging"
	"github.com/oriumgames/pile/internal/store"
)

// smallFile is the size up to which a file is always written anew. Larger ones
// get only what changed added at the end.
var smallFile int64 = 1 << 20 // tests change it

// Save writes all changes to the file and returns when they are safely on disk.
// If nothing changed, nothing is written. The world can be used during a save.
//
// It also returns the error of an earlier save in the background, once.
func (p *Provider) Save() error {
	if p.conf.readOnly {
		return ErrReadOnly
	}
	p.saveMu.Lock()
	err := p.save()
	p.saveMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	err = errors.Join(p.saveErr, err)
	p.saveErr = nil
	return err
}

// finish closes a provider that filled a new file. If the chunks were too many for
// one save, it writes the file anew, so that it is as small as if they were not,
// and always the same.
func (p *Provider) finish() error {
	if err := p.Save(); err != nil {
		return err
	}
	if p.saves > 1 {
		p.rewrite = true
		if err := p.Save(); err != nil {
			return err
		}
	}
	return p.Close()
}

// SaveAsync saves in the background. Calls during a save lead to one more save
// after it.
//
// If a save in the background fails, the changes stay pending, and the error is
// returned by the next Save. Call Save to know that a save succeeded.
func (p *Provider) SaveAsync() {
	if p.conf.readOnly {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.closing {
		return
	}
	p.saveNext = true
	if !p.saving {
		p.saving = true
		go p.runSaves()
	}
}

func (p *Provider) runSaves() {
	for {
		p.mu.Lock()
		if p.closed || p.closing || !p.saveNext {
			p.saving = false
			p.mu.Unlock()
			return
		}
		p.saveNext = false
		p.mu.Unlock()
		p.waitForQuiet()
		p.saveNow()
	}
}

// waitForQuiet waits a moment while chunks are being stored. Dragonfly stores all
// chunks of a world one after the other. A save in the middle of that would hold some
// chunks from before and some from after, such as an item in two chests or in none.
func (p *Provider) waitForQuiet() {
	for range 20 {
		p.mu.Lock()
		quiet := p.closing || time.Since(p.lastStore) >= 50*time.Millisecond
		p.mu.Unlock()
		if quiet {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// saveNow saves and leaves an error for the next Save to return.
func (p *Provider) saveNow() {
	p.saveMu.Lock()
	err := p.saveChanges(true)
	p.saveMu.Unlock()
	if err != nil {
		p.mu.Lock()
		p.saveErr = err
		p.mu.Unlock()
		p.report(err)
	}
}

func (p *Provider) report(err error) {
	if err != nil && p.conf.saveError != nil {
		p.conf.saveError(err)
	}
}

// contents is the state of a world at one moment, to be written.
type contents struct {
	world *format.World
	gen   uint64
	hash  uint64

	file   *store.File
	groups []*group
	dims   []dimensionContents

	pending bool // see Provider.pending

	// failed holds chunks that could not be encoded. They are taken out of changed, so
	// that the file keeps what it has at their places.
	failed map[place]error
}

// dropFailed takes failed chunks out of changed and reports whether there were any.
func (c *contents) dropFailed() (any bool) {
	for i := range c.dims {
		d := &c.dims[i]
		for pos := range d.changed {
			if c.failed[place{d.name, pos}] != nil {
				delete(d.changed, pos)
				any = true
			}
		}
	}
	return any
}

type dimensionContents struct {
	name    string
	saved   *index
	changed map[chunkPos]*format.Chunk
	// positions lists all chunks in order, or if only changes are written, those
	// that changed.
	positions []chunkPos
}

// find returns the group that holds a chunk, or nil if the chunk changed.
func (d *dimensionContents) find(pos chunkPos) *group {
	if _, ok := d.changed[pos]; ok {
		return nil
	}
	return d.saved.find(pos)
}

// contents returns the state of the world.
func (p *Provider) contents() (*contents, error) {
	// p.mu is not held while taking the mutex of the settings. Dragonfly holds
	// that one while it loads chunks, for which it needs p.mu.
	w := &format.World{}
	p.mu.Lock()
	for {
		s := p.settings
		p.mu.Unlock()
		err := storeSettings(s, w)
		p.mu.Lock()
		if err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if p.settings == s {
			break
		}
	}
	w.UserData, w.Markers, w.Extra = p.userData, p.markers, p.extra
	// A game mode or difficulty that this server does not have loaded as the default.
	// If nobody changed that, it stays.
	if _, ok := world.GameModeByID(int(p.loaded.GameMode)); !ok && w.Settings.GameMode == defaultGameMode {
		w.Settings.GameMode = p.loaded.GameMode
	}
	if _, ok := world.DifficultyByID(int(p.loaded.Difficulty)); !ok && w.Settings.Difficulty == defaultDifficulty {
		w.Settings.Difficulty = p.loaded.Difficulty
	}
	c := &contents{world: w, gen: p.metaGen, file: p.file, groups: p.groups, pending: p.pending()}
	for name, d := range p.dims {
		c.dims = append(c.dims, dimensionContents{name: name, saved: d.saved, changed: maps.Clone(d.changed)})
	}
	p.mu.Unlock()
	slices.SortFunc(c.dims, func(a, b dimensionContents) int { return compareDimensions(a.name, b.name) })
	var err error
	c.hash, err = w.Hash()
	return c, err
}

// pending reports whether there is anything to save. Callers hold p.mu.
func (p *Provider) pending() bool {
	if p.metaGen != p.savedGen {
		return true
	}
	for _, d := range p.dims {
		if len(d.changed) > 0 {
			return true
		}
	}
	return false
}

// save writes the changes. Callers hold p.saveMu.
func (p *Provider) save() error { return p.saveChanges(false) }

// saveChanges is save, but in the background it leaves out the time and weather if
// nothing else changed. They change all the time while somebody is in the world, and
// Close saves them.
func (p *Provider) saveChanges(background bool) error {
	if p.path == "" {
		return nil
	}
	p.mu.Lock()
	closed, pending := p.closed, p.pending()
	p.mu.Unlock()
	if closed {
		if pending {
			return ErrClosed
		}
		return nil
	}
	c, err := p.contents()
	if err != nil {
		return fmt.Errorf("pile: save %s: %w", p.path, err)
	}
	chunks := false
	for _, d := range c.dims {
		chunks = chunks || len(d.changed) > 0
	}
	if !p.rewrite && !chunks && (c.file == nil && !c.pending || c.file != nil && c.hash == p.savedHash && (background || c.world.Clock == p.savedClock)) {
		p.mu.Lock()
		p.savedGen = c.gen
		p.mu.Unlock()
		if c.file == nil {
			return nil
		}
		// The save before may have failed at this step.
		if err := staging.Settle(p.path); err != nil {
			return fmt.Errorf("pile: save %s: %w", p.path, err)
		}
		return nil
	}
	if err := p.write(c, chunks); err != nil {
		return fmt.Errorf("pile: save %s: %w", p.path, err)
	}
	p.report(p.keepSnapshots())
	return nil
}

// write saves c to the provider's file and then takes over the new file.
func (p *Provider) write(c *contents, chunks bool) error {
	err := p.writeOnce(c, chunks, false)
	if err != nil && c.file != nil && !errors.Is(err, ErrChanged) && !p.saved(c) {
		// If the file cannot be written anew, because the disk is full or a part of the
		// old one cannot be read, what changed may still fit at its end.
		if size, _ := c.file.Size(); size > smallFile && c.file.CanAppend() {
			if again := p.writeOnce(c, chunks, true); again == nil || p.saved(c) {
				err = again
			}
		}
	}
	return err
}

// saved reports whether c is in the file.
func (p *Provider) saved(c *contents) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.file != c.file
}

// writeOnce writes c anew or adds it, as startSave decides, or only adds it.
func (p *Provider) writeOnce(c *contents, chunks, atEnd bool) error {
	var w *store.Writer
	var err error
	add := atEnd
	if add {
		w, err = c.file.Append()
	} else {
		w, add, err = p.startSave(c.file)
	}
	if err != nil {
		if w != nil {
			w.Abort()
		}
		return err
	}
	fail := func(err error) error {
		w.Abort()
		return err
	}
	var known []*decoded
	switch {
	case add && !chunks:
		w.KeepAll()
		for _, g := range c.groups {
			known = append(known, g.dec)
		}
	case add:
		known, err = p.writeChanges(w, c)
	default:
		for i := range c.dims {
			c.dims[i].positions = p.positionsOf(&c.dims[i])
		}
		known, err = p.writeAll(w, c)
	}
	if err != nil {
		return fail(err)
	}
	if c.dropFailed() {
		w.Abort()
		return p.writeOnce(c, chunks, atEnd)
	}
	stored, compressed, err := format.EncodeWorld(c.world, p.conf.compression)
	if err != nil {
		return fail(err)
	}
	if err := w.Prepare(stored, compressed); err != nil {
		return fail(err)
	}

	p.mu.Lock()
	f, err := w.Commit()
	if err != nil {
		p.mu.Unlock()
		return fail(err)
	}
	p.file = f
	var indexes map[string]*index
	p.groups, indexes = newIndexes(f, known)
	for _, d := range p.dims {
		d.saved = nil
	}
	for name, x := range indexes {
		if p.dims[name] == nil {
			p.dims[name] = &dimension{}
		}
		p.dims[name].saved = x
	}
	for _, d := range c.dims {
		now := p.dims[d.name]
		for pos, chunk := range d.changed {
			// Not if it changed again while the file was written.
			if cur, ok := now.changed[pos]; ok && cur == chunk {
				delete(now.changed, pos)
				if chunk != nil {
					p.changedBytes -= chunk.Memory()
				}
			}
		}
	}
	p.savedGen, p.savedHash, p.savedClock = c.gen, c.hash, c.world.Clock
	p.saves++
	p.rewrite = false
	p.mu.Unlock()
	if err := w.SyncDir(); err != nil {
		return err
	}
	if len(c.failed) > 0 {
		return &errSomeFailed{c.failed}
	}
	return nil
}

// errSomeFailed reports chunks that were left out of a save that is finished otherwise.
type errSomeFailed struct{ failed map[place]error }

func (e *errSomeFailed) Error() string {
	for at, err := range e.failed {
		return fmt.Sprintf("%d chunks cannot be saved; one is (%d,%d) of %s: %v", len(e.failed), at.pos[0], at.pos[1], at.dimension, err)
	}
	return ""
}

// startSave decides whether to add to the file or to write it anew.
func (p *Provider) startSave(f *store.File) (w *store.Writer, add bool, err error) {
	if f == nil {
		if _, err := os.Lstat(p.path); !errors.Is(err, fs.ErrNotExist) {
			// There was none when the world was opened.
			return nil, false, errors.Join(fmt.Errorf("%w: %s", ErrChanged, p.path), err)
		}
		w, err = store.Create(p.path, store.World)
		return w, false, err
	}
	if size, garbage := f.Size(); !p.rewrite && size > smallFile && garbage <= size/2 && f.CanAppend() {
		w, err = f.Append()
		if err == nil || errors.Is(err, ErrChanged) {
			return w, true, err
		}
		// This program may not be allowed to write to the file, but to its directory.
	}
	w, err = f.Replace()
	return w, false, err
}

// positionsOf returns the positions of all chunks of a dimension in order.
func (p *Provider) positionsOf(d *dimensionContents) []chunkPos {
	out := make([]chunkPos, 0, d.saved.len()+len(d.changed))
	d.saved.each(func(pos chunkPos, _ *group) {
		if _, ok := d.changed[pos]; !ok {
			out = append(out, pos)
		}
	})
	return append(out, d.changedPositions()...)
}

func (d *dimensionContents) changedPositions() (out []chunkPos) {
	for pos, c := range d.changed {
		if c != nil {
			out = append(out, pos)
		}
	}
	return out
}

// writeChanges writes the chunks that changed. All others stay where they are in
// the file.
func (p *Provider) writeChanges(w *store.Writer, c *contents) ([]*decoded, error) {
	var known []*decoded
	changed := map[string]map[chunkPos]*format.Chunk{}
	for _, d := range c.dims {
		changed[d.name] = d.changed
	}
	for _, g := range c.groups {
		gone := changed[g.Dimension]
		var cells []format.Cell
		for _, cell := range g.Cells {
			mask := cell.Mask
			cell.Each(func(x, z int32) {
				if _, ok := gone[chunkPos{x, z}]; ok {
					_, bit := format.CellBit(x, z)
					mask &^= bit
				}
			})
			if mask != 0 {
				cells = append(cells, format.Cell{X: cell.X, Z: cell.Z, Mask: mask})
			}
		}
		if len(cells) == 0 {
			continue
		}
		if err := w.Keep(g.Group, g.Dimension, cells); err != nil {
			return nil, err
		}
		known = append(known, g.dec)
	}
	for i := range c.dims {
		c.dims[i].positions = c.dims[i].changedPositions()
	}
	added, err := p.writeAll(w, c)
	return append(known, added...), err
}

// part is a planned group: either one of the old file, or chunks to encode.
type part struct {
	dim       *dimensionContents
	positions []chunkPos
	keep      *group
}

// written is the result for a part.
type written struct {
	part
	groups  []encoded
	damaged []*group
	failed  []badChunk
}

// badChunk is a chunk that cannot be encoded. That is a bug of pile, but it must not
// keep all others from being saved.
type badChunk struct {
	chunk *format.Chunk
	err   error
}

type encoded struct {
	stored     []byte
	compressed bool
	cells      []format.Cell
}

// writeAll writes the chunks at all positions of c. Groups of the old file that
// would come out the same are copied. It returns what the new groups hold as far
// as that was known.
func (p *Provider) writeAll(w *store.Writer, c *contents) ([]*decoded, error) {
	var parts []part
	for i := range c.dims {
		d := &c.dims[i]
		for _, positions := range format.PlanGroups(d.positions) {
			parts = append(parts, part{dim: d, positions: positions, keep: d.unchanged(positions)})
		}
	}
	var known []*decoded
	damaged := map[*group]*dimensionContents{}
	var order []*group
	type cells struct {
		dim   *dimensionContents
		cells []format.Cell
	}
	var added []cells
	err := inOrder(parts, p.encodePart, func(r written) error {
		if r.keep != nil {
			known = append(known, r.keep.dec)
			return w.Keep(r.keep.Group, r.dim.name, r.keep.Cells)
		}
		for _, b := range r.failed {
			if c.failed == nil {
				c.failed = map[place]error{}
			}
			c.failed[place{r.dim.name, chunkPos{b.chunk.X, b.chunk.Z}}] = b.err
		}
		for _, g := range r.damaged {
			if damaged[g] == nil {
				damaged[g] = r.dim
				order = append(order, g)
			}
		}
		for _, g := range r.groups {
			known = append(known, nil)
			if err := w.Add(g.stored, g.compressed, r.dim.name, g.cells); err != nil {
				return err
			}
			added = append(added, cells{r.dim, g.cells})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Another part may have copied some chunks of a group that is kept below.
	copied := map[place]bool{}
	for _, a := range added {
		for i := 0; i < len(a.cells) && len(order) > 0; i++ {
			a.cells[i].Each(func(x, z int32) { copied[place{a.dim.name, chunkPos{x, z}}] = true })
		}
	}
	// Groups that cannot be read are kept as they are. Maybe a repair, or a
	// newer version of pile, can read them.
	for _, g := range order {
		d := damaged[g]
		var positions []chunkPos
		for _, cell := range g.Cells {
			cell.Each(func(x, z int32) {
				if d.find(chunkPos{x, z}) == g && !copied[place{d.name, chunkPos{x, z}}] {
					positions = append(positions, chunkPos{x, z})
				}
			})
		}
		if len(positions) == 0 {
			continue
		}
		known = append(known, g.dec)
		if err := w.Keep(g.Group, d.name, format.CellsOf(positions)); err != nil {
			return nil, err
		}
	}
	return known, nil
}

// unchanged returns the group of the old file that holds exactly the chunks at
// the positions, or nil.
func (d *dimensionContents) unchanged(positions []chunkPos) *group {
	g := d.find(positions[0])
	if g == nil || g.Chunks != len(positions) {
		return nil
	}
	for _, pos := range positions[1:] {
		if d.find(pos) != g {
			return nil
		}
	}
	return g
}

// encodePart encodes the chunks of a part.
func (p *Provider) encodePart(t part) (written, error) {
	r := written{part: t}
	if t.keep != nil {
		return r, nil
	}
	for {
		again, err := p.encodeChunks(&r)
		if err != nil || !again {
			return r, err
		}
	}
}

// encodeChunks encodes the chunks of r.part without those of groups in r.damaged. If
// it finds another such group, it returns true and has to be called again.
func (p *Provider) encodeChunks(r *written) (again bool, err error) {
	t := r.part
	r.groups, r.failed = nil, nil
	var chunks []*format.Chunk
	var last *group
	var content *format.Group
	for _, pos := range t.positions {
		c := t.dim.changed[pos]
		if c == nil {
			g := t.dim.saved.find(pos)
			if slices.Contains(r.damaged, g) {
				continue
			}
			if g != last {
				var err error
				content, err = p.read(g)
				if errors.Is(err, ErrCorrupt) || errors.Is(err, ErrDecodeBudget) || errors.Is(err, ErrUnsupported) {
					r.damaged = append(r.damaged, g)
					last = nil
					continue
				}
				if err != nil {
					return false, err
				}
				last = g
			}
			var err error
			if c, err = chunkIn(content, pos); err != nil {
				r.damaged = append(r.damaged, g)
				last = nil
				continue
			}
		}
		chunks = append(chunks, c)
	}
	if len(r.damaged) > 0 {
		// The other chunks of the group are not taken from it either.
		chunks = slices.DeleteFunc(chunks, func(c *format.Chunk) bool {
			return slices.Contains(r.damaged, t.dim.find(chunkPos{c.X, c.Z}))
		})
	}
	for _, g := range format.SplitGroup(chunks) {
		out, bad := encodeGroups(t.dim.name, g, p.conf.compression)
		r.groups = append(r.groups, out...)
		for _, b := range bad {
			pos := chunkPos{b.chunk.X, b.chunk.Z}
			if t.dim.changed[pos] == nil {
				// It is in the file already, so it can stay there as it is.
				r.damaged = append(r.damaged, t.dim.saved.find(pos))
				return true, nil
			}
			r.failed = append(r.failed, b)
		}
	}
	return false, nil
}

// encodeGroup is replaced by tests.
var encodeGroup = format.EncodeGroup

func tryEncode(dimension string, chunks []*format.Chunk, c format.Compression) (stored []byte, compressed bool, err error) {
	defer func() {
		if x := recover(); x != nil {
			err = fmt.Errorf("pile: internal error: %v\n%s", x, debug.Stack())
		}
	}()
	return encodeGroup(dimension, chunks, c)
}

// encodeGroups encodes chunks as one group, or as more if they do not fit in one. It
// returns those that cannot be encoded at all.
func encodeGroups(dimension string, chunks []*format.Chunk, c format.Compression) ([]encoded, []badChunk) {
	if len(chunks) == 0 {
		return nil, nil
	}
	stored, compressed, err := tryEncode(dimension, chunks, c)
	if err == nil {
		positions := make([]chunkPos, len(chunks))
		for i, c := range chunks {
			positions[i] = chunkPos{c.X, c.Z}
		}
		return []encoded{{stored: stored, compressed: compressed, cells: format.CellsOf(positions)}}, nil
	}
	if len(chunks) == 1 {
		return nil, []badChunk{{chunks[0], err}}
	}
	a, badA := encodeGroups(dimension, chunks[:len(chunks)/2], c)
	b, badB := encodeGroups(dimension, chunks[len(chunks)/2:], c)
	return append(a, b...), append(badA, badB...)
}

// inOrder runs work for all jobs on all cores and passes the results to emit in
// the order of the jobs. It holds only a few results at a time.
func inOrder[J, R any](jobs []J, do func(J) (R, error), emit func(R) error) error {
	// A panic in a goroutine ends the whole server, with all its other worlds.
	work := func(j J) (r R, err error) {
		defer func() {
			if x := recover(); x != nil {
				err = fmt.Errorf("pile: internal error: %v\n%s", x, debug.Stack())
			}
		}()
		return do(j)
	}
	n := min(len(jobs), runtime.GOMAXPROCS(0))
	if n <= 1 {
		for _, j := range jobs {
			r, err := work(j)
			if err == nil {
				err = emit(r)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	type result struct {
		r   R
		err error
	}
	running := make(chan chan result, n-1) // and one more is waited for
	stop := make(chan struct{})
	go func() {
		defer close(running)
		for _, j := range jobs {
			c := make(chan result, 1)
			select {
			case running <- c:
			case <-stop:
				return
			}
			go func() {
				r, err := work(j)
				c <- result{r, err}
			}()
		}
	}()
	var err error
	for c := range running {
		r := <-c
		if err != nil {
			continue // wait for the rest, which still uses the file
		}
		if err = r.err; err == nil {
			err = emit(r.r)
		}
		if err != nil {
			close(stop)
		}
	}
	return err
}

// SaveAs writes the whole world, with all changes, to another file. An instance
// of a template is written with everything it shares with the template. The
// world itself stays where it is.
func (p *Provider) SaveAs(path string) error {
	path = followLink(path)
	if p.path != "" {
		if same, err := sameFile(path, p.path); err != nil {
			return err
		} else if same {
			return fmt.Errorf("pile: %s is the file of the world itself; use Save", path)
		}
	}
	// Not over a world that is open.
	lock, err := lockWorld(path)
	if err == nil && isNewWorld(path) {
		err = fmt.Errorf("%w: %s", ErrInUse, path)
	}
	if err != nil {
		lock.Unlock()
		return fmt.Errorf("pile: save %s: %w", path, err)
	}
	defer lock.Unlock()
	f, err := p.writeTo(path)
	if err != nil {
		return fmt.Errorf("pile: save %s: %w", path, err)
	}
	return f.Close()
}

// Bytes returns the content of a file with the whole world, with all changes.
func (p *Provider) Bytes() ([]byte, error) {
	f, err := p.writeTo("")
	if err != nil {
		return nil, fmt.Errorf("pile: encode world: %w", err)
	}
	return f.Bytes(), nil
}

// writeTo writes the whole world to a new file, or to memory if path is empty.
func (p *Provider) writeTo(path string) (*store.File, error) {
	p.saveMu.Lock() // so that the file stays the same
	defer p.saveMu.Unlock()
	p.mu.Lock()
	closed := p.closed && p.path != ""
	p.mu.Unlock()
	if closed {
		return nil, ErrClosed
	}
	c, err := p.contents()
	if err != nil {
		return nil, err
	}
	if p.base != nil {
		if err := p.addBase(c); err != nil {
			return nil, err
		}
	}
	for i := range c.dims {
		c.dims[i].positions = p.positionsOf(&c.dims[i])
	}
	w, err := store.Create(path, store.World)
	if err != nil {
		if w != nil {
			w.Abort()
		}
		return nil, err
	}
	w.Once = true
	f, err := func() (*store.File, error) {
		if _, err := p.writeAll(w, c); err != nil {
			return nil, err
		}
		if len(c.failed) > 0 {
			return nil, &errSomeFailed{c.failed}
		}
		stored, compressed, err := format.EncodeWorld(c.world, p.conf.compression)
		if err != nil {
			return nil, err
		}
		if err := w.Prepare(stored, compressed); err != nil {
			return nil, err
		}
		return w.Commit()
	}()
	if errors.Is(err, store.ErrStale) {
		err = ErrClosed // the template was closed
	}
	if err != nil {
		w.Abort()
		return nil, err
	}
	return f, w.SyncDir()
}

// addBase adds the chunks of the template to the contents of an instance.
func (p *Provider) addBase(c *contents) error {
	b, err := p.base.contents()
	if err != nil {
		return err
	}
	for _, from := range b.dims {
		i := slices.IndexFunc(c.dims, func(d dimensionContents) bool { return d.name == from.name })
		if i < 0 {
			c.dims = append(c.dims, from)
			continue
		}
		c.dims[i].saved = from.saved
	}
	slices.SortFunc(c.dims, func(a, b dimensionContents) int { return compareDimensions(a.name, b.name) })
	return nil
}

func sameFile(a, b string) (bool, error) {
	x, err := os.Stat(a)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Neither may exist yet.
			pa, err1 := filepath.Abs(a)
			pb, err2 := filepath.Abs(b)
			return pa == pb, errors.Join(err1, err2)
		}
		return false, err
	}
	y, err := os.Stat(b)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return os.SameFile(x, y), nil
}

// closeSaves is how many saves Close makes before it stops accepting changes.
const closeSaves = 3

// Close saves all changes and closes the world. If the save fails, the world
// stays open, and Close can be called again.
//
// Changes made during Close are saved too, or refused with ErrClosed. Dragonfly
// closes the provider with the first of the worlds that share it, so close the
// others, such as the nether, before.
func (p *Provider) Close() error { return p.closeIf(false) }

// closeAgain repeats a Close that failed, unless a world uses the provider again.
func (p *Provider) closeAgain() error { return p.closeIf(true) }

func (p *Provider) closeIf(failed bool) error {
	p.mu.Lock()
	if failed && !p.closeFailed {
		p.mu.Unlock()
		return nil
	}
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	if p.closing {
		p.mu.Unlock()
		return errors.New("pile: Close is already running")
	}
	p.closing = true
	p.mu.Unlock()
	err := p.close()
	p.report(err)
	return err
}

func (p *Provider) close() (err error) {
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	err = p.saveUntilClean()
	defer p.mu.Unlock()
	p.closing, p.refusing = false, false
	if err != nil && !errors.As(err, new(*errSomeFailed)) {
		p.closeFailed = true
		return err
	}
	defer p.unclaim()
	p.cache.clear()
	p.closed = true
	p.saveErr = nil // what that save missed is saved now
	if p.file == nil || p.path == "" {
		return err
	}
	return errors.Join(err, p.file.Close())
}

// saveUntilClean saves until nothing is left to save and returns with p.mu held,
// so that no change can come in before the provider is closed. Changes are
// accepted while a save runs. If they keep coming, the last save refuses them.
func (p *Provider) saveUntilClean() error {
	for n := 1; !p.conf.readOnly && p.path != ""; n++ {
		err := p.save()
		some := errors.As(err, new(*errSomeFailed))
		p.mu.Lock()
		if err != nil && !some || p.refusing || !p.pending() {
			return err
		}
		// Chunks that cannot be saved are not worth waiting for, but others may have
		// come in the meantime.
		p.refusing = n+1 >= closeSaves || some
		p.mu.Unlock()
	}
	p.mu.Lock()
	return nil
}
