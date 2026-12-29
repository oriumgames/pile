package format

import (
	"bytes"
	"fmt"
	"io"
	"runtime"
	"sync"

	"github.com/cespare/xxhash/v2"
	"github.com/klauspost/compress/zstd"
	"github.com/oriumgames/pile/internal/lru"
)

// Shared zstd machinery.
//
// A decoder holds buffers sized by its concurrency for its whole lifetime,
// although DecodeAll carries nothing between calls. Decoders therefore have
// concurrency 1 and are lent from pools: only as many exist as decodes are
// running, and the collector reclaims idle ones. Without the pool, concurrency
// 1 would serialise every decode in the process.

// Decoded-size ceilings (§8). A hostile frame can declare a huge content size
// and zstd preallocates it, so the caps are low enough that a few concurrent
// hostile inputs cannot exhaust memory.
const (
	maxDecodedBody = 512 << 20
	// maxDecodedFrame covers record, palette and metadata frames.
	maxDecodedFrame = 64 << 20
	// maxDecodedDirectory is larger: one directory describes every chunk.
	maxDecodedDirectory = 512 << 20
	// maxZstdWindow bounds the window a frame may ask a decoder to hold, which
	// the decoded-size ceilings do not (§2.5).
	maxZstdWindow = 8 << 20
)

// lazyEncoder serves one encoder configuration process-wide. Encoders are
// shared rather than pooled because EncodeAll is safe for concurrent use and
// rebuilding one per save is expensive. It is built on first use, so a process
// that only reads never constructs one.
type lazyEncoder struct {
	level zstd.EncoderLevel
	conc  int
	// dict is the shared compression dictionary, or nil for none. It is never
	// mutated after the encoder is registered.
	dict []byte
	once sync.Once
	enc  *zstd.Encoder
}

// encodeAll compresses src, appending the result to dst.
func (p *lazyEncoder) encodeAll(src, dst []byte) []byte {
	p.once.Do(func() {
		opts := []zstd.EOption{
			zstd.WithEncoderLevel(p.level),
			zstd.WithEncoderConcurrency(p.conc),
		}
		if p.dict != nil {
			opts = append(opts, zstd.WithEncoderDict(p.dict))
		}
		e, err := zstd.NewWriter(nil, opts...)
		if err != nil {
			// The options are static and any dictionary was parsed on
			// registration, so no caller input reaches this.
			panic("pile: create zstd encoder: " + err.Error())
		}
		p.enc = e
	})
	return p.enc.EncodeAll(src, dst)
}

// decPool lends decoders bounded at one decoded-size ceiling.
type decPool struct {
	maxMemory uint64
	dict      []byte
	pool      sync.Pool
}

// decodeAll decompresses src, appending the result to dst. The decoder is
// pooled again even after an error, because DecodeAll releases its block
// decoder on every path.
func (p *decPool) decodeAll(src, dst []byte) ([]byte, error) {
	d, _ := p.pool.Get().(*zstd.Decoder)
	if d == nil {
		var err error
		if d, err = p.newDecoder(); err != nil {
			panic("pile: create zstd decoder: " + err.Error())
		}
	}
	out, err := d.DecodeAll(src, dst)
	p.pool.Put(d)
	return out, err
}

func (p *decPool) newDecoder() (*zstd.Decoder, error) {
	opts := []zstd.DOption{
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxWindow(maxZstdWindow),
		zstd.WithDecoderMaxMemory(p.maxMemory),
	}
	if p.dict != nil {
		opts = append(opts, zstd.WithDecoderDicts(p.dict))
	}
	return zstd.NewReader(nil, opts...)
}

// zstdPrefix decompresses the first n bytes of a frame.
func zstdPrefix(src []byte, n int) ([]byte, error) {
	d, err := zstd.NewReader(bytes.NewReader(src),
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true),
		zstd.WithDecoderMaxWindow(maxZstdWindow),
		zstd.WithDecoderMaxMemory(maxDecodedDirectory),
	)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	out := make([]byte, n)
	_, err = io.ReadFull(d, out)
	return out, err
}

type encKey struct {
	level zstd.EncoderLevel
	fast  bool
}

var (
	encMu    sync.Mutex
	encoders = map[encKey]*lazyEncoder{}

	decMu    sync.Mutex
	decPools = map[uint64]*decPool{}
)

// zstdLevel maps a CompressionLevel to a zstd encoder level.
func zstdLevel(l CompressionLevel) zstd.EncoderLevel {
	switch l {
	case CompressionFast:
		return zstd.SpeedFastest
	case CompressionBest:
		return zstd.SpeedBestCompression
	default:
		return zstd.SpeedDefault
	}
}

