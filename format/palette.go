package format

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/worldupgrader/blockupgrader"
)

// Block state property value type codes. Bedrock block state properties are
// exactly these three NBT types, which makes this encoding lossless.
const (
	propByte   = 0
	propInt    = 1
	propString = 2
)

// blockPaletteBuilder accumulates the unique block states referenced by a file
// and assigns them global palette indices. Entries are collected in first-seen
// order; finalize puts them in the canonical order of §3.1.
type blockPaletteBuilder struct {
	reg   world.BlockRegistry
	idx   map[uint32]uint32 // runtime ID → build-order index
	byKey map[string]uint32 // preservedStateKey → build-order index
	ent   []blockPaletteEntry
	// err is the first runtime ID the registry did not know. add sits behind a
	// callback signature that cannot return one, so it is reported by finalize.
	err error
}

type blockPaletteEntry struct {
	rid     uint32
	name    string
	props   map[string]any
	key     string // dedup key while building; ordering uses the encoded bytes
	count   uint64
	version int32 // 0 = the palette's own version
}

func newBlockPaletteBuilder(reg world.BlockRegistry) *blockPaletteBuilder {
	return &blockPaletteBuilder{reg: reg, idx: make(map[uint32]uint32), byKey: make(map[string]uint32)}
}

// add records one reference to the state with the given runtime ID and returns
// its provisional build-order index, which finalize's table remaps.
func (b *blockPaletteBuilder) add(rid uint32) uint32 {
	if i, ok := b.idx[rid]; ok {
		b.ent[i].count++
		return i
	}
	name, props, found := b.reg.RuntimeIDToState(rid)
	if !found {
		// An unknown runtime ID has no state to store. Writing air instead
		// would lose the block silently and could produce a record the reader
		// refuses, so finalize reports the error.
		if b.err == nil {
			b.err = fmt.Errorf("pile: block runtime ID %d is not in the registry", rid)
		}
		name, props = "minecraft:air", nil
	}
	// A registry may number one state twice. Merge aliases here, not only in
	// finalize, so callers can uncount two aliases in one local palette.
	key := preservedStateKey(name, props, 0)
	if i, ok := b.byKey[key]; ok {
		b.idx[rid] = i
		b.ent[i].count++
		return i
	}
	i := uint32(len(b.ent))
	b.ent = append(b.ent, blockPaletteEntry{
		rid: rid, name: name, props: props, key: stateKey(name, props), count: 1,
	})
	b.idx[rid] = i
	b.byKey[key] = i
	return i
}

// preservedStateKey is the dedup key of a block state at a version. Every index
// of such states must build its key here, so that a state at the writer's own
// version and one at version zero are the same entry.
func preservedStateKey(name string, props map[string]any, version int32) string {
	return stateIdentity(name, props) + "@" + strconv.Itoa(int(normaliseStateVersion(version)))
}

// normaliseStateVersion folds the palette's own version into zero, which means
// the same. Decoded states carry an explicit version, and without the fold it
// would come back as an override that §3.1 forbids.
func normaliseStateVersion(v int32) int32 {
	if v == writeBlockVersion {
		return 0
	}
	return v
}

// uncount undoes one reference, for a caller that resolved the same state twice
// within one local palette. That is one appearance (§3.1).
func (b *blockPaletteBuilder) uncount(i uint32) {
	if b.ent[i].count > 1 {
		b.ent[i].count--
	}
}

// addState records one reference to an explicit block state that has no runtime
// ID, such as an unknown state being preserved through a save.
func (b *blockPaletteBuilder) addState(bs BlockState) uint32 {
	version := normaliseStateVersion(bs.Version)
	key := preservedStateKey(bs.Name, bs.Properties, bs.Version)
	if i, ok := b.byKey[key]; ok {
		b.ent[i].count++
		return i
	}
	i := uint32(len(b.ent))
	b.ent = append(b.ent, blockPaletteEntry{
		name: bs.Name, props: bs.Properties, key: key, count: 1, version: version,
	})
	b.byKey[key] = i
	return i
}

