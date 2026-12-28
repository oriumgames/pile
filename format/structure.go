package format

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"math"
	"slices"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
)

// StructureData is the decoded content of a structure file: a block grid of
// fixed dimensions stored as 16³ cells, plus block entities and entities with
// structure-local positions.
type StructureData struct {
	// Size is the dimensions in blocks (width, height, length).
	Size [3]int32
	// Origin is the paste anchor offset applied when the structure is placed.
	Origin [3]int32
	// Cells holds the 16³ cells covering the bounding box, nil for all-air
	// cells. Index order: x-major, then z, then y (see CellIndex).
	Cells []*chunk.SubChunk
	// BlockEntities hold structure-local positions and NBT data.
	BlockEntities []StructureBlockEntity
	// Entities hold NBT data with structure-local Pos.
	Entities []map[string]any
	// UserData is an application-defined metadata blob.
	UserData []byte

	// Unknown and UnknownStates preserve block states that did not resolve
	// against the registry at decode time, so a load/save round trip does not
	// destroy them. Section indexes Cells.
	Unknown       []UnknownBlock
	UnknownStates []BlockState
}

// StructureBlockEntity is a block entity at a structure-local position.
type StructureBlockEntity struct {
	Pos  [3]int32
	Data map[string]any
}

// CellDims returns the cell grid dimensions for a structure size.
func CellDims(size [3]int32) (cx, cy, cz int32) {
	return (size[0] + 15) >> 4, (size[1] + 15) >> 4, (size[2] + 15) >> 4
}

// CellIndex returns the index of cell (x, z, y) in StructureData.Cells:
// x-major, then z, then y.
func CellIndex(size [3]int32, cx, cy, cz int32) int {
	_, ny, nz := CellDims(size)
	return int((cx*nz+cz)*ny + cy)
}

// structureCellCount returns the number of 16³ cells a structure needs, or an
// error if the size is invalid or past the cell ceiling. A decoder uses it to
// check the count before allocating.
func structureCellCount(size [3]int32) (int64, error) {
	if size[0] <= 0 || size[1] <= 0 || size[2] <= 0 {
		return 0, fmt.Errorf("pile: invalid structure size %v", size)
	}
	// Round in 64 bits: size+15 overflows int32 near its maximum, and a
	// negative count would panic in make.
	nx := (int64(size[0]) + 15) >> 4
	ny := (int64(size[1]) + 15) >> 4
	nz := (int64(size[2]) + 15) >> 4
	// Each axis is at most (2^31-1+15)>>4 < 2^27, so the product of three fits
	// in an int64 without wrapping and can be compared against the ceiling.
	cells := nx * ny * nz
	if cells > maxStructureCells {
		return 0, fmt.Errorf("pile: structure size %v too large (%d cells, limit %d)", size, cells, maxStructureCells)
	}
	return cells, nil
}

// NewStructureData allocates an empty structure of the given size.
func NewStructureData(size [3]int32) (*StructureData, error) {
	cells, err := structureCellCount(size)
	if err != nil {
		return nil, err
	}
	return &StructureData{Size: size, Cells: make([]*chunk.SubChunk, cells)}, nil
}

// clearPadding sets every position of an edge cell outside the structure's
// declared size to air.
func clearPadding(s *StructureData, air uint32) {
	nx, ny, nz := CellDims(s.Size)
	for cx := range nx {
		for cy := range ny {
			for cz := range nz {
				cell := s.Cells[CellIndex(s.Size, cx, cy, cz)]
				if cell == nil {
					continue
				}
				// Only cells on three faces have padding, so skip the walk for
				// the rest.
				lim := cellExtent(s.Size, cx, cy, cz)
				if lim == [3]int32{16, 16, 16} {
					continue
				}
				for layer, st := range cell.Layers() {
					// A layer that is already uniform air has nothing to clear.
					if st.Palette().Len() == 1 && st.At(0, 0, 0) == air {
						continue
					}
					for lx := range uint8(16) {
						for ly := range uint8(16) {
							for lz := range uint8(16) {
								if int32(lx) < lim[0] && int32(ly) < lim[1] && int32(lz) < lim[2] {
									continue
								}
								cell.SetBlock(lx, ly, lz, uint8(layer), air)
							}
						}
					}
				}
			}
		}
	}
}