// sharedEncoder returns the process-wide encoder for a compression level.
// fast enables multi-threaded compression (output no longer deterministic).
func sharedEncoder(level CompressionLevel, fast bool) *lazyEncoder {
	k := encKey{level: zstdLevel(level), fast: fast}
	encMu.Lock()
	defer encMu.Unlock()
	if e, ok := encoders[k]; ok {
		return e
	}
	conc := 1
	if fast {
		conc = runtime.GOMAXPROCS(0)
	}
	e := &lazyEncoder{level: k.level, conc: conc}
	encoders[k] = e
	return e
}

// sharedDecoderFor returns the decoder pool bounding decoded output at
// maxMemory. Pools are keyed by ceiling, so a stricter limit is never served by
// a decoder that would allocate past it.
func sharedDecoderFor(maxMemory uint64) *decPool {
	decMu.Lock()
	defer decMu.Unlock()
	if p, ok := decPools[maxMemory]; ok {
		return p
	}
	p := &decPool{maxMemory: maxMemory}
	decPools[maxMemory] = p
	return p
}

// sharedDecoder returns the decoder pool for whole solid bodies.
func sharedDecoder() *decPool { return sharedDecoderFor(maxDecodedBody) }

// sharedFrameDecoder returns the decoder pool for indexed data frames.
func sharedFrameDecoder() *decPool { return sharedDecoderFor(maxDecodedFrame) }

// sharedDirectoryDecoder returns the decoder pool for indexed directory frames.
func sharedDirectoryDecoder() *decPool { return sharedDecoderFor(maxDecodedDirectory) }

// dictCodec holds the codecs for one shared dictionary at one compression
// level. Handles on the same dictionary share it, and the encoder is built only
// when a frame is compressed.
type dictCodec struct {
	enc *lazyEncoder
	dec *decPool
}

type dictKey struct {
	level zstd.EncoderLevel
	size  int
	hash  uint64
}

// Bounds for the dictionary codec cache. Files supply the dictionaries, so
// without a bound a sequence of hostile files would pin memory for the life of
// the process. Sixteen entries cover a world's three dimensions and the second
// handle a compaction opens over each. At maxDictLen the two bounds bind at the
// same point. A miss costs one dictionary parse on the next open.
const (
	dictCacheEntries = 16
	dictCacheBytes   = 16 << 20
)

var (
	dictMu     sync.Mutex
	dictCodecs = lru.New[dictKey, *dictCodec](dictCacheEntries, dictCacheBytes, dictCodecWeight)
)

// dictCodecWeight is what a cached codec keeps alive: the dictionary bytes plus
// an allowance for the structs. Parsed decoders live in a sync.Pool the
// collector empties, so they are not counted.
func dictCodecWeight(c *dictCodec) int { return len(c.dec.dict) + 512 }

// sharedDictCodec returns the codecs for a dictionary at a compression level,
// or an error if the dictionary does not parse.
//
// The cache is bounded, and eviction only unlinks: a caller keeps its codec
// alive through its own reference. Never close an evicted codec, because the
// cache cannot know who still uses it.
func sharedDictCodec(dict []byte, level CompressionLevel) (*dictCodec, error) {
	k := dictKey{level: zstdLevel(level), size: len(dict), hash: xxhash.Sum64(dict)}
	dictMu.Lock()
	defer dictMu.Unlock()
	// The bytes decide, not the hash: xxHash64 is keyless, so a file can carry
	// a dictionary forged to collide with a trusted world's.
	if c, ok := dictCodecs.Get(k); ok && bytes.Equal(c.dec.dict, dict) {
		return c, nil
	}
	dec := &decPool{maxMemory: maxDecodedFrame, dict: dict}
	// Build the first decoder now, so a dictionary that does not parse is
	// refused here and not at a later read.
	d, err := dec.newDecoder()
	if err != nil {
		return nil, fmt.Errorf("pile: create dict decoder: %w", err)
	}
	dec.pool.Put(d)
	c := &dictCodec{enc: &lazyEncoder{level: k.level, conc: 1, dict: dict}, dec: dec}
	dictCodecs.Put(k, c)
	return c, nil
}

// compressBody compresses a body with the shared encoder.
func compressBody(body []byte, level CompressionLevel, fast bool) []byte {
	return sharedEncoder(level, fast).encodeAll(body, make([]byte, 0, len(body)/4))
}
