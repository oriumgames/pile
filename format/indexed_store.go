package format

import (
	"errors"
	"fmt"
	"strings"

	"github.com/cespare/xxhash/v2"
)

// paletteOverride records a pending palette entry whose block version
// differs from the segment's own.
type paletteOverride struct {
	index   uint64
	version int32
}

// addState assigns (or returns) the palette index of a preserved unknown
// state, queueing new entries for the next checkpoint's segment.
func (w *IndexedWorld) addState(bs BlockState) uint32 {
	version := normaliseStateVersion(bs.Version)
	key := preservedStateKey(bs.Name, bs.Properties, bs.Version)
	if idx, ok := w.stateIdx[key]; ok {
		return idx
	}
	if err := w.reservePaletteEntry(checkState(bs.Name, bs.Properties)); err != nil {
		return 0
	}
	idx := uint32(len(w.rids))
	w.stateIdx[key] = idx
	w.newStateKeys = append(w.newStateKeys, key)
	w.rids = append(w.rids, placeholderRid(w.reg))
	w.unknown = append(w.unknown, int32(len(w.unkStates)))
	w.unkStates = append(w.unkStates, bs)
	w.identity = append(w.identity, idx)
	w.pendingBlock.str(bs.Name)
	encodeProps(&w.pendingBlock, bs.Properties)
	if version != 0 {
		// This state is expressed at a different version than the segment it
		// lands in (a preserved unknown state carried through compaction).
		w.pendingOverride = append(w.pendingOverride, paletteOverride{
			index: uint64(w.pendingBlkN), version: version,
		})
	}
	w.pendingBlkN++
	return idx
}

// addBlock assigns (or returns) the palette index of a runtime ID, queueing
// new entries for the next checkpoint's segment.
func (w *IndexedWorld) addBlock(rid uint32) uint32 {
	if idx, ok := w.blockIdx[rid]; ok {
		return idx
	}
	name, props, found := w.reg.RuntimeIDToState(rid)
	if !found {
		// As in the solid builder: an unknown runtime ID stored as air is a
		// block lost without a word, and a section holding nothing else becomes
		// an all-air section the reader refuses. Refuse the Store instead.
		w.noteErr(fmt.Errorf("pile: block runtime ID %d is not in the registry", rid))
		return 0
	}
	// Key by the state, not by the runtime ID. A registry may number the same
	// state twice, and the palette holds one entry per unique state: the solid
	// builder merges such aliases, so indexed mode must too or the same
	// content would encode differently depending on which writer produced it.
	key := preservedStateKey(name, props, 0)
	if idx, ok := w.stateIdx[key]; ok {
		w.blockIdx[rid] = idx
		w.newBlockKeys = append(w.newBlockKeys, rid)
		return idx
	}
	if err := w.reservePaletteEntry(checkState(name, props)); err != nil {
		return 0
	}
	idx := uint32(len(w.rids))
	w.blockIdx[rid] = idx
	w.stateIdx[key] = idx
	w.newBlockKeys = append(w.newBlockKeys, rid)
	w.newStateKeys = append(w.newStateKeys, key)
	w.rids = append(w.rids, rid)
	w.unknown = append(w.unknown, -1)
	w.identity = append(w.identity, idx)
	w.pendingBlock.str(name)
	encodeProps(&w.pendingBlock, props)
	w.pendingBlkN++
	return idx
}

// reservePaletteEntry records the first reason a new block palette entry
// cannot be admitted, without mutating anything. Solid mode validates states
// when it finalizes its palette; indexed mode appends entries as they arrive
// and has no such moment, so the same rules are applied at admission. The
// error is sticky and surfaces from Store, because addBlock and addState sit
// behind resolveColumn's callback signature and cannot return one.
func (w *IndexedWorld) reservePaletteEntry(err error) error {
	if err == nil && len(w.rids) >= maxPalette {
		err = fmt.Errorf("pile: %d block states exceeds limit %d", len(w.rids)+1, maxPalette)
	}
	return w.noteErr(err)
}

