package pile

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
)

// Tests for path traversal, symlinks on atomic rename, permission bits and
// temp-file naming. A second process on the same world directory is out of
// scope by contract.

// symlinkOrSkip creates a symlink, skipping on filesystems that have none.
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("this filesystem has no symlinks: %v", err)
	}
}

// mustWorld builds a saved solid-mode world at dir with one column.
func mustWorld(t *testing.T, dir string) {
	t.Helper()
	reg := testRegistry(t)
	p, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	if err := p.Save(); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestStagedNamesAreNeverWrittenThrough drives every path that stages a file
// under a predictable name, with a symlink to a writable file already at that
// name. None may write through it.
func TestStagedNamesAreNeverWrittenThrough(t *testing.T) {
	reg := testRegistry(t)
	for _, tc := range []struct {
		name string
		// stagedName is the predictable name, relative to the world directory.
		stagedName string
		run        func(t *testing.T, dir string)
	}{
		{
			name:       "Provider.Save",
			stagedName: "overworld.pile.tmp",
			run: func(t *testing.T, dir string) {
				p, err := Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
					t.Fatal(err)
				}
				if err := p.Save(); err != nil {
					t.Fatal(err)
				}
				_ = p.Close()
			},
		},
		{
			name:       "WorldFiles.Write",
			stagedName: "overworld.pile.tmp",
			run: func(t *testing.T, dir string) {
				mustWorld(t, dir)
				wf, err := LoadWorldFiles(dir, reg)
				if err != nil {
					t.Fatal(err)
				}
				if err := wf.Write(dir, reg); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:       "Structure.Save",
			stagedName: "s.pilestruct.tmp",
			run: func(t *testing.T, dir string) {
				s := testStructure(t)
				if err := s.Save(filepath.Join(dir, "s.pilestruct")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:       "Provider.Rollback",
			stagedName: "overworld.pile.rollback",
			run: func(t *testing.T, dir string) {
				p, err := Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close()
				if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
					t.Fatal(err)
				}
				if err := p.Snapshot("s"); err != nil {
					t.Fatal(err)
				}
				if err := p.Rollback("s"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:       "IndexedWorld.Compact",
			stagedName: "overworld.pile.compact",
			run: func(t *testing.T, dir string) {
				path := filepath.Join(dir, "overworld.pile")
				w, err := format.CreateIndexed(path, reg, format.Options{Compression: format.CompressionDefault})
				if err != nil {
					t.Fatal(err)
				}
				if err := w.Compact(); err != nil {
					t.Fatal(err)
				}
				_ = w.Close()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			// The target is outside the world directory, as an attacker's would
			// be.
			outside := filepath.Join(t.TempDir(), "victim")
			if err := os.WriteFile(outside, []byte("untouched"), 0o600); err != nil {
				t.Fatal(err)
			}
			symlinkOrSkip(t, outside, filepath.Join(dir, tc.stagedName))
			tc.run(t, dir)
			got, err := os.ReadFile(outside)
			if err != nil {
				t.Fatalf("the symlink target vanished: %v", err)
			}
			if string(got) != "untouched" {
				t.Fatalf("%s wrote through a symlink at %s: target now %d bytes", tc.name, tc.stagedName, len(got))
			}
		})
	}
}

// TestSaveReplacesASymlinkDestination: rename(2) replaces a symlink and does
// not follow it, so a link at the world file's name cannot redirect a save. A
// dimension file an operator symlinked to another disk therefore becomes a
// regular file on the first solid save.
func TestSaveReplacesASymlinkDestination(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	// A dangling link: following it would create a file outside the world
	// directory.
	outside := filepath.Join(t.TempDir(), "victim")
	symlinkOrSkip(t, outside, filepath.Join(dir, "overworld.pile"))

	p, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	if err := p.Save(); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()

	if _, err := os.Lstat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the save wrote through the destination symlink: %v", err)
	}
	fi, err := os.Lstat(filepath.Join(dir, "overworld.pile"))
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("the destination is still %v, want a regular file", fi.Mode())
	}
}

// TestAppendModeWritesThroughASymlinkedDimensionFile: append mode opens the
// dimension file in place, so it follows a symlink. This is deliberate: an
// operator may keep a dimension on another disk.
func TestAppendModeWritesThroughASymlinkedDimensionFile(t *testing.T) {
	reg := testRegistry(t)
	dir, store := t.TempDir(), t.TempDir()
	real := filepath.Join(store, "overworld.pile")
	w, err := format.CreateIndexed(real, reg, format.Options{Compression: format.CompressionDefault})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(real)
	if err != nil {
		t.Fatal(err)
	}
	symlinkOrSkip(t, real, filepath.Join(dir, "overworld.pile"))

	p, err := Open(dir, AppendMode())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Overworld, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(real)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() <= before.Size() {
		t.Fatalf("append mode did not write through the symlink: %d -> %d", before.Size(), after.Size())
	}
	if fi, err := os.Lstat(filepath.Join(dir, "overworld.pile")); err != nil {
		t.Fatal(err)
	} else if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("append mode replaced the symlink instead of following it")
	}
}

// TestSnapshotNamesCannotEscape: a snapshot name is the only caller-supplied
// string that becomes a path component. Every operation that takes one must
// reject the same set.
func TestSnapshotNamesCannotEscape(t *testing.T) {
	bad := []string{
		"", ".", "..", "../evil", "a/b", `a\b`, "/abs", "./x", "..",
		strings.Repeat("../", 4) + "etc",
	}
	dir := t.TempDir()
	mustWorld(t, dir)
	p, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, name := range bad {
		for _, op := range []struct {
			what string
			run  func(string) error
		}{
			{"Snapshot", p.Snapshot},
			{"Rollback", p.Rollback},
			{"DeleteSnapshot", p.DeleteSnapshot},
		} {
			if err := op.run(name); err == nil {
				t.Errorf("%s(%q) was accepted", op.what, name)
			}
		}
	}
	// Nothing above may have created anything outside snapshots/.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "overworld.pile" && e.Name() != snapshotsDirName {
			t.Errorf("a rejected snapshot name left %q behind", e.Name())
		}
	}
}

