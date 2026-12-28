package format

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/cespare/xxhash/v2"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/klauspost/compress/zstd"
)

// Meta is the cheap-to-read portion of a file: header fields and metadata
// blobs, no chunk data.
type Meta struct {
	Kind         uint8
	Mode         uint8
	Flags        uint32
	BlockVersion int32

	Settings []byte
	UserData []byte
	Stats    []byte
}

// header is the parsed fixed-size file header.
type header struct {
	kind         uint8
	mode         uint8
	flags        uint32
	blockVersion int32
}

// parseFrame validates header, footer and body checksum of a complete file
// and returns the parsed header and the stored (possibly compressed) body.
func parseFrame(file []byte) (header, []byte, error) {
	var h header
	if len(file) < headerSize+footerSize {
		return h, nil, corruptf("file too short (%d bytes)", len(file))
	}
	if [4]byte(file[0:4]) != headerMagic {
		return h, nil, corruptf("bad header magic")
	}
	r := &reader{b: file, off: 4}
	ver, _ := r.take(2)
	version := uint16(ver[0]) | uint16(ver[1])<<8
	if version != Version {
		return h, nil, ErrUnsupportedVersion
	}
	h.kind, _ = r.u8()
	h.mode, _ = r.u8()
	h.flags, _ = r.u32()
	bv, _ := r.u32()
	h.blockVersion = int32(bv)

	if h.kind > KindStructure {
		return h, nil, corruptf("file kind %d is not defined", h.kind)
	}
	// Zero means "the palette's own version" in an override (§3.1), so it
	// cannot also be a version.
	if h.blockVersion == 0 {
		return h, nil, corruptf("blockVersion is zero, which means \"the palette's own version\" and is not a version")
	}
	if h.flags&^knownFlags != 0 {
		return h, nil, ErrUnknownFlags
	}
	// One encoding per header: the reference bits are zero unless the flag is
	// set (§2.3).
	if h.flags&FlagDefaultBiome == 0 && h.flags>>defaultBiomeShift != 0 {
		return h, nil, corruptf("default biome reference set without its flag")
	}
	if h.mode != ModeSolid {
		return h, nil, ErrUnsupportedMode
	}

	ftr := file[len(file)-footerSize:]
	if [4]byte(ftr[footerSize-4:]) != footerMagic {
		return h, nil, corruptf("bad footer magic")
	}
	fr := &reader{b: ftr}
	wantHash, _ := fr.u64()

	// A solid file does not use these control words, and §2.2 requires them to
	// be zero so the file has one encoding.
	for off, name := range map[int]string{8: "directory offset", 16: "directory length", 24: "generation", 32: "previous footer"} {
		if v := binary.LittleEndian.Uint64(ftr[off : off+8]); v != 0 {
			return h, nil, corruptf("solid footer %s must be zero, got %d", name, v)
		}
	}

	stored := file[headerSize : len(file)-footerSize]
	if checkpointHash(file[:headerSize], stored, ftr[8:]) != wantHash {
		return h, nil, ErrChecksum
	}
	return h, stored, nil
}

// decompressBody returns the raw body bytes, decompressing when needed. An
// explicit MaxDecodedBytes bounds the body before it is inflated, because the
// whole body stays live for the decode. Exceeding it returns ErrDecodeBudget.
func decompressBody(h header, stored []byte, cfg readConfig) ([]byte, error) {
	limit := int64(maxDecodedBody)
	if cfg.explicit() {
		limit = min(limit, cfg.decodedByteCeiling())
	}
	if h.flags&FlagUncompressed != 0 {
		// The ceiling is a validity rule about the body, not only a guard
		// against decompression, so it applies to an uncompressed body too.
		if len(stored) > maxDecodedBody {
			return nil, corruptf("body is %d bytes, limit %d", len(stored), maxDecodedBody)
		}
		if int64(len(stored)) > limit {
			return nil, fmt.Errorf("%w: body is %d bytes, the caller's limit is %d", ErrDecodeBudget, len(stored), limit)
		}
		return stored, nil
	}
	if limit < maxDecodedBody {
		// Not a pooled decoder: pools live per ceiling for the life of the
		// process, and a caller may choose any number.
		//
		// A small body may legally declare a full-sized window, so the decoder
		// gets at least one window and the length is checked again below.
		dec := &decPool{maxMemory: uint64(max(limit, maxZstdWindow))}
		body, err := dec.decodeAll(stored, nil)
		if errors.Is(err, zstd.ErrDecoderSizeExceeded) || err == nil && int64(len(body)) > limit {
			return nil, fmt.Errorf("%w: body decompresses past the caller's limit of %d bytes", ErrDecodeBudget, limit)
		} else if err != nil {
			return nil, corruptf("decompress body: %v", err)
		}
		return body, nil
	}
	body, err := sharedDecoder().decodeAll(stored, nil)
	if err != nil {
		return nil, corruptf("decompress body: %v", err)
	}
	return body, nil
}