// noteErr records a rejection without asserting anything about capacity. The
// block and biome palettes have separate limits and separate references, so a
// biome must not be refused because the block palette is full.
func (w *IndexedWorld) noteErr(err error) error {
	if err != nil && w.paletteErr == nil {
		w.paletteErr = err
	}
	return err
}

// addBiome assigns (or returns) the palette index of a biome name.
func (w *IndexedWorld) addBiome(name string) uint32 {
	if idx, ok := w.biomeIdx[name]; ok {
		return idx
	}
	if err := w.noteErr(checkString(name, "biome name")); err != nil {
		return 0
	}
	if !strings.Contains(name, ":") {
		w.noteErr(fmt.Errorf("pile: biome name %q is not namespaced", name))
		return 0
	}
	if len(w.biomeNames) >= maxPalette {
		w.noteErr(fmt.Errorf("pile: %d biomes exceeds limit %d", len(w.biomeNames)+1, maxPalette))
		return 0
	}
	idx := uint32(len(w.biomeNames))
	w.biomeIdx[name] = idx
	w.newBiomeKeys = append(w.newBiomeKeys, name)
	w.biomeNames = append(w.biomeNames, name)
	w.biomeIdent = append(w.biomeIdent, idx)
	// A name the runtime cannot resolve decodes as the fallback, and the entry
	// records the original so a read before the next checkpoint sees it too.
	// Appending -1 unconditionally left the mapping empty until the segment had
	// been written and loaded back, so a read-and-rewrite in between replaced
	// the biome with the fallback.
	id, unknown := fallbackBiomeID(), int32(-1)
	if b, ok := lookupBiome(name); ok {
		id = uint32(b.EncodeBiome())
	} else {
		unknown = int32(len(w.biomeUnkName))
		w.biomeUnkName = append(w.biomeUnkName, name)
	}
	w.biomeIDs = append(w.biomeIDs, id)
	w.biomeUnknown = append(w.biomeUnknown, unknown)
	w.pendingBiome.str(name)
	w.pendingBioN++
	return idx
}

// paletteSnapshot records how far the palettes had grown, so a failed Store
// can wind them back. Every palette structure is append-only within a
// checkpoint, so lengths are enough to undo one; the maps are the exception,
// and the keys a Store inserts are journalled as it goes rather than copied
// out wholesale beforehand. Copying cost a duplicate of all three maps on
// every store, so the price of storing a column grew with the palette the
// world had already accumulated instead of with what the column contributed.
type paletteSnapshot struct {
	rids, identity       int
	unknown, unkStates   int
	blockKeys            int
	stateKeys            int
	biomeKeys            int
	biomeIDs, biomeIdent int
	biomeNames           int
	biomeUnknown         int
	biomeUnkName         int
	pendingBlockLen      int
	pendingBlkN          int
	pendingOverride      int
	pendingBiomeLen      int
	pendingBioN          int
}

func (w *IndexedWorld) snapshotPalettes() paletteSnapshot {
	return paletteSnapshot{
		rids: len(w.rids), identity: len(w.identity),
		unknown: len(w.unknown), unkStates: len(w.unkStates),
		blockKeys: len(w.newBlockKeys),
		stateKeys: len(w.newStateKeys),
		biomeKeys: len(w.newBiomeKeys),
		biomeIDs:  len(w.biomeIDs), biomeIdent: len(w.biomeIdent),
		biomeNames: len(w.biomeNames), biomeUnknown: len(w.biomeUnknown),
		biomeUnkName:    len(w.biomeUnkName),
		pendingBlockLen: w.pendingBlock.len(), pendingBlkN: w.pendingBlkN,
		pendingOverride: len(w.pendingOverride),
		pendingBiomeLen: w.pendingBiome.len(), pendingBioN: w.pendingBioN,
	}
}