// finalize sorts entries into the order of §3.1 and returns the encoded palette
// with a remap table from build-order to final indices. It returns an error if
// a referenced state cannot be stored.
func (b *blockPaletteBuilder) finalize() (encoded []byte, remap []uint32, err error) {
	if b.err != nil {
		return nil, nil, b.err
	}
	// Entries that encode identically at the same version are the same state.
	// Merge them, or nothing could decide their relative order.
	type unique struct {
		key     []byte
		version int32
		count   uint64
	}
	var uniq []unique
	seen := make(map[string]uint32, len(b.ent))
	remap = make([]uint32, len(b.ent))
	for i := range b.ent {
		e := &b.ent[i]
		if err := checkState(e.name, e.props); err != nil {
			return nil, nil, err
		}
		kw := &writer{}
		kw.str(e.name)
		encodeProps(kw, e.props)
		key := kw.bytes()
		dedup := string(key) + "@" + strconv.Itoa(int(e.version))
		if j, ok := seen[dedup]; ok {
			uniq[j].count += e.count
			remap[i] = j
			continue
		}
		j := uint32(len(uniq))
		seen[dedup] = j
		uniq = append(uniq, unique{key: key, version: e.version, count: e.count})
		remap[i] = j
	}
	if len(uniq) > maxPalette {
		return nil, nil, fmt.Errorf("pile: %d block states exceeds limit %d", len(uniq), maxPalette)
	}

	order := make([]uint32, len(uniq))
	for i := range order {
		order[i] = uint32(i)
	}
	slices.SortFunc(order, func(x, y uint32) int {
		ex, ey := &uniq[x], &uniq[y]
		if ex.count != ey.count {
			if ex.count > ey.count {
				return -1
			}
			return 1
		}
		if v := bytes.Compare(ex.key, ey.key); v != 0 {
			return v
		}
		return cmp.Compare(ex.version, ey.version)
	})

	// remap currently points at unique entries in build order; compose it
	// with the sort so callers get final palette indices directly.
	final := make([]uint32, len(uniq))
	for f, u := range order {
		final[u] = uint32(f)
	}
	for i := range remap {
		remap[i] = final[remap[i]]
	}

	w := &writer{}
	w.uvarint(uint64(len(order)))
	type override struct {
		index   uint64
		version int32
	}
	var overrides []override
	for f, u := range order {
		e := &uniq[u]
		w.raw(e.key)
		if e.version != 0 {
			overrides = append(overrides, override{index: uint64(f), version: e.version})
		}
	}
	// Sparse version overrides (§3.1), empty for files with no preserved
	// states.
	slices.SortFunc(overrides, func(x, y override) int { return cmp.Compare(x.index, y.index) })
	w.uvarint(uint64(len(overrides)))
	var prev uint64
	for _, o := range overrides {
		w.uvarint(o.index - prev)
		w.i32(o.version)
		prev = o.index
	}
	return w.bytes(), remap, nil
}

// stateIdentity builds a collision-free identity for a block state: every field
// is length-prefixed, so different states never produce the same string.
func stateIdentity(name string, props map[string]any) string {
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var sb strings.Builder
	writeField := func(s string) {
		sb.WriteString(strconv.Itoa(len(s)))
		sb.WriteByte(':')
		sb.WriteString(s)
	}
	writeField(name)
	sb.WriteString(strconv.Itoa(len(keys)))
	sb.WriteByte(';')
	for _, k := range keys {
		writeField(k)
		switch v := props[k].(type) {
		case uint8:
			sb.WriteByte('b')
			writeField(strconv.Itoa(int(v)))
		case bool:
			sb.WriteByte('b')
			if v {
				writeField("1")
			} else {
				writeField("0")
			}
		case int32:
			sb.WriteByte('i')
			writeField(strconv.Itoa(int(v)))
		case string:
			sb.WriteByte('s')
			writeField(v)
		default:
			sb.WriteByte('?')
			writeField(fmt.Sprintf("%v", v))
		}
	}
	return sb.String()
}

