package pile

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/df-mc/dragonfly/server/world/mcdb"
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

// TestAppendMetadataWithoutColumns: metadata set before the first column was
// dropped by a save that returned nil, and stayed lost once a column arrived.
func TestAppendMetadataWithoutColumns(t *testing.T) {
	for _, store := range []bool{false, true} {
		dir := t.TempDir()
		p := mustOpen(t, dir, AppendMode())
		p.SetUserData([]byte("spawn"))
		if err := p.Save(); err != nil {
			t.Fatal(err)
		}
		if store {
			mustStore(t, p, world.Overworld, world.ChunkPos{0, 0})
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		q := mustOpen(t, dir, AppendMode(), ReadOnly())
		if got := q.UserData(); string(got) != "spawn" {
			t.Fatalf("store=%v: user data came back as %q", store, got)
		}
	}
}

// TestAppendLaterOverworldKeepsMetadata: the overworld's copy wins on load, so
// an overworld file created after the save must not be created without one.
func TestAppendLaterOverworldKeepsMetadata(t *testing.T) {
	dir := t.TempDir()
	p := mustOpen(t, dir, AppendMode())
	mustStore(t, p, world.Nether, world.ChunkPos{0, 0})
	p.SetUserData([]byte("spawn"))
	if err := p.Save(); err != nil {
		t.Fatal(err)
	}
	mustStore(t, p, world.Overworld, world.ChunkPos{0, 0})
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if got := mustOpen(t, dir, AppendMode(), ReadOnly()).UserData(); string(got) != "spawn" {
		t.Fatalf("user data came back as %q", got)
	}
}

// TestAppendRefusedMetadataStillSavesColumns: a blob over the format's limit
// fails the save and must not hold back the checkpoint of the columns.
func TestAppendRefusedMetadataStillSavesColumns(t *testing.T) {
	dir := t.TempDir()
	p := mustOpen(t, dir, AppendMode())
	mustStore(t, p, world.Overworld, world.ChunkPos{0, 0})
	p.SetUserData(make([]byte, 17<<20))
	for range 2 { // still pending, so still reported, the second time
		if err := p.Save(); err == nil {
			t.Fatal("a 17 MiB blob was saved")
		}
	}
	if got := mustOpen(t, dir, AppendMode(), ReadOnly()).ChunkCount(world.Overworld); got != 1 {
		t.Fatalf("the checkpoint holds %d columns, want 1", got)
	}
	p.SetUserData(nil)
}

// TestSolidMetadataSaveIsRetried: with no columns the metadata is the only
// thing that makes a dimension worth saving, so a failed save has to leave it
// pending.
func TestSolidMetadataSaveIsRetried(t *testing.T) {
	dir := t.TempDir()
	p := mustOpen(t, dir)
	p.SetUserData([]byte("spawn"))
	blocker := filepath.Join(dir, "overworld.pile")
	if err := os.Mkdir(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := p.Save(); err == nil {
		t.Fatal("the save succeeded over a directory")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := p.Save(); err != nil {
		t.Fatal(err)
	}
	if got := mustOpen(t, dir, ReadOnly()).UserData(); string(got) != "spawn" {
		t.Fatalf("user data came back as %q", got)
	}
}

// TestStoreKeepsLayersAfterABrokenBlock: layer 0 keeps a palette entry for the
// broken stone, so it did not look like air, and compaction removed it and
// moved the water above it down.
func TestStoreKeepsLayersAfterABrokenBlock(t *testing.T) {
	reg := testRegistry(t)
	ch := chunk.New(reg, world.Overworld.Range())
	water := reg.BlockRuntimeID(block.Water{Still: true, Depth: 8})
	ch.SetBlock(0, 0, 0, 0, reg.BlockRuntimeID(block.Stone{}))
	ch.SetBlock(0, 0, 0, 0, reg.AirRuntimeID())
	ch.SetBlock(1, 0, 1, 1, water)
	p := NewMemory(Registry(reg))
	if err := p.StoreColumn(world.ChunkPos{}, world.Overworld, &chunk.Column{Chunk: ch}); err != nil {
		t.Fatal(err)
	}
	col, err := p.LoadColumn(world.ChunkPos{}, world.Overworld)
	if err != nil {
		t.Fatal(err)
	}
	if l0, l1 := col.Chunk.Block(1, 0, 1, 0), col.Chunk.Block(1, 0, 1, 1); l0 != reg.AirRuntimeID() || l1 != water {
		t.Fatalf("layers came back as %d, %d; want air and water (%d)", l0, l1, water)
	}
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

// TestDamagedAppendWorldIsNotErased: one flipped byte used to open as an older,
// usually empty world, and Close then compacted the intact columns away.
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
// end of the file is what recovery is for and needs no option.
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

// TestSnapshotFailureKeepsThePrevious: the old snapshot used to be deleted
// before the first byte of the new one was copied.
func TestSnapshotFailureKeepsThePrevious(t *testing.T) {
	dir := t.TempDir()
	p := mustOpen(t, dir)
	mustStore(t, p, world.Overworld, world.ChunkPos{0, 0})
	if err := p.Snapshot("a"); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(dir, snapshotsDirName, "a", "overworld.pile")
	want, err := os.ReadFile(snap)
	if err != nil {
		t.Fatal(err)
	}
	// A directory where the source file should be: it opens, and cannot be read.
	src := filepath.Join(dir, "overworld.pile")
	if err := os.Rename(src, src+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := p.Snapshot("a"); err == nil {
		t.Fatal("the snapshot succeeded")
	}
	if got, err := os.ReadFile(snap); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the previous snapshot is gone: %v", err)
	}
	if names, err := p.Snapshots(); err != nil || len(names) != 1 {
		t.Fatalf("got %v, %v", names, err)
	}
}

// TestInterruptedSnapshotReplaceIsHealed: a crash between the two renames
// leaves the snapshot only under its aside name.
func TestInterruptedSnapshotReplaceIsHealed(t *testing.T) {
	dir := t.TempDir()
	p := mustOpen(t, dir)
	mustStore(t, p, world.Overworld, world.ChunkPos{0, 0})
	if err := p.Snapshot("a"); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, snapshotsDirName)
	if err := os.Rename(filepath.Join(root, "a"), filepath.Join(root, replacedPrefix+"a")); err != nil {
		t.Fatal(err)
	}
	if names, err := p.Snapshots(); err != nil || len(names) != 1 || names[0] != "a" {
		t.Fatalf("got %v, %v", names, err)
	}
	if err := p.Rollback("a"); err != nil {
		t.Fatal(err)
	}
}

// TestRollbackFailureChangesNothing covers a snapshot with nothing in it, which
// used to delete the world and return nil, and a copy that fails, which used to
// leave an append-mode provider answering "not found" for every column.
func TestRollbackFailureChangesNothing(t *testing.T) {
	for _, mode := range []struct {
		name string
		opts []Option
	}{{"solid", nil}, {"append", []Option{AppendMode()}}} {
		for _, fault := range []string{"empty", "staging", "corrupt"} {
			t.Run(mode.name+"/"+fault, func(t *testing.T) {
				dir := t.TempDir()
				p := mustOpen(t, dir, mode.opts...)
				mustStore(t, p, world.Overworld, world.ChunkPos{0, 0})
				if err := p.Snapshot("s"); err != nil {
					t.Fatal(err)
				}
				// Not saved: a failed rollback must keep this too.
				mustStore(t, p, world.Overworld, world.ChunkPos{1, 0})
				p.SetUserData([]byte("pending"))

				snap := filepath.Join(dir, snapshotsDirName, "s", "overworld.pile")
				var err error
				switch fault {
				case "empty":
					err = os.Remove(snap)
				case "staging":
					err = os.MkdirAll(filepath.Join(dir, "overworld.pile.rollback", "x"), 0o755)
				case "corrupt":
					err = os.WriteFile(snap, []byte("not a world"), 0o644)
				}
				if err != nil {
					t.Fatal(err)
				}
				err = p.Rollback("s")
				if err == nil {
					t.Fatal("the rollback succeeded")
				}
				if fault == "empty" && !errors.Is(err, ErrNoWorldFiles) {
					t.Fatalf("got %v, want ErrNoWorldFiles", err)
				}
				mustStore(t, p, world.Overworld, world.ChunkPos{2, 0})
				if err := p.Close(); err != nil {
					t.Fatal(err)
				}
				q := mustOpen(t, dir, append(mode.opts, ReadOnly())...)
				if got := q.ChunkCount(world.Overworld); got != 3 {
					t.Fatalf("the world holds %d columns, want 3", got)
				}
				if got := q.UserData(); string(got) != "pending" {
					t.Fatalf("user data came back as %q", got)
				}
			})
		}
	}
}

// TestOpenRefusesAnInterruptedRollback: a dimension that exists only under its
// aside name must not open as an empty one.
func TestOpenRefusesAnInterruptedRollback(t *testing.T) {
	dir := t.TempDir()
	p := mustOpen(t, dir)
	mustStore(t, p, world.Overworld, world.ChunkPos{0, 0})
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "overworld.pile")
	if err := os.Rename(path, path+rollbackOldSuffix); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("the world opened empty")
	}
	if err := os.Rename(path+rollbackOldSuffix, path); err != nil {
		t.Fatal(err)
	}
	mustOpen(t, dir)
}

// TestImportFailureLeavesTheDestinationAlone: a failed import used to remove
// the whole destination, whatever else was in it.
func TestImportFailureLeavesTheDestinationAlone(t *testing.T) {
	reg := testRegistry(t)
	src := t.TempDir()
	db, err := mcdb.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	// Stored in a chunk its block entity does not belong to, which pile's
	// writer refuses.
	if err := db.StoreColumn(world.ChunkPos{9, 9}, world.Overworld, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	dst := filepath.Join(parent, "out")
	if err := os.Mkdir(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(dst, "notes.txt")
	if err := os.WriteFile(notes, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportMCDB(src, dst, Registry(reg)); err == nil {
		t.Fatal("the import succeeded")
	}
	if got, err := os.ReadFile(notes); err != nil || string(got) != "keep" {
		t.Fatalf("the destination's own file is gone: %v", err)
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 1 {
		t.Fatalf("staging was left behind: %v", entries)
	}

	link := filepath.Join(parent, "link")
	if err := os.Symlink(src, link); err != nil {
		link = src
	}
	for _, d := range []string{src, filepath.Join(src, "a", "b"), link, filepath.Join(link, "a")} {
		if _, err := ImportMCDB(src, d, Registry(reg)); err == nil {
			t.Fatalf("importing into %s succeeded", d)
		}
	}
	if !IsMCDB(src) {
		t.Fatal("the source world is gone")
	}
}

// TestImportIntoAnExistingDirectory: the finished world joins what is there.
func TestImportIntoAnExistingDirectory(t *testing.T) {
	reg := testRegistry(t)
	src, dst := t.TempDir(), t.TempDir()
	db, err := mcdb.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "notes.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if n, err := ImportMCDB(src, dst, Registry(reg)); err != nil || n != 1 {
		t.Fatalf("got %d, %v", n, err)
	}
	if got := mustOpen(t, dst, ReadOnly()).ChunkCount(world.Overworld); got != 1 {
		t.Fatalf("got %d columns, want 1", got)
	}
}
