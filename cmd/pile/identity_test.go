package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile"
)

// TestHashIsIndependentOfModeAndCompression: the hash depends on the content
// only, not on the compressor, the compression level or the storage mode.
func TestHashIsIndependentOfModeAndCompression(t *testing.T) {
	reg := testRegistry(t)
	limit := decodeLimit{}

	solid := t.TempDir()
	buildWorldA(t, solid)
	base, err := hashTarget(solid, reg, limit)
	if err != nil {
		t.Fatal(err)
	}
	if len(base) == 0 {
		t.Fatal("no dimension was hashed")
	}

	// The same content written at a different compression level.
	fast := t.TempDir()
	copyWorldWith(t, solid, fast, reg, pile.Compression(pile.CompressionFast))
	if got, err := hashTarget(fast, reg, limit); err != nil {
		t.Fatal(err)
	} else if !sameHashes(base, got) {
		t.Errorf("compression changed the identity: %v vs %v", base, got)
	}

	// And in indexed mode, whose bytes are history-dependent by design.
	indexed := t.TempDir()
	copyWorldWith(t, solid, indexed, reg, pile.AppendMode())
	if got, err := hashTarget(indexed, reg, limit); err != nil {
		t.Fatal(err)
	} else if !sameHashes(base, got) {
		t.Errorf("the file mode changed the identity: %v vs %v", base, got)
	}

	// A hash that ignored the content would pass the checks above.
	other := t.TempDir()
	buildWorldB(t, other)
	if got, err := hashTarget(other, reg, limit); err != nil {
		t.Fatal(err)
	} else if sameHashes(base, got) {
		t.Error("two different worlds hashed the same")
	}
}

// copyWorldWith rewrites a world into dst through a provider opened with opts,
// giving the same content in different bytes.
func copyWorldWith(t *testing.T, src, dst string, reg world.BlockRegistry, opts ...pile.Option) {
	t.Helper()
	in, err := pile.Open(src, pile.Registry(reg), pile.ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out, err := pile.Open(dst, append(opts, pile.Registry(reg))...)
	if err != nil {
		t.Fatal(err)
	}
	for _, dim := range dimensions {
		for pos, col := range in.Columns(dim) {
			if err := out.StoreColumn(pos, dim, col); err != nil {
				t.Fatal(err)
			}
		}
		if err := in.IterError(); err != nil {
			t.Fatal(err)
		}
	}
	out.SaveSettings(in.Settings())
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestHashRefusesALoneIndexedFile: an indexed file has no canonical bytes of
// its own (§5), so hashing one outside its world is an error.
func TestHashRefusesALoneIndexedFile(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	buildWorldA(t, dir)
	indexed := t.TempDir()
	copyWorldWith(t, dir, indexed, reg, pile.AppendMode())

	_, err := hashTarget(filepath.Join(indexed, "overworld.pile"), reg, decodeLimit{})
	if err == nil {
		t.Fatal("a lone indexed file was hashed")
	}
	if !strings.Contains(err.Error(), "world directory") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
}

// TestSnapshotRoundTrip takes a snapshot, lists it, changes the world, rolls
// back and finds the change gone.
func TestSnapshotRoundTrip(t *testing.T) {
	reg := testRegistry(t)
	dir := t.TempDir()
	buildWorldA(t, dir)
	before, err := hashTarget(dir, reg, decodeLimit{})
	if err != nil {
		t.Fatal(err)
	}

	if err := cmdSnapshot([]string{dir, "clean"}); err != nil {
		t.Fatal(err)
	}
	p, err := pile.Open(dir, pile.Registry(reg), pile.ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	names, err := p.Snapshots()
	_ = p.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != "clean" {
		t.Fatalf("snapshots = %v, want [clean]", names)
	}

	buildWorldB(t, dir)
	changed, err := hashTarget(dir, reg, decodeLimit{})
	if err != nil {
		t.Fatal(err)
	}
	if sameHashes(before, changed) {
		t.Fatal("the fixture did not change the world, so the rollback proves nothing")
	}

	if err := cmdRollback([]string{dir, "clean"}); err != nil {
		t.Fatal(err)
	}
	after, err := hashTarget(dir, reg, decodeLimit{})
	if err != nil {
		t.Fatal(err)
	}
	if !sameHashes(before, after) {
		t.Errorf("rollback did not restore the world: %v, want %v", after, before)
	}

	// The state before the rollback was kept as a snapshot.
	p, err = pile.Open(dir, pile.Registry(reg), pile.ReadOnly())
	if err != nil {
		t.Fatal(err)
	}
	names, err = p.Snapshots()
	_ = p.Close()
	if err != nil {
		t.Fatal(err)
	}
	var kept bool
	for _, n := range names {
		if n == "pre-rollback" {
			kept = true
		}
	}
	if !kept {
		t.Errorf("rollback did not keep the previous state; snapshots = %v", names)
	}

	if err := cmdDeleteSnapshot([]string{dir, "clean"}); err != nil {
		t.Fatal(err)
	}
	if err := cmdSnapshots([]string{dir}); err != nil {
		t.Fatal(err)
	}
}

func TestVersionCommand(t *testing.T) {
	if err := cmdVersion(nil); err != nil {
		t.Fatal(err)
	}
}
