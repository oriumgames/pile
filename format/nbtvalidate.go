package format

// Bounded structural validation for little-endian NBT. gophertunnel's decoder
// allocates list and array backing storage from declared lengths before
// reading elements, so a few hostile bytes can request a multi-gigabyte
// allocation that no recover() can catch; it also recurses per nesting level,
// so deeply nested input can exhaust the stack. Every blob is therefore walked
// here first: each declared length must fit the bytes that remain, and nesting
// is capped, and the number of values the blob decodes into is bounded because
// the byte bound alone does not cover a list of empty compounds. The walk is a
// single linear pass; it allocates one string per compound key it compares.

// maxNBTDepth bounds compound/list nesting.
const maxNBTDepth = 64

// nbtWalker is a bounds-checked cursor over an NBT blob.
type nbtWalker struct {
	b   []byte
	off int
	// elems counts the containers the blob will decode into. Lengths are
	// bounded against the bytes that remain, which bounds arrays but not
	// containers nested in containers: an empty compound is a handful of bytes
	// and a whole map, whether it sits in a list or in another compound.
	elems int
}

// count charges n decoded containers against the blob's budget. Only values
// that allocate one object each are charged: scalars inside a list or an array
// share a single slice and cost nothing here.
func (w *nbtWalker) count(n int) error {
	w.elems += n
	if w.elems > maxNBTElements {
		return corruptf("nbt: more than %d values", maxNBTElements)
	}
	return nil
}

func (w *nbtWalker) remaining() int { return len(w.b) - w.off }

func (w *nbtWalker) skip(n int) error {
	if n < 0 || w.remaining() < n {
		return corruptf("nbt: truncated (want %d bytes, have %d)", n, w.remaining())
	}
	w.off += n
	return nil
}

func (w *nbtWalker) u8() (byte, error) {
	if w.remaining() < 1 {
		return 0, corruptf("nbt: truncated tag")
	}
	v := w.b[w.off]
	w.off++
	return v, nil
}

func (w *nbtWalker) u16() (int, error) {
	if w.remaining() < 2 {
		return 0, corruptf("nbt: truncated length")
	}
	v := int(w.b[w.off]) | int(w.b[w.off+1])<<8
	w.off += 2
	return v, nil
}

func (w *nbtWalker) i32() (int32, error) {
	if w.remaining() < 4 {
		return 0, corruptf("nbt: truncated length")
	}
	v := int32(uint32(w.b[w.off]) | uint32(w.b[w.off+1])<<8 |
		uint32(w.b[w.off+2])<<16 | uint32(w.b[w.off+3])<<24)
	w.off += 4
	return v, nil
}

// name reads a tag name (u16 length + bytes) and returns it.
func (w *nbtWalker) name() (string, error) {
	n, err := w.u16()
	if err != nil {
		return "", err
	}
	// Refuse the length here rather than leaving it to the NBT reader below,
	// which takes it as a signed int16 and fails with "unexpected buffer end"
	// several layers away from the cause. Same accept/reject boundary, an
	// error that says which rule.
	if n > maxNBTStringWrite {
		return "", corruptf("nbt: compound key of %d bytes, past the %d a Bedrock NBT reader can address", n, maxNBTStringWrite)
	}
	if w.remaining() < n {
		return "", corruptf("nbt: truncated name (want %d bytes, have %d)", n, w.remaining())
	}
	s := string(w.b[w.off : w.off+n])
	w.off += n
	return s, nil
}

// minPayloadSize is the smallest number of bytes a payload of the given tag
// type can occupy. Used to bound element counts before iterating.
func minPayloadSize(t byte) (int, bool) {
	switch t {
	case tagByte:
		return 1, true
	case tagShort:
		return 2, true
	case tagInt, tagFloat:
		return 4, true
	case tagLong, tagDouble:
		return 8, true
	case tagString:
		return 2, true // length prefix only
	case tagByteArray, tagIntArray, tagLongArray:
		return 4, true // length prefix only
	case tagList:
		return 5, true // element type + count
	case tagCompound:
		return 1, true // TAG_End
	}
	return 0, false
}

// validateNBT checks that a blob is a structurally sound little-endian NBT
// compound whose declared lengths all fit within it.
func validateNBT(b []byte) error {
	_, err := measureNBT(b)
	return err
}

// measureNBT validates a blob and reports how many containers it decodes into,
// the root included.
func measureNBT(b []byte) (containers int, err error) {
	w := &nbtWalker{b: b}
	if err := w.root(); err != nil {
		return 0, err
	}
	return w.elems + 1, nil
}

