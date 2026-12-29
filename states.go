package pile

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/df-mc/goleveldb/leveldb"
	"github.com/df-mc/goleveldb/leveldb/opt"
	"github.com/oriumgames/pile/format"
	"github.com/sandertv/gophertunnel/minecraft/nbt"
)

// BlockStates returns all block states used in a world, sorted by name. It does
// not matter whether a registry has them.
func (p *Provider) BlockStates() ([]*format.State, error) {
	found := map[string]*format.State{}
	for _, name := range p.Dimensions() {
		for c, err := range p.Dimension(name).Chunks() {
			if err != nil {
				return nil, err
			}
			for _, s := range c.States() {
				found[s.String()] = s
			}
		}
	}
	return sortedStates(found), nil
}

func sortedStates(m map[string]*format.State) []*format.State {
	out := make([]*format.State, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, m[k])
	}
	return out
}

// MCDBBlockStates returns all block states used in a leveldb world, sorted by
// name. It does not matter whether a registry has them. The world is not
// changed.
func MCDBBlockStates(dir string) ([]*format.State, error) {
	db, err := leveldb.OpenFile(filepath.Join(dir, "db"), &opt.Options{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("pile: open %s: %w", dir, err)
	}
	defer func() { _ = db.Close() }()

	reg := format.NewRegistry(nil)
	found := map[string]*format.State{}
	it := db.NewIterator(nil, nil)
	defer it.Release()
	for it.Next() {
		k := it.Key()
		// Keys of sections: eight bytes of position, the tag and the index. Outside
		// the overworld a four-byte dimension sits between position and tag.
		if !((len(k) == 10 && k[8] == 0x2F) || (len(k) == 14 && k[12] == 0x2F)) {
			continue
		}
		entries, err := mcdbSubChunkPalette(it.Value())
		if err != nil {
			return nil, fmt.Errorf("pile: section at %x: %w", k, err)
		}
		for _, e := range entries {
			s, err := reg.State(e.Name, e.State, e.Version)
			if err != nil {
				return nil, fmt.Errorf("pile: section at %x: %w", k, err)
			}
			found[s.String()] = s
		}
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, errors.New("pile: no blocks found; is this a Bedrock world?")
	}
	return sortedStates(found), nil
}

// stateKey returns a text that is the same for equal properties only. A bool is
// the byte that Bedrock stores it as.
func stateKey(props map[string]any) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(props)) {
		v := props[k]
		if x, ok := v.(bool); ok {
			v = uint8(0)
			if x {
				v = uint8(1)
			}
		}
		fmt.Fprintf(&b, "%s=%T:%v\x00", k, v, v)
	}
	return b.String()
}

// mcdbBlockEntry is one palette entry as stored on disk.
type mcdbBlockEntry struct {
	Name    string         `nbt:"name"`
	State   map[string]any `nbt:"states"`
	Version int32          `nbt:"version"`
}

// mcdbSubChunkPalette returns every palette entry of a stored sub-chunk without
// decoding its indices. Layout, version 8 or 9: a version byte, a storage count,
// an index byte (version 9 only), then per storage a header, the packed indices,
// a palette count and that many NBT compounds.
func mcdbSubChunkPalette(v []byte) ([]mcdbBlockEntry, error) {
	if len(v) < 2 {
		return nil, fmt.Errorf("sub-chunk of %d bytes", len(v))
	}
	ver, storages := v[0], int(v[1])
	b := v[2:]
	if ver == 9 {
		if len(b) < 1 {
			return nil, errors.New("version 9 sub-chunk with no index byte")
		}
		b = b[1:]
	}
	var out []mcdbBlockEntry
	for s := range storages {
		if len(b) < 1 {
			return nil, fmt.Errorf("storage %d: truncated header", s)
		}
		bits := int(b[0] >> 1)
		b = b[1:]
		// 0x7F marks an absent storage: no indices and no palette follow.
		if bits == 0x7F {
			continue
		}
		if bits > 32 {
			return nil, fmt.Errorf("storage %d: %d bits per entry", s, bits)
		}
		// Zero bits is a uniform storage: one palette entry and no index words.
		words := 0
		if bits > 0 {
			per := 32 / bits
			words = (4096 + per - 1) / per
		}
		if len(b) < words*4 {
			return nil, fmt.Errorf("storage %d: truncated indices", s)
		}
		b = b[words*4:]
		// A uniform storage writes no palette count. Reading one would consume the
		// start of the NBT that follows.
		count := int32(1)
		if bits > 0 {
			if len(b) < 4 {
				return nil, fmt.Errorf("storage %d: truncated palette count", s)
			}
			count = int32(binary.LittleEndian.Uint32(b[:4]))
			b = b[4:]
			if count < 1 {
				return nil, fmt.Errorf("storage %d: palette count %d", s, count)
			}
		}
		r := bytes.NewReader(b)
		dec := nbt.NewDecoderWithEncoding(r, nbt.LittleEndian)
		for i := range count {
			var e mcdbBlockEntry
			if err := dec.Decode(&e); err != nil {
				return nil, fmt.Errorf("storage %d entry %d: %w", s, i, err)
			}
			out = append(out, e)
		}
		b = b[len(b)-r.Len():]
	}
	return out, nil
}