// stateKey builds the readable form of a block state, name[key=value,...] with
// keys sorted. It is not collision-free and never decides the palette order.
func stateKey(name string, props map[string]any) string {
	if len(props) == 0 {
		return name
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var sb strings.Builder
	sb.WriteString(name)
	sb.WriteByte('[')
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(k)
		sb.WriteByte('=')
		switch v := props[k].(type) {
		case uint8:
			sb.WriteString(strconv.Itoa(int(v)))
		case bool:
			if v {
				sb.WriteString("1")
			} else {
				sb.WriteString("0")
			}
		case int32:
			sb.WriteString(strconv.Itoa(int(v)))
		case string:
			sb.WriteString(v)
		default:
			sb.WriteString("?")
		}
	}
	sb.WriteByte(']')
	return sb.String()
}

// checkState reports whether a block state's identifiers fit the decoder's
// string limit.
func checkState(name string, props map[string]any) error {
	if err := checkString(name, "block state name"); err != nil {
		return err
	}
	if len(props) > 64 {
		return fmt.Errorf("pile: block state %q has %d properties, limit 64", name, len(props))
	}
	for k, v := range props {
		if err := checkString(k, "block state property name"); err != nil {
			return err
		}
		switch tv := v.(type) {
		case uint8, bool, int32:
		case string:
			if err := checkString(tv, "block state property value"); err != nil {
				return err
			}
		default:
			return fmt.Errorf("pile: block state %q property %q has unsupported type %T", name, k, v)
		}
	}
	return nil
}

// encodeProps writes a state's properties with keys in sorted order.
func encodeProps(w *writer, props map[string]any) {
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	w.uvarint(uint64(len(keys)))
	for _, k := range keys {
		w.str(k)
		switch v := props[k].(type) {
		case uint8:
			w.u8(propByte)
			w.u8(v)
		case bool:
			// A custom registry may present Bedrock's byte booleans as Go bools
			// (§3.1).
			w.u8(propByte)
			if v {
				w.u8(1)
			} else {
				w.u8(0)
			}
		case int32:
			w.u8(propInt)
			w.i32(v)
		case string:
			w.u8(propString)
			w.str(v)
		default:
			// Not a Bedrock property type; checkState refuses it before any
			// caller encodes.
			w.u8(propString)
			w.str(stateKey("", map[string]any{k: v}))
		}
	}
}

// BlockState is a block state as stored in a palette: name plus Bedrock
// properties (byte, int32 or string values). It preserves states that do not
// resolve against the runtime registry.
type BlockState struct {
	Name       string
	Properties map[string]any
	// Version is the Minecraft block version the name and properties are
	// expressed at. Zero means the version of the palette that holds the entry.
	// Preserved states keep their file's version, so a later runtime that knows
	// the state upgrades it from the right starting point.
	Version int32
}

// parsedState is a block state read from a palette, before resolution.
type parsedState struct {
	name    string
	props   map[string]any
	version int32 // 0 = the palette's own version
}

