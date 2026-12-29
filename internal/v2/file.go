// Package v2 reads files of pile version 2, so that they can be converted to the
// current version. It cannot write them. format.md describes the format.
package v2

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"slices"

	"github.com/cespare/xxhash/v2"
	"github.com/klauspost/compress/zstd"
	"github.com/oriumgames/pile/format"
)

const (
	headerSize = 16
	footerSize = 44

	kindStructure = 1
	modeIndexed   = 1

	flagLight        = 1 << 0
	flagStats        = 1 << 1
	flagDefaultBiome = 1 << 3
	flagUncompressed = 1 << 4
	knownFlags       = flagLight | flagStats | flagDefaultBiome | flagUncompressed | 0xFFFF0000

	maxBody   = 512 << 20
	maxFrame  = 64 << 20
	maxWindow = 8 << 20
)

// ErrVersion reports a file that is not of version 2.
var ErrVersion = errors.New("pile: not a file of pile version 2")

func corruptf(f string, args ...any) error {
	return fmt.Errorf("%w: "+f, append([]any{format.ErrCorrupt}, args...)...)
}

// Is reports whether b, the start of a file, belongs to a file of version 2.
func Is(b []byte) bool {
	return len(b) >= 6 && string(b[:4]) == "PILE" && binary.LittleEndian.Uint16(b[4:]) == 2
}

// File is an open file of version 2: one dimension of a world, or a structure.
type File struct {
	// World holds the settings, clock and user data, or for a structure its
	// size, origin and user data.
	World format.World
	// Damage is not nil if the newest state of the file is damaged and the file
	// was opened at an older one, with chunks missing or outdated.
	Damage error
	// Behind is set if something follows the state that is used: a save that did not
	// finish, or a newer state that is damaged beyond recognition.
	Behind bool

	f      io.ReaderAt
	close  func() error
	size   int64
	reg    *format.Registry
	max    int64
	flags  uint32
	header [headerSize]byte
	dict   []byte

	blocks []*format.State
	derive map[*format.State]bool // those that have to be derived, see format.Registry.StateOf
	biomes []*format.Biome

	// A solid file is decoded in one piece.
	solid []record
	// An indexed file is read one chunk at a time.
	dir []frame
}

type frame struct {
	x, z   int32
	off    int64
	length uint32
	hash   uint64
}

// Open opens a file. maxBytes bounds the size of what is decoded at once; 0 is
// the limit of the format.
func Open(path string, reg *format.Registry, maxBytes int64) (*File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err == nil {
		var v *File
		if v, err = Read(f, st.Size(), reg, maxBytes); err == nil {
			v.close = f.Close
			return v, nil
		}
	}
	_ = f.Close()
	return nil, fmt.Errorf("%s: %w", path, err)
}

// Read opens a file of a given size that r reads.
func Read(r io.ReaderAt, size int64, reg *format.Registry, maxBytes int64) (*File, error) {
	v := &File{f: r, size: size, reg: reg, max: maxBytes, close: func() error { return nil }}
	if size < headerSize+footerSize {
		return nil, corruptf("the file is too short")
	}
	if _, err := r.ReadAt(v.header[:], 0); err != nil {
		return nil, err
	}
	h := v.header[:]
	if string(h[:4]) != "PILE" {
		return nil, corruptf("the file does not start with PILE")
	}
	if !Is(h) {
		return nil, ErrVersion
	}
	v.flags = binary.LittleEndian.Uint32(h[8:])
	if h[7] == modeIndexed {
		return v, v.openIndexed()
	}
	if h[6] > kindStructure || h[7] > modeIndexed {
		return nil, corruptf("file kind %d, mode %d", h[6], h[7])
	}
	if v.flags&^knownFlags != 0 {
		return nil, corruptf("unknown flags %#x", v.flags)
	}
	return v, v.openSolid()
}

// Close closes the file.
func (v *File) Close() error { return v.close() }

// Len returns the number of chunks.
func (v *File) Len() int { return len(v.solid) + len(v.dir) }

// Chunks reads all chunks in the order of the file. After an error it goes on
// with the next chunk.
func (v *File) Chunks() iter.Seq2[*format.Chunk, error] {
	return func(yield func(*format.Chunk, error) bool) {
		for i := range v.solid {
			c, err := v.convert(&v.solid[i])
			if !yield(c, err) {
				return
			}
			v.solid[i] = record{} // no longer needed
		}
		for _, e := range v.dir {
			c, err := v.readChunk(e)
			if err != nil {
				err = fmt.Errorf("chunk (%d,%d): %w", e.x, e.z, err)
			}
			if !yield(c, err) {
				return
			}
		}
	}
}

