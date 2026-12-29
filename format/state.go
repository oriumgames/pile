package format

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/worldupgrader/blockupgrader"
)

// Types of a block state property. Bedrock uses exactly these three.
const (
	propByte   = 0
	propInt    = 1
	propString = 2
)

const (
	airName = "minecraft:air"
	// placeholderName is the block that states unknown to the server load as.
	placeholderName = "minecraft:info_update"
	// fallbackBiome is the biome that unknown or missing biomes load as.
	fallbackBiome = "minecraft:plains"
)

// exactVersion is 1.21.60.33, the first version that pile writes with format 3.
const exactVersion = 0x01153C21

// CurrentBlockVersion is the Minecraft version, as a block version number, that
// this build of pile writes block states at.
func CurrentBlockVersion() int32 { return writeBlockVersion }

// State is one block state: a block's name with its properties. States are
// shared between chunks and must not be changed.
type State struct {
	// Name is the block's identifier, such as minecraft:stone. It is empty only
	// for Nothing.
	Name string
	// Properties holds bytes, int32s and strings.
	Properties map[string]any
	// Version is the Minecraft version the state is written at.
	Version int32

	enc   string // the encoded name and properties
	rid   uint32
	known bool
}

// Nothing marks a position of a structure that has no content of its own:
// pasting the structure leaves the block that is already there. It is allowed
// only in structures.
var Nothing = &State{}

// Known reports whether the server's block registry has this state. A state it
// does not have loads as a placeholder block and is written back unchanged.
func (s *State) Known() bool { return s.known }

// RuntimeID returns the state's runtime ID, or false if the registry does not
// have the state.
func (s *State) RuntimeID() (uint32, bool) { return s.rid, s.known }

// IsAir reports whether the state is air.
func (s *State) IsAir() bool { return s.Name == airName }

// Same reports whether two states are the same block state.
func (s *State) Same(o *State) bool {
	if s == o {
		return true
	}
	if s.enc != o.enc || s.Name != o.Name {
		return false
	}
	return s.Version == o.Version || s.IsAir()
}

// String returns the state as name[key=value,...] with the keys sorted.
func (s *State) String() string {
	if s.Name == "" {
		return "nothing"
	}
	if len(s.Properties) == 0 {
		return s.Name
	}
	var b strings.Builder
	b.WriteString(s.Name)
	for i, k := range slices.Sorted(maps.Keys(s.Properties)) {
		b.WriteByte("[,"[min(i, 1)])
		fmt.Fprintf(&b, "%s=%v", k, normalProperty(s.Properties[k]))
	}
	b.WriteByte(']')
	return b.String()
}

// normalProperty returns a property as the type a file stores. A registry may
// present Bedrock's byte booleans as Go bools.
func normalProperty(v any) any {
	if b, ok := v.(bool); ok {
		if b {
			return uint8(1)
		}
		return uint8(0)
	}
	return v
}

// encodeState returns the encoding of a name and its properties.
func encodeState(name string, props map[string]any) (string, error) {
	if name == "" {
		return "", fmt.Errorf("pile: block state without a name")
	}
	if err := checkString(name, "block name"); err != nil {
		return "", err
	}
	if len(props) > maxProperties {
		return "", fmt.Errorf("pile: block %q has %d properties, limit %d", name, len(props), maxProperties)
	}
	w := &writer{b: make([]byte, 0, 64)}
	w.str(name)
	w.uvarint(uint64(len(props)))
	for _, k := range slices.Sorted(maps.Keys(props)) {
		if err := checkString(k, "block property name"); err != nil {
			return "", err
		}
		w.str(k)
		switch v := normalProperty(props[k]).(type) {
		case uint8:
			w.u8(propByte)
			w.u8(v)
		case int32:
			w.u8(propInt)
			w.i32(v)
		case string:
			if err := checkString(v, "block property value"); err != nil {
				return "", err
			}
			w.u8(propString)
			w.str(v)
		default:
			return "", fmt.Errorf("pile: block %q has property %q of type %T", name, k, v)
		}
	}
	return string(w.bytes()), nil
}

