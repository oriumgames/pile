package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/oriumgames/pile"
	"github.com/oriumgames/pile/format"
)

func (c *call) options(more ...pile.Option) []pile.Option {
	return append(more, pile.MaxDecodedBytes(c.max))
}

func (c *call) structureOptions(more ...pile.StructureOption) []pile.StructureOption {
	return append(more, pile.StructureMaxDecodedBytes(c.max))
}

// open opens a world that must exist: pile.Open would start a new one, which
// hides a mistyped path.
func (c *call) open(path string, opts ...pile.Option) (*pile.Provider, error) {
	if _, err := os.Stat(path); err != nil {
		// Open knows more about old worlds.
		if _, err := pile.Open(path, pile.ReadOnly()); err != nil {
			return nil, err
		}
	}
	return pile.Open(path, c.options(opts...)...)
}

// read opens a world to look at it.
func (c *call) read(path string) (*pile.Provider, error) { return c.open(path, pile.ReadOnly()) }

// readAny opens a file that may be a world or a structure. One of the results is
// nil.
func (c *call) readAny(path string) (*pile.Provider, *pile.Structure, error) {
	p, err := c.read(path)
	if errors.Is(err, pile.ErrWrongKind) {
		s, err := pile.LoadStructure(path, c.structureOptions()...)
		return nil, s, err
	}
	return p, nil, err
}

// newFile reports a file that exists where one is to be made.
func newFile(path string) error {
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(err, fmt.Errorf("%s already exists", path))
	}
	return nil
}

// parsePos parses "x,y,z".
func parsePos(s string) (cube.Pos, error) {
	n, err := parseInts(s, 3)
	if err != nil {
		return cube.Pos{}, err
	}
	return cube.Pos{n[0], n[1], n[2]}, nil
}

func parseInts(s string, n int) ([]int, error) {
	parts := strings.Split(s, ",")
	if len(parts) != n {
		return nil, usageError{fmt.Sprintf("%q is not %d numbers separated by commas", s, n)}
	}
	out := make([]int, n)
	for i, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return nil, usageError{fmt.Sprintf("%q: %q is not a whole number", s, p)}
		}
		out[i] = v
	}
	return out, nil
}

// area is a range of blocks along X and Z, both ends included.
type area struct{ x1, z1, x2, z2 int }

var everything = area{math.MinInt, math.MinInt, math.MaxInt, math.MaxInt}

func parseArea(s string) (area, error) {
	if s == "" {
		return everything, nil
	}
	n, err := parseInts(s, 4)
	if err != nil {
		return area{}, err
	}
	return area{min(n[0], n[2]), min(n[1], n[3]), max(n[0], n[2]), max(n[1], n[3])}, nil
}

// touches reports whether any block of a chunk is in the area.
func (a area) touches(x, z int32) bool {
	bx, bz := int(x)<<4, int(z)<<4
	return bx <= a.x2 && bx+15 >= a.x1 && bz <= a.z2 && bz+15 >= a.z1
}

func (a area) String() string { return fmt.Sprintf("%d,%d,%d,%d", a.x1, a.z1, a.x2, a.z2) }

// dimension returns the dimension with a name, which must have chunks.
func dimension(p *pile.Provider, name string) (*pile.Dimension, error) {
	if d := p.Dimension(name); d.Count() > 0 {
		return d, nil
	}
	return nil, fmt.Errorf("the world has no chunks in %s; it has some in: %s", name, strings.Join(p.Dimensions(), ", "))
}

// bounds returns the lowest and highest corner of all sections with blocks.
func bounds(d *pile.Dimension) (lo, hi cube.Pos, ok bool, err error) {
	lo, hi = cube.Pos{math.MaxInt, math.MaxInt, math.MaxInt}, cube.Pos{math.MinInt, math.MinInt, math.MinInt}
	for c, err := range d.Chunks() {
		if err != nil {
			return lo, hi, false, err
		}
		for _, s := range c.Blocks.Storages {
			at := cube.Pos{int(c.X) << 4, s.Section << 4, int(c.Z) << 4}
			for i, v := range at {
				lo[i], hi[i] = min(lo[i], v), max(hi[i], v+15)
			}
			ok = true
		}
	}
	return lo, hi, ok, nil
}

// eachChunk calls f for all chunks of a file.
func eachChunk(p *pile.Provider, s *pile.Structure, f func(dimension string, c *format.Chunk) error) error {
	if s != nil {
		for _, c := range s.Chunks() {
			if err := f("", c); err != nil {
				return err
			}
		}
		return nil
	}
	for _, name := range p.Dimensions() {
		for c, err := range p.Dimension(name).Chunks() {
			if err != nil {
				return err
			}
			if err := f(name, c); err != nil {
				return err
			}
		}
	}
	return nil
}

// plural returns "1 chunk" or "2 chunks".
func plural(n int, what string) string {
	switch {
	case n == 1:
		return "1 " + what
	case strings.HasSuffix(what, "y"):
		return fmt.Sprintf("%d %sies", n, strings.TrimSuffix(what, "y"))
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func printf(f string, args ...any) { fmt.Fprintf(stdout, f, args...) }

// writeOutput writes a file that is not a pile file. A mistyped -o must not destroy a
// world.
func writeOutput(path string, b []byte) error {
	if f, err := os.Open(path); err == nil {
		start := make([]byte, 4)
		_, _ = io.ReadFull(f, start)
		_ = f.Close()
		if string(start) == "PILE" {
			return fmt.Errorf("%s is a world or structure and is not replaced", path)
		}
	}
	return os.WriteFile(path, b, 0o644)
}
