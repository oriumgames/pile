// Package store keeps groups of chunks and world data in a file. It knows how a
// file is put together, how to add to one without risking what is there, and how
// to find the last complete save after a crash. It does not look inside groups.
package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"

	"github.com/cespare/xxhash/v2"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/staging"
)

// Kinds of files.
const (
	World     = 0
	Structure = 1
)

// Types of frames.
const (
	typeGroup = 1
	typeWorld = 2
	typeList  = 3
	typeEnd   = 4
)

const (
	headerSize = format.HeaderSize
	frameSize  = format.FrameHeaderSize
	endBody    = 24
	endSize    = frameSize + endBody

	flagCompressed = 1

	// smallFile is the size up to which a file is kept in memory while it is
	// open. The handle is then closed, so other programs can replace the file.
	smallFile = 1 << 20
)

var (
	// ErrDamaged reports a file whose newest save was written completely and is
	// no longer readable. A crash while saving is not damage: the save before it
	// is then used.
	ErrDamaged = errors.New("pile: file is damaged")
	// ErrVersion2 reports a file made by version 2 of pile.
	ErrVersion2 = errors.New("pile: file of pile version 2")
	// ErrStale reports that the file was replaced since it was opened. Look the
	// group up again.
	ErrStale = errors.New("pile: file was replaced")
	// ErrChanged reports that another program wrote to the file.
	ErrChanged = errors.New("pile: file was changed by another program")
)

func corruptf(f string, args ...any) error {
	return fmt.Errorf("%w: "+f, append([]any{format.ErrCorrupt}, args...)...)
}

// source is the bytes of a file, in memory or on disk.
type source struct {
	mu     sync.RWMutex
	data   []byte
	f      *os.File
	closed bool
}

func (s *source) readAt(b []byte, off int64) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch {
	case s.closed:
		return ErrStale
	case s.f != nil:
		_, err := s.f.ReadAt(b, off)
		if errors.Is(err, io.EOF) {
			return corruptf("the file ends early")
		}
		return err
	case off < 0 || off > int64(len(s.data)) || int64(len(b)) > int64(len(s.data))-off:
		return corruptf("the file ends early")
	}
	copy(b, s.data[off:])
	return nil
}

// bytes returns n bytes at off, without copying them if they are in memory.
func (s *source) bytes(off, n int64) ([]byte, error) {
	s.mu.RLock()
	if s.f == nil && !s.closed && off >= 0 && n >= 0 && off <= int64(len(s.data)) && n <= int64(len(s.data))-off {
		defer s.mu.RUnlock()
		return s.data[off : off+n : off+n], nil
	}
	s.mu.RUnlock()
	b := make([]byte, n)
	return b, s.readAt(b, off)
}

func (s *source) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.f != nil {
		return s.f.Close()
	}
	return nil
}

// Group is a group of a file.
type Group struct {
	format.ListGroup
	src *source
}

// Read returns the content of the group. Its error matches format.ErrCorrupt if
// the group is damaged, and is ErrStale if the file was replaced.
func (g *Group) Read() (stored []byte, compressed bool, err error) {
	f, err := readFrame(g.src, g.Offset, int64(g.Length), typeGroup)
	return f.body, f.compressed, err
}

type frame struct {
	typ        uint8
	compressed bool
	body       []byte
}

// readFrame reads the frame at off, whose body is n bytes long, and checks it.
func readFrame(s *source, off, n int64, typ uint8) (frame, error) {
	b, err := s.bytes(off, frameSize+n)
	if err != nil {
		return frame{}, err
	}
	f, err := parseFrame(b)
	if err != nil {
		return frame{}, err
	}
	if f.typ != typ || int64(len(f.body)) != n {
		return frame{}, corruptf("the data at %d is of another type or length", off)
	}
	return f, nil
}

// frameLength returns the type of the frame that b starts with and the length of
// its body, without checking the body.
func frameLength(b []byte) (typ uint8, n int64, ok bool) {
	if len(b) < frameSize || b[0] != 0xAB || b[1] != 0x50 || b[2] < typeGroup || b[2] > typeEnd || b[3]&^flagCompressed != 0 {
		return 0, 0, false
	}
	return b[2], int64(binary.LittleEndian.Uint32(b[4:])), true
}