// parseStatePalette reads a count-prefixed list of encoded block states
// followed by the sparse version-override table.
func parseStatePalette(r *reader, blockVersion int32) ([]parsedState, error) {
	n, err := r.count(maxPalette, "block palette")
	if err != nil {
		return nil, err
	}
	// Each entry takes at least 2 bytes, which bounds a hostile count.
	if n > r.remaining()/2+1 {
		return nil, corruptf("block palette count %d exceeds input", n)
	}
	// The capacity is a capped hint: two bytes of input buy a much larger
	// parsedState and property map, so the count alone must not reserve memory.
	entries := make([]parsedState, 0, min(n, maxPrealloc))
	for range n {
		name, err := r.str()
		if err != nil {
			return nil, err
		}
		propN, err := r.count(64, "state property")
		if err != nil {
			return nil, err
		}
		props := make(map[string]any, propN)
		prevKey, first := "", true
		for range propN {
			k, err := r.str()
			if err != nil {
				return nil, err
			}
			// Keys strictly ascend (§3.1). Any order would allow many
			// encodings, and with a duplicate the later value would silently
			// win.
			if !first {
				if k == prevKey {
					return nil, corruptf("duplicate state property %q", k)
				}
				if k < prevKey {
					return nil, corruptf("state properties must ascend, %q follows %q", k, prevKey)
				}
			}
			prevKey, first = k, false
			t, err := r.u8()
			if err != nil {
				return nil, err
			}
			switch t {
			case propByte:
				v, err := r.u8()
				if err != nil {
					return nil, err
				}
				props[k] = v
			case propInt:
				v, err := r.u32()
				if err != nil {
					return nil, err
				}
				props[k] = int32(v)
			case propString:
				v, err := r.str()
				if err != nil {
					return nil, err
				}
				props[k] = v
			default:
				return nil, corruptf("unknown property type %d", t)
			}
		}
		entries = append(entries, parsedState{name: name, props: props})
	}
	overrideN, err := r.count(uint64(len(entries)), "palette version override")
	if err != nil {
		return nil, err
	}
	var prev uint64
	for i := range overrideN {
		delta, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		if i > 0 && delta == 0 {
			return nil, corruptf("palette version overrides must be strictly ascending")
		}
		idx := prev + delta
		// The sum is modular: after index 5, a delta of 2^64-2 lands on index
		// 3, which the bounds test below accepts. §3.1 requires the ascent.
		if idx < prev {
			return nil, corruptf("palette version override index chain wraps: delta %d after index %d", delta, prev)
		}
		if idx >= uint64(len(entries)) {
			return nil, corruptf("palette version override index %d out of range", idx)
		}
		v, err := r.u32()
		if err != nil {
			return nil, err
		}
		if int32(v) == 0 {
			return nil, corruptf("palette version override must not be zero")
		}
		// An override equal to the palette's own version is a second encoding
		// of an entry with none.
		if int32(v) == blockVersion {
			return nil, corruptf("palette version override equals the palette's own version")
		}
		entries[idx].version = int32(v)
		prev = idx
	}
	// One entry per state (§3.1), checked here because the override table
	// decides the versions. The key takes the stored version, and not
	// preservedStateKey, or validity would depend on the version this program
	// writes.
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		key := stateIdentity(e.name, e.props) + "@" + strconv.Itoa(int(e.version))
		if _, dup := seen[key]; dup {
			return nil, corruptf("duplicate block palette entry %q", e.name)
		}
		seen[key] = struct{}{}
	}
	return entries, nil
}

// resolveState upgrades a parsed state to the current block version and looks
// it up in the registry.
func resolveState(e parsedState, reg world.BlockRegistry, blockVersion int32) (uint32, bool) {
	if e.version != 0 {
		blockVersion = e.version // preserved state: upgrade from its own version
	}
	// The upgrader edits the map it is given, and an unresolved entry is
	// written back from e.props, so give it a clone.
	up := blockupgrader.Upgrade(blockupgrader.BlockState{
		Name: e.name, Properties: maps.Clone(e.props), Version: blockVersion,
	})
	props := up.Properties
	if props == nil {
		props = map[string]any{}
	}
	// A property newer than the saved state takes its default, as in the game
	// and dragonfly's own decoder.
	defaults, _ := reg.DefaultProperties(up.Name)
	for k, v := range defaults {
		if _, ok := props[k]; !ok {
			props[k] = v
		}
	}
	rid, ok := reg.StateToRuntimeID(up.Name, props)
	if !ok {
		return 0, false
	}
	// StateToRuntimeID answers an unknown state with the block's default state
	// and still reports success. Check the answer, or an unknown stair is saved
	// turned around instead of preserved.
	_, got, ok := reg.RuntimeIDToState(rid)
	if !ok || !sameProperties(props, got) {
		return 0, false
	}
	return rid, true
}

