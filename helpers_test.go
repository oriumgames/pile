package pile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
)

// Regression tests for losses that used to be reported as success.

func mustStore(t *testing.T, p *Provider, dim world.Dimension, positions ...world.ChunkPos) {
	t.Helper()
	reg := testRegistry(t)
	for _, pos := range positions {
		if err := p.StoreColumn(pos, dim, testColumn(t, reg, pos)); err != nil {
			t.Fatal(err)
		}
	}
}

func mustOpen(t *testing.T, dir string, opts ...Option) *Provider {
	t.Helper()
	p, err := Open(dir, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// damagedWorld writes an append-mode world of n columns and flips one byte of
// a stored record.
func damagedWorld(t *testing.T, n int32) (dir, path string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "overworld.pile")
	p := mustOpen(t, dir, AppendMode())
	for x := range n {
		mustStore(t, p, world.Overworld, world.ChunkPos{x, 0})
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/3] ^= 1
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := format.OpenIndexed(path, testRegistry(t), true)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if w.Damage() == nil {
		t.Fatal("the flipped byte did not damage a checkpoint, so the fixture proves nothing")
	}
	return dir, path
}
