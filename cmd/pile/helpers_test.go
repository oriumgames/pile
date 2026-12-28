package main

import (
	"testing"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile"
)

func chunkCount(t *testing.T, dir string) int {
	t.Helper()
	p, err := pile.Open(dir, pile.ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	return p.ChunkCount(world.Overworld)
}