// Biome is one biome. Biomes are shared between chunks and must not be changed.
type Biome struct {
	// Name is the identifier, always with a namespace: minecraft:plains.
	Name string

	id    uint32
	known bool
}

// Known reports whether the server knows this biome. An unknown one loads as
// plains and is written back unchanged.
func (b *Biome) Known() bool { return b.known }

// Registry connects the names in files to the numbers a server uses at run
// time. It remembers every state it resolved, so states are resolved once per
// server and not once per chunk. It is safe for concurrent use.
type Registry struct {
	blocks   world.BlockRegistry
	extender Extender // blocks, if it is one

	air, placeholder uint32
	airState         *State
	byRID            []atomic.Pointer[State]

	mu    sync.RWMutex
	extra map[uint32]*State // runtime IDs past byRID
	// raw maps the encoding of a state in a file, with its version, to the
	// state. The files decide what is in here, so it is emptied when it is full.
	raw     map[string]resolved
	rawSize int // of the keys

	biomeMu   sync.RWMutex
	biomes    map[string]*Biome
	biomeSize int
	biomeByID map[uint32]*Biome
	plains    *Biome
}

// resolved is what a state in a file stands for.
type resolved struct {
	state *State
	// derive is set if the state had to be given properties that depend on the blocks
	// around it, such as the sides a fence is connected to. See Chunk.LegacyStates.
	derive bool
}

// The most that is remembered. Names can be long, and files decide about them.
const (
	maxCachedStates = 1 << 16
	maxCachedBytes  = 8 << 20
)

// Extender can be implemented by a world.BlockRegistry to give numbers to what it
// does not know, where a placeholder would be used otherwise. Conversions to
// other formats use it to lose nothing.
type Extender interface {
	// UnknownState returns a runtime ID past the registry's own for a state.
	UnknownState(name string, props map[string]any) uint32
	// UnknownBiome returns the number of a biome, or an error that Column then
	// returns.
	UnknownBiome(name string) (uint32, error)
}

// NewRegistry returns a Registry for a server's blocks and finalizes them. A nil
// registry is allowed: chunks can then be read, changed and written, but not
// turned into dragonfly's chunks.
func NewRegistry(blocks world.BlockRegistry) *Registry { return newRegistry(blocks) }

// SharedRegistry is NewRegistry, but gives the same one every time for
// world.DefaultBlockRegistry. A registry takes some hundred kilobytes, and a server
// can have thousands of worlds open.
func SharedRegistry(blocks world.BlockRegistry) *Registry {
	if blocks == world.BlockRegistry(world.DefaultBlockRegistry) {
		return defaultRegistry()
	}
	return newRegistry(blocks)
}

var defaultRegistry = sync.OnceValue(func() *Registry { return newRegistry(world.DefaultBlockRegistry) })

func newRegistry(blocks world.BlockRegistry) *Registry {
	r := &Registry{
		blocks: blocks, extra: map[uint32]*State{}, raw: map[string]resolved{},
		biomes: map[string]*Biome{}, biomeByID: map[uint32]*Biome{},
	}
	r.plains = r.Biome(fallbackBiome)
	enc, _ := encodeState(airName, nil)
	r.airState = &State{Name: airName, enc: enc, Version: writeBlockVersion}
	if blocks == nil {
		return r
	}
	blocks.Finalize()
	r.extender, _ = blocks.(Extender)
	r.byRID = make([]atomic.Pointer[State], blocks.BlockCount())
	r.air = blocks.AirRuntimeID()
	r.airState.rid, r.airState.known = r.air, true
	if int(r.air) < len(r.byRID) {
		r.byRID[r.air].Store(r.airState)
	}
	r.placeholder = r.air
	if rid, ok := blocks.StateToRuntimeID(placeholderName, map[string]any{}); ok {
		r.placeholder = rid
	}
	return r
}