func hash(parts ...[]byte) uint64 {
	h := xxhash.New()
	for _, p := range parts {
		_, _ = h.Write(p)
	}
	return h.Sum64()
}

// inflate returns the content of a stored block.
func (v *File) inflate(stored []byte, compressed bool, limit int64, dict []byte) ([]byte, error) {
	policy := false
	if v.max > 0 && v.max < limit {
		limit, policy = v.max, true
	}
	tooLarge := func() error {
		if policy {
			return format.ErrDecodeBudget
		}
		return corruptf("a block is larger than %d bytes", limit)
	}
	if !compressed {
		if int64(len(stored)) > limit {
			return nil, tooLarge()
		}
		return stored, nil
	}
	opts := []zstd.DOption{zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxWindow),
		// A small block may ask for a full window.
		zstd.WithDecoderMaxMemory(uint64(max(limit, maxWindow)))}
	if dict != nil {
		opts = append(opts, zstd.WithDecoderDicts(dict))
	}
	d, err := zstd.NewReader(nil, opts...)
	if err != nil {
		return nil, corruptf("dictionary: %v", err)
	}
	defer d.Close()
	body, err := d.DecodeAll(stored, nil)
	if errors.Is(err, zstd.ErrDecoderSizeExceeded) || err == nil && int64(len(body)) > limit {
		return nil, tooLarge()
	} else if err != nil {
		return nil, corruptf("decompress: %v", err)
	}
	return body, nil
}

// openSolid reads a file whose content is one block.
func (v *File) openSolid() error {
	file := make([]byte, v.size)
	if _, err := v.f.ReadAt(file, 0); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	foot := file[len(file)-footerSize:]
	stored := file[headerSize : len(file)-footerSize]
	if string(foot[footerSize-4:]) != "ELIP" {
		return corruptf("the file does not end with ELIP")
	}
	if hash(v.header[:], stored, foot[8:]) != binary.LittleEndian.Uint64(foot) {
		return corruptf("the checksum does not match")
	}
	body, err := v.inflate(stored, v.flags&flagUncompressed == 0, maxBody, nil)
	if err != nil {
		return err
	}
	r := &reader{b: body}
	if err := v.readMeta(r, v.flags&flagStats != 0); err != nil {
		return err
	}
	version := int32(binary.LittleEndian.Uint32(v.header[12:]))
	if err := v.readBlockPalette(r, version); err != nil {
		return err
	}
	if err := v.readBiomePalette(r); err != nil {
		return err
	}
	n, err := r.count(1<<24, "section")
	if err != nil {
		return err
	}
	var blobs []blob
	for range n {
		b, err := readBlob(r)
		if err != nil {
			return err
		}
		blobs = append(blobs, b)
	}
	table := func(r *reader) (blob, error) {
		i, err := r.uvarint()
		if err != nil {
			return blob{}, err
		}
		if i >= uint64(len(blobs)) {
			return blob{}, corruptf("section %d of %d", i, len(blobs))
		}
		return blobs[i], nil
	}
	if v.header[6] == kindStructure {
		return v.readStructure(r, table)
	}
	if n, err = r.count(1<<26, "chunk"); err != nil {
		return err
	}
	var x, z int64
	seen := map[[2]int64]bool{}
	for range n {
		dx, err := r.svarint()
		if err != nil {
			return err
		}
		dz, err := r.svarint()
		if err != nil {
			return err
		}
		x, z = x+dx, z+dz
		if x != int64(int32(x)) || z != int64(int32(z)) || seen[[2]int64{x, z}] {
			return corruptf("chunk (%d,%d) is out of range or stored twice", x, z)
		}
		seen[[2]int64{x, z}] = true
		if v.max > 0 && int64(len(v.solid)+1)*1024 > v.max {
			return format.ErrDecodeBudget
		}
		rec, err := readRecord(r, table, v.flags&flagLight != 0)
		if err != nil {
			return err
		}
		rec.x, rec.z = int32(x), int32(z)
		v.solid = append(v.solid, rec)
	}
	return r.end()
}

// footer is the record at the end of every state of an indexed file.
type footer struct {
	off, prev int64
	frame     frame // the directory
}

