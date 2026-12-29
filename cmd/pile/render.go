package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"image/png"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile"
	"github.com/oriumgames/pile/format"
)

// maxImage is the largest width and height of an image.
const maxImage = 8192

func cmdRender(c *call) error {
	out := c.String("o", "map.png", "the image to write")
	dim := c.String("dim", format.Overworld, "the dimension to draw")
	background := c.String("bg", "", "color of empty places: #rrggbb; without it they are transparent")
	within := c.String("bounds", "", "draw only the chunks that touch x1,z1,x2,z2")
	noMarkers := c.Bool("no-markers", false, "leave out the markers")
	if err := c.parse(1, 1); err != nil {
		return err
	}
	var bg color.RGBA
	if *background != "" {
		var err error
		if bg, err = parseHexColor(*background); err != nil {
			return err
		}
	}
	box, err := parseArea(*within)
	if err != nil {
		return err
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
	// Empty chunks can lie far away, so the size of the image depends on those
	// that have blocks.
	var drawn []world.ChunkPos
	for ch, err := range d.Chunks() {
		if err != nil {
			return err
		}
		if len(ch.Blocks.Storages) > 0 && box.touches(ch.X, ch.Z) {
			drawn = append(drawn, world.ChunkPos{ch.X, ch.Z})
		}
	}
	if len(drawn) == 0 {
		return errors.New("there are no blocks to draw")
	}
	img := newPicture(drawn)
	if img == nil {
		return tooLargeError(drawn)
	}
	if *background != "" {
		for i := 0; i < len(img.Pix); i += 4 {
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = bg.R, bg.G, bg.B, 255
		}
	}
	for _, pos := range drawn {
		ch, err := d.Chunk(pos[0], pos[1])
		if err != nil {
			return err
		}
		img.chunk(ch, p.Registry())
	}
	names := map[string]color.RGBA{}
	if !*noMarkers {
		for _, m := range d.AllMarkers() {
			col := markerColor(m.Name)
			if img.marker(m.Value, col) {
				names[m.Name] = col
			}
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		return err
	}
	if err := writeOutput(*out, b.Bytes()); err != nil {
		return err
	}
	size := img.Bounds().Size()
	printf("%d x %d blocks: %s\n", size.X, size.Y, *out)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		col := names[name]
		printf("  #%02x%02x%02x  %s\n", col.R, col.G, col.B, name)
	}
	return nil
}

// picture is a map with one pixel for each column of blocks.
type picture struct {
	*image.RGBA
	x, z int // the block at the first pixel
}

// newPicture returns an image that has space for some chunks, or nil if it would
// be too large.
func newPicture(chunks []world.ChunkPos) *picture {
	b := boxOf(chunks)
	if b.x2-b.x1 >= maxImage || b.z2-b.z1 >= maxImage {
		return nil
	}
	return &picture{image.NewRGBA(image.Rect(0, 0, b.x2-b.x1+1, b.z2-b.z1+1)), b.x1, b.z1}
}

// chunk draws the highest block of every column. Higher ones are brighter.
func (img *picture) chunk(ch *format.Chunk, reg *format.Registry) {
	bottom, height := int(ch.MinSection)<<4, float64(int(ch.Sections)<<4)
	colors := map[*format.State]color.RGBA{}
	for i := range 256 {
		x, z := uint8(i>>4), uint8(i&15)
		for _, s := range slices.Backward(ch.Blocks.Storages) {
			if s.Layer != 0 {
				continue
			}
			y := s.Section<<4 + 15
			for ; y >= s.Section<<4 && ch.Block(x, y, z, 0, reg).IsAir(); y-- {
			}
			if y < s.Section<<4 {
				continue
			}
			state := ch.Block(x, y, z, 0, reg)
			col, ok := colors[state]
			if !ok {
				col = blockColor(state.Name, state.Properties)
				colors[state] = col
			}
			img.SetRGBA(int(ch.X)<<4+int(x)-img.x, int(ch.Z)<<4+int(z)-img.z, shade(col, 0.55+0.55*float64(y-bottom)/height))
			break
		}
	}
}

// marker draws all places in the value of a marker and reports whether there are
// any. Positions in a list are the points of a path.
func (img *picture) marker(v any, col color.RGBA) (found bool) {
	switch v := v.(type) {
	case []any:
		var last any
		for _, e := range v {
			found = img.marker(e, col) || found
			if a, ok := point(last); ok {
				if b, ok := point(e); ok {
					img.line(a, b, col)
				}
			}
			last = e
		}
	case map[string]any:
		for _, e := range v {
			found = img.marker(e, col) || found
		}
	case pile.Box:
		a, c := [2]float64{float64(v.Min[0]), float64(v.Min[2])}, [2]float64{float64(v.Max[0]), float64(v.Max[2])}
		b, d := [2]float64{c[0], a[1]}, [2]float64{a[0], c[1]}
		img.line(a, b, col)
		img.line(b, c, col)
		img.line(c, d, col)
		img.line(d, a, col)
		return true
	default:
		at, ok := point(v)
		if ok {
			img.line([2]float64{at[0] - 2, at[1]}, [2]float64{at[0] + 2, at[1]}, col)
			img.line([2]float64{at[0], at[1] - 2}, [2]float64{at[0], at[1] + 2}, col)
		}
		return ok
	}
	return found
}

func point(v any) ([2]float64, bool) {
	switch v := v.(type) {
	case pile.Pos:
		return [2]float64{v[0], v[2]}, true
	case pile.Block:
		return [2]float64{float64(v[0]), float64(v[2])}, true
	}
	return [2]float64{}, false
}

// line draws the part of a line that is in the image.
func (img *picture) line(a, b [2]float64, col color.RGBA) {
	size := img.Bounds().Size()
	low, high := 0.0, 1.0
	for i, edge := range [2][2]float64{{float64(img.x), float64(img.x + size.X)}, {float64(img.z), float64(img.z + size.Y)}} {
		d := b[i] - a[i]
		if d == 0 {
			if a[i] < edge[0] || a[i] >= edge[1] {
				return
			}
			continue
		}
		t0, t1 := (edge[0]-a[i])/d, (edge[1]-a[i])/d
		low, high = max(low, min(t0, t1)), min(high, max(t0, t1))
	}
	if low > high {
		return
	}
	dx, dz := b[0]-a[0], b[1]-a[1]
	steps := math.Ceil(max(math.Abs(dx), math.Abs(dz)) * (high - low))
	for i := 0.0; i <= steps; i++ {
		t := low + (high-low)*i/max(steps, 1)
		img.SetRGBA(int(math.Floor(a[0]+dx*t))-img.x, int(math.Floor(a[1]+dz*t))-img.z, col)
	}
}

// markerColor returns a bright color for a name.
func markerColor(name string) color.RGBA {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	sum := h.Sum32()
	c := [3]uint8{255, uint8(sum >> 8), 0}
	i := sum % 6
	order := [6][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}[i]
	return color.RGBA{c[order[0]], c[order[1]], c[order[2]], 255}
}

// dyeColors maps the 16 Bedrock "color" state property values to display
// colors ("silver" is Bedrock's light gray).
var dyeColors = map[string]color.RGBA{
	"white":      {249, 255, 254, 255},
	"orange":     {249, 128, 29, 255},
	"magenta":    {199, 78, 189, 255},
	"light_blue": {58, 179, 218, 255},
	"yellow":     {254, 216, 61, 255},
	"lime":       {128, 199, 31, 255},
	"pink":       {243, 139, 170, 255},
	"gray":       {71, 79, 82, 255},
	"silver":     {157, 157, 151, 255},
	"light_gray": {157, 157, 151, 255},
	"cyan":       {22, 156, 156, 255},
	"purple":     {137, 50, 184, 255},
	"blue":       {60, 68, 170, 255},
	"brown":      {131, 84, 50, 255},
	"green":      {94, 124, 22, 255},
	"red":        {176, 46, 38, 255},
	"black":      {29, 29, 33, 255},
}

// blockColor picks a display color for a block: the dye color when the state
// has a "color" property, a curated color for common families, and a hash of
// the name otherwise.
func blockColor(name string, props map[string]any) color.RGBA {
	n := strings.TrimPrefix(name, "minecraft:")
	if cv, ok := props["color"].(string); ok {
		if c, ok := dyeColors[cv]; ok {
			if strings.Contains(n, "terracotta") || strings.Contains(n, "stained_hardened_clay") {
				return shade(c, 0.75) // terracotta variants are muted
			}
			return c
		}
	}
	// Newer flattened names carry the color in the identifier, e.g. red_wool.
	for dye, c := range dyeColors {
		if strings.HasPrefix(n, dye+"_") {
			if strings.Contains(n, "terracotta") {
				return shade(c, 0.75)
			}
			return c
		}
	}
	for _, e := range []struct {
		sub string
		c   color.RGBA
	}{
		{"water", color.RGBA{63, 118, 228, 255}},
		{"lava", color.RGBA{234, 105, 23, 255}},
		{"grass_block", color.RGBA{121, 176, 76, 255}},
		{"grass", color.RGBA{121, 176, 76, 255}},
		{"leaves", color.RGBA{58, 121, 39, 255}},
		{"snow", color.RGBA{243, 246, 251, 255}},
		{"ice", color.RGBA{160, 200, 255, 255}},
		{"sandstone", color.RGBA{219, 207, 163, 255}},
		{"sand", color.RGBA{229, 217, 173, 255}},
		{"gravel", color.RGBA{136, 130, 127, 255}},
		{"dirt", color.RGBA{134, 96, 67, 255}},
		{"podzol", color.RGBA{106, 76, 45, 255}},
		{"mycelium", color.RGBA{122, 103, 108, 255}},
		{"planks", color.RGBA{162, 130, 78, 255}},
		{"log", color.RGBA{109, 85, 50, 255}},
		{"wood", color.RGBA{109, 85, 50, 255}},
		{"deepslate", color.RGBA{80, 80, 82, 255}},
		{"bedrock", color.RGBA{60, 60, 60, 255}},
		{"obsidian", color.RGBA{21, 18, 30, 255}},
		{"netherrack", color.RGBA{110, 53, 51, 255}},
		{"end_stone", color.RGBA{221, 223, 165, 255}},
		{"stone", color.RGBA{126, 126, 126, 255}},
		{"cobble", color.RGBA{110, 110, 110, 255}},
		{"andesite", color.RGBA{132, 135, 132, 255}},
		{"diorite", color.RGBA{188, 188, 188, 255}},
		{"granite", color.RGBA{149, 103, 86, 255}},
		{"terracotta", color.RGBA{152, 94, 68, 255}},
		{"concrete", color.RGBA{155, 155, 155, 255}},
		{"glass", color.RGBA{200, 230, 240, 255}},
		{"wool", color.RGBA{222, 222, 222, 255}},
		{"quartz", color.RGBA{235, 229, 222, 255}},
		{"brick", color.RGBA{150, 97, 83, 255}},
	} {
		if strings.Contains(n, e.sub) {
			return e.c
		}
	}
	// Deterministic fallback: hash the name into a muted color.
	hs := fnv.New32a()
	_, _ = hs.Write([]byte(n))
	v := hs.Sum32()
	return color.RGBA{
		R: uint8(96 + v%128),
		G: uint8(96 + (v>>8)%128),
		B: uint8(96 + (v>>16)%128),
		A: 255,
	}
}

// parseHexColor parses "#rrggbb".
func parseHexColor(s string) (color.RGBA, error) {
	s = strings.TrimPrefix(s, "#")
	if len(s) != 6 {
		return color.RGBA{}, fmt.Errorf("invalid color %q, want #rrggbb", s)
	}
	var r, g, b uint8
	if _, err := fmt.Sscanf(s, "%02x%02x%02x", &r, &g, &b); err != nil {
		return color.RGBA{}, fmt.Errorf("invalid color %q: %w", s, err)
	}
	return color.RGBA{R: r, G: g, B: b, A: 255}, nil
}

// shade scales a color's brightness by f (clamped).
func shade(c color.RGBA, f float64) color.RGBA {
	cl := func(v float64) uint8 {
		if v > 255 {
			return 255
		}
		if v < 0 {
			return 0
		}
		return uint8(v)
	}
	return color.RGBA{R: cl(float64(c.R) * f), G: cl(float64(c.G) * f), B: cl(float64(c.B) * f), A: 255}
}

// box is an area with some of the chunks.
type box struct {
	area
	chunks int
}

func boxOf(chunks []world.ChunkPos) box {
	b := box{area{math.MaxInt, math.MaxInt, math.MinInt, math.MinInt}, len(chunks)}
	for _, c := range chunks {
		x, z := int(c[0])<<4, int(c[1])<<4
		b.x1, b.z1, b.x2, b.z2 = min(b.x1, x), min(b.z1, z), max(b.x2, x+15), max(b.z2, z+15)
	}
	return b
}

// tooLargeError lists the areas that have blocks, to choose --bounds from.
func tooLargeError(chunks []world.ChunkPos) error {
	all := boxOf(chunks)
	var b strings.Builder
	fmt.Fprintf(&b, "%d x %d blocks are too many for one image, at most %d x %d; use --bounds", all.x2-all.x1+1, all.z2-all.z1+1, maxImage, maxImage)
	if boxes := clusters(chunks); len(boxes) > 1 {
		b.WriteString(". Areas with blocks:")
		for i, x := range boxes {
			if i == 12 {
				fmt.Fprintf(&b, "\n  and %d more", len(boxes)-i)
				break
			}
			fmt.Fprintf(&b, "\n  --bounds %-28s %s", x.area, plural(x.chunks, "chunk"))
		}
	}
	return errors.New(b.String())
}

// clusters groups chunks that lie near each other, largest group first. It cuts
// at wide gaps along Z and then along X, so two groups that overlap in both
// directions count as one.
func clusters(chunks []world.ChunkPos) []box {
	var out []box
	for _, band := range splitAtGaps(chunks, 1) {
		for _, group := range splitAtGaps(band, 0) {
			out = append(out, boxOf(group))
		}
	}
	slices.SortStableFunc(out, func(a, b box) int { return cmp.Compare(b.chunks, a.chunks) })
	return out
}

func splitAtGaps(chunks []world.ChunkPos, axis int) (out [][]world.ChunkPos) {
	const gap = 32 // chunks
	chunks = slices.Clone(chunks)
	slices.SortStableFunc(chunks, func(a, b world.ChunkPos) int { return cmp.Compare(a[axis], b[axis]) })
	start := 0
	for i := 1; i <= len(chunks); i++ {
		if i == len(chunks) || int(chunks[i][axis])-int(chunks[i-1][axis]) > gap {
			out = append(out, chunks[start:i])
			start = i
		}
	}
	return out
}
