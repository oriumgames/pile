// Package format implements the pile version 3 encoding: it turns chunks into
// the bytes of a pile file and back. It never opens files. format.md describes
// every byte.
//
// Programs that only want to use worlds should use the pile package instead.
package format

import (
	"errors"
	"fmt"
)

// Version is the format version this package reads and writes.
const Version = 3

// Errors that decoding returns, wrapped with details.
var (
	// ErrCorrupt reports bytes that are not valid pile data.
	ErrCorrupt = errors.New("pile: corrupt data")
	// ErrUnsupported reports data that needs a newer version of pile.
	ErrUnsupported = errors.New("pile: made by a newer version of pile")
	// ErrDecodeBudget reports that decoding was stopped because the result
	// would have passed the caller's limit. It does not wrap ErrCorrupt: the
	// data may be perfectly valid.
	ErrDecodeBudget = errors.New("pile: decoding exceeds the memory limit")
)

func corruptf(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrCorrupt}, args...)...)
}

// Limits of the format. A reader refuses data beyond them.
const (
	// MaxGroupChunks is the most chunks one group holds.
	MaxGroupChunks = 128
	// MaxLayers is the most block layers a section has. Dragonfly loops
	// forever on a 256th.
	MaxLayers = 255
	// MinSection and MaxSection bound the sections of a chunk, because a
	// block's Y is an int16 in dragonfly.
	MinSection = -2048
	MaxSection = 2047
	// MaxStructureSide is the longest side of a structure along X and Z.
	MaxStructureSide = 1 << 20
	// MaxStructureHeight is the highest a structure can be.
	MaxStructureHeight = (MaxSection + 1) * 16

	maxGroupBody  = 256 << 20 // decompressed bytes of a group
	maxWorldBody  = 64 << 20  // decompressed bytes of the world data
	maxPalette    = 1 << 16
	maxBiomes     = 254 // the two highest tags have a meaning of their own
	maxProperties = 64
	maxPerChunk   = 1 << 20 // block entities, entities or updates each
	maxStringLen  = 1<<16 - 1
	maxBlobLen    = 16 << 20
	maxNBTDepth   = 64
	// maxNBTElements bounds the containers one NBT blob holds. An empty
	// compound is one byte and becomes a whole map.
	maxNBTElements = 1 << 20
	maxValueDepth  = 64

	// maxPrealloc caps every allocation sized by a count from the input.
	maxPrealloc = 4096
	// maxZstdWindow bounds the memory a compressed block can ask a decoder for.
	maxZstdWindow = 8 << 20
)

// Limits is the most memory a decode may use. The zero value applies only the
// limits of the format.
type Limits struct {
	// MaxBytes bounds the decoded size of one group or of the world data, in
	// bytes of memory. It is an estimate, so leave headroom.
	MaxBytes int64
}

// budget counts estimated bytes against a caller's limit. A nil budget counts
// nothing.
type budget struct{ left int64 }

func (l Limits) budget() *budget {
	if l.MaxBytes <= 0 {
		return nil
	}
	return &budget{left: l.MaxBytes}
}

func (b *budget) charge(n int64) error {
	if b == nil {
		return nil
	}
	if b.left -= n; b.left < 0 {
		return ErrDecodeBudget
	}
	return nil
}

// Estimated memory of decoded items that take much less space in a file.
const (
	stateCost        = 512
	chunkCost        = 1024
	entryCost        = 128
	nbtContainerCost = 128
)