func (v *File) readAt(off, n int64) ([]byte, error) {
	if off < 0 || n < 0 || off > v.size-n {
		return nil, corruptf("a block at %d of %d bytes is outside the file", off, n)
	}
	b := make([]byte, n)
	if _, err := v.f.ReadAt(b, off); err != nil {
		return nil, err
	}
	return b, nil
}

// footerAt returns the footer at off if there is a valid one.
func (v *File) footerAt(off int64) (ft footer, ok bool) {
	if off < headerSize || off > v.size-footerSize {
		return ft, false
	}
	b, err := v.readAt(off, footerSize)
	if err != nil || string(b[footerSize-4:]) != "ELIP" {
		return ft, false
	}
	return v.parseFooter(off, b)
}

// damagedFooter reports whether the file ends with a footer that is damaged, and not with
// a save that broke off.
func (v *File) damagedFooter() bool {
	off := v.size - footerSize
	if off < headerSize {
		return false
	}
	b, err := v.readAt(off, footerSize)
	if err != nil {
		return false
	}
	if string(b[footerSize-4:]) == "ELIP" {
		return true
	}
	b = append(slices.Clone(b[:footerSize-4]), "ELIP"...)
	_, ok := v.parseFooter(off, b)
	return ok
}

func (v *File) parseFooter(off int64, b []byte) (ft footer, ok bool) {
	word := func(at int) uint64 { return binary.LittleEndian.Uint64(b[at:]) }
	dir, n, prev := word(8), word(16), word(32)
	if dir < headerSize || dir > uint64(off) || n == 0 || n > uint64(off)-dir || prev >= uint64(off) {
		return ft, false
	}
	stored, err := v.readAt(int64(dir), int64(n))
	if err != nil {
		return ft, false
	}
	if hash(v.header[:], stored, b[8:]) != word(0) {
		// The header may be what is damaged. The directory repeats its content.
		body, _, err := v.readDirectory(stored)
		if err != nil {
			return ft, false
		}
		h := append([]byte("PILE\x02\x00"), body[:10]...)
		if hash(h, stored, b[8:]) != word(0) {
			return ft, false
		}
	}
	return footer{off: off, prev: int64(prev), frame: frame{off: int64(dir), length: uint32(n), hash: hash(stored)}}, true
}

// readDirectory returns the content of a directory, which says itself whether
// the file is compressed.
func (v *File) readDirectory(stored []byte) (body []byte, flags uint32, err error) {
	for _, compressed := range []bool{true, false} {
		body, err = v.inflate(stored, compressed, maxBody, nil)
		if errors.Is(err, format.ErrDecodeBudget) {
			return nil, 0, err
		}
		if err != nil || len(body) < 10 || body[0] != 0 || body[1] != modeIndexed {
			continue
		}
		if flags = binary.LittleEndian.Uint32(body[2:]); (flags&flagUncompressed == 0) == compressed {
			return body, flags, nil
		}
	}
	return nil, 0, corruptf("the directory is unreadable")
}

// openIndexed finds the newest state that is intact.
func (v *File) openIndexed() error {
	const maxTries = 256
	var queue []footer
	seen := map[int64]bool{}
	add := func(off int64) {
		if !seen[off] && len(queue) < maxTries {
			seen[off] = true
			if ft, ok := v.footerAt(off); ok {
				queue = append(queue, ft)
			}
		}
	}
	add(v.size - footerSize)
	if len(queue) == 0 {
		// The end is not a footer: a crash while saving. Look for the last one.
		if v.damagedFooter() {
			v.Damage = corruptf("the end of the file is damaged")
		} else {
			v.Behind = true
		}
		const window = 1 << 20
		for hi := v.size; hi > headerSize && len(queue) == 0; {
			lo := max(hi-window, headerSize)
			b, err := v.readAt(lo, hi-lo)
			if err != nil {
				return err
			}
			for i := len(b) - 4; i >= 0 && len(queue) == 0; i-- {
				if string(b[i:i+4]) == "ELIP" {
					add(lo + int64(i) - (footerSize - 4))
				}
			}
			if lo == headerSize {
				break
			}
			hi = lo + 3
		}
	}
	err := corruptf("no complete state found")
	for i := 0; i < len(queue); i++ {
		if err = v.load(queue[i].frame); err == nil {
			return nil
		}
		if errors.Is(err, format.ErrDecodeBudget) {
			return err
		}
		if v.Damage == nil {
			v.Damage = err
		}
		add(queue[i].prev)
	}
	return err
}