func (w *IndexedWorld) restorePalettes(s paletteSnapshot) {
	w.rids = w.rids[:s.rids]
	w.identity = w.identity[:s.identity]
	w.unknown = w.unknown[:s.unknown]
	w.unkStates = w.unkStates[:s.unkStates]
	for _, k := range w.newBlockKeys[s.blockKeys:] {
		delete(w.blockIdx, k)
	}
	for _, k := range w.newStateKeys[s.stateKeys:] {
		delete(w.stateIdx, k)
	}
	for _, k := range w.newBiomeKeys[s.biomeKeys:] {
		delete(w.biomeIdx, k)
	}
	w.newBlockKeys = w.newBlockKeys[:s.blockKeys]
	w.newStateKeys = w.newStateKeys[:s.stateKeys]
	w.newBiomeKeys = w.newBiomeKeys[:s.biomeKeys]
	w.biomeIDs = w.biomeIDs[:s.biomeIDs]
	w.biomeIdent = w.biomeIdent[:s.biomeIdent]
	w.biomeNames = w.biomeNames[:s.biomeNames]
	w.biomeUnknown = w.biomeUnknown[:s.biomeUnknown]
	w.biomeUnkName = w.biomeUnkName[:s.biomeUnkName]
	w.pendingBlock.b = w.pendingBlock.b[:s.pendingBlockLen]
	w.pendingBlkN = s.pendingBlkN
	w.pendingOverride = w.pendingOverride[:s.pendingOverride]
	w.pendingBiome.b = w.pendingBiome.b[:s.pendingBiomeLen]
	w.pendingBioN = s.pendingBioN
}

// Store encodes and appends a column, replacing any previous record at its
// position. The column is read, not retained; the caller keeps ownership.
func (w *IndexedWorld) Store(c Column) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.readOnly {
		return ErrReadOnlyFile
	}
	if w.closed {
		return errors.New("pile: indexed world is closed")
	}
	if err := validateColumn(c); err != nil {
		return err
	}
	// The column ceiling, checked before the column is encoded so a refused
	// Store costs nothing. There used to be a second copy of this check further
	// down, against maxDirEntries, from when the two constants differed by
	// three orders of magnitude; they are one number now, so the second copy
	// had no input that could reach it.
	if _, exists := w.dir[[2]int32{c.X, c.Z}]; !exists && len(w.dir) >= maxChunks {
		return fmt.Errorf("pile: indexed world already holds %d chunks, the format limit", maxChunks)
	}
	cr := extractColumnRaw(c, w.opts.SkipBiomes, w.opts.StoreLight, placeholderRid(w.reg))
	if cr.err != nil {
		return fmt.Errorf("pile: encode chunk (%d,%d): %w", c.X, c.Z, cr.err)
	}
	// Resolving a column appends to the cumulative and pending palettes as it
	// goes, and the first entry it cannot admit is only reported afterwards.
	// A rejected Store must leave nothing behind: entries added before the bad
	// one are valid but unreferenced, and would still reach the next
	// checkpoint, so an empty world that refused a column would not encode
	// like an empty world that never saw one.
	w.newBlockKeys = w.newBlockKeys[:0]
	w.newStateKeys = w.newStateKeys[:0]
	w.newBiomeKeys = w.newBiomeKeys[:0]
	snap := w.snapshotPalettes()
	// Any failure from here on has to wind the palettes back, not just the
	// one the palette itself reported: a record that is too large, a frame
	// that will not append, or a directory that is full all leave the same
	// unreferenced entries behind, and they would still reach the next
	// checkpoint.
	committed := false
	defer func() {
		if !committed {
			w.restorePalettes(snap)
		}
	}()
	// Indexed palettes are first-seen order with no frequency sorting, so
	// nothing there consumes a reference count.
	ci := resolveColumn(&cr, w.addBlock, w.addBiome, w.addState, func(uint32) {}, func(uint32) {})
	if w.paletteErr != nil {
		err := w.paletteErr
		w.paletteErr = nil
		return fmt.Errorf("pile: chunk (%d,%d): %w", c.X, c.Z, err)
	}
	cb := buildColBlobs(&ci, w.identity, w.biomeIdent, 0, false)
	body := &writer{b: make([]byte, 0, 8<<10)}
	encodeRecordBody(body, &ci, &cb, w.identity, w.opts.StoreLight, func(bw *writer, blob []byte) {
		bw.raw(blob)
	})
	if n := body.len(); n > maxDecodedFrame {
		// The reader caps a frame's decompressed size; refuse to write a
		// record this process could not read back.
		return fmt.Errorf("pile: chunk (%d,%d) encodes to %d bytes, limit %d", c.X, c.Z, n, maxDecodedFrame)
	}
	ref, stored, err := w.appendFrame(body.bytes())
	if err != nil {
		return err
	}
	key := [2]int32{c.X, c.Z}
	if prev, ok := w.dir[key]; ok {
		w.liveBytes -= int64(prev.length)
	}
	w.dir[key] = dirEntry{off: ref.off, length: ref.length, hash: xxhash.Sum64(stored)}
	w.liveBytes += int64(ref.length)
	w.recordsDirty = true
	committed = true
	return nil
}

