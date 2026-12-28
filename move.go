package pile

import (
	"errors"
	"math"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/oriumgames/pile/format"
)

// ErrWouldClip is returned by MoveWorld when the offset would push content
// outside the dimension's vertical range and MoveOptions.Clip is false.
var ErrWouldClip = errors.New("pile: move would clip content outside the world's vertical range")

// ErrUnmovableUserData is returned by MoveWorld when the world carries
// application metadata and MoveOptions.KeepUserData is false.
//
// User data is opaque to pile, so coordinates inside it cannot be translated and
// would silently point at the wrong places after the move. Set KeepUserData and
// translate the data yourself.
var ErrUnmovableUserData = errors.New("pile: world carries user data, which pile cannot translate")

// MoveOptions configures MoveWorld.
type MoveOptions struct {
	// Offset is the block translation applied to everything in the world.
	Offset cube.Pos
	// Clip permits cutting content that lands outside the vertical range.
	// Without it, a move that would lose anything fails with ErrWouldClip.
	Clip bool
	// DryRun computes the report without writing anything.
	DryRun bool
	// Backup copies the current files into snapshots/pre-move before writing.
	Backup bool
	// KeepUserData permits moving a world that carries user data, which is
	// copied untranslated. Without it such a move fails with
	// ErrUnmovableUserData.
	KeepUserData bool
	// Registry used for block resolution; nil uses world.DefaultBlockRegistry.
	Registry world.BlockRegistry
	// MaxDecoded bounds the decoded state of the world's files in bytes, as
	// MaxDecodedBytes does for a provider. 0 is the format's own ceiling.
	MaxDecoded int64
}

// MoveReport describes what a move did (or, for a dry run, would do).
type MoveReport struct {
	Offset cube.Pos
	// Chunks is the number of columns translated across all dimensions.
	Chunks int
	// FastPath is true when the offset was chunk-aligned horizontally with no
	// vertical component, so blocks were re-keyed without being rewritten.
	FastPath bool

	// Clipped content counts (non-air blocks, and entries dropped).
	ClippedBlocks        int
	ClippedBlockEntities int
	ClippedEntities      int
	ClippedTicks         int
}

// ClippedTotal sums all clipped content.
func (r *MoveReport) ClippedTotal() int {
	return r.ClippedBlocks + r.ClippedBlockEntities + r.ClippedEntities + r.ClippedTicks
}

// MoveWorld translates a pile world on disk: all blocks, biomes, entities,
// block entities, scheduled ticks and the spawn position. Files keep their mode
// (solid or indexed) and are written back as WorldFiles.Write does. An error
// before that leaves the world untouched.
//
// User data, world-level or per-chunk, is not translated. A world carrying any
// is refused with ErrUnmovableUserData unless MoveOptions.KeepUserData is set.
func MoveWorld(dir string, opt MoveOptions) (*MoveReport, error) {
	reg := opt.Registry
	if reg == nil {
		reg = world.DefaultBlockRegistry
	}
	reg.Finalize()
	report := &MoveReport{Offset: opt.Offset, FastPath: isFastOffset(opt.Offset)}

	wf, err := LoadWorldFiles(dir, reg, MaxDecodedBytes(opt.MaxDecoded))
	if err != nil {
		return nil, err
	}

	for i := range wf.Dims {
		out, err := translateColumns(wf.Dims[i].Columns, reg, opt.Offset, report)
		if err != nil {
			return nil, err
		}
		wf.Dims[i].Columns = out
		report.Chunks += len(out)
	}
	if report.ClippedTotal() > 0 && !opt.Clip {
		return report, ErrWouldClip
	}
	// Checked before the dry run returns, so that a dry run reports the refusal.
	if !opt.KeepUserData && hasUserData(wf) {
		return report, ErrUnmovableUserData
	}
	if opt.DryRun {
		return report, nil
	}

	// Only the spawn is left to translate; everything else moved with its column.
	if wf.Settings, err = moveSettings(wf.Settings, opt.Offset); err != nil {
		return nil, err
	}

	if opt.Backup {
		if err := wf.Backup(dir, "pre-move"); err != nil {
			return nil, err
		}
	}
	return report, wf.Write(dir, reg)
}

