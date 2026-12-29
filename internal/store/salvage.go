package store

import (
	"github.com/oriumgames/pile/format"
)

// Salvage holds everything readable in a file, whether or not it belongs to the
// newest save.
type Salvage struct {
	Kind uint8
	// Newest is the last complete save if there is one.
	Newest *File
	// Groups lists all intact groups in the order of the file, so the newest
	// comes last.
	Groups []Group
	// WorldData is the newest intact world data.
	WorldData  []byte
	Compressed bool

	src *source
}

// Close closes the file.
func (s *Salvage) Close() error { return s.src.close() }

// OpenSalvage searches a whole file for intact data. It needs neither a valid
// header nor a complete save.
func OpenSalvage(path string) (*Salvage, error) {
	src, size, _, err := openSource(path)
	if err != nil {
		return nil, err
	}
	s := &Salvage{src: src}
	head, err := src.bytes(0, min(size, headerSize))
	if err != nil {
		_ = src.close()
		return nil, err
	}
	kind, err := CheckHeader(head)
	if err == nil {
		s.Newest, _ = load(src, size, format.Limits{})
	}
	if err := s.scan(size); err != nil {
		_ = src.close()
		return nil, err
	}
	if s.Kind = kind; err != nil {
		// The header is damaged. The world data tells what the file is.
		if w, werr := format.DecodeWorld(s.WorldData, s.Compressed, true, format.Limits{}); werr == nil && w.Structure != nil {
			s.Kind = Structure
		}
	}
	return s, nil
}

// scan looks for a frame at every position that is not part of an intact one.
func (s *Salvage) scan(size int64) error {
	const window = 1 << 20
	// Data that looks like many large frames would make this take forever.
	budget := 64*size + 1<<30
	for off := int64(0); off <= size-frameSize; {
		b, err := s.src.bytes(off, min(window, size-off))
		if err != nil {
			return err
		}
		i := 0
		for ; i <= len(b)-frameSize; i++ {
			if b[i] != 0xAB {
				continue
			}
			_, n, ok := frameLength(b[i:])
			at := off + int64(i)
			if !ok || n > size-at-frameSize || n > budget {
				continue
			}
			budget -= n
			whole, err := s.src.bytes(at, frameSize+n)
			if err != nil {
				return err
			}
			f, err := parseFrame(whole)
			if err != nil {
				continue
			}
			switch f.typ {
			case typeGroup:
				s.Groups = append(s.Groups, Group{ListGroup: format.ListGroup{Offset: at, Length: uint32(n)}, src: s.src})
			case typeWorld:
				s.WorldData, s.Compressed = f.body, f.compressed
			}
			i += int(frameSize + n)
			break
		}
		off += int64(i)
	}
	return nil
}