// Blocks returns the block registry the Registry was made for, or nil.
func (r *Registry) Blocks() world.BlockRegistry { return r.blocks }

// Air returns the state of air.
func (r *Registry) Air() *State { return r.airState }

// ByRuntimeID returns the state with a runtime ID.
func (r *Registry) ByRuntimeID(rid uint32) (*State, error) {
	if int(rid) < len(r.byRID) {
		if s := r.byRID[rid].Load(); s != nil {
			return s, nil
		}
	} else {
		r.mu.RLock()
		s := r.extra[rid]
		r.mu.RUnlock()
		if s != nil {
			return s, nil
		}
	}
	if r.blocks == nil {
		return nil, fmt.Errorf("pile: no block registry")
	}
	name, props, ok := r.blocks.RuntimeIDToState(rid)
	if !ok {
		// Storing air instead would lose the block without a word.
		return nil, fmt.Errorf("pile: block runtime ID %d is not in the registry", rid)
	}
	enc, err := encodeState(name, props)
	if err != nil {
		return nil, err
	}
	s := &State{Name: name, Properties: normalProperties(props), enc: enc, Version: writeBlockVersion, rid: rid, known: true}
	if int(rid) >= len(r.byRID) {
		// See Extender: the state is carried over, but the server does not know
		// it.
		s.known = false
		r.mu.Lock()
		defer r.mu.Unlock()
		if prev := r.extra[rid]; prev != nil {
			return prev, nil
		}
		r.extra[rid] = s
		return s, nil
	}
	// A registry may number one state twice. Both numbers then share the state
	// that the registry itself gives for the name.
	if first, ok := r.blocks.StateToRuntimeID(name, props); ok && first != rid && int(first) < len(r.byRID) {
		if n, p, ok := r.blocks.RuntimeIDToState(first); ok && n == name {
			if e, err := encodeState(n, p); err == nil && e == enc {
				if fs, err := r.ByRuntimeID(first); err == nil {
					s = fs
				}
			}
		}
	}
	if !r.byRID[rid].CompareAndSwap(nil, s) {
		s = r.byRID[rid].Load()
	}
	return s, nil
}

func normalProperties(props map[string]any) map[string]any {
	if len(props) == 0 {
		return nil
	}
	out := make(map[string]any, len(props))
	for k, v := range props {
		out[k] = normalProperty(v)
	}
	return out
}

// State returns the state with a name and properties, as written at a Minecraft
// version; 0 is the current one. An older state is updated to the current
// version if the registry then has it. If it does not, the state is kept as it
// is, so that a server that knows it can still read it.
func (r *Registry) State(name string, props map[string]any, version int32) (*State, error) {
	if version == 0 {
		version = writeBlockVersion
	}
	enc, err := encodeState(name, props)
	if err != nil {
		return nil, err
	}
	return r.state([]byte(enc), version, func() (string, map[string]any) { return name, normalProperties(props) }).state, nil
}

// StateOf is State, and also reports whether the state has to be derived from the
// blocks around it, see Chunk.LegacyStates.
func (r *Registry) StateOf(name string, props map[string]any, version int32) (s *State, derive bool, err error) {
	enc, err := encodeState(name, props)
	if err != nil {
		return nil, false, err
	}
	x := r.state([]byte(enc), version, func() (string, map[string]any) { return name, normalProperties(props) })
	return x.state, x.derive, nil
}