// parseFrame checks the frame that b starts with.
func parseFrame(b []byte) (frame, error) {
	typ, n, ok := frameLength(b)
	if !ok {
		return frame{}, corruptf("no data where some is expected")
	}
	if n > int64(len(b)-frameSize) {
		return frame{}, corruptf("the data is cut off")
	}
	body := b[frameSize : frameSize+n : frameSize+n]
	if frameHash(b, body) != binary.LittleEndian.Uint64(b[8:]) {
		return frame{}, corruptf("the checksum does not match")
	}
	return frame{typ: typ, compressed: b[3]&flagCompressed != 0, body: body}, nil
}

func frameHash(header, body []byte) uint64 {
	h := xxhash.New()
	_, _ = h.Write(header[:8])
	_, _ = h.Write(body)
	return h.Sum64()
}

// appendFrameHeader appends the header of a frame.
func appendFrameHeader(b []byte, typ uint8, compressed bool, body []byte) []byte {
	at := len(b)
	b = append(b, 0xAB, 0x50, typ, 0)
	if compressed {
		b[at+3] = flagCompressed
	}
	b = binary.LittleEndian.AppendUint32(b, uint32(len(body)))
	return binary.LittleEndian.AppendUint64(b, frameHash(b[at:], body))
}

func header(kind uint8) []byte { return []byte{'P', 'I', 'L', 'E', format.Version, 0, kind, 0} }

// CheckHeader checks the start of a file and returns its kind.
func CheckHeader(b []byte) (kind uint8, err error) {
	if len(b) < headerSize || string(b[:4]) != "PILE" {
		return 0, corruptf("not a pile file")
	}
	switch v := binary.LittleEndian.Uint16(b[4:]); {
	case v == 2:
		return 0, ErrVersion2
	case v > format.Version:
		return 0, fmt.Errorf("%w: it has version %d, this program reads %d", format.ErrUnsupported, v, format.Version)
	case v != format.Version:
		return 0, corruptf("version %d", v)
	}
	if b[6] > Structure || b[7] != 0 {
		return 0, fmt.Errorf("%w: it is of kind %d", format.ErrUnsupported, b[6])
	}
	return b[6], nil
}

// File is the state of a file at one save. A later save makes a new File.
type File struct {
	// Kind is World or Structure.
	Kind uint8
	// Groups lists the groups in the order of the file. If Single is set, the
	// file has one group and no chunk list, and Cells is not filled in.
	Groups []Group
	Single bool
	// WorldData is the stored world data.
	WorldData  []byte
	Compressed bool
	// Recovered reports that the end of the file was an unfinished save, which
	// was ignored.
	Recovered bool

	path string
	src  *source
	list int64 // offset of the chunk list, 0 if there is none
	size int64 // up to the end of the save; what follows is unfinished
	live int64 // bytes that are still used

	uncertain bool        // see CanAppend
	stat      os.FileInfo // of the file on disk after the save, nil in memory
	leftover  int64       // up to where a save that failed may have written
	lock      *staging.FileLock
}

// Size returns the size of the file, and how much of it is no longer used.
func (f *File) Size() (total, garbage int64) { return f.size, max(0, f.size-f.live) }

// Check reads all of a file and reports the first damage.
func Check(path string, lim format.Limits) error {
	f, err := Open(path, lim)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, g := range f.Groups {
		if _, _, err := g.Read(); err != nil {
			return err
		}
	}
	return nil
}

// Close closes the file and gives back its lock. Reading a group afterwards fails
// with ErrStale.
func (f *File) Close() error {
	f.lock.Unlock()
	f.lock = nil
	return f.src.close()
}

// SetLock hands the lock of the file over to f.
func (f *File) SetLock(l *staging.FileLock) { f.lock = l }

// Replaces renames the file of f to path, where that of old is, which may be nil.
// f gets a lock, and old must not be used any more. If it fails, old goes on.
func (f *File) Replaces(old *File, path string) error {
	if err := staging.PreserveMode(f.path, path); err != nil {
		return err
	}
	var had *staging.FileLock
	if old != nil {
		had = old.lock
	}
	l, err := staging.LockNext(f.path, path, had)
	if err != nil {
		return err
	}
	if err := rename(f, old, path); err != nil {
		if l != had {
			l.Unlock()
		}
		return err
	}
	f.path, f.lock = path, l
	if old != nil {
		if had != l {
			had.Unlock()
		}
		old.lock = nil
	}
	return nil
}

