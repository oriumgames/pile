package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"

	"github.com/cespare/xxhash/v2"
	"github.com/oriumgames/pile"
	"github.com/oriumgames/pile/format"
)

// chunkKey names a chunk of a world.
type chunkKey struct {
	dim  string
	x, z int32
}

// compare calls f for every chunk that is not the same in both worlds. a or b is
// nil if the chunk is only in the other.
func compare(from, to *pile.Provider, f func(k chunkKey, a, b *format.Chunk) error) error {
	dims := from.Dimensions()
	for _, name := range to.Dimensions() {
		if !slices.Contains(dims, name) {
			dims = append(dims, name)
		}
	}
	for _, name := range dims {
		old, now := from.Dimension(name), to.Dimension(name)
		for a, err := range old.Chunks() {
			if err != nil {
				return err
			}
			b, err := now.Chunk(a.X, a.Z)
			if errors.Is(err, pile.ErrNotFound) {
				b = nil
			} else if err != nil {
				return err
			}
			if b == nil || !a.Equal(b) {
				if err := f(chunkKey{name, a.X, a.Z}, a, b); err != nil {
					return err
				}
			}
		}
		has := map[[2]int32]bool{}
		for _, pos := range old.Positions() {
			has[pos] = true
		}
		for _, pos := range now.Positions() {
			if has[pos] {
				continue
			}
			b, err := now.Chunk(pos[0], pos[1])
			if err != nil {
				return err
			}
			if err := f(chunkKey{name, pos[0], pos[1]}, nil, b); err != nil {
				return err
			}
		}
	}
	return nil
}

// changedBlocks counts the positions with another block.
func changedBlocks(a, b *format.Chunk, reg *format.Registry) int {
	type section struct{ y, layers int }
	var sections []section
	for _, c := range []*format.Chunk{a, b} {
		for _, s := range c.Blocks.Storages {
			i := slices.IndexFunc(sections, func(o section) bool { return o.y == s.Section })
			if i < 0 {
				sections, i = append(sections, section{y: s.Section}), len(sections)
			}
			sections[i].layers = max(sections[i].layers, int(s.Layer)+1)
		}
	}
	n := 0
	for _, s := range sections {
		for at := range format.SectionSize {
			x, z, y := uint8(at>>8), uint8(at>>4&15), s.y<<4|at&15
			for layer := range uint8(s.layers) {
				if !a.Block(x, y, z, layer, reg).Same(b.Block(x, y, z, layer, reg)) {
					n++
					break
				}
			}
		}
	}
	return n
}

func cmdDiff(c *call) error {
	if err := c.parse(2, 2); err != nil {
		return err
	}
	from, err := c.read(c.path[0])
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := c.read(c.path[1])
	if err != nil {
		return err
	}
	defer to.Close()
	same := true
	report := func(f string, args ...any) {
		same = false
		printf(f+"\n", args...)
	}
	a, b := reflect.ValueOf(settingsOf(from.Settings())), reflect.ValueOf(settingsOf(to.Settings()))
	for i := range a.NumField() {
		if x, y := a.Field(i).Interface(), b.Field(i).Interface(); x != y {
			report("setting %s: %v, before %v", a.Type().Field(i).Tag.Get("json"), y, x)
		}
	}
	if !bytes.Equal(from.UserData(), to.UserData()) {
		report("user data: %d bytes, before %d", len(to.UserData()), len(from.UserData()))
	}
	if err := diffMarkers(from.AllMarkers(), to.AllMarkers(), report); err != nil {
		return err
	}
	var added, removed, changed int
	if err := compare(from, to, func(k chunkKey, a, b *format.Chunk) error {
		switch {
		case a == nil:
			added++
			report("new chunk (%d,%d) %s", k.x, k.z, k.dim)
		case b == nil:
			removed++
			report("deleted chunk (%d,%d) %s", k.x, k.z, k.dim)
		default:
			changed++
			report("changed chunk (%d,%d) %s: %s", k.x, k.z, k.dim, plural(changedBlocks(a, b, from.Registry()), "block"))
		}
		return nil
	}); err != nil {
		return err
	}
	if same {
		printf("no difference\n")
		return nil
	}
	if added+removed+changed > 0 {
		printf("%s new, %d deleted, %d changed\n", plural(added, "chunk"), removed, changed)
	}
	return errNo
}

// diffMarkers reports the markers that were added, deleted or changed. Markers
// with the same name are told apart by their order.
func diffMarkers(from, to []pile.Marker, report func(f string, args ...any)) error {
	byName := func(markers []pile.Marker) (names []string, values map[string][]string, _ error) {
		values = map[string][]string{}
		for _, m := range markers {
			v, err := json.Marshal(valueJSON{m.Value})
			if err != nil {
				return nil, nil, err
			}
			name := label(m)
			if len(values[name]) == 0 {
				names = append(names, name)
			}
			values[name] = append(values[name], string(v))
		}
		return names, values, nil
	}
	names, old, err := byName(from)
	if err != nil {
		return err
	}
	more, now, err := byName(to)
	if err != nil {
		return err
	}
	for _, name := range more {
		if len(old[name]) == 0 {
			names = append(names, name)
		}
	}
	for _, name := range names {
		// Markers at both ends that did not change say nothing.
		a, b := old[name], now[name]
		for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
			a, b = a[1:], b[1:]
		}
		for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
			a, b = a[:len(a)-1], b[:len(b)-1]
		}
		for i := range max(len(a), len(b)) {
			switch {
			case i >= len(a):
				report("new marker %s: %s", name, b[i])
			case i >= len(b):
				report("deleted marker %s: %s", name, a[i])
			case a[i] != b[i]:
				report("marker %s: %s, before %s", name, b[i], a[i])
			}
		}
	}
	return nil
}

