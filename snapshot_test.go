package pile

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/df-mc/dragonfly/server/world"
)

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