// root validates a whole blob: one unnamed compound and nothing after it.
func (w *nbtWalker) root() error {
	t, err := w.u8()
	if err != nil {
		return err
	}
	if t != tagCompound {
		return corruptf("nbt: root tag type %d is not a compound", t)
	}
	root, err := w.name()
	if err != nil {
		return err
	}
	if root != "" {
		// One canonical envelope: the root compound is unnamed.
		return corruptf("nbt: root compound must be unnamed, got %q", root)
	}
	if err := w.payload(tagCompound, 0); err != nil {
		return err
	}
	if w.remaining() != 0 {
		return corruptf("nbt: %d trailing bytes", w.remaining())
	}
	return nil
}

// payload validates one tag payload of the given type.
func (w *nbtWalker) payload(t byte, depth int) error {
	if depth > maxNBTDepth {
		return corruptf("nbt: nesting deeper than %d", maxNBTDepth)
	}
	switch t {
	case tagByte:
		return w.skip(1)
	case tagShort:
		return w.skip(2)
	case tagInt, tagFloat:
		return w.skip(4)
	case tagLong, tagDouble:
		return w.skip(8)
	case tagString:
		n, err := w.u16()
		if err != nil {
			return err
		}
		if n > maxNBTStringWrite {
			return corruptf("nbt: string of %d bytes, past the %d a Bedrock NBT reader can address", n, maxNBTStringWrite)
		}
		return w.skip(n)
	case tagByteArray, tagIntArray, tagLongArray:
		n, err := w.i32()
		if err != nil {
			return err
		}
		if n < 0 {
			return corruptf("nbt: negative array length %d", n)
		}
		elem := 1
		if t == tagIntArray {
			elem = 4
		} else if t == tagLongArray {
			elem = 8
		}
		if int64(n)*int64(elem) > int64(w.remaining()) {
			return corruptf("nbt: array of %d elements exceeds remaining input", n)
		}
		return w.skip(int(n) * elem)
	case tagList:
		et, err := w.u8()
		if err != nil {
			return err
		}
		n, err := w.i32()
		if err != nil {
			return err
		}
		if n < 0 {
			return corruptf("nbt: negative list length %d", n)
		}
		if n == 0 {
			// Canonical form: an empty list carries no element type, so only
			// TAG_End is valid. Any other type would be a second encoding of
			// the same value.
			if et != tagEnd {
				return corruptf("nbt: empty list declares element type %d, want TAG_End", et)
			}
			return nil
		}
		if et == tagEnd {
			return corruptf("nbt: non-empty list declares TAG_End element type")
		}
		minSize, ok := minPayloadSize(et)
		if !ok {
			return corruptf("nbt: unknown list element type %d", et)
		}
		// Bound the count before iterating: the declared elements must be
		// able to fit in what remains.
		if int64(n)*int64(minSize) > int64(w.remaining()) {
			return corruptf("nbt: list of %d elements (type %d) exceeds remaining input", n, et)
		}
		// A list of scalars decodes into one slice, so its length costs
		// nothing per element. A list of compounds or of lists decodes into
		// one container per element, and that is the amplification: an empty
		// compound is a single byte and a whole map.
		if et == tagCompound || et == tagList {
			if err := w.count(int(n)); err != nil {
				return err
			}
		}
		for range n {
			if err := w.payload(et, depth+1); err != nil {
				return err
			}
		}
		return nil
	case tagCompound:
		// Keys must be unique and strictly ascending: duplicates are
		// ambiguous, and a fixed order is what makes equal content produce
		// equal bytes across independent writers.
		prev, first := "", true
		for {
			ct, err := w.u8()
			if err != nil {
				return err
			}
			if ct == tagEnd {
				return nil
			}
			if _, ok := minPayloadSize(ct); !ok {
				return corruptf("nbt: unknown tag type %d", ct)
			}
			// A compound that is a field of another compound decodes into its
			// own map, exactly as an element of a list of compounds does, and
			// costs about as little to write: a tag byte, a two-byte name
			// length, a name (keys ascend strictly, so siblings cannot repeat
			// one) and TAG_End. Charging only the list case left the stated
			// ceiling unimplemented — a blob of two million sibling compounds
			// fitted inside the 16 MiB blob limit and decoded into twice the
			// budget. The root compound is not charged: it is the blob, not
			// something nested in it.
			if ct == tagCompound || ct == tagList {
				if err := w.count(1); err != nil {
					return err
				}
			}
			key, err := w.name()
			if err != nil {
				return err
			}
			if !first && key <= prev {
				if key == prev {
					return corruptf("nbt: duplicate compound key %q", key)
				}
				return corruptf("nbt: compound keys must ascend, %q follows %q", key, prev)
			}
			prev, first = key, false
			if err := w.payload(ct, depth+1); err != nil {
				return err
			}
		}
	}
	return corruptf("nbt: unknown tag type %d", t)
}