// state returns the state with an encoding, calling parse only for one it has
// not seen before.
func (r *Registry) state(enc []byte, version int32, parse func() (string, map[string]any)) resolved {
	var kb [256]byte
	key := append(binary.LittleEndian.AppendUint32(kb[:0], uint32(version)), enc...)
	r.mu.RLock()
	s := r.raw[string(key)]
	r.mu.RUnlock()
	if s.state != nil {
		return s
	}
	name, props := parse()
	s = r.resolve(name, props, version)
	if s.state == nil {
		s.state = &State{Name: name, Properties: props, Version: version, enc: string(enc)}
		if name == airName && len(props) == 0 {
			s.state = r.airState
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if prev := r.raw[string(key)]; prev.state != nil {
		return prev
	}
	if len(r.raw) >= maxCachedStates || r.rawSize > maxCachedBytes {
		r.raw, r.rawSize = map[string]resolved{}, 0
	}
	r.rawSize += len(key)
	r.raw[string(key)] = s
	return s
}

// cloneProperties returns a copy that can be changed, also of nil.
func cloneProperties(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+4)
	maps.Copy(out, m)
	return out
}

// resolve updates a state to the current version and looks it up. There is no state in
// the result if the registry does not have it.
func (r *Registry) resolve(name string, props map[string]any, version int32) resolved {
	if r.blocks == nil {
		return resolved{}
	}
	result := func(s *State, more bool) resolved {
		if more && s != nil {
			b, _ := r.blocks.BlockByRuntimeID(s.rid)
			_, more = b.(world.StateDeriver)
		}
		return resolved{s, more && s != nil}
	}
	if version >= writeBlockVersion {
		// The upgrader must not see it: it changes some current states too, such
		// as red mushroom blocks to stems.
		if s, filled := r.lookup(name, cloneProperties(props)); s != nil {
			return result(s, filled)
		}
	}
	if version >= exactVersion {
		// It also changes states of exactly the version that a change came with,
		// although they are new already. Those of pile always are.
		version++
	}
	// The upgrader edits the map it is given.
	up := blockupgrader.Upgrade(blockupgrader.BlockState{Name: name, Properties: cloneProperties(props), Version: version})
	more := len(up.Properties) > len(props)
	s, filled := r.lookup(up.Name, up.Properties)
	return result(s, more || filled)
}

// lookup returns the state of the registry with a name and properties, or nil, and
// whether it added some. It may change want.
func (r *Registry) lookup(name string, want map[string]any) (_ *State, filled bool) {
	if want == nil {
		want = map[string]any{}
	}
	// A property newer than the saved state takes its default, as in the game.
	defaults, _ := r.blocks.DefaultProperties(name)
	for k, v := range defaults {
		if _, ok := want[k]; !ok {
			want[k] = v
			filled = true
		}
	}
	rid, ok := r.blocks.StateToRuntimeID(name, want)
	if !ok || int(rid) >= len(r.byRID) {
		return nil, false
	}
	// Dragonfly answers an unknown state with the block's default state and
	// reports success. Check the answer, or an unknown stair would be saved
	// turned around instead of being kept.
	got, props, ok := r.blocks.RuntimeIDToState(rid)
	if !ok || got != name || !sameProperties(want, props) {
		return nil, false
	}
	s, err := r.ByRuntimeID(rid)
	if err != nil {
		return nil, false
	}
	return s, filled
}

// sameProperties reports whether two property maps name one state.
func sameProperties(a, b map[string]any) bool {
	return maps.EqualFunc(a, b, func(x, y any) bool { return normalProperty(x) == normalProperty(y) })
}

// Biome returns the biome with a name. A name without a namespace gets
// minecraft's.
func (r *Registry) Biome(name string) *Biome {
	if !strings.Contains(name, ":") {
		name = "minecraft:" + name
	}
	r.biomeMu.RLock()
	b := r.biomes[name]
	r.biomeMu.RUnlock()
	if b != nil {
		if b.known {
			return b
		}
		// It may have been registered since.
		if _, ok := lookupBiome(name); !ok {
			return b
		}
	}
	b = &Biome{Name: name}
	if wb, ok := lookupBiome(name); ok {
		b.id, b.known = uint32(wb.EncodeBiome()), true
	}
	r.biomeMu.Lock()
	defer r.biomeMu.Unlock()
	if prev := r.biomes[name]; prev != nil && prev.known == b.known {
		return prev
	}
	if len(r.biomes) >= maxCachedStates || r.biomeSize > maxCachedBytes {
		r.biomes, r.biomeSize = map[string]*Biome{}, 0
	}
	r.biomeSize += len(name)
	r.biomes[name] = b
	return b
}

// unknownBiomes is the namespace of biomes of which only the number is known.
const unknownBiomes = "unknown:"

// UnknownBiomeID returns the number of a biome that was not registered when it
// was stored, and so has no name of its own.
func UnknownBiomeID(name string) (uint32, bool) {
	s, ok := strings.CutPrefix(name, unknownBiomes)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 32)
	return uint32(n), err == nil
}

