package staging

import (
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
)

// TestCreateRefusesAnExistingPath: temporary files are staged under
// names that are trivially predictable from the file they are rewriting, in
// whatever directory that file happens to live in. os.Create would follow a
// symlink planted at one of them; this must not.
func TestCreateRefusesAnExistingPath(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "world.pile.upgrade")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("this filesystem has no symlinks: %v", err)
	}
	f, err := Create(link)
	if err != nil {
		t.Fatalf("staging over a symlink failed for the wrong reason: %v", err)
	}
	_, _ = f.WriteAt([]byte("staged"), 0)
	_ = f.Close()
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "original" {
		t.Fatalf("the symlink target was written through: %q", got)
	}
}

// TestPreserveModeKeepsTheDestinationBits: a tool that rewrites a world file
// replaces its inode, so without this the file it leaves behind carries the
// staging mode rather than the one the operator set.
func TestPreserveModeKeepsTheDestinationBits(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "world.pile")
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, "world.pile.upgrade")
	f, err := Create(tmp)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if err := PreserveMode(tmp, dst); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("staged file has mode %v, want -rw-------", fi.Mode().Perm())
	}
	// A destination that does not exist leaves the staging mode alone, and one
	// that is not a regular file is not something to copy bits from.
	if err := PreserveMode(tmp, filepath.Join(dir, "absent")); err != nil {
		t.Fatalf("a missing destination was an error: %v", err)
	}
}

// TestRenamesAtOnce renames many files in one directory. When Settle returns, a sync
// must have seen the new file, whoever asked for it.
func TestRenamesAtOnce(t *testing.T) {
	const files, rounds = 24, 200
	dir := t.TempDir()
	name := func(i int) string { return filepath.Join(dir, strconv.Itoa(i)) }
	var safe [files]atomic.Int64 // the round that is sure to stay after a crash
	Trace = func(op Op) error {
		if op.Kind != OpSyncDir {
			return nil
		}
		for i := range safe {
			b, _ := os.ReadFile(name(i))
			n, _ := strconv.ParseInt(string(b), 10, 64)
			for old := safe[i].Load(); n > old && !safe[i].CompareAndSwap(old, n); old = safe[i].Load() {
			}
		}
		return nil
	}
	defer func() { Trace = nil }()
	var lost atomic.Int64
	var wg sync.WaitGroup
	for i := range files {
		wg.Go(func() {
			for n := int64(1); n <= rounds; n++ {
				if err := os.WriteFile(name(i)+".tmp", strconv.AppendInt(nil, n, 10), 0o644); err != nil {
					t.Error(err)
				}
				if err := Rename(name(i)+".tmp", name(i)); err != nil {
					t.Error(err)
				}
				if err := Settle(name(i)); err != nil {
					t.Error(err)
				}
				if safe[i].Load() < n {
					lost.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if n := lost.Load(); n > 0 {
		t.Errorf("%d of %d renames could be undone by a crash", n, files*rounds)
	}
}
