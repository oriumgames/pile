package format

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/cespare/xxhash/v2"
)

// World is everything in a file that is not part of a chunk.
type World struct {
	// Settings and Clock are used only by worlds.
	Settings Settings
	Clock    Clock
	// UserData belongs to the program that uses the world.
	UserData []byte
	Markers  []Marker
	// Structure is set in structures and nil in worlds.
	Structure *StructureInfo
	// Extra holds parts written by a newer version of pile. They are kept
	// when the world is saved again.
	Extra []Part
}

// Settings are the settings of a world. Zero is not a useful value for all of
// them.
type Settings struct {
	Name               string
	Spawn              [3]int32
	TimeCycle          bool
	WeatherCycle       bool
	RequiredSleepTicks int64
	// GameMode and Difficulty are dragonfly's numbers.
	GameMode   int32
	Difficulty int32
	TickRange  int32
}

// Clock is the time and weather of a world. It changes on every tick, so it does
// not count as content: see World.Hash.
type Clock struct {
	Time        int64
	Tick        int64
	RainTime    int64
	ThunderTime int64
	Raining     bool
	Thundering  bool
}

// StructureInfo is the size of a structure in blocks, and the offset from the
// position it is pasted at to its lowest corner.
type StructureInfo struct {
	Size   [3]int32
	Origin [3]int32
}

// Marker is a named place, or anything else about a map that a program wants to
// find by name. Markers are ordered, and any number may share a name.
type Marker struct {
	Name string
	// Dimension is the name of the dimension the marker's positions are in. It
	// is empty in structures.
	Dimension string
	// Value holds the data; see Pos for what it may consist of.
	Value any
}

// Part is a part of the world data that this version of pile does not know.
type Part struct {
	Type int
	Data []byte
}

// Types of parts of the world data.
const (
	partSettings  = 1
	partClock     = 2
	partWorldData = 3
	partMarkers   = 4
	partStructure = 5
	partWorldMax  = 5
)

const (
	maxMarkers      = 1 << 20
	maxPartType     = 1 << 20
	maxStructureOff = 1 << 30
)

// EncodeWorld encodes the world data. It returns the stored bytes and whether
// they are compressed.
func EncodeWorld(w *World, c Compression) (stored []byte, compressed bool, err error) {
	defer encodeSlot()()
	body, err := encodeWorld(w, true)
	if err != nil {
		return nil, false, fmt.Errorf("pile: world data: %w", err)
	}
	check := func() error { // see checkGroup
		d, err := DecodeWorld(stored, compressed, w.Structure != nil, Limits{})
		if err != nil {
			return fmt.Errorf("pile: world data could not be read again after it was encoded: %w", err)
		}
		if again, err := encodeWorld(d, true); err != nil || !bytes.Equal(again, body) {
			return errors.Join(errors.New("pile: world data changed when it was encoded"), err)
		}
		return nil
	}
	if stored, compressed = c.compress(body, 0); check() != nil {
		stored, compressed = body, false
		if err := check(); err != nil {
			return nil, false, err
		}
	}
	return stored, compressed, nil
}

// Hash returns a number that is equal for equal world data. The clock does not
// count: a world in which only time passed has not changed.
func (w *World) Hash() (uint64, error) {
	body, err := encodeWorld(w, false)
	if err != nil {
		return 0, fmt.Errorf("pile: world data: %w", err)
	}
	return xxhash.Sum64(body), nil
}