// biomeForID returns the biome with a numeric ID.
func (r *Registry) biomeForID(id uint32) *Biome {
	r.biomeMu.RLock()
	b := r.biomeByID[id]
	r.biomeMu.RUnlock()
	if b != nil {
		return b
	}
	wb, ok := world.BiomeByID(int(id))
	if !ok {
		// Not remembered as a number: the biome may still be registered.
		return r.Biome(unknownBiomes + strconv.FormatUint(uint64(id), 10))
	}
	b = r.Biome(wb.String())
	if !b.known || b.id != id {
		// Two biomes with one name: keep the number this chunk uses.
		b = &Biome{Name: b.Name, id: id, known: true}
	}
	r.biomeMu.Lock()
	r.biomeByID[id] = b
	r.biomeMu.Unlock()
	return b
}

// biomeID returns the numeric ID a biome loads as.
func (r *Registry) biomeID(b *Biome) (uint32, error) {
	switch {
	case b.known:
		return b.id, nil
	case r.extender != nil:
		return r.extender.UnknownBiome(b.Name)
	}
	return r.plainsID(), nil
}

func (r *Registry) plainsID() uint32 {
	if r.plains.known {
		return r.plains.id
	}
	return 1
}

// lookupBiome finds a registered biome. Dragonfly names vanilla biomes without
// a namespace.
func lookupBiome(name string) (world.Biome, bool) {
	if b, ok := world.BiomeByName(name); ok {
		return b, true
	}
	if rest, ok := strings.CutPrefix(name, "minecraft:"); ok {
		return world.BiomeByName(rest)
	}
	return nil, false
}

// runtimeID returns the runtime ID a state loads as.
func (r *Registry) runtimeID(s *State) uint32 {
	switch {
	case s.known:
		return s.rid
	case s.Name == "":
		return r.air
	case r.extender != nil:
		up := blockupgrader.Upgrade(blockupgrader.BlockState{Name: s.Name, Properties: cloneProperties(s.Properties), Version: s.Version})
		return r.extender.UnknownState(up.Name, up.Properties)
	}
	return r.placeholder
}

// writeBlockPalette writes states with their versions relative to the version
// of the group.
func writeBlockPalette(w *writer, pal []*State) {
	w.uvarint(uint64(len(pal)))
	overrides := 0
	for _, s := range pal {
		if s.Name == "" {
			w.str("")
			w.uvarint(0)
		} else {
			w.raw([]byte(s.enc))
		}
		if s.overridden() {
			overrides++
		}
	}
	w.uvarint(uint64(overrides))
	prev := 0
	for i, s := range pal {
		if s.overridden() {
			w.uvarint(uint64(i - prev))
			w.i32(s.Version)
			prev = i
		}
	}
}

// overridden reports whether a state is stored with a version of its own.
func (s *State) overridden() bool {
	return s.Name != "" && !s.IsAir() && s.Version != writeBlockVersion
}