// structBEAscends reports whether b follows a in the (y, z, x) order §4.8 fixes
// for a structure's block entities. Positions are (x, y, z).
func structBEAscends(a, b [3]int32) bool {
	if a[1] != b[1] {
		return a[1] < b[1]
	}
	if a[2] != b[2] {
		return a[2] < b[2]
	}
	return a[0] < b[0]
}

// cellExtent returns how far into a cell the declared box reaches on each
// axis: 16 when the cell is wholly inside, less where the box ends inside it.
func cellExtent(size [3]int32, cx, cy, cz int32) [3]int32 {
	base := [3]int32{cx * 16, cy * 16, cz * 16}
	var lim [3]int32
	for i := range 3 {
		lim[i] = min(16, max(0, size[i]-base[i]))
	}
	return lim
}

// validateStructureData rejects content that would encode into a structure
// file the decoder refuses to read back.
func validateStructureData(s *StructureData) error {
	if s == nil {
		return fmt.Errorf("pile: nil structure data")
	}
	if err := checkBlob(s.UserData, "structure user data"); err != nil {
		return err
	}
	if n := len(s.Entities); n > maxPerChunk {
		return fmt.Errorf("pile: structure has %d entities, limit %d", n, maxPerChunk)
	}
	if n := len(s.BlockEntities); n > maxPerChunk {
		return fmt.Errorf("pile: structure has %d block entities, limit %d", n, maxPerChunk)
	}
	for i := range 3 {
		if s.Size[i] <= 0 || int64(s.Size[i]) > maxStructureSize {
			// The decoder applies the same ceiling.
			return fmt.Errorf("pile: invalid structure size %v", s.Size)
		}
	}
	// §8 bounds the cell grid as well as each axis: [1048576, 272, 16] is legal
	// on every axis and still past the cell ceiling.
	if _, err := structureCellCount(s.Size); err != nil {
		return err
	}
	// §4.8: at most one block entity per position. The reader rejects repeats.
	seen := make(map[[3]int32]struct{}, len(s.BlockEntities))
	for _, be := range s.BlockEntities {
		for i := range 3 {
			if be.Pos[i] < 0 || be.Pos[i] >= s.Size[i] {
				return fmt.Errorf("pile: block entity at %v is outside the structure %v", be.Pos, s.Size)
			}
		}
		if _, dup := seen[be.Pos]; dup {
			return fmt.Errorf("pile: two block entities at %v", be.Pos)
		}
		seen[be.Pos] = struct{}{}
	}
	return nil
}

// clipToStructure narrows a preserved-state entry to the part inside the
// declared box. An entry in the padding yields nothing, and a whole-storage
// entry on an edge cell yields one entry per in-bounds position.
func clipToStructure(s *StructureData, u UnknownBlock) []UnknownBlock {
	if insideStructure(s, u) {
		return []UnknownBlock{u}
	}
	if u.Index != WholeStorage || !cellExists(s, u.Section) {
		return nil
	}
	// Walk only the positions inside the box: an edge cell of a long thin
	// structure holds few of the 4096.
	nx, ny, nz := CellDims(s.Size)
	cy := u.Section % int32(ny)
	t := u.Section / int32(ny)
	cz := t % int32(nz)
	cx := t / int32(nz)
	_ = nx
	lim := cellExtent(s.Size, cx, cy, cz)
	var out []UnknownBlock
	for x := int32(0); x < lim[0]; x++ {
		for z := int32(0); z < lim[2]; z++ {
			for y := int32(0); y < lim[1]; y++ {
				out = append(out, UnknownBlock{
					Section: u.Section, Layer: u.Layer, State: u.State,
					Index: uint16(x)<<8 | uint16(z)<<4 | uint16(y),
				})
			}
		}
	}
	return out
}

// cellExists reports whether a cell index names a cell of this structure.
func cellExists(s *StructureData, sec int32) bool {
	nx, ny, nz := CellDims(s.Size)
	return sec >= 0 && int64(sec) < int64(nx)*int64(ny)*int64(nz)
}