func encodeWorld(w *World, clock bool) ([]byte, error) {
	out := &writer{}
	if w.Structure == nil {
		s := &writer{}
		if err := checkString(w.Settings.Name, "world name"); err != nil {
			return nil, err
		}
		s.str(w.Settings.Name)
		for _, v := range w.Settings.Spawn {
			s.svarint(int64(v))
		}
		s.u8(flags(w.Settings.TimeCycle, w.Settings.WeatherCycle))
		s.svarint(w.Settings.RequiredSleepTicks)
		s.svarint(int64(w.Settings.GameMode))
		s.svarint(int64(w.Settings.Difficulty))
		s.svarint(int64(w.Settings.TickRange))
		out.part(partSettings, s)
		if clock && w.Clock != (Clock{}) {
			s := &writer{}
			s.svarint(w.Clock.Time)
			s.svarint(w.Clock.Tick)
			s.svarint(w.Clock.RainTime)
			s.svarint(w.Clock.ThunderTime)
			s.u8(flags(w.Clock.Raining, w.Clock.Thundering))
			out.part(partClock, s)
		}
	}
	if err := checkBlob(w.UserData, "user data"); err != nil {
		return nil, err
	}
	out.part(partWorldData, &writer{b: w.UserData})
	if err := writeMarkers(out, w.Markers, w.Structure != nil); err != nil {
		return nil, err
	}
	if st := w.Structure; st != nil {
		if err := st.check(); err != nil {
			return nil, err
		}
		s := &writer{}
		for _, v := range st.Size {
			s.uvarint(uint64(v))
		}
		for _, v := range st.Origin {
			s.svarint(int64(v))
		}
		out.part(partStructure, s)
	}
	prev := partWorldMax
	for _, e := range w.Extra {
		if e.Type <= prev || e.Type > maxPartType {
			return nil, fmt.Errorf("part %d is out of order", e.Type)
		}
		prev = e.Type
		out.uvarint(uint64(e.Type) << 1)
		out.blob(e.Data)
	}
	if out.len() > maxWorldBody {
		return nil, fmt.Errorf("%d bytes, limit %d", out.len(), maxWorldBody)
	}
	return out.bytes(), nil
}

func flags(bits ...bool) (f uint8) {
	for i, b := range bits {
		if b {
			f |= 1 << i
		}
	}
	return f
}

func writeMarkers(out *writer, markers []Marker, structure bool) error {
	if len(markers) == 0 {
		return nil
	}
	if len(markers) > maxMarkers {
		return fmt.Errorf("%d markers, limit %d", len(markers), maxMarkers)
	}
	s := &writer{}
	s.uvarint(uint64(len(markers)))
	v := &valueWriter{w: s}
	for _, m := range markers {
		if err := checkString(m.Name, "marker name"); err != nil {
			return err
		}
		if err := checkString(m.Dimension, "dimension name"); err != nil {
			return err
		}
		if structure != (m.Dimension == "") {
			return fmt.Errorf("marker %q: markers of worlds, and only those, have a dimension", m.Name)
		}
		s.str(m.Name)
		if m.Dimension == Overworld {
			s.str("")
		} else {
			s.str(m.Dimension)
		}
		if err := v.value(m.Value, 0); err != nil {
			return fmt.Errorf("marker %q: %w", m.Name, err)
		}
	}
	out.part(partMarkers, s)
	return nil
}

func (s *StructureInfo) check() error {
	if s.Size[0] < 1 || s.Size[1] < 1 || s.Size[2] < 1 ||
		s.Size[0] > MaxStructureSide || s.Size[1] > MaxStructureHeight || s.Size[2] > MaxStructureSide {
		return fmt.Errorf("a structure of %dx%dx%d blocks: each side must be 1 to %d long, and the height at most %d",
			s.Size[0], s.Size[1], s.Size[2], MaxStructureSide, MaxStructureHeight)
	}
	for _, v := range s.Origin {
		if v < -maxStructureOff || v > maxStructureOff {
			return fmt.Errorf("structure origin %v is out of range", s.Origin)
		}
	}
	return nil
}

// Sections returns how many sections high the chunks of the structure are.
func (s *StructureInfo) Sections() int { return int(s.Size[1]+15) / 16 }

// DecodeWorld decodes the world data. structure tells what kind of file it comes
// from.
func DecodeWorld(stored []byte, compressed, structure bool, lim Limits) (*World, error) {
	b := lim.budget()
	body, err := decompress(stored, compressed, maxWorldBody, b)
	if err != nil {
		return nil, err
	}
	d := &worldDecoder{budget: b, structure: structure}
	r := &reader{b: body}
	if err := r.eachPart(partWorldMax, d.part, func(typ uint64, p []byte) error {
		if typ > maxPartType {
			return corruptf("a part of type %d", typ)
		}
		d.w.Extra = append(d.w.Extra, Part{Type: int(typ), Data: slices.Clone(p)})
		return b.charge(entryCost + int64(len(p)))
	}); err != nil {
		return nil, err
	}
	if structure && d.w.Structure == nil {
		return nil, corruptf("a structure without its size")
	}
	if !structure && !d.settings {
		return nil, corruptf("a world without settings")
	}
	return &d.w, nil
}

