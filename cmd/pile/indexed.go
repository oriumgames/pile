package main

import (
	"fmt"
	"io"
	"os"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
)

// openIndexed opens an indexed file for a command that reads or rewrites all of
// it, and refuses one that opened only by falling back past a damaged
// checkpoint. Such a file reads as an older and shorter world with nothing
// wrong with it, so a command that went ahead would report on, copy or rewrite
// that world as though it were the whole one.
func openIndexed(f string, reg world.BlockRegistry, readOnly bool, limit decodeLimit) (*format.IndexedWorld, error) {
	w, err := format.OpenIndexed(f, reg, readOnly, limit.readOpts()...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", f, err)
	}
	if damage := w.Damage(); damage != nil {
		n := w.ChunkCount()
		_ = w.Close()
		return nil, fmt.Errorf("%s: damaged: %w\nan older checkpoint holds %d chunks; restore a backup, or accept that state with `pile compact --recover`, which keeps the damaged file beside it", f, damage, n)
	}
	return w, nil
}

// keepDamaged copies a damaged file to <file>.damaged before it is rewritten.
// An existing copy is left alone: the first is the closest to the original.
func keepDamaged(f string) (string, error) {
	keep := f + ".damaged"
	if _, err := os.Lstat(keep); err == nil {
		return keep, nil
	}
	in, err := os.Open(f)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := createStaged(keep)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, in)
	if err2 := out.Sync(); err == nil {
		err = err2
	}
	if err2 := out.Close(); err == nil {
		err = err2
	}
	if err == nil {
		err = preserveMode(keep, f)
	}
	if err != nil {
		_ = os.Remove(keep)
		return "", err
	}
	return keep, nil
}