// insideStructure reports whether a preserved-state entry lies within the
// declared box. A whole-storage entry does only when its cell has no padding.
func insideStructure(s *StructureData, u UnknownBlock) bool {
	nx, ny, nz := CellDims(s.Size)
	if u.Section < 0 || int64(u.Section) >= int64(nx)*int64(ny)*int64(nz) {
		return false
	}
	// Inverse of CellIndex: idx = (cx*nz + cz)*ny + cy.
	cy := u.Section % int32(ny)
	t := u.Section / int32(ny)
	cz := t % int32(nz)
	cx := t / int32(nz)
	base := [3]int32{cx * 16, cy * 16, cz * 16}
	if u.Index == WholeStorage {
		for i := range 3 {
			if base[i]+16 > s.Size[i] {
				return false
			}
		}
		return true
	}
	local := [3]int32{
		int32(u.Index>>8) & 0xF, int32(u.Index) & 0xF, int32(u.Index>>4) & 0xF,
	}
	for i := range 3 {
		if base[i]+local[i] >= s.Size[i] {
			return false
		}
	}
	return true
}

// WriteStructure encodes a structure file. Output is deterministic.
//
// Unlike WriteWorld it mutates s: positions of an edge cell outside the
// declared box are cleared to air in place, because padding is not content
// (§6). Do not write a StructureData that another goroutine is using.
func WriteStructure(out io.Writer, s *StructureData, reg world.BlockRegistry, opts Options) error {
	if err := validateStructureData(s); err != nil {
		return err
	}
	nx, ny, nz := CellDims(s.Size)
	if int64(len(s.Cells)) != int64(nx)*int64(ny)*int64(nz) {
		return fmt.Errorf("pile: cell count %d does not match size %v", len(s.Cells), s.Size)
	}
	// The reader applies the same ceiling. It also bounds the padding pass,
	// whose cost is cells times layers.
	storages := 0
	for _, c := range s.Cells {
		if c != nil {
			storages += len(c.Layers())
		}
	}
	if storages > maxDecodedStorages {
		return fmt.Errorf("pile: structure holds %d section storages, limit %d", storages, maxDecodedStorages)
	}

	// Padding is not content (§6): clear it so equal structures encode
	// identically and hidden data cannot ride along.
	clearPadding(s, reg.AirRuntimeID())

	blockPal := newBlockPaletteBuilder(reg)
	placeholder := placeholderRid(reg)
	air := reg.AirRuntimeID()
	unknownBySec := make(map[secLayer][]UnknownBlock, len(s.Unknown))
	for _, u := range s.Unknown {
		// A sidecar entry in the padding would put a state back into what was
		// just cleared, so entries are clipped by position. A whole-storage
		// entry on an edge cell also covers real content, so it is expanded
		// into the positions inside the box.
		for _, e := range clipToStructure(s, u) {
			k := secLayer{sec: e.Section, layer: e.Layer}
			unknownBySec[k] = append(unknownBySec[k], e)
		}
	}
	sidecarN := sidecarLayerCounts(unknownBySec)

	// Pass 1: extract cells.
	type cellData struct{ layers []secData }
	cells := make([]cellData, len(s.Cells))
	addBlock := func(rid uint32) uint32 { return blockPal.add(rid) }
	for i, sub := range s.Cells {
		var layers []*chunk.PalettedStorage
		if sub != nil {
			layers = sub.Layers()
		}
		// A preserved state can name a layer or cell with no storage when the
		// placeholder resolves to air, so walk every layer the sidecar reaches.
		n := max(len(layers), sidecarN[int32(i)])
		if n == 0 {
			continue
		}
		if n > maxLayers {
			return fmt.Errorf("pile: cell %d has %d layers (limit %d)", i, n, maxLayers)
		}
		// Canonicalise like world sections (§6): trailing all-air layers are
		// dropped and a cell left with none is absent. Internal ones stay,
		// because layer numbers are semantic.
		raws := make([]rawBlockSec, 0, n)
		for l := range n {
			// Extract into raw form so preserved states can be injected before
			// the palette is resolved.
			raw := rawBlockSec{rids: []uint32{air}}
			if l < len(layers) {
				raw = rawBlockSec{}
				sd := extractStorage(layers[l], func(v uint32) uint32 {
					raw.rids = append(raw.rids, v)
					return uint32(len(raw.rids) - 1)
				})
				raw.idx = sd.idx
			}
			if entries := unknownBySec[secLayer{sec: int32(i), layer: uint8(l)}]; len(entries) > 0 {
				injectUnknown(&raw, entries, placeholder, len(s.UnknownStates))
			}
			raws = append(raws, raw)
		}
		for len(raws) > 0 && airOnlyLayer(raws[len(raws)-1], air) {
			raws = raws[:len(raws)-1]
		}
		if len(raws) == 0 {
			continue
		}
		cd := cellData{layers: make([]secData, 0, len(raws))}
		for _, raw := range raws {
			pal := make([]uint32, len(raw.rids))
			seen := make(map[uint32]struct{}, len(raw.rids))
			for j, rid := range raw.rids {
				if raw.states != nil && raw.states[j] >= 0 {
					pal[j] = blockPal.addState(s.UnknownStates[raw.states[j]])
				} else {
					pal[j] = addBlock(rid)
				}
				// §3.1 counts local palettes, so two aliases of one state in
				// one palette are one appearance.
				if _, dup := seen[pal[j]]; dup {
					blockPal.uncount(pal[j])
				}
				seen[pal[j]] = struct{}{}
			}
			cd.layers = append(cd.layers, secData{pal: pal, idx: raw.idx})
		}
		cells[i] = cd
	}
	blockPalBytes, blockRemap, err := blockPal.finalize()
	if err != nil {
		return err
	}

	// Pass 2: blob table + structure record.
	table := newBlobTable()
	rec := &writer{}
	for i := range 3 {
		rec.uvarint(uint64(s.Size[i]))
	}
	for i := range 3 {
		rec.svarint(int64(s.Origin[i]))
	}
	presence := make([]byte, (len(cells)+7)/8)
	for i, cd := range cells {
		if cd.layers != nil {
			presence[i/8] |= 1 << (i % 8)
		}
	}
	rec.raw(presence)
	for _, cd := range cells {
		if cd.layers == nil {
			continue
		}
		rec.uvarint(uint64(len(cd.layers)))
		for _, sd := range cd.layers {
			rec.uvarint(uint64(table.add(canonicalBlob(sd, blockRemap))))
		}
	}
	// Canonical order (§4.8). Marshal before the sort so ties break on the
	// written bytes, not on the stripped x/y/z keys.
	type structBE struct {
		pos [3]int32
		nbt []byte
	}
	bes := make([]structBE, 0, len(s.BlockEntities))
	for _, be := range s.BlockEntities {
		data := make(map[string]any, len(be.Data))
		for k, v := range be.Data {
			if k == "x" || k == "y" || k == "z" {
				continue
			}
			data[k] = v
		}
		blob, err := marshalNBT(data)
		if err != nil {
			return fmt.Errorf("pile: block entity at %v: %w", be.Pos, err)
		}
		if err := checkBlob(blob, fmt.Sprintf("block entity NBT at %v", be.Pos)); err != nil {
			return err
		}
		bes = append(bes, structBE{pos: be.Pos, nbt: blob})
	}
	slices.SortFunc(bes, func(a, b structBE) int {
		if v := cmp.Compare(a.pos[1], b.pos[1]); v != 0 {
			return v
		}
		if v := cmp.Compare(a.pos[2], b.pos[2]); v != 0 {
			return v
		}
		if v := cmp.Compare(a.pos[0], b.pos[0]); v != 0 {
			return v
		}
		return bytes.Compare(a.nbt, b.nbt)
	})
	ents := slices.Clone(s.Entities)
	slices.SortStableFunc(ents, compareNBT)

	rec.uvarint(uint64(len(bes)))
	for _, be := range bes {
		for i := range 3 {
			rec.uvarint(uint64(be.pos[i]))
		}
		rec.blob(be.nbt)
	}
	rec.uvarint(uint64(len(ents)))
	for i, e := range ents {
		blob, err := marshalNBT(e)
		if err != nil {
			return fmt.Errorf("pile: entity %d: %w", i, err)
		}
		if err := checkBlob(blob, fmt.Sprintf("entity %d NBT", i)); err != nil {
			return err
		}
		rec.blob(blob)
	}

	// Body layout of §6.
	body := &writer{}
	body.blob(nil) // settings
	body.blob(s.UserData)
	body.raw(blockPalBytes)
	body.uvarint(0) // biome palette: structures store no biomes
	table.encode(body)
	body.raw(rec.bytes())

	if n := body.len(); n > maxDecodedBody {
		return fmt.Errorf("pile: structure body is %d bytes, limit %d", n, maxDecodedBody)
	}
	flags := uint32(0)
	stored := body.bytes()
	if opts.Compression == CompressionNone {
		flags |= FlagUncompressed
	} else {
		// Shared process-wide: an encoder's compression state is tens of
		// megabytes, far more than a small structure is worth.
		stored = compressBody(stored, opts.Compression, false)
	}

	hdr := &writer{}
	hdr.raw(headerMagic[:])
	hdr.u16(Version)
	hdr.u8(KindStructure)
	hdr.u8(ModeSolid)
	hdr.u32(flags)
	hdr.i32(writeBlockVersion)

	tail := &writer{}
	tail.u64(0) // directory offset
	tail.u64(0) // directory length
	tail.u64(0) // generation
	tail.u64(0) // previous footer offset
	tail.raw(footerMagic[:])
	ftr := &writer{}
	ftr.u64(checkpointHash(hdr.bytes(), stored, tail.bytes()))
	ftr.raw(tail.bytes())

	for _, part := range [][]byte{hdr.bytes(), stored, ftr.bytes()} {
		if _, err := out.Write(part); err != nil {
			return fmt.Errorf("pile: write: %w", err)
		}
	}
	return nil
}

