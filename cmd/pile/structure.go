package main

import (
	"errors"
	"fmt"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/oriumgames/pile"
	"github.com/oriumgames/pile/format"
	"os"
)

func cmdExtract(c *call) error {
	lowest := c.String("min", "", "one corner: x,y,z")
	highest := c.String("max", "", "the opposite corner, which is included: x,y,z")
	dim := c.String("dim", format.Overworld, "the dimension to extract from")
	skipAir := c.Bool("skip-air", false, "store air as nothing, so that a paste leaves what is there")
	if err := c.parse(2, 2); err != nil {
		return err
	}
	if *lowest == "" || *highest == "" {
		return usageError{"extract needs --min and --max"}
	}
	a, err := parsePos(*lowest)
	if err != nil {
		return err
	}
	b, err := parsePos(*highest)
	if err != nil {
		return err
	}
	for i := range a {
		a[i], b[i] = min(a[i], b[i]), max(a[i], b[i])
	}
	p, err := c.read(c.path[0])
	if err != nil {
		return err
	}
	defer p.Close()
	d, err := dimension(p, *dim)
	if err != nil {
		return err
	}
	opts := c.structureOptions()
	if *skipAir {
		opts = append(opts, pile.SkipAir())
	}
	s, err := d.Extract(a, b, opts...)
	if err != nil {
		return err
	}
	if st, err := os.Stat(c.path[1]); err == nil && st.Size() > 0 {
		// It may replace a structure, but nothing else.
		if _, err := pile.LoadStructure(c.path[1], c.structureOptions()...); err != nil {
			return fmt.Errorf("%s exists and is not a structure, so it is not replaced", c.path[1])
		}
	}
	if err := s.Save(c.path[1]); err != nil {
		return err
	}
	size := s.Dimensions()
	printf("extracted %d x %d x %d blocks and %s: %s\n", size[0], size[1], size[2], plural(len(s.AllMarkers()), "marker"), c.path[1])
	return nil
}

func cmdPaste(c *call) error {
	where := c.String("at", "", "where to paste: x,y,z")
	dim := c.String("dim", format.Overworld, "the dimension to paste into")
	skipAir := c.Bool("skip-air", false, "leave what is there where the structure has air")
	if err := c.parse(2, 2); err != nil {
		return err
	}
	if *where == "" {
		return usageError{"paste needs --at"}
	}
	at, err := parsePos(*where)
	if err != nil {
		return err
	}
	opts := c.structureOptions()
	if *skipAir {
		opts = append(opts, pile.SkipAir())
	}
	s, err := pile.LoadStructure(c.path[0], opts...)
	if err != nil {
		return err
	}
	p, err := c.open(c.path[1], pile.ManualSave())
	if err != nil {
		return err
	}
	defer p.Discard() // if something fails, not half a structure
	d := p.Dimension(*dim)
	if err := d.Paste(s, at); err != nil {
		return err
	}
	size, base := s.Dimensions(), at.Add(s.Origin())
	corner, err := d.Chunk(int32(base[0]>>4), int32(base[2]>>4))
	if err != nil && !errors.Is(err, pile.ErrNotFound) {
		return err
	}
	if err == nil {
		lowest, highest := corner.MinSection<<4, (corner.MinSection+corner.Sections)<<4-1
		switch {
		case base[1] > highest || base[1]+size[1]-1 < lowest:
			return fmt.Errorf("nothing of the structure is between Y %d and %d, where the world has blocks", lowest, highest)
		case base[1] < lowest:
			printf("cut off below: the lowest %d layers of the structure\n", lowest-base[1])
		}
		if top := base[1] + size[1] - 1; top > highest {
			printf("cut off above: the highest %d layers of the structure\n", top-highest)
		}
	}
	if err := p.Close(); err != nil {
		return err
	}
	printf("pasted %d x %d x %d blocks into %s\n", size[0], size[1], size[2], c.path[1])
	return nil
}

func cmdOrigin(c *call) error {
	set := c.String("set", "", "offset from the position it is pasted at to its lowest corner: x,y,z")
	zero := c.Bool("zero", false, "paste it by its lowest corner")
	center := c.Bool("center", false, "paste it by the middle of its lowest layer")
	if err := c.parse(1, 1); err != nil {
		return err
	}
	s, err := pile.LoadStructure(c.path[0], c.structureOptions()...)
	if err != nil {
		return err
	}
	var o cube.Pos
	switch size := s.Dimensions(); {
	case *set != "" && !*zero && !*center:
		if o, err = parsePos(*set); err != nil {
			return err
		}
	case *zero && *set == "" && !*center:
	case *center && *set == "" && !*zero:
		o = cube.Pos{-size[0] / 2, 0, -size[2] / 2}
	default:
		return usageError{"origin needs one of --set, --zero and --center"}
	}
	old := s.Origin()
	if err := s.SetOrigin(o); err != nil {
		return err
	}
	if err := s.Save(c.path[0]); err != nil {
		return err
	}
	printf("origin %d,%d,%d, before %d,%d,%d\n", o[0], o[1], o[2], old[0], old[1], old[2])
	return nil
}