// rename puts the file of f in the place of that of old. Windows refuses that
// while either is open, so both are closed for the moment there.
func rename(f, old *File, path string) error {
	if runtime.GOOS != "windows" {
		return staging.Rename(f.path, path)
	}
	files := []*source{f.src}
	if old != nil {
		files = append(files, old.src)
	}
	for _, s := range files {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.f != nil && !s.closed {
			_ = s.f.Close()
		}
	}
	err := staging.Rename(f.path, path)
	for i, s := range files {
		if s.f == nil || s.closed {
			continue
		}
		if i == 1 && err == nil {
			s.closed = true // the old file is gone
			continue
		}
		at := path
		if i == 0 && err != nil {
			at = f.path
		}
		h, oerr := os.Open(at)
		if oerr != nil {
			s.closed = true
			err = errors.Join(err, oerr)
			continue
		}
		s.f = h
	}
	return err
}

// Open opens a file at its last complete save.
func Open(path string, lim format.Limits) (*File, error) {
	src, size, st, err := openSource(path)
	if err != nil {
		return nil, err
	}
	f, err := load(src, size, lim)
	if err != nil {
		_ = src.close()
		return nil, err
	}
	f.path, f.stat = path, st
	return f, nil
}

func openSource(path string) (*source, int64, os.FileInfo, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, 0, nil, err
	}
	st, err := fh.Stat()
	if err != nil {
		_ = fh.Close()
		return nil, 0, nil, err
	}
	if !st.Mode().IsRegular() {
		_ = fh.Close()
		return nil, 0, nil, fmt.Errorf("pile: %s is not a file", path)
	}
	if st.Size() > smallFile {
		return &source{f: fh}, st.Size(), st, nil
	}
	defer fh.Close()
	b, err := io.ReadAll(io.LimitReader(fh, smallFile+1))
	if err != nil {
		return nil, 0, nil, err
	}
	return &source{data: b}, int64(len(b)), st, nil
}

// OpenBytes opens a file held in memory. b must not be changed afterwards.
func OpenBytes(b []byte, lim format.Limits) (*File, error) {
	return load(&source{data: b}, int64(len(b)), lim)
}

// end is the content of an end record.
type end struct {
	off, list, world int64
}

// parseEnd reads the end record in b, which is at off in the file.
func parseEnd(b []byte, off int64) (end, bool) {
	f, err := parseFrame(b)
	if err != nil || f.typ != typeEnd || f.compressed || len(f.body) != endBody {
		return end{}, false
	}
	word := func(i int) uint64 { return binary.LittleEndian.Uint64(f.body[i:]) }
	list, world := word(8), word(16)
	if word(0) != uint64(off) || list >= uint64(off) || world < headerSize || world >= uint64(off) {
		return end{}, false
	}
	return end{off: off, list: int64(list), world: int64(world)}, true
}

// load finds the last complete save and reads what it says.
func load(src *source, size int64, lim format.Limits) (*File, error) {
	head, err := src.bytes(0, min(size, headerSize))
	if err != nil {
		return nil, err
	}
	kind, err := CheckHeader(head)
	if err != nil {
		return nil, err
	}
	e, recovered, err := findEnd(src, size)
	if err != nil {
		return nil, err
	}
	f := &File{Kind: kind, Recovered: recovered, src: src, list: e.list, size: e.off + endSize}
	damaged := func(what string, err error) error {
		if errors.Is(err, format.ErrCorrupt) {
			return fmt.Errorf("%w: its %s cannot be read: %w", ErrDamaged, what, err)
		}
		return err
	}
	world, err := frameAt(src, e.world, e.off, typeWorld)
	if err != nil {
		return nil, damaged("world data", err)
	}
	f.WorldData, f.Compressed = world.body, world.compressed
	f.live = headerSize + endSize + frameSize + int64(len(world.body))
	if e.list == 0 {
		b, err := src.bytes(headerSize, frameSize)
		if err != nil {
			return nil, err
		}
		typ, n, ok := frameLength(b)
		if !ok || typ != typeGroup || headerSize+frameSize+n > e.off {
			// The group is damaged. It is reported when it is read.
			n = max(0, e.world-headerSize-frameSize)
		}
		f.Single = true
		f.Groups = []Group{{ListGroup: format.ListGroup{Offset: headerSize, Length: uint32(n)}, src: src}}
		f.live += frameSize + n
		return f, nil
	}
	list, err := frameAt(src, e.list, e.off, typeList)
	if err != nil {
		return nil, damaged("chunk list", err)
	}
	groups, err := format.DecodeList(list.body, list.compressed, kind == Structure, e.off, lim)
	if err != nil {
		return nil, damaged("chunk list", err)
	}
	f.live += frameSize + int64(len(list.body))
	f.Groups = make([]Group, len(groups))
	for i, g := range groups {
		f.Groups[i] = Group{ListGroup: g, src: src}
		f.live += (frameSize + int64(g.Length)) * int64(g.Live()) / int64(g.Chunks)
	}
	return f, nil
}

