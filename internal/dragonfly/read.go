package dragonfly

import (
	"encoding/binary"
	"fmt"

	"github.com/df-mc/dragonfly/server/world/chunk"
)

// Storage is one layer of a section, or its biomes, read from a chunk. A nil
// Index means every position holds Values[0]. Values may repeat or be unused.
type Storage struct {
	Values []uint32
	Index  *Indices
}

// ReadLayers returns the block layers of section i, or nil if it has none.
func ReadLayers(ch *chunk.Chunk, i int) ([]Storage, error) {
	if ch.Sub()[i].Empty() {
		return nil, nil
	}
	data := chunk.EncodeSubChunk(ch, chunk.NetworkEncoding, i)
	if len(data) < 3 || data[0] != 9 {
		return nil, fmt.Errorf("pile: dragonfly wrote an unknown section encoding")
	}
	r := reader{b: data[3:]}
	layers := make([]Storage, data[1])
	for l := range layers {
		st, same, err := r.storage()
		if err != nil {
			return nil, err
		}
		if same {
			return nil, fmt.Errorf("pile: dragonfly wrote a layer that refers to no other")
		}
		layers[l] = st
	}
	return layers, r.end()
}

// ReadBiomes returns the biomes of every section, bottom first. Sections that
// are equal to the one below share its Index.
func ReadBiomes(ch *chunk.Chunk) ([]Storage, error) {
	r := reader{b: chunk.EncodeBiomes(ch, chunk.NetworkEncoding)}
	out := make([]Storage, len(ch.Sub()))
	for i := range out {
		st, same, err := r.storage()
		if err != nil {
			return nil, err
		}
		if same {
			if i == 0 {
				return nil, fmt.Errorf("pile: dragonfly wrote biomes that refer to no others")
			}
			st = out[i-1]
		}
		out[i] = st
	}
	return out, r.end()
}

// reader reads dragonfly's network encoding.
type reader struct{ b []byte }

func (r *reader) end() error {
	if len(r.b) != 0 {
		return fmt.Errorf("pile: dragonfly wrote %d bytes more than expected", len(r.b))
	}
	return nil
}

func (r *reader) varint() (int64, error) {
	v, n := binary.Varint(r.b)
	if n <= 0 {
		return 0, fmt.Errorf("pile: dragonfly wrote a broken number")
	}
	r.b = r.b[n:]
	return v, nil
}

// storage reads one storage. same reports that it repeats the previous one.
func (r *reader) storage() (st Storage, same bool, err error) {
	if len(r.b) == 0 {
		return st, false, fmt.Errorf("pile: dragonfly wrote too few layers")
	}
	bits := int(r.b[0] >> 1)
	r.b = r.b[1:]
	if bits == 0x7F {
		return st, true, nil
	}
	n := int64(1)
	if bits > 0 {
		if bits > 16 {
			return st, false, fmt.Errorf("pile: dragonfly wrote indices of %d bits", bits)
		}
		size := wordsFor(bits) * 4
		if len(r.b) < size {
			return st, false, fmt.Errorf("pile: dragonfly wrote too few indices")
		}
		st.Index = new(Indices)
		unpack(bits, r.b[:size], st.Index)
		r.b = r.b[size:]
		if n, err = r.varint(); err != nil {
			return st, false, err
		}
		if n < 1 || n > int64(len(r.b)) {
			return st, false, fmt.Errorf("pile: dragonfly wrote a palette of %d values", n)
		}
	}
	st.Values = make([]uint32, n)
	for i := range st.Values {
		v, err := r.varint()
		if err != nil {
			return st, false, err
		}
		st.Values[i] = uint32(v)
	}
	if st.Index != nil {
		for _, i := range st.Index {
			if int(i) >= len(st.Values) {
				return st, false, fmt.Errorf("pile: a section uses palette entry %d of %d", i, len(st.Values))
			}
		}
	}
	return st, false, nil
}

// unpack splits packed words into indices.
func unpack(bits int, words []byte, out *Indices) {
	per, mask := 32/bits, uint32(1)<<bits-1
	s := out[:]
	for len(s) > 0 {
		v := binary.LittleEndian.Uint32(words)
		words = words[4:]
		k := min(per, len(s))
		for j := range k {
			s[j] = uint16(v & mask)
			v >>= bits & 31
		}
		s = s[k:]
	}
}