// Column reads and decodes the column at a position. Returns ErrNoColumn if
// none is stored.
func (w *IndexedWorld) Column(x, z int32) (Column, error) {
	w.mu.Lock()
	body, rids, biomeIDs, unknown, unkStates, bioUnknown, bioNames, storeLight, err := w.fetchRecordLocked(x, z)
	// Snapshotted under the lock for the same reason the palettes above are:
	// recordBudget reads the live directory, which a concurrent Store grows.
	budget := w.recordBudget()
	w.mu.Unlock()
	if err != nil {
		return Column{}, err
	}
	return w.applyRecordBody(body, rids, biomeIDs, unknown, unkStates, bioUnknown, bioNames, storeLight, x, z, budget)
}

// columnHeld is Column with w.mu held for the entire call (used by Compact so
// no Store can interleave).
func (w *IndexedWorld) columnHeld(x, z int32) (Column, error) {
	body, rids, biomeIDs, unknown, unkStates, bioUnknown, bioNames, storeLight, err := w.fetchRecordLocked(x, z)
	if err != nil {
		return Column{}, err
	}
	return w.applyRecordBody(body, rids, biomeIDs, unknown, unkStates, bioUnknown, bioNames, storeLight, x, z, w.recordBudget())
}

// fetchRecordLocked reads, verifies and decompresses a record frame. Caller
// holds w.mu.
func (w *IndexedWorld) fetchRecordLocked(x, z int32) (body []byte, rids, biomeIDs []uint32, unknown []int32, unkStates []BlockState, bioUnknown []int32, bioNames []string, storeLight bool, err error) {
	e, ok := w.dir[[2]int32{x, z}]
	if !ok {
		return nil, nil, nil, nil, nil, nil, nil, false, ErrNoColumn
	}
	stored := make([]byte, e.length)
	if _, err := w.f.ReadAt(stored, e.off); err != nil {
		return nil, nil, nil, nil, nil, nil, nil, false, err
	}
	if xxhash.Sum64(stored) != e.hash {
		return nil, nil, nil, nil, nil, nil, nil, false, fmt.Errorf("%w: record (%d,%d) checksum mismatch", ErrChecksum, x, z)
	}
	if w.compressed {
		dec := sharedFrameDecoder()
		if w.dictCodec != nil {
			dec = w.dictCodec.dec
		}
		body, err = dec.decodeAll(stored, nil)
		if err != nil {
			return nil, nil, nil, nil, nil, nil, nil, false, corruptf("decompress record (%d,%d): %v", x, z, err)
		}
	} else {
		// The ceiling is a rule about the record, so an uncompressed one past
		// it is just as invalid as a compressed one that decodes past it.
		if len(stored) > maxDecodedFrame {
			return nil, nil, nil, nil, nil, nil, nil, false,
				corruptf("record (%d,%d) is %d bytes, limit %d", x, z, len(stored), maxDecodedFrame)
		}
		body = stored
	}
	// Every palette slice the decode needs is snapshotted here, under the lock.
	// Reading any of them off the struct afterwards races a concurrent Store or
	// Compact, and a stale length against fresh references is an index panic.
	return body, w.rids, w.biomeIDs, w.unknown, w.unkStates, w.biomeUnknown, w.biomeUnkName, w.opts.StoreLight, nil
}

