package main

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile"
	"github.com/oriumgames/pile/format"
)

func cmdInspect(c *call) error {
	if err := c.parse(1, 1); err != nil {
		return err
	}
	p, s, err := c.readAny(c.path[0])
	if err != nil {
		return err
	}
	st, err := os.Stat(c.path[0])
	if err != nil {
		return err
	}
	line := func(name, f string, args ...any) { printf("%-12s %s\n", name, fmt.Sprintf(f, args...)) }
	var markers []pile.Marker
	var user int
	if s != nil {
		d, o := s.Dimensions(), s.Origin()
		line("kind", "structure")
		line("size", "%d bytes", st.Size())
		line("blocks", "%d x %d x %d", d[0], d[1], d[2])
		line("origin", "%d,%d,%d", o[0], o[1], o[2])
		markers, user = s.AllMarkers(), len(s.UserData())
	} else {
		defer p.Close()
		line("kind", "world")
		line("size", "%d bytes", st.Size())
		for _, name := range p.Dimensions() {
			line("dimension", "%s: %s", name, plural(p.Dimension(name).Count(), "chunk"))
		}
		s := settingsOf(p.Settings())
		mode, _ := world.GameModeByID(s.GameMode)
		line("name", "%s", s.Name)
		line("spawn", "%d,%d,%d", s.Spawn[0], s.Spawn[1], s.Spawn[2])
		line("time", "%d, %s", s.Time, map[bool]string{true: "passing", false: "standing still"}[s.TimeCycle])
		line("game mode", "%s", strings.TrimPrefix(fmt.Sprintf("%T", mode), "world."))
		markers, user = p.AllMarkers(), len(p.UserData())
	}
	line("user data", "%d bytes", user)
	line("markers", "%d", len(markers))
	counts := map[string]int{}
	for _, m := range markers {
		counts[label(m)]++
	}
	for _, name := range slices.Sorted(maps.Keys(counts)) {
		line("", "%s: %d", name, counts[name])
	}
	return nil
}

// label names a marker with its dimension, unless that is the overworld.
func label(m pile.Marker) string {
	if m.Dimension == "" || m.Dimension == format.Overworld {
		return m.Name
	}
	return m.Name + " in " + m.Dimension
}

func cmdVerify(c *call) error {
	if err := c.parse(1, 1); err != nil {
		return err
	}
	r, err := pile.Verify(c.path[0], c.options()...)
	if err != nil {
		return err
	}
	printf("%s in %s, %d bytes", plural(r.Chunks, "chunk"), plural(r.Groups, "group"), r.Size)
	if r.Unused > 0 {
		printf(", %d of them no longer used", r.Unused)
	}
	printf("\n")
	if r.Recovered {
		printf("the last save was not finished; this is the state before it\n")
	}
	if len(r.Problems) == 0 {
		printf("no damage\n")
		return nil
	}
	for _, p := range r.Problems {
		printf("damaged: %v\n", p)
	}
	printf("%s cannot be read; `pile repair %s <new file>` may find earlier copies\n", plural(len(r.Damaged), "chunk"), c.path[0])
	return errNo
}

