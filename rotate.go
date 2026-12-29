package pile

import (
	"strings"

	"fmt"
	"slices"

	"github.com/oriumgames/pile/format"
)

// Rotate returns the structure turned clockwise, seen from above, by a number of
// quarter turns, with its blocks, entities and markers. The origin turns along,
// so a structure still turns around the position it is pasted at.
//
// The direction properties of blocks that are common in Bedrock are turned:
// those of stairs, logs, signs, doors, furnaces, chests, rails, walls and many more.
// Blocks with others keep their state.
func (s *Structure) Rotate(quarters int) (*Structure, error) {
	for range (quarters%4 + 4) % 4 {
		var err error
		if s, err = s.rotateOnce(); err != nil {
			return nil, fmt.Errorf("pile: rotate structure: %w", err)
		}
	}
	return s, nil
}

func (s *Structure) rotateOnce() (*Structure, error) {
	sizeX, sizeZ := int(s.info.Size[0]), int(s.info.Size[2])
	out := *s
	out.info.Size = [3]int32{s.info.Size[2], s.info.Size[1], s.info.Size[0]}
	// The block at the lowest corner afterwards is the one that had X 0 and the
	// highest Z.
	out.info.Origin = [3]int32{-(s.info.Origin[2] + s.info.Size[2] - 1), s.info.Origin[1], s.info.Origin[0]}
	out.chunks = make(map[chunkPos]*format.Chunk, len(s.chunks))
	out.markers = mapMarkers(s.markers, func(v any) any { return turnPlace(v, sizeZ) })
	out.user = slices.Clone(s.user)

	turned := map[*format.State]*format.State{s.reg.Air(): s.reg.Air(), format.Nothing: format.Nothing}
	turn := func(st *format.State) *format.State {
		n := turned[st]
		if n == nil {
			n = s.rotateState(st)
			turned[st] = n
		}
		return n
	}
	to := newEditors(out.edit)
	for _, c := range s.Chunks() {
		src, err := format.Edit(c, true, s.reg)
		if err != nil {
			return nil, err
		}
		ox, oz := int(c.X)<<4, int(c.Z)<<4
		for _, st := range c.Blocks.Storages {
			for x := ox; x < min(ox+16, sizeX); x++ {
				for z := oz; z < min(oz+16, sizeZ); z++ {
					nx, nz := sizeZ-1-z, x
					e, err := to.at(nx, nz)
					if err != nil {
						return nil, err
					}
					for y := st.Section << 4; y < min(st.Section<<4+16, int(s.info.Size[1])); y++ {
						e.SetBlock(uint8(nx&15), y, uint8(nz&15), st.Layer, turn(src.Block(uint8(x&15), y, uint8(z&15), st.Layer)))
					}
				}
			}
		}
		for _, be := range c.BlockEntities {
			data, err := format.UnmarshalNBT(be.NBT)
			if err != nil {
				return nil, err
			}
			movePair(data, func(x, z int) (int, int) { return sizeZ - 1 - z, x })
			if yaw, ok := data["Rotation"].(float32); ok { // a skull on the ground
				if yaw += 90; yaw >= 360 { // dragonfly expects 0 to 360 here
					yaw -= 360
				}
				data["Rotation"] = yaw
			}
			nx, nz := sizeZ-1-(oz|int(be.Z)), ox|int(be.X)
			if nx < 0 || nz >= sizeX {
				continue
			}
			e, err := to.at(nx, nz)
			if err != nil {
				return nil, err
			}
			e.SetBlockEntity(uint8(nx&15), int(be.Y), uint8(nz&15), data)
		}
		for _, en := range c.Entities {
			data, err := format.UnmarshalNBT(en.NBT)
			if err != nil {
				return nil, err
			}
			nx, nz := sizeZ-1-oz, ox
			if p, ok := entityPos(data); ok {
				p[0], p[2] = float64(sizeZ)-p[2], p[0]
				setEntityPos(data, p)
				// Exactly on the edge counts as inside.
				nx, nz = max(0, min(int(p[0]), sizeZ-1)), max(0, min(int(p[2]), sizeX-1))
			}
			turnEntity(data)
			e, err := to.at(max(0, nx), nz)
			if err != nil {
				return nil, err
			}
			addEntity(e, en.ID, data)
		}
	}
	for _, pos := range to.order {
		if err := out.finish(pos, to.m[pos]); err != nil {
			return nil, err
		}
	}
	return &out, nil
}

// turnEntity turns the direction an entity looks and moves in.
func turnEntity(data map[string]any) {
	if yaw, ok := data["Yaw"].(float32); ok {
		data["Yaw"] = float32(turnYaw(float64(yaw)))
	}
	if r, ok := data["Rotation"].([]any); ok && len(r) == 2 {
		if yaw, ok := r[0].(float32); ok {
			data["Rotation"] = []any{float32(turnYaw(float64(yaw))), r[1]}
		}
	}
	for _, key := range []string{"Motion", "Velocity"} {
		if m, ok := data[key].([]any); ok && len(m) == 3 {
			if x, ok := m[0].(float32); ok {
				if z, ok := m[2].(float32); ok {
					data[key] = []any{0 - z, m[1], x}
				}
			}
		}
	}
}

