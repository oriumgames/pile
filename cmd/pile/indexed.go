package main

import (
	"fmt"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
)

// openIndexed opens an indexed file for a command that reads or rewrites all of
// it. It refuses a file that opened only by falling back past a damaged
// checkpoint: such a file looks like a valid but older and shorter world.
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
