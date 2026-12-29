package main

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/oriumgames/pile"
	"github.com/oriumgames/pile/format"
)

func cmdMove(c *call) error {
	by := c.String("by", "", "move by x,y,z")
	spawnTo := c.String("spawn-to", "", "move so that the spawn ends up at x,y,z")
	center := c.Bool("center", false, "move the middle of the map to about 0,0, by whole chunks")
	clip := c.Bool("clip", false, "allow blocks above and below the world to be cut off")
	keep := c.Bool("keep-user-data", false, "move a world with user data, which stays as it is")
	dryRun := c.Bool("dry-run", false, "only tell what would happen")
	noBackup := c.Bool("no-backup", false, "do not keep the world as snapshot pre-move")
	if err := c.parse(1, 1); err != nil {
		return err
	}
	given := 0
	for _, b := range []bool{*by != "", *spawnTo != "", *center} {
		if b {
			given++
		}
	}
	if given != 1 {
		return usageError{"move needs one of --by, --spawn-to and --center"}
	}
	path := c.path[0]
	var offset cube.Pos
	var err error
	if *by != "" {
		if offset, err = parsePos(*by); err != nil {
			return err
		}
	} else {
		p, err := c.read(path)
		if err != nil {
			return err
		}
		offset, err = offsetFor(p, *spawnTo)
		if err := errors.Join(err, p.Close()); err != nil {
			return err
		}
	}
	if offset == (cube.Pos{}) {
		printf("the world is already there\n")
		return nil
	}
	o := pile.MoveOptions{Offset: offset, Clip: *clip, KeepUserData: *keep, DryRun: *dryRun, Snapshot: "pre-move"}
	if *noBackup {
		o.Snapshot = ""
	}
	r, err := pile.MoveWorld(path, o, c.options()...)
	switch {
	case errors.Is(err, pile.ErrWouldClip):
		return fmt.Errorf("this would cut off %s; use --clip to allow it", clipped(r))
	case errors.Is(err, pile.ErrUnmovableUserData):
		return errors.New("the world has user data; if it holds positions, they would be wrong after the move\n" +
			"use --keep-user-data to move the rest, or keep positions in markers, which move along")
	case err != nil:
		return err
	}
	verb := "moved"
	if *dryRun {
		verb = "would move"
	}
	printf("%s everything by %d,%d,%d: %s, %s\n", verb, offset[0], offset[1], offset[2], plural(r.Chunks, "chunk"), plural(r.Markers, "marker"))
	if r.Clipped() > 0 {
		printf("cut off: %s\n", clipped(r))
	}
	if !*dryRun && !*noBackup {
		printf("the state before is snapshot pre-move\n")
	}
	return nil
}

func clipped(r *pile.MoveReport) string {
	return fmt.Sprintf("%s, %s, %s and %s", plural(r.ClippedBlocks, "block"), plural(r.ClippedBlockEntities, "block entity"),
		plural(r.ClippedEntities, "entity"), plural(r.ClippedUpdates, "scheduled update"))
}

// offsetFor returns how far to move a world to bring its spawn to a position, or
// if that is empty, the middle of its first dimension to about 0, 0.
func offsetFor(p *pile.Provider, spawnTo string) (cube.Pos, error) {
	if spawnTo != "" {
		to, err := parsePos(spawnTo)
		if err != nil {
			return cube.Pos{}, err
		}
		return to.Sub(p.Settings().Spawn), nil
	}
	dims := p.Dimensions()
	if len(dims) == 0 {
		return cube.Pos{}, errors.New("the world has no chunks")
	}
	lo, hi, ok, err := bounds(p.Dimension(dims[0]))
	if err == nil && !ok {
		err = fmt.Errorf("the world has no blocks in %s", dims[0])
	}
	return cube.Pos{-toChunk((lo[0] + hi[0]) >> 1), 0, -toChunk((lo[2] + hi[2]) >> 1)}, err
}

// toChunk rounds to the nearest multiple of 16. A world that moves by whole
// chunks keeps its exact chunks.
func toChunk(v int) int { return (v + 8) >> 4 << 4 }