type worldDecoder struct {
	w         World
	budget    *budget
	structure bool
	settings  bool
}

func (d *worldDecoder) part(typ int, r *reader) (err error) {
	if d.structure && (typ == partSettings || typ == partClock) || !d.structure && typ == partStructure {
		return corruptf("part %d belongs to another kind of file", typ)
	}
	// ints reads numbers of the size of an int32.
	ints := func(out ...*int32) error {
		for _, p := range out {
			if *p, err = r.svarint32("a number"); err != nil {
				return err
			}
		}
		return nil
	}
	bits := func(out ...*bool) error {
		f, err := r.u8()
		if err != nil {
			return err
		}
		if f>>len(out) != 0 {
			return corruptf("unknown flags %#x", f)
		}
		for i, p := range out {
			*p = f>>i&1 != 0
		}
		return nil
	}
	switch typ {
	case partSettings:
		s := &d.w.Settings
		d.settings = true
		if s.Name, err = r.str(); err != nil {
			return err
		}
		if err := ints(&s.Spawn[0], &s.Spawn[1], &s.Spawn[2]); err != nil {
			return err
		}
		if err := bits(&s.TimeCycle, &s.WeatherCycle); err != nil {
			return err
		}
		if s.RequiredSleepTicks, err = r.svarint(); err != nil {
			return err
		}
		return ints(&s.GameMode, &s.Difficulty, &s.TickRange)
	case partClock:
		c := &d.w.Clock
		for _, p := range []*int64{&c.Time, &c.Tick, &c.RainTime, &c.ThunderTime} {
			if *p, err = r.svarint(); err != nil {
				return err
			}
		}
		return bits(&c.Raining, &c.Thundering)
	case partWorldData:
		p, err := r.take(r.remaining())
		if err != nil {
			return err
		}
		if len(p) > maxBlobLen {
			return corruptf("user data of %d bytes, limit %d", len(p), maxBlobLen)
		}
		d.w.UserData = slices.Clone(p)
		return d.budget.charge(int64(len(p)))
	case partMarkers:
		return d.markers(r)
	case partStructure:
		s := &StructureInfo{}
		for i := range s.Size {
			n, err := r.count(MaxStructureSide, "structure side")
			if err != nil {
				return err
			}
			s.Size[i] = int32(n)
		}
		if err := ints(&s.Origin[0], &s.Origin[1], &s.Origin[2]); err != nil {
			return err
		}
		if err := s.check(); err != nil {
			return corruptf("%v", err)
		}
		d.w.Structure = s
	}
	return nil
}

func (d *worldDecoder) markers(r *reader) error {
	n, err := r.count(maxMarkers, "marker")
	if err != nil {
		return err
	}
	if n > r.remaining()/3 {
		return corruptf("%d markers do not fit", n)
	}
	if err := d.budget.charge(int64(n) * entryCost); err != nil {
		return err
	}
	d.w.Markers = make([]Marker, n)
	v := &valueReader{r: r, budget: d.budget}
	for i := range d.w.Markers {
		m := &d.w.Markers[i]
		if m.Name, err = r.str(); err != nil {
			return err
		}
		if m.Dimension, err = r.str(); err != nil {
			return err
		}
		switch {
		case d.structure && m.Dimension != "":
			return corruptf("a marker of a structure with a dimension")
		case m.Dimension == Overworld:
			return corruptf("the overworld is written without its name")
		case m.Dimension == "" && !d.structure:
			m.Dimension = Overworld
		}
		if m.Value, err = v.value(0); err != nil {
			return err
		}
	}
	return nil
}

// CheckMarkers reports markers that cannot be stored. structure tells whether
// they belong to a structure.
func CheckMarkers(markers []Marker, structure bool) error {
	return writeMarkers(&writer{}, markers, structure)
}