// readMetaBlobs reads the meta block from the start of the body. It validates
// the NBT blobs, since a non-canonical one is a second encoding of the same
// metadata. User data is opaque.
func readMetaBlobs(r *reader, flags uint32) (settings, userData, stats []byte, err error) {
	nbtBlob := func(what string) ([]byte, error) {
		b, err := r.blob()
		if err != nil {
			return nil, err
		}
		if len(b) > 0 {
			if err := validateNBT(b); err != nil {
				return nil, fmt.Errorf("%s: %w", what, err)
			}
		}
		return b, nil
	}
	if settings, err = nbtBlob("settings"); err != nil {
		return
	}
	if userData, err = r.blob(); err != nil {
		return
	}
	if flags&FlagStats != 0 {
		stats, err = nbtBlob("stats")
		if err != nil {
			return
		}
		if err = checkStatsBlob(stats); err != nil {
			return
		}
	}
	// The §7 tags are a validity rule, so the reader enforces exactly what the
	// writer does.
	if err = checkSettingsBlob(settings); err != nil {
		return
	}
	return
}

// ReadMeta parses header fields and metadata blobs from a complete file without
// decoding any chunk data.
//
// It accepts ReadOptions so a caller can pass one policy to every reader, but
// MaxDecodedBytes does not apply here: no columns or section storages are
// decoded, and §8's own ceilings bound the body and its NBT.
func ReadMeta(file []byte, opts ...ReadOption) (*Meta, error) {
	_ = newReadConfig(opts)
	h, stored, err := parseFrame(file)
	if err != nil {
		return nil, err
	}
	body, err := decompressBody(h, stored, readConfig{})
	if err != nil {
		return nil, err
	}
	r := &reader{b: body}
	settings, userData, stats, err := readMetaBlobs(r, h.flags)
	if err != nil {
		return nil, err
	}
	return &Meta{
		Kind: h.kind, Mode: h.mode, Flags: h.flags, BlockVersion: h.blockVersion,
		Settings: cloneBytes(settings), UserData: cloneBytes(userData),
		Stats: cloneBytes(stats),
	}, nil
}

// ReadWorld decodes a complete world file. The registry must be finalized;
// palette entries that cannot be resolved against it decode as
// minecraft:info_update. MaxDecodedBytes bounds this one call, which holds
// every column at once.
func ReadWorld(file []byte, reg world.BlockRegistry, opts ...ReadOption) (*WorldData, error) {
	cfg := newReadConfig(opts)
	h, stored, err := parseFrame(file)
	if err != nil {
		return nil, err
	}
	if h.kind != KindWorld {
		return nil, corruptf("file kind %d is not a world", h.kind)
	}
	body, err := decompressBody(h, stored, cfg)
	if err != nil {
		return nil, err
	}

	r := &reader{b: body}
	d := &WorldData{}
	var stats []byte
	if d.Settings, d.UserData, stats, err = readMetaBlobs(r, h.flags); err != nil {
		return nil, err
	}
	_ = stats
	d.Settings = cloneBytes(d.Settings)
	d.UserData = cloneBytes(d.UserData)

	budget := newStorageBudget(cfg)
	if err := budget.chargePalette(r); err != nil {
		return nil, err
	}
	rids, unknown, unkStates, err := decodeBlockPalette(r, reg, h.blockVersion)
	if err != nil {
		return nil, err
	}
	if err := budget.chargePalette(r); err != nil {
		return nil, err
	}
	biomeIDs, bioUnknown, bioNames, err := decodeBiomePalette(r)
	if err != nil {
		return nil, err
	}
	budget.unknownBlocks, budget.unknownBiomes = unknown, bioUnknown
	blobs, err := decodeBlobTable(r)
	if err != nil {
		return nil, err
	}

	// Absent biome sections take the file's default when it names one, and
	// otherwise the fallback of an unresolved name (§4.7).
	defaultBiome := fallbackBiomeID()
	defaultUnknown := int32(-1)
	defaultRef := uint32(0)
	haveDefault := h.flags&FlagDefaultBiome != 0
	if haveDefault {
		ref := h.flags >> defaultBiomeShift
		if int(ref) >= len(biomeIDs) {
			return nil, corruptf("default biome reference %d out of range", ref)
		}
		defaultRef = ref
		defaultBiome = biomeIDs[ref]
		if bioUnknown != nil {
			defaultUnknown = bioUnknown[ref]
		}
	}

	chunkN, err := r.count(maxChunks, "chunk")
	if err != nil {
		return nil, err
	}
	haveLight := h.flags&FlagStoreLight != 0

	// Parse phase (serial): record boundaries are implicit, so records are
	// walked in order. The capacity is only a hint and is capped: a recRaw is
	// far larger than the smallest record, so sizing it from the count would
	// let a few kilobytes ask for gigabytes.
	raws := make([]recRaw, 0, min(chunkN, r.remaining()/8+1, maxPrealloc))
	// Blob ids are assigned in first-use order (§3.4): each reference repeats a
	// seen id or is exactly the next unseen one.
	used := make([]bool, len(blobs))
	nextID := uint64(0)
	src := tableBlobSource(blobs, used, &nextID)
	var prevX, prevZ int64
	var prevKey uint64
	for range chunkN {
		// Charged before the record is parsed, so a hostile chunk count stops
		// at the caller's ceiling. An empty record still costs a column.
		if err := budget.chargeColumns(1); err != nil {
			return nil, err
		}
		dx, err := r.svarint()
		if err != nil {
			return nil, err
		}
		dz, err := r.svarint()
		if err != nil {
			return nil, err
		}
		// Range-check in 64 bits: a wrapping sum would let two byte sequences
		// denote the same chunk position.
		sx, sz := prevX+dx, prevZ+dz
		if sx < math.MinInt32 || sx > math.MaxInt32 || sz < math.MinInt32 || sz > math.MaxInt32 {
			return nil, corruptf("chunk position (%d,%d) out of int32 range", sx, sz)
		}
		x, z := int32(sx), int32(sz)
		// Morton keys strictly ascend (§4), which rejects both duplicate chunks
		// and reordered records.
		if key := mortonKey(x, z); len(raws) > 0 && key <= prevKey {
			return nil, corruptf("chunk (%d,%d) is out of order or duplicated", x, z)
		} else {
			prevKey = key
		}
		rr, err := parseRecordBodyBudgeted(r, src, haveLight, x, z, budget)
		if err != nil {
			return nil, err
		}
		prevX, prevZ = int64(x), int64(z)
		raws = append(raws, rr)
	}
	if r.remaining() != 0 {
		return nil, corruptf("%d trailing bytes after last chunk", r.remaining())
	}
	if haveLight {
		any := false
		for i := range raws {
			for _, b := range raws[i].lightPresence {
				if b != 0 {
					any = true
					break
				}
			}
		}
		if !any {
			// Setting the flag without any light is a second encoding of the
			// same world with the flag clear (§2.3).
			return nil, corruptf("StoreLight is set but no section carries light")
		}
	}
	// §3.4: a blob no record references is content nothing reads.
	for i, u := range used {
		if !u {
			return nil, corruptf("blob %d is never referenced", i)
		}
	}

	// Apply phase (parallel): chunk construction and NBT decoding.
	air := reg.AirRuntimeID()
	cols := make([]Column, len(raws))
	errs := make([]error, len(raws))
	parallelFor(len(raws), 0, func(i int) {
		cols[i], errs[i] = applyRecord(&raws[i], reg, rids, biomeIDs, air, defaultBiome, defaultRef, haveDefault, defaultUnknown, unknown, unkStates, bioUnknown, bioNames)
	})
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	d.Columns = cols
	return d, nil
}