// applyRecordBody decodes a fetched record body into a Column.
func (w *IndexedWorld) applyRecordBody(body []byte, rids, biomeIDs []uint32, unknown []int32, unkStates []BlockState, bioUnknown []int32, bioNames []string, storeLight bool, x, z int32, budget *storageBudget) (Column, error) {
	r := &reader{b: body}
	// Indexed mode never elides a biome section, so it names no default; a
	// section absent because biomes were skipped still takes the version-stable
	// fallback rather than a numeric id.
	col, err := decodeRecordBody(r, w.reg, rids, biomeIDs, w.reg.AirRuntimeID(), fallbackBiomeID(), 0, false, storeLight, -1, unknown, unkStates,
		bioUnknown, bioNames,
		func(r *reader) (decBlob, error) { return decodeOneBlob(r) }, x, z, budget)
	if err != nil {
		return Column{}, err
	}
	if r.remaining() != 0 {
		return Column{}, corruptf("%d trailing bytes in record (%d,%d)", r.remaining(), x, z)
	}
	return col, nil
}

// metaFrameLen returns the encoded size of a metadata frame, so the aggregate
// can be checked where the blobs arrive rather than where they are written.
func metaFrameLen(blobs ...[]byte) int {
	w := &writer{}
	for _, b := range blobs {
		w.blob(b)
	}
	return w.len()
}

// SetMeta replaces the metadata blobs, persisted on the next checkpoint. It
// rejects blobs the decoder would refuse, so a checkpoint can never write a
// file that fails to reopen (which would silently roll back to an older
// checkpoint, losing chunks stored since).
func (w *IndexedWorld) SetMeta(settings, userData []byte) error {
	// Refuse where a store would. Reporting success on a world that can never
	// persist the change leaves Meta answering with something no reader will
	// ever see.
	w.mu.Lock()
	readOnly, closed := w.readOnly, w.closed
	w.mu.Unlock()
	if readOnly {
		return ErrReadOnlyFile
	}
	if closed {
		return errors.New("pile: indexed world is closed")
	}
	for _, b := range []struct {
		p    []byte
		what string
		nbt  bool
	}{
		{settings, "world settings blob", true},
		{userData, "world user data", false},
	} {
		if err := checkBlob(b.p, b.what); err != nil {
			return err
		}
		// checkBlob only bounds the length. The reader also demands canonical
		// NBT of the designated blobs, and a checkpoint that fails to reopen
		// rolls the world back to an older one, losing every chunk stored
		// since, so the check belongs here rather than at write time.
		if b.nbt && len(b.p) > 0 {
			if err := validateNBT(b.p); err != nil {
				return fmt.Errorf("pile: %s: %w", b.what, err)
			}
		}
	}
	if err := checkSettingsBlob(settings); err != nil {
		return err
	}
	// The blobs go into one frame, and the frame has its own ceiling. Two
	// individually legal 16 MiB blobs no longer reach it -- four did, before
	// the border and the markers left -- so this cannot currently fire. It
	// stays because metaFrameLen also counts the length prefixes and a third
	// blob would make it live again, and because checking only the parts is
	// how SetMeta would report success while every later checkpoint failed,
	// which is the rollback this call exists to prevent.
	if n := metaFrameLen(settings, userData); n > maxDecodedFrame {
		return fmt.Errorf("pile: metadata frame is %d bytes, limit %d", n, maxDecodedFrame)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.settings, w.userData = cloneBytes(settings), cloneBytes(userData)
	w.metaDirty = true
	return nil
}
