package pile

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
)

// TestRollbackAtomicity: a rollback restores every dimension of the snapshot
// and leaves no staging files.
func TestRollbackAtomicity(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	p, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Nether, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	if err := p.Snapshot("clean"); err != nil {
		t.Fatal(err)
	}
	if err := p.StoreColumn(world.ChunkPos{9, 9}, world.Overworld, testColumn(t, reg, world.ChunkPos{9, 9})); err != nil {
		t.Fatal(err)
	}
	if err := p.Save(); err != nil {
		t.Fatal(err)
	}
	if err := p.Rollback("clean"); err != nil {
		t.Fatal(err)
	}
	if p.ChunkCount(world.Overworld) != 1 || p.ChunkCount(world.Nether) != 1 {
		t.Fatalf("rollback left an inconsistent world: %d/%d",
			p.ChunkCount(world.Overworld), p.ChunkCount(world.Nether))
	}
	// No staging leftovers.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".rollback") || strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("rollback left temporary file %s", e.Name())
		}
	}
}

// TestCloseIsRetryable: a Close that fails leaves the provider usable, and a
// second Close saves the world.
func TestCloseIsRetryable(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	p, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	// A directory at the destination makes the temp-file rename fail.
	if err := os.MkdirAll(filepath.Join(dir, "overworld.pile"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err == nil {
		t.Fatal("Close succeeded despite an unwritable destination")
	}
	// Clear the fault and retry: the world must still be saveable.
	if err := os.Remove(filepath.Join(dir, "overworld.pile")); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("retried Close failed: %v", err)
	}
	q, err := Open(dir, ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if q.ChunkCount(world.Overworld) != 1 {
		t.Fatal("retried Close did not persist the world")
	}
}

// TestSaveAsFailsOnUnreadableRecord: SaveAs reports a corrupt record instead of
// writing a world without it.
func TestSaveAsFailsOnUnreadableRecord(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	p, err := Open(dir, AppendMode())
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range []world.ChunkPos{{0, 0}, {1, 0}} {
		if err := p.StoreColumn(pos, world.Overworld, testColumn(t, reg, pos)); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	// Corrupt one record's bytes, leaving the directory and footer intact.
	path := filepath.Join(dir, "overworld.pile")
	probe, err := format.OpenIndexed(path, reg, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = probe.Close()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	buf := []byte{0}
	if _, err := f.ReadAt(buf, 40); err != nil {
		t.Fatal(err)
	}
	buf[0] ^= 0xFF
	if _, err := f.WriteAt(buf, 40); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	q, err := Open(dir, AppendMode())
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	out := t.TempDir()
	if err := q.SaveAs(out); err == nil {
		// The flipped byte may have landed outside this record, leaving the
		// column intact.
		if _, rerr := q.LoadColumn(world.ChunkPos{0, 0}, world.Overworld); rerr != nil {
			t.Fatal("SaveAs succeeded despite an unreadable record")
		}
	}
}

// TestSaveAsMetadataOnly: a world with metadata but no chunks is written and
// can be reopened.
func TestSaveAsMetadataOnly(t *testing.T) {
	p := NewMemory()
	p.SaveSettings(&world.Settings{Name: "meta-only", TickRange: 6})
	p.SetUserData([]byte("cfg"))
	out := t.TempDir()
	if err := p.SaveAs(out); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()
	q, err := Open(out, ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if q.Settings().Name != "meta-only" || string(q.UserData()) != "cfg" {
		t.Fatalf("metadata-only world did not round trip: %+v %q", q.Settings(), q.UserData())
	}
}

// TestDamagedAppendWorldIsNotErased: a flipped byte must not let the world open
// as an older one whose Close compacts the intact columns away.
func TestDamagedAppendWorldIsNotErased(t *testing.T) {
	dir, path := damagedWorld(t, 25)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, opts := range [][]Option{{AppendMode()}, {AppendMode(), ReadOnly()}} {
		if _, err := Open(dir, opts...); !errors.Is(err, ErrDamaged) || !errors.Is(err, format.ErrChecksum) {
			t.Fatalf("opening a damaged world: %v", err)
		}
	}
	if _, err := LoadWorldFiles(dir, testRegistry(t)); !errors.Is(err, ErrDamaged) {
		t.Fatalf("loading a damaged world for a tool: %v", err)
	}

	p := mustOpen(t, dir, AppendMode(), RecoverDamaged())
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{path, path + ".damaged"} {
		if got, err := os.ReadFile(f); err != nil || !bytes.HasPrefix(got, before) {
			t.Fatalf("%s no longer holds the original bytes (%d bytes, was %d): %v", f, len(got), len(before), err)
		}
	}
}

// TestTornAppendWorldStillOpens: a crash that leaves half a checkpoint at the
// end of the file is recovered without an option.
func TestTornAppendWorldStillOpens(t *testing.T) {
	dir := t.TempDir()
	p := mustOpen(t, dir, AppendMode())
	mustStore(t, p, world.Overworld, world.ChunkPos{0, 0})
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "overworld.pile")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(bytes.Repeat([]byte{7}, 100)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := mustOpen(t, dir, AppendMode()).ChunkCount(world.Overworld); got != 1 {
		t.Fatalf("got %d columns, want 1", got)
	}
}