// rotateState returns a state turned a quarter clockwise, or the state itself if
// it has no direction or the result is not a block.
func (s *Structure) rotateState(st *format.State) *format.State {
	props := rotateStateProps(st.Name, st.Properties)
	if props == nil {
		return st
	}
	n, err := s.reg.State(st.Name, props, st.Version)
	if err != nil || st.Known() && !n.Known() {
		return st
	}
	return n
}

// cardinalCW maps cardinal direction names one quarter turn clockwise.
var cardinalCW = map[string]string{
	"north": "east", "east": "south", "south": "west", "west": "north",
}

// rotateStateProps returns a rotated copy of props, or nil when nothing in
// the state rotates.
func rotateStateProps(name string, props map[string]any) map[string]any {
	changed := false
	out := make(map[string]any, len(props))
	for k, v := range props {
		// What a block has at each of its four sides, such as the connections of fences
		// and redstone.
		if at := strings.LastIndexAny(k, "_"); at > 0 {
			switch k[:at] {
			case "minecraft:connection", "redstone", "wall_connection_type", "pale_moss_carpet_side":
				if to, ok := cardinalCW[k[at+1:]]; ok {
					out[k[:at+1]+to] = v
					changed = true
					continue
				}
			}
		}
		out[k] = v
		switch k {
		case "minecraft:cardinal_direction", "minecraft:block_face", "facing":
			if sv, ok := v.(string); ok {
				if nv, ok := cardinalCW[sv]; ok {
					out[k] = nv
					changed = true
				}
			}
		case "minecraft:facing_direction":
			if sv, ok := v.(string); ok {
				if nv, ok := cardinalCW[sv]; ok {
					out[k] = nv
					changed = true
				}
			}
		case "facing_direction":
			// 0 down, 1 up, 2 north, 3 south, 4 west, 5 east.
			if iv, ok := toInt32(v); ok {
				m := map[int32]int32{2: 5, 5: 3, 3: 4, 4: 2}
				if nv, ok := m[iv]; ok {
					out[k] = nv
					changed = true
				}
			}
		case "torch_facing_direction", "lever_direction", "orientation":
			// Words such as west, up_north_south and down_east.
			if sv, ok := v.(string); ok {
				words := strings.Split(sv, "_")
				for i, w := range words {
					if n, ok := cardinalCW[w]; ok {
						words[i] = n
					}
				}
				if len(words) == 3 && words[1] == "south" { // it is written up_north_south
					words[1], words[2] = words[2], words[1]
				}
				out[k] = strings.Join(words, "_")
				changed = changed || out[k] != sv
			}
		case "coral_direction":
			// 0 west, 1 east, 2 north, 3 south.
			if iv, ok := toInt32(v); ok && iv >= 0 && iv < 4 {
				out[k] = [...]int32{2, 3, 1, 0}[iv]
				changed = true
			}
		case "coral_fan_direction":
			// 0 east to west, 1 north to south.
			if iv, ok := toInt32(v); ok && iv >= 0 && iv < 2 {
				out[k] = 1 - iv
				changed = true
			}
		case "huge_mushroom_bits":
			// 1 to 9 are the caps from the northwest to the southeast, row by row.
			if iv, ok := toInt32(v); ok && iv >= 1 && iv <= 9 {
				out[k] = [...]int32{3, 6, 9, 2, 5, 8, 1, 4, 7}[iv-1]
				changed = true
			}
		case "vine_direction_bits":
			// Bits for south, west, north and east.
			if iv, ok := toInt32(v); ok && iv >= 0 && iv < 16 {
				out[k] = (iv<<1 | iv>>3) & 15
				changed = true
			}
		case "rail_direction":
			// 0 north to south, 1 east to west, 2 to 5 up to the east, west, north
			// and south, 6 to 9 curves.
			if iv, ok := toInt32(v); ok && iv >= 0 && iv < 10 {
				out[k] = [...]int32{1, 0, 5, 4, 2, 3, 7, 8, 9, 6}[iv]
				changed = true
			}
		case "direction":
			if strings.HasSuffix(name, "trapdoor") {
				// Numbered like stairs, see weirdo_direction.
				if iv, ok := toInt32(v); ok && iv >= 0 && iv < 4 {
					out[k] = [...]int32{2, 3, 1, 0}[iv]
					changed = true
				}
				continue
			}
			// 0 south, 1 west, 2 north, 3 east (clockwise ring).
			if iv, ok := toInt32(v); ok && iv >= 0 && iv < 4 {
				out[k] = (iv + 1) % 4
				changed = true
			}
		case "weirdo_direction":
			// Stairs: 0 east, 1 west, 2 south, 3 north.
			if iv, ok := toInt32(v); ok {
				m := map[int32]int32{0: 2, 2: 1, 1: 3, 3: 0}
				if nv, ok := m[iv]; ok {
					out[k] = nv
					changed = true
				}
			}
		case "ground_sign_direction":
			// 16 steps around the circle.
			if iv, ok := toInt32(v); ok && iv >= 0 && iv < 16 {
				out[k] = (iv + 4) % 16
				changed = true
			}
		case "pillar_axis", "portal_axis":
			if sv, ok := v.(string); ok {
				switch sv {
				case "x":
					out[k] = "z"
					changed = true
				case "z":
					out[k] = "x"
					changed = true
				}
			}
		}
	}
	if !changed {
		return nil
	}
	return out
}

// toInt32 normalises NBT integer property values.
func toInt32(v any) (int32, bool) {
	switch x := v.(type) {
	case int32:
		return x, true
	case uint8:
		return int32(x), true
	}
	return 0, false
}