// blobSource resolves the next section blob of a record: solid mode reads a
// blob table reference, indexed mode parses inline blob bytes.
type blobSource func(r *reader) (decBlob, error)

// tableBlobSource returns a blobSource reading references into a blob table.
func tableBlobSource(blobs []decBlob, used []bool, nextID *uint64) blobSource {
	return func(r *reader) (decBlob, error) {
		ref, err := r.uvarint()
		if err != nil {
			return decBlob{}, err
		}
		// Compared unsigned: a reference past 2^63 turns negative as an int
		// and would pass a signed bound.
		if ref >= uint64(len(blobs)) {
			return decBlob{}, corruptf("section blob reference %d out of range", ref)
		}
		if nextID != nil {
			if ref > *nextID {
				return decBlob{}, corruptf("blob %d referenced before %d: ids are assigned in first-use order", ref, *nextID)
			}
			if ref == *nextID {
				*nextID++
			}
		}
		if used != nil {
			used[ref] = true
		}
		return blobs[ref], nil
	}
}

// recRaw is a parsed chunk record before the parallel apply phase. Byte slices
// alias the body. Section data has one entry per present section, in ascending
// order, so a hostile record with no sections present cannot force large
// allocations.
type recRaw struct {
	x, z          int32
	minSection    int64
	sectionN      int
	presence      []byte      // block presence bitset (aliases body)
	bioPresence   []byte      // biome presence bitset (aliases body)
	lightPresence []byte      // light presence bitset (aliases body)
	layers        [][]decBlob // one per present block section
	biomes        []decBlob   // one per present biome section
	light         []lightPair // one per present block section (aliasing body)
	bes           []beRawEntry
	ents          [][]byte
	tick          int64
	ticks         []tickRawEntry
	userData      []byte
}

type beRawEntry struct {
	packedXZ uint8
	y        int64
	nbt      []byte
}

type tickRawEntry struct {
	packedXZ uint8
	y        int64
	ref      uint64
	at       int64
}

// parseRecordBody reads one chunk record without applying it.
func parseRecordBody(r *reader, src blobSource, haveLight bool, x, z int32) (recRaw, error) {
	return parseRecordBodyBudgeted(r, src, haveLight, x, z, &storageBudget{limit: maxDecodedStorages})
}

// storageBudget bounds how many paletted storages one file decodes into, and
// how many bytes of live decoded state the caller will pay for.
//
// Both are charged at the same places. limit is §8's validity rule, so
// exceeding it makes the file corrupt. byteLimit is the caller's, and exceeding
// it reports ErrDecodeBudget instead.
type storageBudget struct {
	limit, used int
	// byteLimit is the caller's MaxDecodedBytes ceiling, already clamped to
	// §8's. Zero, which only hand-built budgets have, means §8's own.
	byteLimit, byteUsed int64

	// measured turns on charges for what a decode really allocates: section
	// headers, index words, palettes, sidecars, light and NBT. It is set only
	// when the caller passed MaxDecodedBytes, so the default accepts files by
	// the flat model alone.
	measured bool
	// unknownBlocks and unknownBiomes map palette references to unresolved
	// states (-1 when resolved), so a section is charged for its sidecar
	// entries.
	unknownBlocks, unknownBiomes []int32
}