// sameProperties reports whether two property maps name one state. A boolean
// property may be a byte or a bool, and the two forms are equal here.
func sameProperties(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		w, ok := b[k]
		if !ok || propertyValue(v) != propertyValue(w) {
			return false
		}
	}
	return true
}

func propertyValue(v any) any {
	if b, ok := v.(bool); ok {
		if b {
			return uint8(1)
		}
		return uint8(0)
	}
	return v
}

// placeholderRid returns the runtime ID that unresolvable states decode as.
func placeholderRid(reg world.BlockRegistry) uint32 {
	if rid, ok := reg.StateToRuntimeID("minecraft:info_update", map[string]any{}); ok {
		return rid
	}
	return reg.AirRuntimeID()
}

// decodeBlockPalette reads the global block palette and resolves every entry to
// a runtime ID in reg, upgrading older states. Unresolved entries get the
// placeholder block; unknown[i] is their index into states, which holds the
// originals, and -1 for resolved entries.
func decodeBlockPalette(r *reader, reg world.BlockRegistry, blockVersion int32) (rids []uint32, unknown []int32, states []BlockState, err error) {
	entries, err := parseStatePalette(r, blockVersion)
	if err != nil {
		return nil, nil, nil, err
	}
	placeholder := placeholderRid(reg)
	rids = make([]uint32, len(entries))
	unknown = make([]int32, len(entries))
	for i, e := range entries {
		unknown[i] = -1
		rid, ok := resolveState(e, reg, blockVersion)
		if !ok {
			rid = placeholder
			unknown[i] = int32(len(states))
			v := e.version
			if v == 0 {
				v = blockVersion // the file's version applies to this entry
			}
			states = append(states, BlockState{Name: e.name, Properties: e.props, Version: v})
		}
		rids[i] = rid
	}
	return rids, unknown, states, nil
}

// biomePaletteBuilder accumulates unique biome names in the order of §3.2:
// descending reference count, then name.
type biomePaletteBuilder struct {
	idx map[string]uint32
	ent []biomePaletteEntry
}

type biomePaletteEntry struct {
	name  string
	count uint64
}

func newBiomePaletteBuilder() *biomePaletteBuilder {
	return &biomePaletteBuilder{idx: make(map[string]uint32)}
}

// addName records a biome by its stored name, used to re-emit names the
// runtime could not resolve.
func (b *biomePaletteBuilder) addName(name string) uint32 { return b.add(name, 1) }

func (b *biomePaletteBuilder) add(name string, weight uint64) uint32 {
	if i, ok := b.idx[name]; ok {
		b.ent[i].count += weight
		return i
	}
	i := uint32(len(b.ent))
	b.ent = append(b.ent, biomePaletteEntry{name: name, count: weight})
	b.idx[name] = i
	return i
}

// uncount undoes one reference, for a local palette that resolved the same name
// twice. That is one appearance (§3.2).
func (b *biomePaletteBuilder) uncount(i uint32) {
	if b.ent[i].count > 1 {
		b.ent[i].count--
	}
}