func cmdPrune(c *call) error {
	within := c.String("bounds", "", "delete chunks that lie completely outside of x1,z1,x2,z2")
	empty := c.Bool("empty", false, "delete chunks that hold nothing; a server with a generator fills them")
	dryRun := c.Bool("dry-run", false, "only tell what would happen")
	noBackup := c.Bool("no-backup", false, "do not keep the world as snapshot pre-prune")
	if err := c.parse(1, 1); err != nil {
		return err
	}
	if *within == "" && !*empty {
		return usageError{"prune needs --bounds or --empty"}
	}
	keep, err := parseArea(*within)
	if err != nil {
		return err
	}
	return c.change("pre-prune", *dryRun, *noBackup, func(p *pile.Provider) (int, error) {
		n, left := 0, 0
		for _, name := range p.Dimensions() {
			d := p.Dimension(name)
			var gone [][2]int32
			if *empty {
				for ch, err := range d.Chunks() {
					if err != nil {
						return 0, err
					}
					if ch.Empty() || !keep.touches(ch.X, ch.Z) {
						gone = append(gone, [2]int32{ch.X, ch.Z})
					}
				}
			} else {
				for _, pos := range d.Positions() {
					if !keep.touches(pos[0], pos[1]) {
						gone = append(gone, pos)
					}
				}
			}
			left += d.Count() - len(gone)
			for _, pos := range gone {
				if err := d.DeleteChunk(pos[0], pos[1]); err != nil {
					return 0, err
				}
			}
			n += len(gone)
		}
		if n > 0 && left == 0 {
			return 0, errors.New("this would delete every chunk")
		}
		printf("%s to delete, %d stay\n", plural(n, "chunk"), left)
		return n, nil
	})
}

// change runs f on a world and saves the result, unless f fails or reports that
// it changed nothing.
func (c *call) change(snapshot string, dryRun, noBackup bool, f func(p *pile.Provider) (int, error)) error {
	path := c.path[0]
	p, err := c.open(path, pile.ManualSave())
	if err != nil {
		return err
	}
	defer p.Discard() // if something fails
	switch n, err := f(p); {
	case err != nil:
		return err
	case n == 0:
		printf("nothing changed\n")
		return nil
	case dryRun:
		return nil
	}
	if !noBackup {
		if err := c.snapshot(snapshot); err != nil {
			return err
		}
	}
	if err := p.Close(); err != nil {
		return err
	}
	c.changed(snapshot, noBackup)
	return nil
}

// snapshot keeps the world as it is on disk. Commands call it only when they are
// about to save, because it replaces the snapshot of the command before.
func (c *call) snapshot(name string) error {
	return pile.KeepSnapshot(c.path[0], name)
}

func (c *call) changed(snapshot string, noBackup bool) {
	printf("changed %s\n", c.path[0])
	if !noBackup {
		printf("the state before is snapshot %s\n", snapshot)
	}
}

func cmdCompact(c *call) error {
	if err := c.parse(1, 1); err != nil {
		return err
	}
	path := c.path[0]
	before, err := os.Stat(path)
	if err != nil {
		return err
	}
	err = pile.Rewrite(path, "", func(from, to *pile.Provider) error {
		return eachChunk(from, nil, func(dim string, ch *format.Chunk) error { return to.Dimension(dim).StoreChunk(ch) })
	}, c.options(pile.Compression(pile.CompressionBest))...)
	if err != nil {
		return err
	}
	after, err := os.Stat(path)
	if err != nil {
		return err
	}
	printf("%d bytes, before %d\n", after.Size(), before.Size())
	return nil
}

func cmdReplace(c *call) error {
	from := c.String("from", "", "the block to replace: minecraft:oak_log, or with properties, minecraft:oak_log[pillar_axis=y]")
	unknown := c.Bool("unknown", false, "replace all blocks that this version does not know")
	to := c.String("to", "minecraft:air", "the block to put there")
	dryRun := c.Bool("dry-run", false, "only tell what would happen")
	noBackup := c.Bool("no-backup", false, "do not keep the world as snapshot pre-replace")
	if err := c.parse(1, 1); err != nil {
		return err
	}
	if (*from != "") == *unknown {
		return usageError{"replace needs either --from or --unknown"}
	}
	snapshot := "pre-replace"
	if *noBackup {
		snapshot = ""
	}
	// Every chunk may change, too many to hold in memory. So write a new file.
	err := pile.Rewrite(c.path[0], snapshot, func(old, p *pile.Provider) error {
		state, err := findState(p.Registry(), *to)
		if err != nil {
			return err
		}
		wanted := func(s *format.State) bool { return !s.Known() }
		if *from != "" {
			name, props, err := parseState(*from)
			if err != nil {
				return err
			}
			wanted = func(s *format.State) bool { return s.Name == name && matches(s.Properties, props) }
		}
		counts := map[string]int{}
		if err := eachChunk(old, nil, func(dim string, ch *format.Chunk) error {
			changed, err := replaceBlocks(ch, wanted, state, p.Registry(), counts)
			switch {
			case err != nil || *dryRun:
				return err
			case changed != nil:
				ch = changed
			}
			return p.Dimension(dim).StoreChunk(ch)
		}); err != nil {
			return err
		}
		total := 0
		for _, k := range slices.SortedFunc(maps.Keys(counts), func(a, b string) int {
			return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(a, b))
		}) {
			printf("%8d  %s\n", counts[k], k)
			total += counts[k]
		}
		if total == 0 {
			return errNothing
		}
		printf("%s to replace by %s\n", plural(total, "block"), state)
		if *dryRun {
			return errDryRun
		}
		return nil
	}, c.options()...)
	switch {
	case errors.Is(err, errNothing):
		printf("nothing changed\n")
		return nil
	case errors.Is(err, errDryRun):
		return nil
	case err != nil:
		return err
	}
	c.changed("pre-replace", *noBackup)
	return nil
}