// Measured costs, in bytes. They follow the allocations applyRecord makes and
// are rounded up; map and allocator overhead is approximated.
const (
	// sectionBytes is one section of a chunk with nothing in it: the sub
	// chunk, its slot, its biome storage and that storage's palette.
	sectionBytes = 256
	// paletteEntryBytes is one resolved global palette entry with its lookup
	// keys, which an indexed handle keeps for as long as it is open.
	paletteEntryBytes = 256
	// sidecarBytes is one preserved position, with the slack append leaves.
	sidecarBytes = 32
	// nbtContainerBytes is one decoded map or slice.
	nbtContainerBytes = 64
)

// chargeMeasured charges bytes that only an explicit caller limit counts.
func (b *storageBudget) chargeMeasured(n int64) error {
	if b == nil || !b.measured {
		return nil
	}
	return b.chargeBytes(n)
}

// chargePalette charges for the palette that starts at r without consuming it,
// so the refusal comes before the palette is built.
func (b *storageBudget) chargePalette(r *reader) error {
	if b == nil || !b.measured {
		return nil
	}
	return b.chargeBytes(paletteCost(r))
}

// paletteCost is the live cost of the palette starting at r. A malformed count
// costs nothing here: the palette decoder is about to refuse it.
func paletteCost(r *reader) int64 {
	peek := *r
	n, err := peek.count(maxPalette, "palette")
	if err != nil {
		return 0
	}
	return int64(n) * paletteEntryBytes
}

// chargeBlob charges for the storage a section blob becomes. Every reference
// builds its own storage, so a shared blob is charged once per reference.
func (b *storageBudget) chargeBlob(blob decBlob, unknown []int32) error {
	if b == nil || !b.measured {
		return nil
	}
	n := int64(len(blob.refs))*4 + int64(storageWordCount(storageSizeFor(len(blob.refs))))*4
	unresolved := func(ref uint32) bool { return int(ref) < len(unknown) && unknown[ref] >= 0 }
	if slices.ContainsFunc(blob.refs, unresolved) {
		if blob.width == widthUniform {
			n += sidecarBytes
		} else {
			var idx [4096]uint16
			if err := blobIndices(blob, len(blob.refs), &idx); err != nil {
				return err
			}
			for _, li := range idx {
				if unresolved(blob.refs[li]) {
					n += sidecarBytes
				}
			}
		}
	}
	return b.chargeBytes(n)
}

// blockSidecar and biomeSidecar return the reference maps chargeBlob needs,
// tolerating the nil budget the other charges accept.
func (b *storageBudget) blockSidecar() []int32 {
	if b == nil {
		return nil
	}
	return b.unknownBlocks
}

func (b *storageBudget) biomeSidecar() []int32 {
	if b == nil {
		return nil
	}
	return b.unknownBiomes
}

// chargeNBT charges for what an NBT blob decodes into: its scalars, and the
// maps and slices around them, which are where a small blob grows.
func (b *storageBudget) chargeNBT(blob []byte) error {
	if b == nil || !b.measured {
		return nil
	}
	containers, err := measureNBT(blob)
	if err != nil {
		return err
	}
	return b.chargeBytes(int64(len(blob))*4 + int64(containers)*nbtContainerBytes)
}

// newStorageBudget builds the budget one whole-file decode is held to.
func newStorageBudget(cfg readConfig) *storageBudget {
	return &storageBudget{limit: maxDecodedStorages, byteLimit: cfg.decodedByteCeiling(), measured: cfg.explicit()}
}

func (b *storageBudget) charge(n int) error {
	if b == nil {
		return nil
	}
	b.used += n
	if b.used > b.limit {
		return corruptf("file decodes into more than %d section storages", b.limit)
	}
	return b.chargeBytes(int64(n) * storageBytes)
}

// chargeEntries charges n entries of a per-chunk collection: block entities,
// entities or scheduled ticks. §8 bounds these per chunk only, so without this
// charge the caller's ceiling would not bound them per file.
func (b *storageBudget) chargeEntries(n int) error {
	if b == nil {
		return nil
	}
	return b.chargeBytes(int64(n) * entryBytes)
}

// chargeColumns charges n whole decoded columns: a solid chunk record, an
// indexed directory entry, or an indexed record being decoded on demand.
func (b *storageBudget) chargeColumns(n int) error {
	if b == nil {
		return nil
	}
	return b.chargeBytes(int64(n) * columnBytes)
}

// chargeBytes is the caller's half. It reports ErrDecodeBudget, which does not
// wrap ErrCorrupt: nothing here is a claim that the file is invalid.
func (b *storageBudget) chargeBytes(n int64) error {
	limit := b.byteLimit
	if limit <= 0 {
		limit = decodedBytesCeiling
	}
	b.byteUsed += n
	if b.byteUsed > limit {
		return fmt.Errorf("%w: decode reached %d bytes, the caller's limit is %d",
			ErrDecodeBudget, b.byteUsed, limit)
	}
	return nil
}

