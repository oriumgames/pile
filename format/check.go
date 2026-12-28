package format

import (
	"bytes"
	"errors"

	"github.com/cespare/xxhash/v2"
	"github.com/df-mc/dragonfly/server/world"
)

// chunkCurrentBlockVersion returns the block version writers stamp.
func chunkCurrentBlockVersion() int32 { return writeBlockVersion }

// UnresolvedStates returns the canonical strings of all block states in a
// solid world or structure file that do not resolve against reg, after block
// version upgrading. An empty result means every block in the file will load
// exactly; non-empty means those states would decode as placeholder blocks.
//
// A MaxDecodedBytes option bounds the decompressed body and the palette.
func UnresolvedStates(file []byte, reg world.BlockRegistry, opts ...ReadOption) ([]string, error) {
	cfg := newReadConfig(opts)
	reg.Finalize()
	h, stored, err := parseFrame(file)
	if err != nil {
		return nil, err
	}
	body, err := decompressBody(h, stored, cfg)
	if err != nil {
		return nil, err
	}
	r := &reader{b: body}
	if _, _, _, err := readMetaBlobs(r, h.flags); err != nil {
		return nil, err
	}
	if err := newStorageBudget(cfg).chargePalette(r); err != nil {
		return nil, err
	}
	entries, err := parseStatePalette(r, h.blockVersion)
	if err != nil {
		return nil, err
	}
	return unresolvedOf(entries, reg, h.blockVersion), nil
}

// UnresolvedStates re-reads the world's palette segments and reports states
// that do not resolve against the registry the world was opened with.
func (w *IndexedWorld) UnresolvedStates() ([]string, error) {
	// Held for the whole call: readFrame reads w.f, w.compressed and w.dictCodec,
	// which Compact replaces. It also does not re-check the frame hash, so old
	// offsets read against the new file would decode whatever is there.
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, errors.New("pile: indexed world is closed")
	}

	var out []string
	for _, seg := range w.blockSegs {
		body, err := w.readFrame(seg)
		if err != nil {
			return nil, err
		}
		r := &reader{b: body}
		segVersion, err := r.u32()
		if err != nil {
			return nil, err
		}
		entries, err := parseStatePalette(r, int32(segVersion))
		if err != nil {
			return nil, err
		}
		out = append(out, unresolvedOf(entries, w.reg, int32(segVersion))...)
	}
	return out, nil
}

// BlockStates returns every block state in a solid world or structure file's
// palette, without resolving any of them against a registry. It therefore works
// on worlds whose blocks the program does not implement, and says what a registry
// has to cover before a conversion.
//
// A MaxDecodedBytes option bounds the decompressed body and the palette.
func BlockStates(file []byte, opts ...ReadOption) ([]BlockState, error) {
	cfg := newReadConfig(opts)
	h, stored, err := parseFrame(file)
	if err != nil {
		return nil, err
	}
	body, err := decompressBody(h, stored, cfg)
	if err != nil {
		return nil, err
	}
	r := &reader{b: body}
	if _, _, _, err := readMetaBlobs(r, h.flags); err != nil {
		return nil, err
	}
	if err := newStorageBudget(cfg).chargePalette(r); err != nil {
		return nil, err
	}
	entries, err := parseStatePalette(r, h.blockVersion)
	if err != nil {
		return nil, err
	}
	return statesOf(entries, h.blockVersion), nil
}

// BlockStates returns every block state in the indexed world's palette
// segments, without resolving any of them.
func (w *IndexedWorld) BlockStates() ([]BlockState, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, errors.New("pile: indexed world is closed")
	}
	var out []BlockState
	for _, seg := range w.blockSegs {
		body, err := w.readFrame(seg)
		if err != nil {
			return nil, err
		}
		r := &reader{b: body}
		segVersion, err := r.u32()
		if err != nil {
			return nil, err
		}
		entries, err := parseStatePalette(r, int32(segVersion))
		if err != nil {
			return nil, err
		}
		out = append(out, statesOf(entries, int32(segVersion))...)
	}
	return out, nil
}

// statesOf converts parsed palette entries to the exported form, replacing the
// zero that means "the palette's own version" with that version.
func statesOf(entries []parsedState, blockVersion int32) []BlockState {
	out := make([]BlockState, len(entries))
	for i, e := range entries {
		v := e.version
		if v == 0 {
			v = blockVersion
		}
		out[i] = BlockState{Name: e.name, Properties: e.props, Version: v}
	}
	return out
}

func unresolvedOf(entries []parsedState, reg world.BlockRegistry, blockVersion int32) []string {
	var out []string
	for _, e := range entries {
		if _, ok := resolveState(e, reg, blockVersion); !ok {
			out = append(out, stateKey(e.name, e.props))
		}
	}
	return out
}

// ContentHash returns a stable identity for a world or structure file's content:
// its canonical uncompressed body, hashed. Unlike the file's own bytes it does not
// depend on the compressor, so it suits "is this the same map" comparisons, cache
// keys and map versioning (§4.8).
//
// It excludes stats, light and the dimension, which is the file's name and not
// part of its content. Callers that span dimensions must key on the dimension as
// well. The file is decoded in full, so opts apply as they do to ReadWorld.
func ContentHash(file []byte, reg world.BlockRegistry, opts ...ReadOption) (uint64, error) {
	h, _, err := parseFrame(file)
	if err != nil {
		return 0, err
	}
	if h.kind == KindStructure {
		s, err := ReadStructure(file, reg, opts...)
		if err != nil {
			return 0, err
		}
		var buf bytes.Buffer
		if err := WriteStructure(&buf, s, reg, Options{Compression: CompressionNone}); err != nil {
			return 0, err
		}
		out := buf.Bytes()
		return xxhash.Sum64(out[headerSize : len(out)-footerSize]), nil
	}
	// Re-encode into the canonical projection. Derived content (stats, cached
	// light) is excluded, while header state that decoding resolves into the body
	// (block version, default biome) is included. Hashing the stored body would do
	// the opposite on both counts.
	d, err := ReadWorld(file, reg, opts...)
	if err != nil {
		return 0, err
	}
	var buf bytes.Buffer
	if err := WriteWorld(&buf, d, reg, Options{Compression: CompressionNone}); err != nil {
		return 0, err
	}
	out := buf.Bytes()
	return xxhash.Sum64(out[headerSize : len(out)-footerSize]), nil
}
