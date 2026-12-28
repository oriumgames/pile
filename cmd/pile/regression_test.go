package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile"
	"github.com/oriumgames/pile/format"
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

// TestRollbackCanBeUndone: restoring pre-rollback used to overwrite it with the
// current state first, and a mistyped name replaced it before failing.
func TestRollbackCanBeUndone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "overworld.pile")
	writeWorldAt(t, path, []format.Column{solidColumn(t, 0, 0)})
	if err := cmdSnapshot([]string{dir, "clean"}); err != nil {
		t.Fatal(err)
	}
	writeWorldAt(t, path, []format.Column{solidColumn(t, 0, 0), solidColumn(t, 1, 0)})

	if err := cmdRollback([]string{dir, "clean"}); err != nil {
		t.Fatal(err)
	}
	if got := chunkCount(t, dir); got != 1 {
		t.Fatalf("got %d chunks after the rollback, want 1", got)
	}
	if err := cmdRollback([]string{dir, "claen"}); err == nil {
		t.Fatal("a mistyped snapshot name was accepted")
	}
	if err := cmdRollback([]string{dir, "pre-rollback"}); err != nil {
		t.Fatal(err)
	}
	if got := chunkCount(t, dir); got != 2 {
		t.Fatalf("got %d chunks after undoing it, want 2", got)
	}
	if err := cmdRollback([]string{dir, "pre-rollback-2"}); err != nil {
		t.Fatal(err)
	}
	if got := chunkCount(t, dir); got != 1 {
		t.Fatalf("got %d chunks after redoing it, want 1", got)
	}
}

// TestCommandsRefuseADamagedWorld: a damaged file opens as an older world, so
// every command that rewrites or vouches for it has to say so instead.
func TestCommandsRefuseADamagedWorld(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "overworld.pile")
	w, err := format.CreateIndexed(path, reg, format.Options{Compression: format.CompressionDefault})
	if err != nil {
		t.Fatal(err)
	}
	for x := range int32(20) {
		if err := w.Store(solidColumn(t, x, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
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
	for name, run := range map[string]func() error{
		"compact": func() error { return cmdCompact([]string{dir}) },
		"mode":    func() error { return cmdMode([]string{dir, "solid"}) },
		"upgrade": func() error { return cmdUpgrade([]string{dir}) },
		"verify":  func() error { return cmdVerify([]string{dir}) },
		"stats":   func() error { return cmdStats([]string{dir}) },
		"prune":   func() error { return cmdPrune([]string{"--empty", dir}) },
	} {
		if err := run(); err == nil {
			t.Errorf("%s accepted a damaged world", name)
		}
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(data) {
		t.Fatalf("a refused command changed the file: %v", err)
	}
	if err := cmdCompact([]string{"--recover", dir}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path + ".damaged"); err != nil || string(got) != string(data) {
		t.Fatalf("the damaged original was not kept: %v", err)
	}
	if err := cmdVerify([]string{dir}); err != nil {
		t.Fatalf("the recovered world does not verify: %v", err)
	}
}
