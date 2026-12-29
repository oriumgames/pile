package format

import (
	"bytes"
	"errors"
	"runtime"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// Compression selects how hard to compress. Every choice produces files that
// load equally fast.
type Compression int

const (
	// CompressionBest makes the smallest files. It is the default.
	CompressionBest Compression = iota
	// CompressionDefault takes about a third of the time of CompressionBest.
	CompressionDefault
	// CompressionFast is the fastest.
	CompressionFast
	// CompressionNone stores data as it is.
	CompressionNone
)

// encoders lends encoders, by level and by whether the body fits in the window.
// One encoder compresses one body at a time and the best level takes tens of
// megabytes for it, so only one is kept and more exist only during large saves.
var encoders [CompressionNone][2]struct {
	mu   sync.Mutex
	kept *zstd.Encoder
	more sync.Pool
}

// compress returns the stored form of body and whether it is compressed. A body
// that compression does not make smaller is stored as it is.
//
// The body is split at an offset and the parts are compressed on their own if
// that is smaller. Text and block numbers have little in common, and each
// compresses better without the other.
func (c Compression) compress(body []byte, split int) (stored []byte, compressed bool) {
	if c < 0 || c >= CompressionNone {
		return body, false
	}
	stored = make([]byte, 0, len(body)/8+64)
	if split > 0 && split < len(body) {
		stored = c.encode(body[split:], c.encode(body[:split], stored))
	}
	// Trying the whole body as well is worth it only where the few bytes that
	// a second part costs matter.
	if len(stored) == 0 || len(stored) < 1<<10 {
		if whole := c.encode(body, nil); len(stored) == 0 || len(whole) < len(stored) {
			stored = whole
		}
	}
	if len(stored) >= len(body) {
		return body, false
	}
	return stored, true
}

// encodeSlots limits how much is encoded at the same time. The bodies are many times
// larger than what is stored, every encoder of the best level takes tens of megabytes,
// and a server that stops saves all its worlds at once.
var encodeSlots = make(chan struct{}, runtime.GOMAXPROCS(0))

// encodeSlot waits for its turn to encode. Call the result at the end.
func encodeSlot() (done func()) {
	encodeSlots <- struct{}{}
	return func() { <-encodeSlots }
}

// encode appends the compressed form of a part to out. It returns nothing if the
// compressor panics, so that a bug in it cannot end a server. The data is then stored
// as it is, see checkGroup.
func (c Compression) encode(part, out []byte) (_ []byte) {
	small := len(part) <= maxZstdWindow
	e := &encoders[c][0]
	if !small {
		e = &encoders[c][1]
	}
	if e.mu.TryLock() {
		defer e.mu.Unlock()
		defer func() {
			if recover() != nil {
				e.kept = nil
			}
		}()
		if e.kept == nil {
			e.kept = c.newEncoder(small)
		}
		return e.kept.EncodeAll(part, out)
	}
	enc, _ := e.more.Get().(*zstd.Encoder)
	if enc == nil {
		enc = c.newEncoder(small)
	}
	defer func() { _ = recover() }()
	out = enc.EncodeAll(part, out)
	e.more.Put(enc)
	return out
}

func (c Compression) newEncoder(small bool) *zstd.Encoder {
	level := [...]zstd.EncoderLevel{zstd.SpeedBestCompression, zstd.SpeedDefault, zstd.SpeedFastest}[c]
	// The stored hash covers the block, so zstd's own checksum is not needed. A
	// single-segment block always states its size, which the format requires.
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(level), zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderCRC(false), zstd.WithWindowSize(maxZstdWindow), zstd.WithSingleSegment(small))
	if err != nil {
		panic("pile: create zstd encoder: " + err.Error())
	}
	return enc
}

// decoders lends decoders. Each decodes one block at a time, so only as many
// exist as decodes are running.
var decoders = sync.Pool{New: func() any {
	d, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxWindow(maxZstdWindow), zstd.WithDecoderMaxMemory(maxGroupBody),
		zstd.IgnoreChecksum(true))
	if err != nil {
		panic("pile: create zstd decoder: " + err.Error())
	}
	return d
}}

// decompress returns the body of a stored block that is at most limit bytes
// long, or limit clamped to the caller's budget.
func decompress(stored []byte, compressed bool, limit int, b *budget) ([]byte, error) {
	allowed := int64(limit)
	if b != nil {
		allowed = min(allowed, b.left)
	}
	tooLarge := func() error {
		if allowed < int64(limit) {
			return ErrDecodeBudget
		}
		return corruptf("data is larger than %d bytes", limit)
	}
	if !compressed {
		if int64(len(stored)) > allowed {
			return nil, tooLarge()
		}
		return stored, b.charge(int64(len(stored)))
	}
	// Every zstd frame of a pile file states its decoded size, so the total is
	// known before any memory is taken.
	size, err := frameSizes(stored)
	if err != nil {
		return nil, err
	}
	if size > uint64(allowed) {
		return nil, tooLarge()
	}
	d := decoders.Get().(*zstd.Decoder)
	defer decoders.Put(d)
	body, err := d.DecodeAll(stored, make([]byte, 0, size))
	if errors.Is(err, zstd.ErrDecoderSizeExceeded) {
		return nil, tooLarge()
	} else if err != nil {
		return nil, corruptf("compressed block: %v", err)
	}
	if uint64(len(body)) != size {
		return nil, corruptf("compressed block holds %d bytes and states %d", len(body), size)
	}
	return body, b.charge(int64(len(body)))
}

// frameSizes walks the zstd frames in b and returns their decoded size in total.
func frameSizes(b []byte) (total uint64, err error) {
	for len(b) > 0 {
		var h zstd.Header
		if err := h.Decode(b); err != nil {
			return 0, corruptf("compressed block: %v", err)
		}
		if h.Skippable || !h.HasFCS || h.FrameContentSize > maxGroupBody {
			return 0, corruptf("a compressed block that does not state its size")
		}
		total += h.FrameContentSize
		b = b[h.HeaderSize:]
		for last := false; !last; {
			if len(b) < 3 {
				return 0, corruptf("a compressed block that ends early")
			}
			v := uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16
			n := int(v >> 3)
			if v>>1&3 == 1 {
				n = 1 // one byte, repeated n times
			}
			if last, b = v&1 != 0, b[3:]; n > len(b) {
				return 0, corruptf("a compressed block that ends early")
			}
			b = b[n:]
		}
		if h.HasCheckSum {
			if len(b) < 4 {
				return 0, corruptf("a compressed block that ends early")
			}
			b = b[4:]
		}
	}
	return total, nil
}

// Compress returns the stored form of body and whether it is compressed.
func Compress(body []byte, c Compression) (stored []byte, compressed bool) {
	defer encodeSlot()()
	if stored, compressed = c.compress(body, 0); compressed {
		// Better large than wrong.
		if b, err := decompress(stored, true, len(body), nil); err != nil || !bytes.Equal(b, body) {
			return body, false
		}
	}
	return stored, compressed
}