func parseRecordBodyBudgeted(r *reader, src blobSource, haveLight bool, x, z int32, budget *storageBudget) (recRaw, error) {
	rr := recRaw{x: x, z: z}
	var err error
	if rr.minSection, err = r.svarint(); err != nil {
		return rr, err
	}
	if rr.sectionN, err = r.count(maxSectionCnt, "section"); err != nil {
		return rr, err
	}
	if rr.sectionN == 0 {
		return rr, corruptf("chunk (%d,%d) has no sections", x, z)
	}
	// sectionN alone does not bound the span: a small chunk based far outside
	// the int16 block Y domain would have its section index silently narrowed.
	if rr.minSection < minSectionIdx || rr.minSection > maxSectionIdx ||
		rr.minSection+int64(rr.sectionN) > maxSectionIdx+1 {
		return rr, corruptf("chunk (%d,%d) spans sections %d..%d, outside the addressable range %d..%d",
			x, z, rr.minSection, rr.minSection+int64(rr.sectionN)-1, minSectionIdx, maxSectionIdx)
	}
	// Every section is built whether or not the record stores anything in it.
	if err := budget.chargeMeasured(int64(rr.sectionN) * sectionBytes); err != nil {
		return rr, err
	}

	var err2 error
	if rr.presence, err2 = r.take((rr.sectionN + 7) / 8); err2 != nil {
		return rr, err2
	}
	if err := bitsetTail(rr.presence, rr.sectionN); err != nil {
		return rr, err
	}
	for i := range rr.sectionN {
		if rr.presence[i/8]&(1<<(i%8)) == 0 {
			continue
		}
		layerN, err := r.count(maxLayers, "layer")
		if err != nil {
			return rr, err
		}
		if layerN == 0 {
			// A present section with no layers is a second encoding of an
			// absent section.
			return rr, corruptf("section %d is present but declares no layers", i)
		}
		// A blob reference is one byte and becomes a live storage, so bounding
		// the input does not bound the result.
		if err := budget.charge(layerN); err != nil {
			return rr, err
		}
		layers := make([]decBlob, layerN)
		for l := range layerN {
			if layers[l], err = src(r); err != nil {
				return rr, err
			}
			if err := budget.chargeBlob(layers[l], budget.blockSidecar()); err != nil {
				return rr, err
			}
		}
		rr.layers = append(rr.layers, layers)
	}

	if rr.bioPresence, err2 = r.take((rr.sectionN + 7) / 8); err2 != nil {
		return rr, err2
	}
	if err := bitsetTail(rr.bioPresence, rr.sectionN); err != nil {
		return rr, err
	}
	for i := range rr.sectionN {
		if rr.bioPresence[i/8]&(1<<(i%8)) == 0 {
			continue
		}
		blob, err := src(r)
		if err != nil {
			return rr, err
		}
		if err := budget.chargeBlob(blob, budget.biomeSidecar()); err != nil {
			return rr, err
		}
		rr.biomes = append(rr.biomes, blob)
	}

	if haveLight {
		if rr.lightPresence, err2 = r.take((rr.sectionN + 7) / 8); err2 != nil {
			return rr, err2
		}
		if err := bitsetTail(rr.lightPresence, rr.sectionN); err != nil {
			return rr, err
		}
		for i := range rr.sectionN {
			if rr.lightPresence[i/8]&(1<<(i%8)) == 0 {
				continue
			}
			flags, err := r.u8()
			if err != nil {
				return rr, err
			}
			if flags&^0x03 != 0 {
				return rr, corruptf("light flags %#x set reserved bits", flags)
			}
			if flags == 0 {
				return rr, corruptf("light entry for section %d carries no arrays", i)
			}
			var lp lightPair
			if flags&1 != 0 {
				if lp.block, err = r.take(lightArrayLen); err != nil {
					return rr, err
				}
			}
			if flags&2 != 0 {
				if lp.sky, err = r.take(lightArrayLen); err != nil {
					return rr, err
				}
			}
			if err := budget.chargeMeasured(int64(len(lp.block) + len(lp.sky))); err != nil {
				return rr, err
			}
			rr.light = append(rr.light, lp)
		}
	}

	beN, err := r.count(maxPerChunk, "block entity")
	if err != nil {
		return rr, err
	}
	// Charged on the declared count, before any entry is read.
	if err := budget.chargeEntries(beN); err != nil {
		return rr, err
	}
	for range beN {
		packed, err := r.u8()
		if err != nil {
			return rr, err
		}
		y, err := r.svarint()
		if err != nil {
			return rr, err
		}
		blob, err := r.blob()
		if err != nil {
			return rr, err
		}
		if err := budget.chargeNBT(blob); err != nil {
			return rr, err
		}
		rr.bes = append(rr.bes, beRawEntry{packedXZ: packed, y: y, nbt: blob})
	}

	entN, err := r.count(maxPerChunk, "entity")
	if err != nil {
		return rr, err
	}
	if err := budget.chargeEntries(entN); err != nil {
		return rr, err
	}
	for range entN {
		blob, err := r.blob()
		if err != nil {
			return rr, err
		}
		if err := budget.chargeNBT(blob); err != nil {
			return rr, err
		}
		rr.ents = append(rr.ents, blob)
	}

	if rr.tick, err = r.svarint(); err != nil {
		return rr, err
	}

	stN, err := r.count(maxPerChunk, "scheduled tick")
	if err != nil {
		return rr, err
	}
	if err := budget.chargeEntries(stN); err != nil {
		return rr, err
	}
	for range stN {
		packed, err := r.u8()
		if err != nil {
			return rr, err
		}
		y, err := r.svarint()
		if err != nil {
			return rr, err
		}
		ref, err := r.uvarint()
		if err != nil {
			return rr, err
		}
		at, err := r.svarint()
		if err != nil {
			return rr, err
		}
		rr.ticks = append(rr.ticks, tickRawEntry{packedXZ: packed, y: y, ref: ref, at: at})
	}

	userData, err := r.blob()
	if err != nil {
		return rr, err
	}
	rr.userData = userData
	return rr, nil
}

