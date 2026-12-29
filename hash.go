package pile

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/cespare/xxhash/v2"
	"github.com/oriumgames/pile/format"
)

// Hash returns a number that is the same for worlds with the same content: all
// chunks, settings, user data and markers. The time and weather do not count, and
// neither does how the file was compressed or saved.
//
// It tells versions of a map apart. It does not protect against someone who
// wants two worlds to have the same number.
func (p *Provider) Hash() (uint64, error) {
	p.mu.Lock()
	w := format.World{UserData: p.userData, Markers: p.markers, Extra: p.extra}
	settings := p.settings
	p.mu.Unlock()
	if err := storeSettings(settings, &w); err != nil {
		return 0, err
	}
	data, err := w.Hash()
	if err != nil {
		return 0, err
	}
	h := hasher{}
	h.add(data)
	for _, name := range p.Dimensions() {
		n, err := p.Dimension(name).Hash()
		if err != nil {
			return 0, err
		}
		h.add(xxhash.Sum64String(name))
		h.add(n)
	}
	return h.sum(), nil
}

// Hash is Provider.Hash for the chunks of a dimension only.
func (d *Dimension) Hash() (uint64, error) {
	if d.err != nil {
		return 0, d.err
	}
	h := hasher{}
	var failed error
	eachChunk(d.p, d.name, func(c *format.Chunk, err error) (uint64, error) {
		if err != nil {
			return 0, err
		}
		return c.Hash(), nil
	}, func(pos chunkPos, n uint64, err error) bool {
		if failed = err; err != nil {
			return false
		}
		h.add(uint64(uint32(pos[0]))<<32 | uint64(uint32(pos[1])))
		h.add(n)
		return true
	})
	if failed != nil {
		return 0, fmt.Errorf("pile: hash %s: %w", d.name, failed)
	}
	return h.sum(), nil
}

// Hash returns a number that is the same for structures with the same content.
func (s *Structure) Hash() (uint64, error) {
	info := s.info
	w := format.World{UserData: s.user, Markers: s.markers, Structure: &info, Extra: s.extra}
	data, err := w.Hash()
	if err != nil {
		return 0, err
	}
	h := hasher{}
	h.add(data)
	for _, c := range s.Chunks() {
		h.add(uint64(uint32(c.X))<<32 | uint64(uint32(c.Z)))
		h.add(c.Hash())
	}
	return h.sum(), nil
}

// hasher combines numbers into one.
type hasher struct{ b []byte }

func (h *hasher) add(v uint64) {
	if len(h.b) >= 1<<16 {
		h.b = slices.Clip(binary.LittleEndian.AppendUint64(nil, xxhash.Sum64(h.b)))
	}
	h.b = binary.LittleEndian.AppendUint64(h.b, v)
}

func (h *hasher) sum() uint64 { return xxhash.Sum64(h.b) }
