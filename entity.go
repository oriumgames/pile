package pile

import (
	"math"

	"github.com/oriumgames/pile/format"
)

// Entities, and a few block entities, hold positions in their data. The
// functions here change them when blocks move.

// entityPos returns the position in the data of an entity.
func entityPos(data map[string]any) (p [3]float64, ok bool) {
	switch pos := data["Pos"].(type) {
	case []any:
		if len(pos) != 3 {
			return p, false
		}
		for i, v := range pos {
			switch v := v.(type) {
			case float32:
				p[i] = float64(v)
			case float64:
				p[i] = v
			default:
				return p, false
			}
		}
	case []float32:
		if len(pos) != 3 {
			return p, false
		}
		for i, v := range pos {
			p[i] = float64(v)
		}
	default:
		return p, false
	}
	for _, v := range p {
		if math.IsNaN(v) || math.Abs(v) > maxCoord {
			return p, false
		}
	}
	return p, true
}

func setEntityPos(data map[string]any, p [3]float64) {
	data["Pos"] = []any{float32(p[0]), float32(p[1]), float32(p[2])}
}

// chunkOf returns the chunk an entity at p belongs to.
func chunkOf(p [3]float64) chunkPos {
	return chunkPos{int32(int(math.Floor(p[0])) >> 4), int32(int(math.Floor(p[2])) >> 4)}
}

// addEntity adds an entity to a chunk. If the chunk has one with the same ID, as
// when a structure is pasted twice, it gets another.
func addEntity(e *format.Editor, id int64, data map[string]any) {
	for hasEntity(e.Edited(), id) {
		id = otherID(id)
	}
	e.AddEntity(id, data)
}

func otherID(id int64) int64 { return id*6364136223846793005 + 1442695040888963407 }

func hasEntity(c *format.Chunk, id int64) bool {
	for _, e := range c.Entities {
		if e.ID == id {
			return true
		}
	}
	return false
}

// movePair changes the position of the other half in the data of a double chest,
// which Bedrock stores in full.
func movePair(data map[string]any, f func(x, z int) (int, int)) {
	x, ok1 := data["pairx"].(int32)
	z, ok2 := data["pairz"].(int32)
	if !ok1 || !ok2 {
		return
	}
	nx, nz := f(int(x), int(z))
	data["pairx"], data["pairz"] = int32(nx), int32(nz)
}

// editor returns an editor for a chunk of a world, or for a new one if c is nil.
func (p *Provider) editor(c *format.Chunk, pos chunkPos, minSection, sections int) (*format.Editor, error) {
	if c != nil {
		return format.Edit(c, false, p.reg)
	}
	return format.NewEditor(pos[0], pos[1], minSection, sections, p.reg), nil
}
