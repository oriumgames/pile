package pile

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/df-mc/goleveldb/leveldb"
	"github.com/google/uuid"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/staging"
	"github.com/oriumgames/pile/internal/store"
)

// Errors to test for with errors.Is.
var (
	// ErrReadOnly is returned by methods that change a world opened with
	// ReadOnly. StoreColumn, SaveSettings and SetUserData do nothing instead, so
	// that dragonfly can run such a world without complaints.
	ErrReadOnly = errors.New("pile: world is read-only")
	// ErrNotFound reports that no chunk is stored at a position. It is
	// dragonfly's leveldb.ErrNotFound, which world.Provider requires.
	ErrNotFound = leveldb.ErrNotFound
	// ErrCorrupt reports data that is not valid. If LoadColumn returns it, that
	// chunk is damaged; others may be fine.
	ErrCorrupt = format.ErrCorrupt
	// ErrUnsupported reports data that this version of pile cannot read, usually because
	// it needs a newer one.
	ErrUnsupported = format.ErrUnsupported
	// ErrLeftOut is returned when a chunk was stored without some of its entities,
	// because their data cannot be stored.
	ErrLeftOut = format.ErrLeftOut
	// ErrDecodeBudget reports data larger than MaxDecodedBytes allows. It does
	// not match ErrCorrupt.
	ErrDecodeBudget = format.ErrDecodeBudget
	// ErrDamaged reports a file that cannot be opened because the part that says
	// where everything is was damaged. Repair recovers what is left. A crash
	// while saving is not damage: the save before it is then opened.
	ErrDamaged = store.ErrDamaged
	// ErrInUse is returned by Open if the world is already open for writing, here or
	// in another program. It is free again after Close, or when that program ends.
	// Worlds can always be opened with ReadOnly.
	ErrInUse = errors.New("pile: the world is already open")
	// ErrChanged is returned by saves if something else saved to the file since the
	// world was opened, such as a second server. Nothing is overwritten then. The
	// world cannot be saved to that file any more; SaveAs keeps it.
	ErrChanged = store.ErrChanged
	// ErrOldVersion reports a world or structure made by version 2 of pile,
	// which Upgrade converts.
	ErrOldVersion = errors.New("pile: made by pile version 2")
	// ErrWrongKind reports a structure opened as a world, or the reverse.
	ErrWrongKind = errors.New("pile: wrong kind of file")
	// ErrClosed is returned once a provider is closed. It does not match
	// ErrNotFound, which makes dragonfly generate the chunk anew.
	ErrClosed = errors.New("pile: provider is closed")
)

// Provider stores a world, with all its dimensions, in one file. It implements
// dragonfly's world.Provider and is safe for concurrent use.
//
// Chunks are read from the file when they are needed. Changes are kept in memory
// until the next Save, or Close, which writes only what changed.
type Provider struct {
	conf  config
	reg   *format.Registry
	path  string // empty if the world is only in memory
	cache *groupCache
	// base is the template of an instance. Chunks that the instance did not
	// change are read from it.
	base *Provider

	// saveMu is held during a save. It is taken before mu. Files are written
	// without holding mu, so the world goes on during a save.
	saveMu sync.Mutex
	mu     sync.Mutex

	file   *store.File // nil if nothing was saved yet
	groups []*group    // of file
	dims   map[string]*dimension
	// changedBytes is the memory taken by all changed chunks.
	changedBytes int

	settings *world.Settings
	userData []byte
	markers  []format.Marker
	extra    []format.Part
	// metaGen counts the changes of the four above, and savedGen is its value at
	// the last save.
	metaGen, savedGen uint64
	savedHash         uint64 // of the world data in the file
	savedClock        format.Clock

	closed   bool
	closing  bool // no more saves in the background
	refusing bool // the last save of Close runs
	saving   bool // a save in the background runs
	saveNext bool // and another is to follow
	saveErr  error
	iterErr  error
	// unread holds chunks that LoadColumn could not load. See StoreColumn.
	unread map[place]error
	// claimed is set if the path of the world is in newWorlds.
	claimed *runtime.Cleanup
	// closeFailed is set if Close failed. AutoSave then tries it again.
	closeFailed bool
	// loaded holds the settings as they were in the file.
	loaded format.Settings
	// lastStore is when a chunk was changed last.
	lastStore time.Time
	saves     int  // how often the file was written
	rewrite   bool // the next save writes the file anew
}