// frameAt reads the frame at off, which must end before limit.
func frameAt(src *source, off, limit int64, typ uint8) (frame, error) {
	if off < headerSize || off > limit-frameSize {
		return frame{}, corruptf("data at %d is outside the file", off)
	}
	b, err := src.bytes(off, frameSize)
	if err != nil {
		return frame{}, err
	}
	_, n, ok := frameLength(b)
	if !ok || n > limit-off-frameSize {
		return frame{}, corruptf("no data at %d", off)
	}
	return readFrame(src, off, n, typ)
}

// findEnd returns the end record of the last complete save.
func findEnd(src *source, size int64) (e end, recovered bool, err error) {
	var tail []byte
	if size >= headerSize+endSize {
		if tail, err = src.bytes(size-endSize, endSize); err != nil {
			return e, false, err
		}
		if e, ok := parseEnd(tail, size-endSize); ok {
			return e, false, nil
		}
	}
	e, ok, err := lastEnd(src, size)
	if err != nil {
		return e, false, err
	}
	if !ok {
		return e, false, fmt.Errorf("%w: it holds no complete save: %w", ErrDamaged, corruptf("no end record"))
	}
	finished, err := finishedSave(src, e.off+endSize, size, tail)
	if err != nil {
		return e, false, err
	}
	if finished {
		return e, false, fmt.Errorf("%w: the end of the newest save cannot be read: %w", ErrDamaged, corruptf("end record"))
	}
	return e, true, nil
}

// lastEnd searches the file backwards for a valid end record.
func lastEnd(src *source, size int64) (end, bool, error) {
	const window = 1 << 20
	mark := []byte{0xAB, 0x50, typeEnd, 0, endBody, 0, 0, 0}
	for hi := size; hi > headerSize; {
		lo := max(hi-window, headerSize)
		// The window overlaps the one before it by a record.
		b, err := src.bytes(lo, min(size, hi+endSize)-lo)
		if err != nil {
			return end{}, false, err
		}
		for i := min(hi-lo, int64(len(b))-endSize); i >= 0; i-- {
			if b[i] == mark[0] && string(b[i:i+8]) == string(mark) {
				if e, ok := parseEnd(b[i:i+endSize], lo+i); ok {
					return e, true, nil
				}
			}
		}
		hi = lo
	}
	return end{}, false, nil
}

// finishedSave reports whether the bytes from off to the end of the file are a
// save that was written completely, although its end record, tail, is not valid.
// All of a save but its end record is on disk before the end record is written,
// so an unfinished one breaks off earlier, or has an end record of which a
// whole disk sector is missing.
func finishedSave(src *source, off, size int64, tail []byte) (bool, error) {
	at := size - endSize
	frames := 0 // every save has world data at least
	for ; off < at; frames++ {
		b, err := src.bytes(off, frameSize)
		if err != nil {
			return false, err
		}
		_, n, ok := frameLength(b)
		if !ok {
			return false, nil
		}
		off += frameSize + n
	}
	if off != at || frames < 1 {
		return false, nil
	}
	const sector = 512
	cut := int((sector - at%sector) % sector)
	if cut >= endSize {
		cut = 0
	}
	zero := func(b []byte) bool {
		for _, c := range b {
			if c != 0 {
				return false
			}
		}
		return true
	}
	if zero(tail[cut:]) || cut > 0 && zero(tail[:cut]) {
		return false, nil
	}
	// The file may also break off inside another piece of data. The first 16
	// bytes of an end record but for its checksum are known, so it can be told
	// even with some damage.
	known := binary.LittleEndian.AppendUint64(appendFrameHeader(nil, typeEnd, false, make([]byte, endBody))[:8], uint64(at))
	// Zeros are also what is left where nothing was written, so they alone do
	// not count.
	same, sameNonzero, nonzero := 0, 0, 0
	for i, c := range known {
		if c != 0 {
			nonzero++
		}
		if tail[i+i/8*8] == c {
			same++
			if c != 0 {
				sameNonzero++
			}
		}
	}
	return same >= 12 && sameNonzero*2 > nonzero, nil
}

// KindOf returns the kind of an existing file of any version. ok is false if there is
// none, or if it is something else.
func KindOf(path string) (kind uint8, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	b := make([]byte, headerSize)
	if _, err := io.ReadFull(f, b); err != nil || string(b[:4]) != "PILE" {
		return 0, false
	}
	return b[6], true
}