// load reads the directory of a state and checks every block it names.
func (v *File) load(dir frame) error {
	v.dir, v.blocks, v.derive, v.biomes, v.dict, v.World = nil, nil, nil, nil, nil, format.World{}
	stored, err := v.readAt(dir.off, int64(dir.length))
	if err != nil {
		return err
	}
	body, flags, err := v.readDirectory(stored)
	if err != nil {
		return err
	}
	v.flags = flags
	r := &reader{b: body[10:]}
	ref := func() (f frame, err error) {
		off, err := r.uvarint()
		if err != nil {
			return f, err
		}
		n, err := r.uvarint()
		if err != nil {
			return f, err
		}
		h, err := r.u64()
		if err != nil {
			return f, err
		}
		if off > uint64(v.size) || n > uint64(v.size)-off {
			return f, corruptf("a block at %d of %d bytes is outside the file", off, n)
		}
		return frame{off: int64(off), length: uint32(n), hash: h}, nil
	}
	meta, err := ref()
	if err != nil {
		return err
	}
	dict, err := ref()
	if err != nil {
		return err
	}
	if dict.length > 0 {
		b, err := v.readFrame(dict)
		if err != nil {
			return err
		}
		v.dict = b
	}
	v.World.Settings = defaultSettings()
	if meta.length > 0 {
		b, err := v.readFrame(meta)
		if err != nil {
			return err
		}
		if err := v.readMeta(&reader{b: b}, false); err != nil {
			return err
		}
	}
	for part := range 2 {
		n, err := r.count(1<<20, "palette")
		if err != nil {
			return err
		}
		for range n {
			f, err := ref()
			if err != nil {
				return err
			}
			b, err := v.readFrame(f)
			if err != nil {
				return err
			}
			pr := &reader{b: b}
			if part == 0 {
				version, err := pr.u32()
				if err != nil {
					return err
				}
				err = v.readBlockPalette(pr, int32(version))
				if err != nil {
					return err
				}
			} else if err := v.readBiomePalette(pr); err != nil {
				return err
			}
			if err := pr.end(); err != nil {
				return err
			}
		}
	}
	n, err := r.count(1<<26, "chunk")
	if err != nil {
		return err
	}
	if v.max > 0 && int64(n)*32 > v.max {
		return format.ErrDecodeBudget
	}
	var x, z, off int64
	seen := make(map[[2]int64]bool, min(n, 4096))
	for range n {
		var d [3]int64
		for i := range d {
			if d[i], err = r.svarint(); err != nil {
				return err
			}
		}
		x, z, off = x+d[0], z+d[1], off+d[2]
		length, err := r.uvarint()
		if err != nil {
			return err
		}
		h, err := r.u64()
		if err != nil {
			return err
		}
		if x != int64(int32(x)) || z != int64(int32(z)) || seen[[2]int64{x, z}] {
			return corruptf("chunk (%d,%d) is out of range or stored twice", x, z)
		}
		seen[[2]int64{x, z}] = true
		if off < headerSize || off > v.size || length > uint64(v.size-off) {
			return corruptf("chunk (%d,%d) is outside the file", x, z)
		}
		v.dir = append(v.dir, frame{x: int32(x), z: int32(z), off: off, length: uint32(length), hash: h})
	}
	if err := r.end(); err != nil {
		return err
	}
	for _, e := range v.dir {
		b, err := v.readAt(e.off, int64(e.length))
		if err != nil {
			return err
		}
		if xxhash.Sum64(b) != e.hash {
			return corruptf("chunk (%d,%d): the checksum does not match", e.x, e.z)
		}
	}
	return nil
}

// readFrame reads one block of an indexed file.
func (v *File) readFrame(f frame) ([]byte, error) {
	stored, err := v.readAt(f.off, int64(f.length))
	if err != nil {
		return nil, err
	}
	if xxhash.Sum64(stored) != f.hash {
		return nil, corruptf("the checksum of the block at %d does not match", f.off)
	}
	return v.inflate(stored, v.flags&flagUncompressed == 0, maxFrame, v.dict)
}

func (v *File) readChunk(e frame) (*format.Chunk, error) {
	body, err := v.readFrame(e)
	if err != nil {
		return nil, err
	}
	r := &reader{b: body}
	rec, err := readRecord(r, readBlob, v.flags&flagLight != 0)
	if err != nil {
		return nil, err
	}
	if err := r.end(); err != nil {
		return nil, err
	}
	rec.x, rec.z = e.x, e.z
	return v.convert(&rec)
}