func (b *biomePaletteBuilder) finalize() (encoded []byte, remap []uint32, err error) {
	order := make([]uint32, len(b.ent))
	for i := range order {
		order[i] = uint32(i)
	}
	slices.SortFunc(order, func(x, y uint32) int {
		ex, ey := &b.ent[x], &b.ent[y]
		if ex.count != ey.count {
			if ex.count > ey.count {
				return -1
			}
			return 1
		}
		return strings.Compare(ex.name, ey.name)
	})
	if len(order) > maxPalette {
		return nil, nil, fmt.Errorf("pile: %d biomes exceeds limit %d", len(order), maxPalette)
	}
	remap = make([]uint32, len(b.ent))
	w := &writer{}
	w.uvarint(uint64(len(order)))
	for final, build := range order {
		remap[build] = uint32(final)
		if err := checkString(b.ent[build].name, "biome name"); err != nil {
			return nil, nil, err
		}
		if !strings.Contains(b.ent[build].name, ":") {
			return nil, nil, fmt.Errorf("pile: biome name %q is not namespaced", b.ent[build].name)
		}
		w.str(b.ent[build].name)
	}
	return w.bytes(), remap, nil
}

// decodeBiomePalette reads the global biome palette and resolves names to
// numeric IDs. Unresolved names fall back to plains; unknown[i] is their index
// into names, which holds the originals, and -1 for resolved entries.
func decodeBiomePalette(r *reader) (ids []uint32, unknown []int32, names []string, err error) {
	n, err := r.count(maxPalette, "biome palette")
	if err != nil {
		return nil, nil, nil, err
	}
	if n > r.remaining()/2+1 {
		return nil, nil, nil, corruptf("biome palette count %d exceeds input", n)
	}
	// The capacity is a capped hint: these reserve about sixty bytes per two
	// bytes of input, so the count alone must not decide it.
	hint := min(n, maxPrealloc)
	ids = make([]uint32, 0, hint)
	unknown = make([]int32, 0, hint)
	seen := make(map[string]struct{}, hint)
	for range n {
		name, err := r.str()
		if err != nil {
			return nil, nil, nil, err
		}
		// Names are fully qualified (§3.2). Accepting the bare form too would
		// give one biome two encodings.
		if !strings.Contains(name, ":") {
			return nil, nil, nil, corruptf("biome name %q is not namespaced", name)
		}
		// One entry per biome (§3.2).
		if _, dup := seen[name]; dup {
			return nil, nil, nil, corruptf("duplicate biome palette entry %q", name)
		}
		seen[name] = struct{}{}
		unk := int32(-1)
		bio, ok := lookupBiome(name)
		if !ok {
			unk = int32(len(names))
			names = append(names, name)
			bio, ok = lookupBiome(plainsBiomeName())
		}
		unknown = append(unknown, unk)
		if ok {
			ids = append(ids, uint32(bio.EncodeBiome()))
		} else {
			ids = append(ids, 1) // plains, last resort
		}
	}
	return ids, unknown, names, nil
}

// biomeName resolves a numeric biome ID to its canonical name, falling back to
// plains.
func biomeName(id uint32) string {
	if b, ok := world.BiomeByID(int(id)); ok {
		return qualifyBiome(b.String())
	}
	return plainsBiomeName()
}

// fallbackBiomeID is the numeric id a decoder substitutes for an absent section
// with no file default and for an unresolved name. It is looked up by name
// because numeric ids depend on the game version (§4.7).
func fallbackBiomeID() uint32 {
	if b, ok := lookupBiome(plainsBiomeName()); ok {
		return uint32(b.EncodeBiome())
	}
	return 1
}

// qualifyBiome returns a biome identifier in the namespaced form §3.2 requires.
// Dragonfly names vanilla biomes without a namespace.
func qualifyBiome(name string) string {
	if strings.Contains(name, ":") {
		return name
	}
	return "minecraft:" + name
}

// lookupBiome resolves a canonical biome name, accounting for dragonfly
// storing vanilla biomes unnamespaced.
func lookupBiome(name string) (world.Biome, bool) {
	if b, ok := world.BiomeByName(name); ok {
		return b, true
	}
	if rest, cut := strings.CutPrefix(name, "minecraft:"); cut {
		if b, ok := world.BiomeByName(rest); ok {
			return b, true
		}
	}
	return nil, false
}