// ReadStructure decodes a structure file. MaxDecodedBytes bounds this one call.
// A structure has no columns, so the ceiling mainly covers its decoded section
// storages.
func ReadStructure(file []byte, reg world.BlockRegistry, opts ...ReadOption) (*StructureData, error) {
	cfg := newReadConfig(opts)
	h, stored, err := parseFrame(file)
	if err != nil {
		return nil, err
	}
	if h.kind != KindStructure {
		return nil, corruptf("file kind %d is not a structure", h.kind)
	}
	// A structure header may set no other flag (§6); ignoring one would allow
	// several encodings.
	if h.flags&^FlagUncompressed != 0 {
		return nil, corruptf("flags 0x%08X are not valid for a structure", h.flags)
	}
	body, err := decompressBody(h, stored, cfg)
	if err != nil {
		return nil, err
	}
	r := &reader{b: body}
	settings, userData, _, err := readMetaBlobs(r, h.flags)
	if err != nil {
		return nil, err
	}
	if len(settings) != 0 {
		return nil, corruptf("structure metadata must contain only user data")
	}
	budget := newStorageBudget(cfg)
	if err := budget.chargePalette(r); err != nil {
		return nil, err
	}
	rids, unknown, unkStates, err := decodeBlockPalette(r, reg, h.blockVersion)
	if err != nil {
		return nil, err
	}
	budget.unknownBlocks = unknown
	// Structures store no biomes, so the palette must be empty (§6).
	biomeIDs, _, _, err := decodeBiomePalette(r)
	if err != nil {
		return nil, err
	}
	if len(biomeIDs) != 0 {
		return nil, corruptf("structure declares %d biome palette entries, want 0", len(biomeIDs))
	}
	blobs, err := decodeBlobTable(r)
	if err != nil {
		return nil, err
	}

	var size [3]int32
	for i := range 3 {
		v, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		if v == 0 || v > maxStructureSize {
			return nil, corruptf("invalid structure size component %d", v)
		}
		size[i] = int32(v)
	}
	// The cell grid takes eight bytes per cell and a few input bytes decide its
	// size. The presence bitset that follows is mandatory, so checking that it
	// fits bounds the grid by the input without rejecting any valid file.
	cellsWanted, err := structureCellCount(size)
	if err != nil {
		return nil, corruptf("%v", err)
	}
	if (cellsWanted+7)/8 > int64(r.remaining()) {
		return nil, corruptf("structure of %d cells cannot fit its presence bitset in %d remaining bytes",
			cellsWanted, r.remaining())
	}
	if err := budget.chargeMeasured(cellsWanted * 8); err != nil {
		return nil, err
	}
	s, err := NewStructureData(size)
	if err != nil {
		return nil, corruptf("%v", err)
	}
	s.UserData = cloneBytes(userData)
	for i := range 3 {
		v, err := r.svarint()
		if err != nil {
			return nil, err
		}
		// Narrowing silently would give one structure two encodings (§6).
		if v < math.MinInt32 || v > math.MaxInt32 {
			return nil, corruptf("structure origin %d is outside int32", v)
		}
		s.Origin[i] = int32(v)
	}

	air := reg.AirRuntimeID()
	// §3.4 applies to cells as it does to world records: blob ids are assigned
	// in first-use order, and every blob must be referenced.
	used := make([]bool, len(blobs))
	nextID := uint64(0)
	src := tableBlobSource(blobs, used, &nextID)
	presence, err := r.take((len(s.Cells) + 7) / 8)
	if err != nil {
		return nil, err
	}
	if err := bitsetTail(presence, len(s.Cells)); err != nil {
		return nil, err
	}
	for i := range s.Cells {
		if presence[i/8]&(1<<(i%8)) == 0 {
			continue
		}
		layerN, err := r.count(maxLayers, "layer")
		if err != nil {
			return nil, err
		}
		if layerN == 0 {
			return nil, corruptf("cell %d is present but declares no layers", i)
		}
		// A layer is one reference on the wire and a live storage in memory.
		if err := budget.charge(layerN); err != nil {
			return nil, err
		}
		if err := budget.chargeMeasured(sectionBytes); err != nil {
			return nil, err
		}
		// Resolve all layers first: the canonical check below needs the last
		// one.
		cellBlobs := make([]decBlob, 0, layerN)
		for range layerN {
			cb, err := src(r)
			if err != nil {
				return nil, err
			}
			if err := budget.chargeBlob(cb, unknown); err != nil {
				return nil, err
			}
			cellBlobs = append(cellBlobs, cb)
		}
		if err := checkSectionCanonical(cellBlobs, rids, unknown, air, int32(i)); err != nil {
			return nil, err
		}
		sub := chunk.NewSubChunk(air)
		for l, cb := range cellBlobs {
			report := func(idx uint16, state uint32) {
				s.Unknown = append(s.Unknown, UnknownBlock{
					Section: int32(i), Layer: uint8(l), Index: idx, State: state,
				})
			}
			if err := applyBlockBlob(sub, uint8(l), cb, rids, air, unknown, report); err != nil {
				return nil, err
			}
		}
		s.Cells[i] = sub
	}
	// §3.4: a blob no cell references is content nothing reads.
	for i, u := range used {
		if !u {
			return nil, corruptf("blob %d is never referenced", i)
		}
	}

	beN, err := r.count(maxPerChunk, "block entity")
	if err != nil {
		return nil, err
	}
	// Charged like a chunk record's collections, but only under an explicit
	// limit: the default never counted them for a structure.
	if err := budget.chargeMeasured(int64(beN) * entryBytes); err != nil {
		return nil, err
	}
	var prevBE *[3]int32
	for range beN {
		var pos [3]int32
		for i := range 3 {
			v, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			// Positions are structure-local. This check also keeps the int32
			// conversion from wrapping.
			if v >= uint64(size[i]) {
				return nil, corruptf("block entity coordinate %d outside structure size %v", v, size)
			}
			pos[i] = int32(v)
		}
		// §4.8 orders by (y, z, x) with at most one entry per position. Strict
		// ascent enforces both.
		if prevBE != nil && !structBEAscends(*prevBE, pos) {
			return nil, corruptf("structure block entities are out of order or repeat position %v", pos)
		}
		cur := pos
		prevBE = &cur
		blob, err := r.blob()
		if err != nil {
			return nil, err
		}
		if err := budget.chargeNBT(blob); err != nil {
			return nil, err
		}
		data, err := unmarshalNBT(blob)
		if err != nil {
			return nil, err
		}
		s.BlockEntities = append(s.BlockEntities, StructureBlockEntity{Pos: pos, Data: data})
	}
	entN, err := r.count(maxPerChunk, "entity")
	if err != nil {
		return nil, err
	}
	if err := budget.chargeMeasured(int64(entN) * entryBytes); err != nil {
		return nil, err
	}
	for range entN {
		blob, err := r.blob()
		if err != nil {
			return nil, err
		}
		if err := budget.chargeNBT(blob); err != nil {
			return nil, err
		}
		data, err := unmarshalNBT(blob)
		if err != nil {
			return nil, err
		}
		s.Entities = append(s.Entities, data)
	}
	if r.remaining() != 0 {
		return nil, corruptf("%d trailing bytes after structure record", r.remaining())
	}
	if len(s.Unknown) > 0 {
		s.UnknownStates = unkStates
	}
	return s, nil
}