// dimension holds the chunks of a dimension.
type dimension struct {
	saved *index
	// changed holds chunks that are not saved yet. nil means deleted.
	changed map[chunkPos]*format.Chunk
}

var _ world.Provider = (*Provider)(nil)

// Open opens the world in a file such as maps/lobby.pile. If there is none, the
// world is empty and the file is made by the first save, unless ReadOnly is
// given: then it is an error that matches fs.ErrNotExist.
//
// Worlds of pile version 2, which are directories, are refused with
// ErrOldVersion. Upgrade converts them.
func Open(path string, opts ...Option) (*Provider, error) {
	// The first save of another provider can make the file while this opens it.
	for range 100 {
		if p, err := tryOpen(path, opts); p != nil || err != nil {
			return p, err
		}
	}
	return nil, fmt.Errorf("pile: open %s: the file cannot be locked", path)
}

// tryOpen opens a world. It returns nil and no error if it has to be tried again.
func tryOpen(path string, opts []Option) (*Provider, error) {
	p := newProvider(opts)
	// The program may change its working directory while the world is open.
	full, err := filepath.Abs(followLink(path))
	if err != nil {
		return nil, fmt.Errorf("pile: open %s: %w", path, err)
	}
	p.path = full
	lock, err := p.lock()
	if err != nil {
		return nil, err
	}
	f, err := openStore(p.path, store.World, p.conf.limits)
	if errors.Is(err, fs.ErrNotExist) && !p.conf.readOnly {
		if !p.claim() {
			return nil, fmt.Errorf("%w: %s", ErrInUse, p.path)
		}
		if _, err := os.Stat(p.path); err == nil {
			p.unclaim() // somebody made it in the meantime
			return nil, nil
		}
		return p, nil
	}
	if err != nil {
		lock.Unlock()
		return nil, err
	}
	if lock == nil && !p.conf.readOnly {
		_ = f.Close() // there was no file yet that could be locked
		return nil, nil
	}
	f.SetLock(lock)
	if err := p.load(f); err != nil {
		_ = f.Close()
		if errors.Is(err, ErrCorrupt) {
			return nil, damagedError(path, fmt.Errorf("%w: %w", ErrDamaged, err))
		}
		return nil, fmt.Errorf("pile: open %s: %w", path, err)
	}
	return p, nil
}

// newWorlds holds the paths of open worlds that had no file when they were opened,
// so that there was nothing to lock.
var (
	newWorldsMu sync.Mutex
	newWorlds   = map[string]bool{}
)

// isNewWorld reports whether a world is open that is to be saved at a path where there
// was nothing.
func isNewWorld(path string) bool {
	full, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	newWorldsMu.Lock()
	defer newWorldsMu.Unlock()
	return newWorlds[full]
}

func (p *Provider) claim() bool {
	newWorldsMu.Lock()
	defer newWorldsMu.Unlock()
	if newWorlds[p.path] {
		return false
	}
	newWorlds[p.path] = true
	// Like the lock of a file, it does not outlive a provider that nobody has.
	c := runtime.AddCleanup(p, func(path string) {
		newWorldsMu.Lock()
		defer newWorldsMu.Unlock()
		delete(newWorlds, path)
	}, p.path)
	p.claimed = &c
	return true
}

func (p *Provider) unclaim() {
	if p.claimed == nil {
		return
	}
	p.claimed.Stop()
	p.claimed = nil
	newWorldsMu.Lock()
	defer newWorldsMu.Unlock()
	delete(newWorlds, p.path)
}

// lock makes sure that nothing else has the world open for writing. It returns nil
// if there is no file yet or the world is read-only.
func (p *Provider) lock() (*staging.FileLock, error) {
	if p.conf.readOnly {
		return nil, nil
	}
	return lockWorld(p.path)
}

func lockWorld(path string) (*staging.FileLock, error) {
	l, err := staging.Lock(path)
	if errors.Is(err, staging.ErrLocked) {
		return nil, fmt.Errorf("%w: %s", ErrInUse, path)
	}
	return l, nil // opening the file tells about all other errors
}