// A patch file holds, with all numbers in little-endian order:
//
//	"PILP", uint16 version, uint32 length of the header, the header as JSON,
//	uint64 xxHash64 of all of that, and a world file with the changed chunks and
//	the settings, markers and user data of the new world.
const (
	patchMagic   = "PILP"
	patchVersion = 3
)

type patchHeader struct {
	// Before and After are the hashes of the two worlds, in hexadecimal.
	Before string `json:"before"`
	After  string `json:"after"`
	// Deleted lists the chunks to delete of each dimension.
	Deleted map[string][][2]int32 `json:"deleted,omitempty"`
}

func hashText(p *pile.Provider) (string, error) {
	h, err := p.Hash()
	return fmt.Sprintf("%016x", h), err
}

func cmdPatch(c *call) error {
	out := c.String("o", "", "the patch file to write")
	if err := c.parse(2, 2); err != nil {
		return err
	}
	if *out == "" {
		return usageError{"patch needs -o"}
	}
	from, err := c.read(c.path[0])
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := c.read(c.path[1])
	if err != nil {
		return err
	}
	defer to.Close()
	changes := pile.NewMemory(pile.Compression(pile.CompressionBest))
	if err := dataOf(to).apply(changes, worldData{}); err != nil {
		return err
	}
	head := patchHeader{Deleted: map[string][][2]int32{}}
	stored, deleted := 0, 0
	if err := compare(from, to, func(k chunkKey, _, b *format.Chunk) error {
		if b == nil {
			deleted++
			head.Deleted[k.dim] = append(head.Deleted[k.dim], [2]int32{k.x, k.z})
			return nil
		}
		stored++
		return changes.Dimension(k.dim).StoreChunk(b)
	}); err != nil {
		return err
	}
	if head.Before, err = hashText(from); err != nil {
		return err
	}
	if head.After, err = hashText(to); err != nil {
		return err
	}
	world, err := changes.Bytes()
	if err != nil {
		return err
	}
	text, err := json.Marshal(head)
	if err != nil {
		return err
	}
	b := binary.LittleEndian.AppendUint16([]byte(patchMagic), patchVersion)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(text)))
	b = append(b, text...)
	b = binary.LittleEndian.AppendUint64(b, xxhash.Sum64(b))
	b = append(b, world...)
	if err := writeOutput(*out, b); err != nil {
		return err
	}
	printf("%s to store, %d to delete, %d bytes: %s\n", plural(stored, "chunk"), deleted, len(b), *out)
	return nil
}

func readPatch(b []byte) (h patchHeader, world []byte, err error) {
	const start = len(patchMagic) + 6
	if len(b) < start || string(b[:len(patchMagic)]) != patchMagic {
		return h, nil, errors.New("this is not a patch")
	}
	if v := binary.LittleEndian.Uint16(b[len(patchMagic):]); v != patchVersion {
		return h, nil, fmt.Errorf("the patch has version %d, but this program reads version %d; make it again", v, patchVersion)
	}
	end := start + int(binary.LittleEndian.Uint32(b[start-4:]))
	if end > len(b)-8 || xxhash.Sum64(b[:end]) != binary.LittleEndian.Uint64(b[end:]) {
		return h, nil, errors.New("the patch is damaged")
	}
	return h, b[end+8:], json.Unmarshal(b[start:end], &h)
}

func cmdApply(c *call) error {
	force := c.Bool("force", false, "apply it even if the world is not the one the patch was made from")
	noBackup := c.Bool("no-backup", false, "do not keep the world as snapshot pre-apply")
	if err := c.parse(2, 2); err != nil {
		return err
	}
	b, err := os.ReadFile(c.path[1])
	if err != nil {
		return err
	}
	head, data, err := readPatch(b)
	if err != nil {
		return fmt.Errorf("%s: %w", c.path[1], err)
	}
	changes, err := pile.OpenBytes(data, c.options(pile.ReadOnly())...)
	if err != nil {
		return fmt.Errorf("%s: %w", c.path[1], err)
	}
	// Check before change takes a snapshot, which would replace an earlier one.
	p, err := c.read(c.path[0])
	if err != nil {
		return err
	}
	now, err := hashText(p)
	if err := errors.Join(err, p.Close()); err != nil {
		return err
	}
	switch {
	case now == head.After && head.After != head.Before:
		printf("the world already has these changes\n")
		return nil
	case now != head.Before && !*force:
		return errors.New("the patch was made from another state of the world; use --force to apply it anyway")
	}
	return c.change("pre-apply", false, *noBackup, func(p *pile.Provider) (int, error) {
		for name, list := range head.Deleted {
			for _, pos := range list {
				if err := p.Dimension(name).DeleteChunk(pos[0], pos[1]); err != nil {
					return 0, err
				}
			}
		}
		if err := eachChunk(changes, nil, func(dim string, ch *format.Chunk) error {
			return p.Dimension(dim).StoreChunk(ch)
		}); err != nil {
			return 0, err
		}
		if err := dataOf(changes).apply(p, worldData{}); err != nil {
			return 0, err
		}
		after, err := hashText(p)
		if err == nil && after != head.After && now == head.Before {
			err = errors.New("the result is not what the patch describes; the world stays as it was")
		}
		return 1, err
	})
}