func cmdStats(c *call) error {
	if err := c.parse(1, 1); err != nil {
		return err
	}
	p, s, err := c.readAny(c.path[0])
	if err != nil {
		return err
	}
	if p != nil {
		defer p.Close()
	}
	var chunks, empty, sections, entities, blockEntities, updates int
	kinds := map[string]int{}
	if err := eachChunk(p, s, func(_ string, c *format.Chunk) error {
		chunks++
		if c.Empty() {
			empty++
		}
		sections += len(c.Blocks.Storages)
		entities += len(c.Entities)
		blockEntities += len(c.BlockEntities)
		updates += len(c.Updates)
		count := func(nbt []byte, what, key string) error {
			data, err := format.UnmarshalNBT(nbt)
			if name, ok := data[key].(string); ok {
				kinds[what+" "+name]++
			}
			return err
		}
		for _, e := range c.Entities {
			if err := count(e.NBT, "entity", "identifier"); err != nil {
				return err
			}
		}
		for _, e := range c.BlockEntities {
			if err := count(e.NBT, "block entity", "id"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	st, err := os.Stat(c.path[0])
	if err != nil {
		return err
	}
	line := func(name string, v any) { printf("%-24s %v\n", name, v) }
	line("bytes", st.Size())
	line("chunks", chunks)
	line("empty chunks", empty)
	if chunks > 0 {
		line("bytes per chunk", fmt.Sprintf("%.1f", float64(st.Size())/float64(chunks)))
	}
	line("sections with blocks", sections)
	line("scheduled updates", updates)
	line("entities", entities)
	line("block entities", blockEntities)
	for _, k := range slices.SortedFunc(maps.Keys(kinds), func(a, b string) int {
		return cmp.Or(cmp.Compare(kinds[b], kinds[a]), cmp.Compare(a, b))
	}) {
		line("  "+k, kinds[k])
	}
	return nil
}

// statesOf returns the block states of a file.
func statesOf(p *pile.Provider, s *pile.Structure) ([]*format.State, error) {
	if p != nil {
		return p.BlockStates()
	}
	found := map[string]*format.State{}
	for _, c := range s.Chunks() {
		for _, st := range c.States() {
			if st != format.Nothing {
				found[st.String()] = st
			}
		}
	}
	var out []*format.State
	for _, k := range slices.Sorted(maps.Keys(found)) {
		out = append(out, found[k])
	}
	return out, nil
}

// unknownStates returns the block states that this program does not know, but
// for those in allowed namespaces.
func unknownStates(p *pile.Provider, s *pile.Structure, allowed []string) ([]*format.State, error) {
	states, err := statesOf(p, s)
	return slices.DeleteFunc(states, func(s *format.State) bool {
		ns, _, _ := strings.Cut(s.Name, ":")
		return s.Known() || slices.Contains(allowed, ns)
	}), err
}

func cmdCheck(c *call) error {
	allow := c.String("allow", "", "namespaces of blocks to leave out, separated by commas")
	if err := c.parse(1, 1); err != nil {
		return err
	}
	p, s, err := c.readAny(c.path[0])
	if err != nil {
		return err
	}
	if p != nil {
		defer p.Close()
	}
	unknown, err := unknownStates(p, s, strings.Split(*allow, ","))
	if err != nil {
		return err
	}
	if len(unknown) == 0 {
		printf("all blocks are known\n")
		return nil
	}
	printf("%s not known; a server that does not have them either shows a placeholder:\n", plural(len(unknown), "block state"))
	for _, s := range unknown {
		printf("  %s, written at version %s\n", s, versionText(s.Version))
	}
	return errNo
}

func versionText(v int32) string {
	return fmt.Sprintf("%d.%d.%d.%d", v>>24&0xFF, v>>16&0xFF, v>>8&0xFF, v&0xFF)
}

func cmdBlocks(c *call) error {
	custom := c.Bool("custom", false, "leave out blocks of minecraft itself")
	quiet := c.Bool("quiet", false, "print only names")
	if err := c.parse(1, 1); err != nil {
		return err
	}
	var states []*format.State
	if pile.IsMCDB(c.path[0]) {
		var err error
		if states, err = pile.MCDBBlockStates(c.path[0]); err != nil {
			return err
		}
	} else {
		p, s, err := c.readAny(c.path[0])
		if err != nil {
			return err
		}
		if p != nil {
			defer p.Close()
		}
		if states, err = statesOf(p, s); err != nil {
			return err
		}
	}
	byName := map[string][]*format.State{}
	for _, s := range states {
		if !*custom || !strings.HasPrefix(s.Name, "minecraft:") {
			byName[s.Name] = append(byName[s.Name], s)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		if *quiet {
			printf("%s\n", name)
			continue
		}
		// A server that registers the block has to declare these.
		values := map[string][]string{}
		for _, s := range byName[name] {
			for k, v := range s.Properties {
				if t := fmt.Sprint(v); !slices.Contains(values[k], t) {
					values[k] = append(values[k], t)
				}
			}
		}
		line := fmt.Sprintf("%-44s %d", name, len(byName[name]))
		for _, k := range slices.Sorted(maps.Keys(values)) {
			slices.Sort(values[k])
			line += "  " + k + "=" + strings.Join(values[k], ",")
		}
		printf("%s\n", line)
	}
	return nil
}

func cmdHash(c *call) error {
	quiet := c.Bool("quiet", false, "print nothing; the exit status is 1 if the files differ")
	if err := c.parse(1, 1<<20); err != nil {
		return err
	}
	var first uint64
	same := true
	for i, path := range c.path {
		p, s, err := c.readAny(path)
		if err != nil {
			return err
		}
		var h uint64
		if s != nil {
			h, err = s.Hash()
		} else {
			h, err = p.Hash()
			err = errors.Join(err, p.Close())
		}
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if i == 0 {
			first = h
		}
		same = same && h == first
		if !*quiet {
			printf("%016x  %s\n", h, path)
		}
	}
	if !same {
		return errNo
	}
	return nil
}

func cmdVersion(c *call) error {
	if err := c.parse(0, 0); err != nil {
		return err
	}
	printf("pile       %s\n", moduleVersion("github.com/oriumgames/pile"))
	printf("format     %d\n", format.Version)
	printf("minecraft  %s\n", versionText(format.CurrentBlockVersion()))
	printf("dragonfly  %s\n", moduleVersion("github.com/df-mc/dragonfly"))
	return nil
}

// moduleVersion returns the version of a module this program was built with.
func moduleVersion(path string) string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	if bi.Main.Path == path && bi.Main.Version != "" {
		return bi.Main.Version
	}
	for _, dep := range bi.Deps {
		if dep.Path == path {
			if dep.Replace != nil {
				return dep.Replace.Version + " (replaced)"
			}
			return dep.Version
		}
	}
	return "unknown"
}