// OpenBytes opens a world from the content of a file. It is not saved anywhere:
// Save does nothing, and Bytes returns the world with its changes. b must not be
// changed afterwards.
func OpenBytes(b []byte, opts ...Option) (*Provider, error) {
	p := newProvider(opts)
	f, err := store.OpenBytes(b, p.conf.limits)
	if err == nil {
		err = checkKind(f, store.World)
	}
	if errors.Is(err, store.ErrVersion2) {
		return nil, ErrOldVersion
	}
	if err != nil {
		return nil, err
	}
	return p, p.load(f)
}

// NewMemory returns an empty world that is only in memory. Save and Close do
// nothing. Use SaveAs or Bytes to keep it.
func NewMemory(opts ...Option) *Provider { return newProvider(opts) }

func newProvider(opts []Option) *Provider {
	conf := newConfig(opts)
	return &Provider{
		conf: conf, reg: format.SharedRegistry(conf.blocks), cache: newGroupCache(conf.memoryLimit),
		dims: map[string]*dimension{}, settings: defaultSettings(),
	}
}

// followLink returns the file that a symbolic link leads to. Saves often replace
// the file, and must not replace the link instead.
func followLink(path string) string {
	at := path
	for range 40 {
		if st, err := os.Lstat(at); err != nil || st.Mode()&fs.ModeSymlink == 0 {
			return at // the file, or where it will be
		}
		if to, err := filepath.EvalSymlinks(at); err == nil {
			return to
		}
		to, err := os.Readlink(at)
		if err != nil {
			return path
		}
		if !filepath.IsAbs(to) {
			to = filepath.Join(filepath.Dir(at), to)
		}
		at = to
	}
	return path // a circle
}

// openStore opens a file of the given kind and explains what went wrong.
func openStore(path string, kind uint8, lim format.Limits) (*store.File, error) {
	if st, err := os.Stat(path); err == nil && st.IsDir() {
		if isOldWorld(path) {
			return nil, oldVersionError(path)
		}
		return nil, fmt.Errorf("pile: %s is a directory, but a world is one file", path)
	} else if errors.Is(err, fs.ErrNotExist) {
		if dir := strings.TrimSuffix(path, fileExt); dir != path && isOldWorld(dir) {
			return nil, oldVersionError(dir)
		}
	}
	f, err := store.Open(path, lim)
	switch {
	case errors.Is(err, store.ErrVersion2):
		if old := filepath.Dir(path); isOldDimension(filepath.Base(path)) {
			return nil, oldVersionError(old)
		}
		return nil, oldVersionError(path)
	case errors.Is(err, ErrDamaged):
		return nil, damagedError(path, err)
	case errors.As(err, new(*fs.PathError)):
		return nil, fmt.Errorf("pile: %w", err) // it names the path itself
	case err != nil:
		return nil, fmt.Errorf("pile: open %s: %w", path, err)
	}
	if err := checkKind(f, kind); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("pile: open %s: %w", path, err)
	}
	return f, nil
}

func damagedError(path string, err error) error {
	return fmt.Errorf("pile: open %s: %w; go back to a snapshot with `pile rollback %s <name>`, or save what is left with `pile repair`", path, err, path)
}

const fileExt = ".pile"

func checkKind(f *store.File, kind uint8) error {
	switch {
	case f.Kind == kind:
		return nil
	case kind == store.World:
		return fmt.Errorf("%w: it is a structure, not a world", ErrWrongKind)
	}
	return fmt.Errorf("%w: it is a world, not a structure", ErrWrongKind)
}

func oldVersionError(path string) error {
	return fmt.Errorf("%w: %s; run `pile upgrade %s`", ErrOldVersion, path, path)
}

// isOldDimension reports whether name is that of a file in a version 2 world.
func isOldDimension(name string) bool {
	switch name {
	case "overworld.pile", "nether.pile", "end.pile":
		return true
	}
	var id int
	_, err := fmt.Sscanf(name, "dim%d.pile", &id)
	return err == nil && id > 2 && name == fmt.Sprintf("dim%d.pile", id)
}