// Reasons for leaving a world as it is.
var (
	errNothing = errors.New("nothing changed")
	errDryRun  = errors.New("dry run")
)

// replaceBlocks returns a copy of a chunk with some blocks replaced, or nil if it
// has none of them.
func replaceBlocks(ch *format.Chunk, wanted func(*format.State) bool, to *format.State, reg *format.Registry, counts map[string]int) (*format.Chunk, error) {
	old := map[*format.State]bool{}
	for _, s := range ch.States() {
		if s != to && !s.Same(to) && wanted(s) {
			old[s] = true
		}
	}
	if len(old) == 0 {
		return nil, nil
	}
	e, err := format.Edit(ch, false, reg)
	if err != nil {
		return nil, err
	}
	for _, storage := range ch.Blocks.Storages {
		for at := range format.SectionSize {
			x, z, y := uint8(at>>8), uint8(at>>4&15), storage.Section<<4|at&15
			s := e.Block(x, y, z, storage.Layer)
			if !old[s] {
				continue
			}
			counts[s.String()]++
			with := to
			if storage.Layer > 0 && !strings.HasSuffix(to.Name, "water") {
				with = reg.Air() // only water can be in the same place as another block
			}
			e.SetBlock(x, y, z, storage.Layer, with)
			if storage.Layer == 0 {
				e.SetBlockEntity(x, y, z, nil) // it belongs to the old block
			}
		}
	}
	return e.Chunk()
}

// parseState parses name[property=value,...].
func parseState(s string) (string, map[string]string, error) {
	name, list, ok := strings.Cut(s, "[")
	props := map[string]string{}
	if ok {
		if list, ok = strings.CutSuffix(list, "]"); !ok {
			return "", nil, usageError{fmt.Sprintf("%q has no closing bracket", s)}
		}
		for kv := range strings.SplitSeq(list, ",") {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return "", nil, usageError{fmt.Sprintf("%q: %q is not of the form property=value", s, kv)}
			}
			props[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	if !strings.Contains(name, ":") {
		name = "minecraft:" + name
	}
	return name, props, nil
}

// matches reports whether a block has all the wanted properties.
func matches(have map[string]any, want map[string]string) bool {
	for k, v := range want {
		h, ok := have[k]
		if !ok || propertyText(h) != propertyText(v) {
			return false
		}
	}
	return true
}

// propertyText returns the text of a property. Bedrock stores bools as 0 and 1,
// and people write either.
func propertyText(v any) string {
	switch s := fmt.Sprint(v); s {
	case "false":
		return "0"
	case "true":
		return "1"
	default:
		return s
	}
}

// findState returns the one state of a registry that a text describes.
func findState(reg *format.Registry, s string) (*format.State, error) {
	name, props, err := parseState(s)
	if err != nil {
		return nil, err
	}
	var found []uint32
	values := map[string][]string{}
	blocks := reg.Blocks()
	for rid := range uint32(blocks.BlockCount()) {
		n, have, ok := blocks.RuntimeIDToState(rid)
		if !ok || n != name || !matches(have, props) {
			continue
		}
		found = append(found, rid)
		for k, v := range have {
			if t := fmt.Sprint(v); !slices.Contains(values[k], t) {
				values[k] = append(values[k], t)
			}
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("there is no block %s", s)
	case 1:
		return reg.ByRuntimeID(found[0])
	}
	var open []string
	for _, k := range slices.Sorted(maps.Keys(values)) {
		if len(values[k]) > 1 {
			open = append(open, k+" ("+strings.Join(values[k], ", ")+")")
		}
	}
	return nil, fmt.Errorf("%s can be %d blocks; add %s in brackets, as in name[property=value]", s, len(found), strings.Join(open, ", "))
}
