package main

import (
	"path/filepath"
	"testing"

	"github.com/oriumgames/pile/format"
)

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