// isOldWorld reports whether dir is a world of pile version 2.
func isOldWorld(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if isOldDimension(e.Name()) {
			return true
		}
	}
	return false
}

// opened is what is decoded of a file when it is opened.
type opened struct {
	world *format.World
	hash  uint64
	// single is the content of the only group, if there is no chunk list.
	single *format.Group
}

func (p *Provider) decode(f *store.File) (o opened, err error) {
	if o.world, err = format.DecodeWorld(f.WorldData, f.Compressed, false, p.conf.limits); err != nil {
		return o, err
	}
	if f.Single {
		// Only the group itself knows which chunks it holds.
		if o.single, err = decodeGroup(&f.Groups[0], false, p.reg, p.conf.limits); err != nil {
			return o, err
		}
	}
	o.hash, err = o.world.Hash()
	return o, err
}

// load takes over the state of a file.
func (p *Provider) load(f *store.File) error {
	o, err := p.decode(f)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.take(f, o)
	return nil
}

// take makes the decoded file f the state of the provider. Callers hold p.mu.
func (p *Provider) take(f *store.File, o opened) {
	var contents []*decoded
	if f.Single {
		describe(&f.Groups[0], o.single)
		contents = []*decoded{{}}
		p.cache.put(contents[0], o.single)
	}
	groups, indexes := newIndexes(f, contents)
	w := o.world
	p.file, p.groups = f, groups
	p.dims = make(map[string]*dimension, len(indexes))
	for name, x := range indexes {
		p.dims[name] = &dimension{saved: x}
	}
	p.changedBytes = 0
	p.settings, p.userData, p.markers, p.extra = loadSettings(w), w.UserData, w.Markers, w.Extra
	p.loaded = w.Settings
	p.metaGen++
	p.savedGen, p.savedHash, p.savedClock = p.metaGen, o.hash, w.Clock
}

// SetBlockRegistry changes the block registry. Dragonfly calls it with that of
// the world when the world starts. Do not call it while a world uses the
// provider.
func (p *Provider) SetBlockRegistry(blocks world.BlockRegistry) {
	// A new world uses the provider, so AutoSave must not close it any more.
	p.mu.Lock()
	p.closeFailed = false
	p.mu.Unlock()
	if blocks == nil || blocks == p.reg.Blocks() {
		return
	}
	reg := format.SharedRegistry(blocks)
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reg, p.conf.blocks = reg, blocks
	for _, d := range p.dims {
		for pos, c := range d.changed {
			if c != nil {
				d.changed[pos] = c.With(reg)
			}
		}
	}
	p.cache.clear()
}

// Path returns the path of the world's file. It is empty for a world in memory.
func (p *Provider) Path() string { return p.path }

// IsReadOnly reports whether the world was opened with ReadOnly.
func (p *Provider) IsReadOnly() bool { return p.conf.readOnly }

// Settings returns the world's settings. It is not a copy: dragonfly changes
// them as the world runs. A save writes them as they are at that moment.
func (p *Provider) Settings() *world.Settings {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.settings
}

// SaveSettings replaces the settings of the world. They are written by the next
// save.
func (p *Provider) SaveSettings(s *world.Settings) {
	if p.conf.readOnly || s == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.settings = s
	p.metaGen++
}

// UserData returns a copy of the data your program stored with the world.
func (p *Provider) UserData() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneBytes(p.userData)
}