// maxSourceLayers returns the highest storage layer count across a chunk's
// sections, bounded by what the format accepts.
func maxSourceLayers(ch *chunk.Chunk) uint8 {
	n := 1
	for _, sub := range ch.Sub() {
		if l := len(sub.Layers()); l > n {
			n = l
		}
	}
	// Not capped below the format's limit: a layer never visited is silently
	// dropped from the move.
	return uint8(min(n, format.MaxLayers))
}

// sidecarLayers returns how many layers a column's preserved states reach. Where
// the placeholder resolves to air, such a layer may have no storage of its own.
func sidecarLayers(unknown []format.UnknownBlock) uint8 {
	n := uint8(0)
	for _, u := range unknown {
		if u.Layer+1 > n {
			n = u.Layer + 1
		}
	}
	return n
}

// isFastOffset reports whether the offset allows chunk re-keying without
// rewriting block data.
func isFastOffset(off cube.Pos) bool {
	return off.Y() == 0 && off.X()%16 == 0 && off.Z()%16 == 0
}

// bioSrcKey identifies a preserved biome at its source position.
type bioSrcKey struct {
	sec int32
	idx uint16
}

// translateColumns translates one dimension's columns, accumulating clip
// counts into report.
func translateColumns(cols []format.Column, reg world.BlockRegistry, off cube.Pos, report *MoveReport) ([]format.Column, error) {
	if isFastOffset(off) {
		out := make([]format.Column, len(cols))
		for i, c := range cols {
			moveColumnExtras(c.Col, off, report)
			// Unknown blocks are keyed by section and index, which a chunk-aligned
			// offset does not change. Unknown ticks are keyed by absolute position
			// and must move with their updates, or the next save loses the state.
			ticks := make([]format.UnknownTick, len(c.UnknownTicks))
			for j, ut := range c.UnknownTicks {
				ut.Pos = [3]int32{
					ut.Pos[0] + int32(off.X()), ut.Pos[1] + int32(off.Y()), ut.Pos[2] + int32(off.Z()),
				}
				ticks[j] = ut
			}
			out[i] = format.Column{
				X: c.X + int32(off.X()>>4), Z: c.Z + int32(off.Z()>>4),
				Col: c.Col, UserData: c.UserData,
				Unknown: c.Unknown, UnknownTicks: ticks, UnknownStates: c.UnknownStates,
				UnknownBiomes: c.UnknownBiomes, UnknownBiomeNames: c.UnknownBiomeNames,
			}
		}
		return out, nil
	}

	air := reg.AirRuntimeID()
	targets := map[[2]int32]*format.Column{}
	target := func(cx, cz int32, rng cube.Range) *format.Column {
		k := [2]int32{cx, cz}
		t, ok := targets[k]
		if !ok {
			t = &format.Column{X: cx, Z: cz, Col: &chunk.Column{Chunk: chunk.New(reg, rng)}}
			targets[k] = t
		}
		return t
	}

	for _, c := range cols {
		ch := c.Col.Chunk
		r := ch.Range()
		// A preserved state can name a layer the chunk never allocated.
		layerN := max(maxSourceLayers(ch), sidecarLayers(c.Unknown))

		// Preserved unknown states, keyed by source position. Each destination
		// column receives this column's state table once; stateBase is the offset
		// its references are shifted by.
		type srcKey struct {
			sec   int32
			layer uint8
			idx   uint16
		}
		srcUnknown := make(map[srcKey]uint32, len(c.Unknown))
		uniform := make(map[srcKey]uint32, len(c.Unknown))
		for _, u := range c.Unknown {
			k := srcKey{sec: u.Section, layer: u.Layer, idx: u.Index}
			if u.Index == format.WholeStorage {
				uniform[srcKey{sec: u.Section, layer: u.Layer}] = u.State
				continue
			}
			srcUnknown[k] = u.State
		}
		bases := map[*format.Column]uint32{}
		stateBase := func(t *format.Column) uint32 {
			if base, ok := bases[t]; ok {
				return base
			}
			base := uint32(len(t.UnknownStates))
			t.UnknownStates = append(t.UnknownStates, c.UnknownStates...)
			bases[t] = base
			return base
		}

		// The same for preserved biome names, or the move would rewrite an
		// unresolved biome as the runtime's fallback.
		srcBiome := make(map[bioSrcKey]uint32, len(c.UnknownBiomes))
		uniformBiome := make(map[int32]uint32, len(c.UnknownBiomes))
		for _, u := range c.UnknownBiomes {
			if u.Index == format.WholeStorage {
				uniformBiome[u.Section] = u.State
				continue
			}
			srcBiome[bioSrcKey{sec: u.Section, idx: u.Index}] = u.State
		}
		bioBases := map[*format.Column]uint32{}
		biomeBase := func(t *format.Column) uint32 {
			if base, ok := bioBases[t]; ok {
				return base
			}
			base := uint32(len(t.UnknownBiomeNames))
			t.UnknownBiomeNames = append(t.UnknownBiomeNames, c.UnknownBiomeNames...)
			bioBases[t] = base
			return base
		}

		for lx := range uint8(16) {
			for lz := range uint8(16) {
				wx := int(c.X)*16 + int(lx) + off.X()
				wz := int(c.Z)*16 + int(lz) + off.Z()
				tcx, tcz := int32(wx>>4), int32(wz>>4)
				tx, tz := uint8(wx&15), uint8(wz&15)
				var tcol *format.Column
				for yi := r[0]; yi <= r[1]; yi++ {
					y := int16(yi)
					wy := yi + off.Y()
					if wy < r[0] || wy > r[1] {
						for layer := range layerN {
							if ch.Block(lx, y, lz, layer) != air {
								report.ClippedBlocks++
							}
						}
						continue
					}
					if tcol == nil {
						tcol = target(tcx, tcz, r)
					}
					tch := tcol.Col.Chunk
					tch.SetBiome(tx, int16(wy), tz, ch.Biome(lx, y, lz))
					srcSec := int32(int(y) >> 4)
					if len(c.UnknownBiomes) > 0 {
						bsrc := uint16(lx)<<8 | uint16(lz)<<4 | uint16(uint16(y)&15)
						bdst := uint16(tx)<<8 | uint16(tz)<<4 | uint16(uint16(wy)&15)
						state, ok := srcBiome[bioSrcKey{sec: srcSec, idx: bsrc}]
						if !ok {
							state, ok = uniformBiome[srcSec]
						}
						if ok {
							tcol.UnknownBiomes = append(tcol.UnknownBiomes, format.UnknownBlock{
								Section: int32(wy >> 4), Index: bdst,
								State: biomeBase(tcol) + state,
							})
						}
					}
					srcIdx := uint16(lx)<<8 | uint16(lz)<<4 | uint16(uint16(y)&15)
					dstSec := int32(wy >> 4)
					dstIdx := uint16(tx)<<8 | uint16(tz)<<4 | uint16(uint16(wy)&15)
					for layer := range layerN {
						rid := ch.Block(lx, y, lz, layer)
						state, ok := srcUnknown[srcKey{sec: srcSec, layer: layer, idx: srcIdx}]
						if !ok {
							state, ok = uniform[srcKey{sec: srcSec, layer: layer}]
						}
						// Consult the sidecar before the air test: where the placeholder
						// resolves to air, an unresolved block reads as air.
						if !ok && rid == air {
							continue
						}
						if rid != air {
							tch.SetBlock(tx, int16(wy), tz, layer, rid)
						}
						if ok {
							tcol.Unknown = append(tcol.Unknown, format.UnknownBlock{
								Section: dstSec, Layer: layer, Index: dstIdx,
								State: stateBase(tcol) + state,
							})
						}
					}
				}
			}
		}

		r0, r1 := r[0], r[1]
		for _, be := range c.Col.BlockEntities {
			pos := be.Pos.Add(off)
			if pos.Y() < r0 || pos.Y() > r1 {
				report.ClippedBlockEntities++
				continue
			}
			t := target(int32(pos.X()>>4), int32(pos.Z()>>4), r)
			data := deepCopyCompound(be.Data)
			data["x"], data["y"], data["z"] = int32(pos.X()), int32(pos.Y()), int32(pos.Z())
			t.Col.BlockEntities = append(t.Col.BlockEntities, chunk.BlockEntity{Pos: pos, Data: data})
		}
		for _, e := range c.Col.Entities {
			pos, ok := entityPos(e.Data)
			if !ok {
				// Without a readable Pos the entity cannot be translated. Keep it
				// unchanged, in the column its source chunk maps to.
				t := target(int32((int(c.X)*16+off.X())>>4), int32((int(c.Z)*16+off.Z())>>4), r)
				t.Col.Entities = append(t.Col.Entities, chunk.Entity{ID: e.ID, Data: deepCopyCompound(e.Data)})
				continue
			}
			wy := pos[1] + float64(off.Y())
			if wy < float64(r0) || wy > float64(r1)+1 {
				report.ClippedEntities++
				continue
			}
			wx, wz := pos[0]+float64(off.X()), pos[2]+float64(off.Z())
			t := target(int32(int(math.Floor(wx))>>4), int32(int(math.Floor(wz))>>4), r)
			data := deepCopyCompound(e.Data)
			data["Pos"] = []any{float32(wx), float32(wy), float32(wz)}
			t.Col.Entities = append(t.Col.Entities, chunk.Entity{ID: e.ID, Data: data})
		}
		type tickKey struct {
			pos [3]int32
			at  int64
		}
		tickState := make(map[tickKey]uint32, len(c.UnknownTicks))
		for _, ut := range c.UnknownTicks {
			tickState[tickKey{pos: ut.Pos, at: ut.At}] = ut.State
		}
		for _, st := range c.Col.ScheduledBlocks {
			pos := st.Pos.Add(off)
			if pos.Y() < r0 || pos.Y() > r1 {
				report.ClippedTicks++
				continue
			}
			t := target(int32(pos.X()>>4), int32(pos.Z()>>4), r)
			src := tickKey{pos: [3]int32{int32(st.Pos.X()), int32(st.Pos.Y()), int32(st.Pos.Z())}, at: st.Tick}
			if state, ok := tickState[src]; ok {
				t.UnknownTicks = append(t.UnknownTicks, format.UnknownTick{
					Pos:   [3]int32{int32(pos.X()), int32(pos.Y()), int32(pos.Z())},
					At:    st.Tick,
					State: stateBase(t) + state,
				})
			}
			t.Col.ScheduledBlocks = append(t.Col.ScheduledBlocks, chunk.ScheduledBlockUpdate{
				Pos: pos, Block: st.Block, Tick: st.Tick,
			})
		}
		if len(c.UserData) > 0 {
			// Chunk metadata and the column tick follow the chunk containing the
			// translated minimum corner, which is unique per source chunk.
			t := target(int32((int(c.X)*16+off.X())>>4), int32((int(c.Z)*16+off.Z())>>4), r)
			t.UserData = cloneBytes(c.UserData)
		}
		if c.Col.Tick != 0 {
			t := target(int32((int(c.X)*16+off.X())>>4), int32((int(c.Z)*16+off.Z())>>4), r)
			t.Col.Tick = c.Col.Tick
		}
	}

	out := make([]format.Column, 0, len(targets))
	for _, t := range targets {
		out = append(out, *t)
	}
	return out, nil
}