// applyRecord turns a parsed record into a Column: chunk construction, blob
// application and NBT decoding. Safe to run in parallel across records.
func applyRecord(rr *recRaw, reg world.BlockRegistry, rids, biomeIDs []uint32, air, defaultBiome, defaultRef uint32, haveDefault bool, defaultUnknown int32, unknown []int32, unkStates []BlockState, bioUnknown []int32, bioNames []string) (Column, error) {
	x, z := rr.x, rr.z
	rng := cube.Range{int(rr.minSection) * 16, int(rr.minSection+int64(rr.sectionN))*16 - 1}
	ch := chunk.New(reg, rng)
	subs := ch.Sub()
	if len(subs) != rr.sectionN {
		return Column{}, corruptf("chunk (%d,%d): range yields %d sections, record has %d", x, z, len(subs), rr.sectionN)
	}

	col := Column{X: x, Z: z}
	blockCur := 0
	for i := range rr.sectionN {
		if rr.presence[i/8]&(1<<(i%8)) == 0 {
			continue
		}
		// An all-air section must be absent, and trailing all-air layers must
		// be dropped (§4.3).
		layers := rr.layers[blockCur]
		if err := checkSectionCanonical(layers, rids, unknown, air, int32(rr.minSection)+int32(i)); err != nil {
			return Column{}, err
		}
		for l, blob := range layers {
			var report func(idx uint16, state uint32)
			if unknown != nil {
				report = func(idx uint16, state uint32) {
					col.Unknown = append(col.Unknown, UnknownBlock{
						Section: int32(rr.minSection) + int32(i), Layer: uint8(l),
						Index: idx, State: state,
					})
				}
			}
			if err := applyBlockBlob(subs[i], uint8(l), blob, rids, air, unknown, report); err != nil {
				return Column{}, err
			}
		}
		blockCur++
	}
	lightCur := 0
	for i := range rr.sectionN {
		if rr.lightPresence == nil || rr.lightPresence[i/8]&(1<<(i%8)) == 0 {
			continue
		}
		lp := rr.light[lightCur]
		lightCur++
		subSetLight(subs[i], cloneBytes(lp.block), cloneBytes(lp.sky))
	}
	bioCur := 0
	for i := range rr.sectionN {
		if rr.bioPresence[i/8]&(1<<(i%8)) == 0 {
			fillBiome(ch, i, defaultBiome)
			// The default biome can itself be unresolved. Without a sidecar
			// entry a read and rewrite would rename it to the fallback (§4.7).
			if defaultUnknown >= 0 {
				col.UnknownBiomes = append(col.UnknownBiomes, UnknownBlock{
					Section: int32(rr.minSection) + int32(i), Index: WholeStorage,
					State: uint32(defaultUnknown),
				})
			}
			continue
		}
		blob := rr.biomes[bioCur]
		// §4.7: a section uniformly the default biome must be absent. The width
		// alone settles uniformity because §3.3 forbids unused palette entries.
		if haveDefault && blob.width == widthUniform && blob.refs[0] == defaultRef {
			return Column{}, corruptf("section %d stores biomes uniformly the file's default, which must be omitted",
				int32(rr.minSection)+int32(i))
		}
		if err := applyBiomeBlob(ch, i, blob, biomeIDs); err != nil {
			return Column{}, err
		}
		if bioUnknown != nil {
			sec := int32(rr.minSection) + int32(i)
			if blob.width == widthUniform {
				if st := bioUnknown[blob.refs[0]]; st >= 0 {
					col.UnknownBiomes = append(col.UnknownBiomes, UnknownBlock{
						Section: sec, Index: WholeStorage, State: uint32(st),
					})
				}
			} else {
				var idx [4096]uint16
				if err := blobIndices(blob, len(blob.refs), &idx); err == nil {
					for pos, li := range idx {
						if st := bioUnknown[blob.refs[li]]; st >= 0 {
							col.UnknownBiomes = append(col.UnknownBiomes, UnknownBlock{
								Section: sec, Index: uint16(pos), State: uint32(st),
							})
						}
					}
				}
			}
		}
		bioCur++
	}

	col.Col = &chunk.Column{Chunk: ch}
	// §4: every position lies inside the record's span. Dragonfly indexes its
	// sub chunks with int16(y) and no bounds check, so an out-of-range Y would
	// panic the server.
	loY, hiY := rr.minSection*16, (rr.minSection+int64(rr.sectionN))*16-1
	var prevBE *beKey
	for _, be := range rr.bes {
		if be.y < loY || be.y > hiY {
			return Column{}, corruptf("block entity at Y %d is outside the chunk's span %d..%d", be.y, loY, hiY)
		}
		k := beKey{packedXZ: be.packedXZ, y: be.y}
		// §4.8 fixes the order. The ascent is strict, so it also enforces at
		// most one block entity per position.
		if prevBE != nil && !beAscends(*prevBE, k) {
			return Column{}, corruptf("block entities are out of order or repeat a position in chunk (%d,%d)", x, z)
		}
		cur := k
		prevBE = &cur
		data, err := unmarshalNBT(be.nbt)
		if err != nil {
			return Column{}, err
		}
		pos := cube.Pos{int(x)*16 + int(be.packedXZ&0xF), int(be.y), int(z)*16 + int(be.packedXZ>>4)}
		data["x"], data["y"], data["z"] = int32(pos.X()), int32(pos.Y()), int32(pos.Z())
		col.Col.BlockEntities = append(col.Col.BlockEntities, chunk.BlockEntity{Pos: pos, Data: data})
	}
	for i, blob := range rr.ents {
		data, err := unmarshalNBT(blob)
		if err != nil {
			return Column{}, err
		}
		id, ok := data["UniqueID"].(int64)
		if !ok {
			// Conforming writers always store UniqueID as a long, and zero is
			// legal and kept (§4.5). A missing or wrongly typed one gets an id
			// derived from the position and index, so the same record always
			// yields the same id.
			id = syntheticEntityID(x, z, i)
			data["UniqueID"] = id
		}
		col.Col.Entities = append(col.Col.Entities, chunk.Entity{ID: id, Data: data})
	}
	col.Col.Tick = rr.tick
	var prevTick *tickKey
	for _, t := range rr.ticks {
		if t.ref >= uint64(len(rids)) {
			return Column{}, corruptf("scheduled tick block reference %d out of range", t.ref)
		}
		if t.y < loY || t.y > hiY {
			return Column{}, corruptf("scheduled update at Y %d is outside the chunk's span %d..%d", t.y, loY, hiY)
		}
		k := tickKey{packedXZ: t.packedXZ, y: t.y, at: t.at, ref: t.ref}
		// Strict ascent over the whole key also enforces uniqueness.
		if prevTick != nil && !tickAscends(*prevTick, k) {
			return Column{}, corruptf("scheduled updates are out of order or repeat a key in chunk (%d,%d)", x, z)
		}
		curTick := k
		prevTick = &curTick
		pos := cube.Pos{int(x)*16 + int(t.packedXZ&0xF), int(t.y), int(z)*16 + int(t.packedXZ>>4)}
		if unknown != nil && unknown[t.ref] >= 0 {
			col.UnknownTicks = append(col.UnknownTicks, UnknownTick{
				Pos:   [3]int32{int32(pos.X()), int32(pos.Y()), int32(pos.Z())},
				At:    t.at,
				State: uint32(unknown[t.ref]),
			})
		}
		col.Col.ScheduledBlocks = append(col.Col.ScheduledBlocks, chunk.ScheduledBlockUpdate{
			Pos: pos, Block: rids[t.ref], Tick: t.at,
		})
	}
	col.UserData = cloneBytes(rr.userData)
	if len(col.Unknown) > 0 || len(col.UnknownTicks) > 0 {
		col.UnknownStates = unkStates
	}
	if len(col.UnknownBiomes) > 0 {
		col.UnknownBiomeNames = bioNames
	}
	return col, nil
}