// SetUserData stores data of your program with the world. Pile does not look
// into it: positions in it do not move along with the world. Use markers for
// those.
func (p *Provider) SetUserData(b []byte) {
	if p.conf.readOnly {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.userData = cloneBytes(b)
	p.metaGen++
}

// ref identifies the content that was found at a position.
type ref struct {
	chunk *format.Chunk
	saved *decoded
	gone  bool
}

// find looks a position up without reading the file. Callers hold p.mu.
func (p *Provider) find(name string, pos chunkPos) (ref, *group) {
	d := p.dims[name]
	if d == nil {
		return ref{}, nil
	}
	if c, ok := d.changed[pos]; ok {
		return ref{chunk: c, gone: c == nil}, nil
	}
	if g := d.saved.find(pos); g != nil {
		return ref{saved: g.dec}, g
	}
	return ref{}, nil
}

// chunkAt returns the chunk at a position. Its error matches ErrNotFound if
// there is none.
func (p *Provider) chunkAt(name string, pos chunkPos) (*format.Chunk, ref, error) {
	var last *group
	for {
		p.mu.Lock()
		if p.closed && p.path != "" {
			p.mu.Unlock()
			return nil, ref{}, ErrClosed
		}
		r, g := p.find(name, pos)
		p.mu.Unlock()
		switch {
		case r.chunk != nil:
			return r.chunk, r, nil
		case g == nil && p.base != nil && !r.gone:
			c, _, err := p.base.chunkAt(name, pos)
			if err == nil && p.reg != p.base.reg {
				c = c.With(p.reg)
			}
			return c, r, err
		case g == nil:
			return nil, r, ErrNotFound
		}
		d, err := p.read(g)
		if errors.Is(err, store.ErrStale) && g != last {
			last = g // a save replaced the file in the meantime
			continue
		}
		var c *format.Chunk
		if err == nil {
			c, err = chunkIn(d, pos)
		}
		if err != nil {
			return nil, r, fmt.Errorf("pile: read chunk (%d,%d) of %s: %w", pos[0], pos[1], name, err)
		}
		return c, r, nil
	}
}

// changeable reports whether a change can still be saved. Callers hold p.mu.
func (p *Provider) changeable() error {
	if (p.closed || p.refusing) && p.path != "" {
		return ErrClosed
	}
	return nil
}

// change replaces the chunk at a position with what f makes of it. f gets nil if
// there is no chunk, and returns nil to have none. It may be called again if the
// chunk changed in the meantime.
func (p *Provider) change(name string, pos chunkPos, f func(old *format.Chunk) (*format.Chunk, error)) error {
	for {
		old, r, err := p.chunkAt(name, pos)
		if err != nil && !errors.Is(err, ErrNotFound) {
			// Also if the old chunk is damaged. It is not written over, because
			// it may still be possible to recover it.
			return err
		}
		c, err := f(old)
		if err != nil {
			return err
		}
		p.mu.Lock()
		if err := p.changeable(); err != nil {
			p.mu.Unlock()
			return err
		}
		if c == old || c != nil && old != nil && c.Equal(old) {
			p.mu.Unlock()
			return nil
		}
		if now, _ := p.find(name, pos); now != r {
			p.mu.Unlock()
			continue
		}
		p.put(name, pos, c)
		p.lastStore = time.Now()
		limit := max(p.conf.memoryLimit, minUnsaved)
		if p.path == "" || p.saveErr != nil || p.conf.manualSave {
			limit = math.MaxInt64 // there is nowhere to save, it does not work, or nobody asked for it
		}
		unsaved := int64(p.changedBytes)
		p.mu.Unlock()
		switch {
		case unsaved > 2*min(limit, math.MaxInt64/2):
			// Chunks come in faster than they are written, as when a whole world
			// is converted. Wait, or they would fill the memory.
			p.saveNow()
		case unsaved > limit:
			p.SaveAsync()
		}
		return nil
	}
}

// minUnsaved is how many bytes of changed chunks are always kept without
// starting a save.
const minUnsaved = 16 << 20

// put stores a changed chunk. Callers hold p.mu.
func (p *Provider) put(name string, pos chunkPos, c *format.Chunk) {
	d := p.dims[name]
	if d == nil {
		d = &dimension{}
		p.dims[name] = d
	}
	if d.changed == nil {
		d.changed = map[chunkPos]*format.Chunk{}
	}
	if old := d.changed[pos]; old != nil {
		p.changedBytes -= old.Memory()
	}
	if c != nil {
		p.changedBytes += c.Memory()
	}
	d.changed[pos] = c
	if c == nil && p.base == nil && d.saved.find(pos) == nil && p.path == "" {
		delete(d.changed, pos)
	}
}

// LoadColumn returns a copy of a stored chunk. Its error matches ErrNotFound if
// there is none.
func (p *Provider) LoadColumn(pos world.ChunkPos, dim world.Dimension) (*chunk.Column, error) {
	name, err := dimensionName(dim)
	if err != nil {
		return nil, err
	}
	at := place{name, chunkPos(pos)}
	c, _, err := p.chunkAt(name, at.pos)
	var col *chunk.Column
	if err == nil {
		col, err = p.column(c, dim)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil && !errors.Is(err, ErrNotFound) {
		if p.unread == nil {
			p.unread = map[place]error{}
		}
		p.unread[at] = err
	} else if p.unread != nil {
		delete(p.unread, at)
	}
	return col, err
}

// column converts a chunk for dragonfly, leaving out what LoadSkip says.
func (p *Provider) column(c *format.Chunk, dim world.Dimension) (_ *chunk.Column, err error) {
	defer recovered(&err)
	if m := p.conf.loadSkip; m != 0 {
		n := *c
		if m&SkipEntities != 0 {
			n.Entities = nil
		}
		if m&SkipBlockEntities != 0 {
			n.BlockEntities = nil
		}
		if m&SkipScheduledTicks != 0 {
			n.Updates = nil
		}
		if m&SkipBiomes != 0 {
			n.Biomes = format.Biomes{}
		}
		c = &n
	}
	return c.Column(p.reg, dim.Range())
}

// StoreColumn stores a copy of a chunk. If its content is the same as before,
// nothing is saved for it. Read-only worlds ignore the call.
//
// It fails if the chunk before it is damaged in the file, or if the last LoadColumn
// for it failed: what the server has then is not what was there. DeleteChunk allows
// a new one.
//
// An entity, block entity or scheduled update whose data cannot be stored is left
// out. The rest of the chunk is stored, and the error matches ErrLeftOut.
func (p *Provider) StoreColumn(pos world.ChunkPos, dim world.Dimension, col *chunk.Column) error {
	name, err := dimensionName(dim)
	if err != nil {
		return err
	}
	if p.conf.readOnly || p.conf.filterCol != nil && !p.conf.filterCol(pos, dim) {
		return nil
	}
	p.mu.Lock()
	unread := p.unread[place{name, chunkPos(pos)}]
	p.mu.Unlock()
	if unread != nil {
		return fmt.Errorf("pile: chunk (%d,%d) of %s is not replaced, because it could not be loaded before: %w", pos[0], pos[1], name, unread)
	}
	col = p.filter(col)
	var left error
	err = p.change(name, chunkPos(pos), func(old *format.Chunk) (*format.Chunk, error) {
		c, err := format.NewChunk(pos[0], pos[1], col, p.reg, old)
		if left = nil; errors.Is(err, ErrLeftOut) {
			left, err = err, nil
		}
		if err != nil {
			return nil, err
		}
		if p.conf.loadSkip != 0 && old != nil {
			if c, err = keepSkipped(c, old, p.conf.loadSkip, p.reg); err != nil {
				return nil, err
			}
		}
		if p.conf.skip&SkipBiomes != 0 {
			c.Biomes = format.Biomes{}
		}
		if p.conf.skip&SkipChunkUserData != 0 {
			c.UserData = nil
		}
		return c, nil
	})
	if errors.Is(err, ErrClosed) {
		p.report(fmt.Errorf("pile: chunk (%d,%d) of %s came after Close and is lost; close the world that was created first last: %w", pos[0], pos[1], name, err))
	}
	return errors.Join(err, left)
}

// keepSkipped returns c with what was left out of old when it was loaded, which
// would be deleted otherwise.
func keepSkipped(c, old *format.Chunk, m SkipMask, reg *format.Registry) (*format.Chunk, error) {
	e, err := format.Edit(c, false, reg)
	if err != nil {
		return nil, err
	}
	n := e.Edited()
	inside := func(y int32) bool { return e.Contains(int(y)) }
	if m&SkipEntities != 0 {
		// Entities whose data is broken are in c already, see format.NewChunk.
		n.Entities = append(slices.Clone(old.Entities), slices.DeleteFunc(slices.Clone(c.Entities), func(e format.Entity) bool {
			return slices.ContainsFunc(old.Entities, func(o format.Entity) bool { return o.ID == e.ID && bytes.Equal(o.NBT, e.NBT) })
		})...)
	}
	if m&SkipBlockEntities != 0 {
		// Not where the block changed or has new data.
		same := func(b format.BlockEntity) bool {
			return inside(b.Y) && c.Block(b.X, int(b.Y), b.Z, 0, reg).Same(old.Block(b.X, int(b.Y), b.Z, 0, reg)) &&
				!slices.ContainsFunc(c.BlockEntities, func(o format.BlockEntity) bool { return o.X == b.X && o.Y == b.Y && o.Z == b.Z })
		}
		n.BlockEntities = slices.Clone(c.BlockEntities)
		for _, b := range old.BlockEntities {
			if same(b) {
				n.BlockEntities = append(n.BlockEntities, b)
			}
		}
	}
	if m&SkipScheduledTicks != 0 {
		n.Updates = slices.Clone(c.Updates)
		for _, u := range old.Updates {
			u.Tick += c.Tick - old.Tick // as many ticks from now as before
			if inside(u.Y) && !slices.ContainsFunc(n.Updates, func(o format.Update) bool {
				return o.X == u.X && o.Y == u.Y && o.Z == u.Z && o.Tick == u.Tick && o.State.Same(u.State)
			}) {
				n.Updates = append(n.Updates, u)
			}
		}
	}
	if m&SkipBiomes != 0 {
		n.Biomes = format.Biomes{Palette: old.Biomes.Palette}
		for s := c.MinSection; len(old.Biomes.Sections) > 0 && s < c.MinSection+c.Sections; s++ {
			// Sections added above or below continue the nearest.
			i := max(0, min(s-old.MinSection, old.Sections-1))
			n.Biomes.Sections = append(n.Biomes.Sections, old.Biomes.Sections[i])
		}
	}
	return e.Chunk()
}

// filter returns col without what the options leave out.
func (p *Provider) filter(col *chunk.Column) *chunk.Column {
	if col == nil {
		return nil
	}
	out := *col
	if p.conf.skip&SkipEntities != 0 {
		out.Entities = nil
	} else if p.conf.filterEnt != nil {
		out.Entities = filterSlice(col.Entities, p.conf.filterEnt)
	}
	if p.conf.skip&SkipBlockEntities != 0 {
		out.BlockEntities = nil
	} else if p.conf.filterBE != nil {
		out.BlockEntities = filterSlice(col.BlockEntities, p.conf.filterBE)
	}
	if p.conf.skip&SkipScheduledTicks != 0 {
		out.ScheduledBlocks = nil
	}
	return &out
}

func filterSlice[T any](in []T, keep func(T) bool) []T {
	var out []T
	for _, e := range in {
		if keep(e) {
			out = append(out, e)
		}
	}
	return out
}

func cloneBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return append([]byte(nil), b...)
}

// ChunkUserData returns a copy of the data your program stored with a chunk, or
// nil if there is none.
func (p *Provider) ChunkUserData(pos world.ChunkPos, dim world.Dimension) []byte {
	c, err := p.In(dim).Chunk(pos[0], pos[1])
	if err != nil {
		return nil
	}
	return cloneBytes(c.UserData)
}

// SetChunkUserData stores data of your program with a chunk. It does nothing if
// the chunk is not stored.
func (p *Provider) SetChunkUserData(pos world.ChunkPos, dim world.Dimension, b []byte) error {
	name, err := dimensionName(dim)
	if err != nil {
		return err
	}
	if p.conf.readOnly {
		return ErrReadOnly
	}
	b = cloneBytes(b)
	return p.change(name, chunkPos(pos), func(old *format.Chunk) (*format.Chunk, error) {
		if old == nil {
			return nil, nil
		}
		c := *old
		c.UserData = b
		return &c, c.Check(false)
	})
}

// LoadPlayerSpawnPosition asks the SpawnStore. Without one, no player has a
// spawn position of their own.
func (p *Provider) LoadPlayerSpawnPosition(id uuid.UUID) (cube.Pos, bool, error) {
	if p.conf.spawns == nil {
		return cube.Pos{}, false, nil
	}
	return p.conf.spawns.LoadPlayerSpawn(id)
}

// SavePlayerSpawnPosition tells the SpawnStore, if there is one.
func (p *Provider) SavePlayerSpawnPosition(id uuid.UUID, pos cube.Pos) error {
	if p.conf.spawns == nil || p.conf.readOnly {
		return nil
	}
	return p.conf.spawns.SavePlayerSpawn(id, pos)
}