// moveColumnExtras translates entity, block entity and scheduled tick
// positions in place (fast path; the chunk itself is untouched).
func moveColumnExtras(col *chunk.Column, off cube.Pos, _ *MoveReport) {
	for i, be := range col.BlockEntities {
		pos := be.Pos.Add(off)
		col.BlockEntities[i].Pos = pos
		if be.Data != nil {
			be.Data["x"], be.Data["y"], be.Data["z"] = int32(pos.X()), int32(pos.Y()), int32(pos.Z())
		}
	}
	for _, e := range col.Entities {
		if pos, ok := entityPos(e.Data); ok {
			e.Data["Pos"] = []any{
				float32(pos[0] + float64(off.X())),
				float32(pos[1] + float64(off.Y())),
				float32(pos[2] + float64(off.Z())),
			}
		}
	}
	for i := range col.ScheduledBlocks {
		col.ScheduledBlocks[i].Pos = col.ScheduledBlocks[i].Pos.Add(off)
	}
}

// moveSettings translates the spawn position inside a settings blob.
func moveSettings(blob []byte, off cube.Pos) ([]byte, error) {
	s, extra, err := settingsFromNBT(blob)
	if err != nil {
		return nil, err
	}
	s.Spawn = s.Spawn.Add(off)
	return settingsToNBT(s, extra)
}

// hasUserData reports whether a world carries any application metadata, at
// the world level or on any chunk.
func hasUserData(wf *WorldFiles) bool {
	if len(wf.UserData) > 0 {
		return true
	}
	for i := range wf.Dims {
		for _, c := range wf.Dims[i].Columns {
			if len(c.UserData) > 0 {
				return true
			}
		}
	}
	return false
}