// TestCreatedFilesAndDirectoriesHaveTheIntendedMode: files are created 0644 and
// directories 0755, both less the process umask.
func TestCreatedFilesAndDirectoriesHaveTheIntendedMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not meaningful here")
	}
	mask := os.FileMode(umask(t))
	dir := t.TempDir()
	world := filepath.Join(dir, "w")
	mustWorld(t, world)
	p, err := Open(world)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Snapshot("s"); err != nil {
		t.Fatal(err)
	}
	_ = p.Close()

	for _, tc := range []struct {
		path string
		want os.FileMode
	}{
		{filepath.Join(world, "overworld.pile"), 0o644 &^ mask},
		{filepath.Join(world, snapshotsDirName), 0o755 &^ mask},
		{filepath.Join(world, snapshotsDirName, "s"), 0o755 &^ mask},
		{filepath.Join(world, snapshotsDirName, "s", "overworld.pile"), 0o644 &^ mask},
	} {
		fi, err := os.Stat(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != tc.want {
			t.Errorf("%s has mode %v, want %v", tc.path, got, tc.want)
		}
	}
}

// TestSavePreservesAnExistingFilesMode: a save replaces the inode, so it has to
// copy the old mode. Otherwise a world closed to 0600 would become
// world-readable.
func TestSavePreservesAnExistingFilesMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not meaningful here")
	}
	reg := testRegistry(t)
	t.Run("solid save", func(t *testing.T) {
		dir := t.TempDir()
		mustWorld(t, dir)
		path := filepath.Join(dir, "overworld.pile")
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		p, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.StoreColumn(world.ChunkPos{1, 1}, world.Overworld, testColumn(t, reg, world.ChunkPos{1, 1})); err != nil {
			t.Fatal(err)
		}
		if err := p.Save(); err != nil {
			t.Fatal(err)
		}
		_ = p.Close()
		assertMode(t, path, 0o600)
	})
	t.Run("indexed compaction", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "overworld.pile")
		w, err := format.CreateIndexed(path, reg, format.Options{Compression: format.CompressionDefault})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := w.Compact(); err != nil {
			t.Fatal(err)
		}
		_ = w.Close()
		assertMode(t, path, 0o600)
	})
	t.Run("structure save", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "s.pilestruct")
		s := testStructure(t)
		if err := s.Save(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := s.Save(path); err != nil {
			t.Fatal(err)
		}
		assertMode(t, path, 0o600)
	})
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Fatalf("%s has mode %v after the replace, want %v", path, got, want)
	}
}

// TestNoStagingFileSurvivesAFailedSave: a leftover staging file is a
// half-written world, and it blocks the next save's O_EXCL create.
func TestNoStagingFileSurvivesAFailedSave(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	mustWorld(t, dir)
	p, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.StoreColumn(world.ChunkPos{0, 0}, world.Nether, testColumn(t, reg, world.ChunkPos{0, 0})); err != nil {
		t.Fatal(err)
	}
	// A directory at the destination makes only the final rename fail.
	if err := os.MkdirAll(filepath.Join(dir, "nether.pile"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := p.Save(); err == nil {
		t.Fatal("the save reported success over an unwritable destination")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("a failed save left %q behind", e.Name())
		}
	}
	_ = p.Close()
}

// TestOpenRefusesADimensionFileThatIsADirectory: a directory at a dimension
// file's name is an error, not a panic or an empty world.
func TestOpenRefusesADimensionFileThatIsADirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "overworld.pile"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("a directory named overworld.pile opened as a world")
	} else if errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reported as missing rather than as the wrong kind of file: %v", err)
	}
}

// testStructure builds a minimal saveable structure.
func testStructure(t *testing.T) *Structure {
	t.Helper()
	data, err := format.NewStructureData([3]int32{1, 1, 1})
	if err != nil {
		t.Fatal(err)
	}
	return newStructure(data, StructureRegistry(testRegistry(t)))
}