// readBlockPalette reads the states of a group written at a version. If any has to be
// derived, derive tells which.
func readBlockPalette(r *reader, reg *Registry, version int32, structure bool, b *budget) (pal []*State, derive []bool, err error) {
	n, err := r.count(maxPalette, "block palette")
	if err != nil {
		return nil, nil, err
	}
	if n > r.remaining()/2 {
		return nil, nil, corruptf("block palette of %d entries does not fit", n)
	}
	if err := b.charge(int64(n) * stateCost); err != nil {
		return nil, nil, err
	}
	encs := make([][]byte, n)
	for i := range encs {
		at := r.off
		if err := skipState(r); err != nil {
			return nil, nil, err
		}
		encs[i] = r.b[at:r.off]
	}
	versions := map[int]int32{}
	overrides, err := r.count(uint64(n), "block version override")
	if err != nil {
		return nil, nil, err
	}
	at := uint64(0)
	for i := range overrides {
		d, err := r.uvarint()
		if err != nil {
			return nil, nil, err
		}
		if i > 0 && d == 0 || d >= uint64(n) || at+d >= uint64(n) {
			return nil, nil, corruptf("block version override out of order")
		}
		at += d
		v, err := r.u32()
		if err != nil {
			return nil, nil, err
		}
		if v == 0 || int32(v) == version {
			return nil, nil, corruptf("block version override %d changes nothing", int32(v))
		}
		versions[int(at)] = int32(v)
	}
	pal = make([]*State, n)
	seen := make(map[string]struct{}, n)
	for i, enc := range encs {
		v, own := versions[i]
		key := string(enc)
		if own {
			key += "@" + strconv.Itoa(int(v))
		} else {
			v = version
		}
		if _, dup := seen[key]; dup {
			return nil, nil, corruptf("block palette holds an entry twice")
		}
		seen[key] = struct{}{}
		if enc[0] == 0 { // an empty name
			if !structure || len(enc) != 2 || enc[1] != 0 || own {
				return nil, nil, corruptf("block state without a name")
			}
			pal[i] = Nothing
			continue
		}
		s := reg.state(enc, v, func() (string, map[string]any) { return parseState(enc) })
		if s.derive {
			if derive == nil {
				derive = make([]bool, n)
			}
			derive[i] = true
		}
		pal[i] = s.state
	}
	return pal, derive, nil
}

// skipState checks one encoded state and moves past it.
func skipState(r *reader) error {
	if _, err := r.strBytes(); err != nil {
		return err
	}
	n, err := r.count(maxProperties, "block property")
	if err != nil {
		return err
	}
	var prev []byte
	for i := range n {
		key, err := r.strBytes()
		if err != nil {
			return err
		}
		if i > 0 && slices.Compare(prev, key) >= 0 {
			return corruptf("block properties are out of order")
		}
		prev = key
		t, err := r.u8()
		if err != nil {
			return err
		}
		switch t {
		case propByte:
			_, err = r.take(1)
		case propInt:
			_, err = r.take(4)
		case propString:
			_, err = r.strBytes()
		default:
			err = corruptf("block property of type %d", t)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// parseState reads a state that skipState accepted.
func parseState(enc []byte) (string, map[string]any) {
	r := &reader{b: enc}
	name, _ := r.str()
	n, _ := r.uvarint()
	if n == 0 {
		return name, nil
	}
	props := make(map[string]any, n)
	for range n {
		k, _ := r.str()
		switch t, _ := r.u8(); t {
		case propByte:
			props[k], _ = r.u8()
		case propInt:
			v, _ := r.u32()
			props[k] = int32(v)
		case propString:
			props[k], _ = r.str()
		}
	}
	return name, props
}

// readBiomePalette reads the biomes of a group.
func readBiomePalette(r *reader, reg *Registry) ([]*Biome, error) {
	n, err := r.count(maxBiomes, "biome palette")
	if err != nil {
		return nil, err
	}
	pal := make([]*Biome, n)
	for i := range pal {
		name, err := r.str()
		if err != nil {
			return nil, err
		}
		if !strings.Contains(name, ":") {
			return nil, corruptf("biome name %q has no namespace", name)
		}
		for _, b := range pal[:i] {
			if b.Name == name {
				return nil, corruptf("biome palette holds %q twice", name)
			}
		}
		pal[i] = reg.Biome(name)
	}
	return pal, nil
}

// compareStates orders states that are used equally often.
func compareStates(a, b *State) int {
	if c := strings.Compare(a.enc, b.enc); c != 0 {
		return c
	}
	return cmp.Compare(a.Version, b.Version)
}