// decodeRecordBody parses and applies a chunk record in one step (indexed
// mode's single-column path).
func decodeRecordBody(r *reader, reg world.BlockRegistry, rids, biomeIDs []uint32, air, defaultBiome, defaultRef uint32, haveDefault, haveLight bool, defaultUnknown int32, unknown []int32, unkStates []BlockState, bioUnknown []int32, bioNames []string, src blobSource, x, z int32, budget *storageBudget) (Column, error) {
	if err := budget.chargeColumns(1); err != nil {
		return Column{}, err
	}
	rr, err := parseRecordBodyBudgeted(r, src, haveLight, x, z, budget)
	if err != nil {
		return Column{}, err
	}
	return applyRecord(&rr, reg, rids, biomeIDs, air, defaultBiome, defaultRef, haveDefault, defaultUnknown, unknown, unkStates, bioUnknown, bioNames)
}

// blobIndices decodes a blob's 4096 local indices into out, validating them
// against the local palette size.
func blobIndices(blob decBlob, paletteLen int, out *[4096]uint16) error {
	// Compare as int: §3.3 allows a palette count of 65536, which would narrow
	// to zero in a uint16.
	n := paletteLen
	switch blob.width {
	case widthU8:
		for i := range 4096 {
			li := int(blob.idx[i])
			if li >= n {
				return corruptf("section index %d out of palette range %d", li, n)
			}
			out[i] = uint16(li)
		}
	case widthU16:
		for i := range 4096 {
			li := int(blob.idx[i*2]) | int(blob.idx[i*2+1])<<8
			if li >= n {
				return corruptf("section index %d out of palette range %d", li, n)
			}
			out[i] = uint16(li)
		}
	}
	return nil
}

