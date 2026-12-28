package pile

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/goleveldb/leveldb"
	"github.com/df-mc/goleveldb/leveldb/opt"
	"github.com/oriumgames/pile/format"
	"github.com/sandertv/gophertunnel/minecraft/nbt"
)

// MCDBBlockStates returns every distinct block state stored in a Bedrock
// world, read straight from the sub-chunk palettes.
//
// No registry is needed, so it also works on worlds holding blocks from a
// behaviour pack. The database is opened read-only and is not modified. A
// sub-chunk that cannot be parsed is an error.
func MCDBBlockStates(dir string) ([]format.BlockState, error) {
	db, err := leveldb.OpenFile(filepath.Join(dir, "db"), &opt.Options{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("pile: open %s: %w", dir, err)
	}
	defer func() { _ = db.Close() }()

	var out []format.BlockState
	seen := map[string]bool{}
	it := db.NewIterator(nil, nil)
	defer it.Release()
	for it.Next() {
		k := it.Key()
		// Sub-chunk keys: eight bytes of position, the tag and the index. Outside
		// the overworld a four-byte dimension sits between position and tag.
		if !((len(k) == 10 && k[8] == 0x2F) || (len(k) == 14 && k[12] == 0x2F)) {
			continue
		}
		entries, err := mcdbSubChunkPalette(it.Value())
		if err != nil {
			// Not skipped: a conversion would later fail on the states missed
			// here, with an error naming a block and not the parser.
			return nil, fmt.Errorf("pile: sub-chunk at %x: %w", k, err)
		}
		for _, e := range entries {
			key := e.Name + "\x00" + stateKey(e.State)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, format.BlockState{Name: e.Name, Properties: e.State, Version: e.Version})
		}
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("pile: no block palettes found; is this a Bedrock world?")
	}
	slices.SortFunc(out, func(a, b format.BlockState) int {
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		return strings.Compare(stateKey(a.Properties), stateKey(b.Properties))
	})
	return out, nil
}

// stateKey renders a property map in a stable order, so two spellings of one
// state compare equal and the scan's output is deterministic.
func stateKey(props map[string]any) string {
	if len(props) == 0 {
		return ""
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%v\x00", k, props[k])
	}
	return b.String()
}

// RegisterMCDBStates registers, on reg, every block state in the Bedrock world
// at dir that reg does not already know, and returns how many it added.
//
// This makes a world holding custom blocks convertible without the behaviour
// pack: dragonfly's chunk decoder fails on any state the registry lacks. Each
// state is registered as a placeholder with no model, collision or behaviour.
// Pile stores states by name and properties, so the converted file still
// carries the real ones.
//
// reg must not be finalized yet; nil uses world.DefaultBlockRegistry.
func RegisterMCDBStates(dir string, reg world.BlockRegistry) (int, error) {
	if reg == nil {
		reg = world.DefaultBlockRegistry
	}
	states, err := MCDBBlockStates(dir)
	if err != nil {
		return 0, err
	}
	added := 0
	for _, s := range states {
		ok, err := registerIfUnknown(reg, world.BlockState{Name: s.Name, Properties: s.Properties})
		if err != nil {
			return 0, err
		}
		if ok {
			added++
		}
	}
	return added, nil
}

// registerIfUnknown registers a state unless the registry already has it, and
// reports whether it added one.
//
// StateToRuntimeID panics before Finalize and RegisterBlockState panics after
// it, and no accessor tells which applies. The state is therefore probed first
// and registered only if the probe could not answer.
func registerIfUnknown(reg world.BlockRegistry, s world.BlockState) (added bool, err error) {
	if known, answered := stateKnown(reg, s); answered {
		if known {
			return false, nil
		}
		return false, fmt.Errorf("pile: the block registry is already finalized, so %s cannot be "+
			"registered; register states before anything calls Finalize", s.Name)
	}
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if msg, ok := r.(string); ok && strings.Contains(msg, "cannot register the same state twice") {
			added, err = false, nil
			return
		}
		panic(r)
	}()
	reg.RegisterBlockState(s)
	return true, nil
}

// stateKnown reports whether reg holds a state, and whether it could answer:
// StateToRuntimeID panics on a registry that is not finalized.
func stateKnown(reg world.BlockRegistry, s world.BlockState) (known, answered bool) {
	defer func() {
		if recover() != nil {
			known, answered = false, false
		}
	}()
	_, ok := reg.StateToRuntimeID(s.Name, s.Properties)
	return ok, true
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

// RegisterBlockState registers a state on reg unless it is already there, and
// reports whether it added one. It is RegisterMCDBStates for a single state from
// another source, such as WorldBlockStates.
func RegisterBlockState(reg world.BlockRegistry, s format.BlockState) (bool, error) {
	if reg == nil {
		reg = world.DefaultBlockRegistry
	}
	return registerIfUnknown(reg, world.BlockState{Name: s.Name, Properties: s.Properties})
}

// WorldBlockStates returns every block state in a pile world's palettes,
// across every dimension file, deduplicated and sorted.
//
// No registry is needed: pile stores states by identifier and properties, so
// states no registry resolves are included.
func WorldBlockStates(dir string, opts ...format.ReadOption) ([]format.BlockState, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.pile"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("pile: no .pile files in %s", dir)
	}
	slices.Sort(files)
	var out []format.BlockState
	seen := map[string]bool{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		states, err := format.BlockStates(raw, opts...)
		if err != nil {
			return nil, fmt.Errorf("pile: %s: %w", f, err)
		}
		for _, s := range states {
			key := s.Name + "\x00" + stateKey(s.Properties)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b format.BlockState) int {
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		return strings.Compare(stateKey(a.Properties), stateKey(b.Properties))
	})
	return out, nil
}
