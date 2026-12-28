package format

// Bounded structural validation for little-endian NBT. gophertunnel's decoder
// allocates from declared lengths before reading elements, so a few hostile
// bytes can request gigabytes that no recover() can catch, and it recurses per
// nesting level, which can exhaust the stack. Every blob is walked here first:
// lengths must fit the remaining bytes, and nesting and the number of
// containers are capped.

// maxNBTDepth bounds compound/list nesting.
const maxNBTDepth = 64

// nbtWalker is a bounds-checked cursor over an NBT blob.
type nbtWalker struct {
	b   []byte
	off int
	// elems counts the containers the blob will decode into. The remaining
	// bytes do not bound these: an empty compound is a few bytes and a whole
	// map.
	elems int
}

// count charges n decoded containers against the blob's budget. Scalars in a
// list or array share one slice and are not charged.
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
	// Refused here because the NBT reader takes the length as a signed int16
	// and would fail with an unrelated error.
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
			// An empty list carries no element type, so any type but TAG_End
			// would be a second encoding.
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
		// Bound the count before iterating: the elements must fit in what
		// remains.
		if int64(n)*int64(minSize) > int64(w.remaining()) {
			return corruptf("nbt: list of %d elements (type %d) exceeds remaining input", n, et)
		}
		// Each compound or list element becomes a container of its own, and an
		// empty compound is a single byte. Scalars share one slice.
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
		// Keys are unique and strictly ascending (§1).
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
			// A compound or list field is a container of its own, as a list
			// element is, and costs only a few bytes to write (§8). The root is
			// not charged.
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