// applyBlockBlob builds a storage from a section blob and places it into a sub
// chunk layer. When unknown is non-nil, positions referencing unresolved
// palette entries are reported so callers can preserve the original states.
func applyBlockBlob(sub *chunk.SubChunk, layer uint8, blob decBlob, rids []uint32, air uint32, unknown []int32, report func(idx uint16, state uint32)) error {
	local := make([]uint32, len(blob.refs))
	localUnk := make([]int32, len(blob.refs))
	anyUnk := false
	for i, ref := range blob.refs {
		if int(ref) >= len(rids) {
			return corruptf("block palette reference %d out of range", ref)
		}
		local[i] = rids[ref]
		localUnk[i] = -1
		if unknown != nil && unknown[ref] >= 0 {
			localUnk[i] = unknown[ref]
			anyUnk = true
		}
	}
	if blob.width == widthUniform {
		// Report before the air check below: the placeholder may itself be air,
		// and the preserved state would be lost on re-encode.
		if anyUnk && report != nil && localUnk[0] >= 0 {
			report(WholeStorage, uint32(localUnk[0]))
		}
		if local[0] == air && !anyUnk {
			// Leave a uniform-air layer unrepresented; subSetLayer pads it when
			// a higher layer follows.
			return nil
		}
		subSetLayer(sub, int(layer), makeStorage(local, nil))
		return nil
	}
	var idx [4096]uint16
	if err := blobIndices(blob, len(local), &idx); err != nil {
		return err
	}
	if anyUnk && report != nil {
		for i, li := range idx {
			if st := localUnk[li]; st >= 0 {
				report(uint16(i), uint32(st))
			}
		}
	}
	subSetLayer(sub, int(layer), makeStorage(local, &idx))
	return nil
}

// applyBiomeBlob builds a biome storage from a decoded blob and installs it
// into one section of a chunk.
func applyBiomeBlob(ch *chunk.Chunk, secIdx int, blob decBlob, biomeIDs []uint32) error {
	local := make([]uint32, len(blob.refs))
	for i, ref := range blob.refs {
		if int(ref) >= len(biomeIDs) {
			return corruptf("biome palette reference %d out of range", ref)
		}
		local[i] = biomeIDs[ref]
	}
	if blob.width == widthUniform {
		chunkSetBiomes(ch, secIdx, makeStorage(local, nil))
		return nil
	}
	var idx [4096]uint16
	if err := blobIndices(blob, len(local), &idx); err != nil {
		return err
	}
	chunkSetBiomes(ch, secIdx, makeStorage(local, &idx))
	return nil
}

// fillBiome sets one section of a chunk to a uniform biome.
func fillBiome(ch *chunk.Chunk, secIdx int, id uint32) {
	chunkSetBiomes(ch, secIdx, makeStorage([]uint32{id}, nil))
}

// tickKey identifies a scheduled update by everything §4.8 orders it on.
type tickKey struct {
	packedXZ uint8
	y        int64
	at       int64
	ref      uint64
}

// checkSectionCanonical rejects a present section whose last stored layer is
// all air (§4.3). A layer holding a preserved unresolved state is not air,
// whatever its placeholder resolves to.
func checkSectionCanonical(layers []decBlob, rids []uint32, unknown []int32, air uint32, sec int32) error {
	// This also covers a section whose layers are all air, since its last layer
	// is.
	if uniformAirBlob(layers[len(layers)-1], rids, unknown, air) {
		return corruptf("section %d ends in an all-air layer, so it is either absent or shorter", sec)
	}
	return nil
}

// uniformAirBlob reports whether a blob resolves to air everywhere.
func uniformAirBlob(b decBlob, rids []uint32, unknown []int32, air uint32) bool {
	if len(b.refs) != 1 {
		return false
	}
	ref := b.refs[0]
	if int(ref) >= len(rids) || rids[ref] != air {
		return false
	}
	// A preserved state is content even when its placeholder is air.
	return unknown == nil || unknown[ref] < 0
}

// beKey identifies a block entity by the position the record stores.
type beKey struct {
	packedXZ uint8
	y        int64
}

// beAscends reports whether b follows a in the (y, z, x) order §4.8 fixes.
func beAscends(a, b beKey) bool {
	if a.y != b.y {
		return a.y < b.y
	}
	az, bz := a.packedXZ>>4, b.packedXZ>>4
	if az != bz {
		return az < bz
	}
	return a.packedXZ&0xF < b.packedXZ&0xF
}

// tickAscends reports whether b follows a in the (y, z, x, tick, reference)
// order §4.8 fixes.
func tickAscends(a, b tickKey) bool {
	if a.y != b.y {
		return a.y < b.y
	}
	if az, bz := a.packedXZ>>4, b.packedXZ>>4; az != bz {
		return az < bz
	}
	if ax, bx := a.packedXZ&0xF, b.packedXZ&0xF; ax != bx {
		return ax < bx
	}
	if a.at != b.at {
		return a.at < b.at
	}
	return a.ref < b.ref
}

// syntheticEntityID derives a stable non-zero entity ID for a record that
// carries none.
func syntheticEntityID(x, z int32, index int) int64 {
	h := xxhash.New()
	var b [16]byte
	binary.LittleEndian.PutUint32(b[0:4], uint32(x))
	binary.LittleEndian.PutUint32(b[4:8], uint32(z))
	binary.LittleEndian.PutUint64(b[8:16], uint64(index))
	_, _ = h.Write(b[:])
	id := int64(h.Sum64() &^ (1 << 63)) // keep it positive
	if id == 0 {
		id = 1
	}
	return id
}

// cloneBytes copies b, returning nil for empty input.
func cloneBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}
