package pile

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/df-mc/dragonfly/server/world"
)

// TestCloseKeepsConcurrentStores: a store during Close is either in the file or
// refused. It used to be accepted and dropped when it landed while the save was
// encoding.
func TestCloseKeepsConcurrentStores(t *testing.T) {
	for name, opts := range map[string][]Option{"solid": nil, "append": {AppendMode()}} {
		t.Run(name, func(t *testing.T) {
			reg := testRegistry(t)
			dir := t.TempDir()
			p := mustOpen(t, dir, opts...)
			for x := range int32(200) {
				mustStore(t, p, world.Overworld, world.ChunkPos{x, 0})
			}
			var accepted atomic.Int32
			started, stopped := make(chan struct{}), make(chan error, 1)
			go func() {
				// Without end, so Close also has to cope with stores that never
				// let it finish cleanly.
				for x := int32(0); ; x++ {
					pos := world.ChunkPos{x, 1}
					if err := p.StoreColumn(pos, world.Overworld, testColumn(t, reg, pos)); err != nil {
						stopped <- err
						return
					}
					if accepted.Add(1) == 1 {
						close(started)
					}
				}
			}()
			<-started
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
			if err := <-stopped; !errors.Is(err, ErrClosed) {
				t.Fatalf("a store after Close returned %v, want ErrClosed", err)
			}
			want := 200 + int(accepted.Load())
			if got := mustOpen(t, dir, append(opts, ReadOnly())...).ChunkCount(world.Overworld); got != want {
				t.Fatalf("%d of %d accepted columns were saved", got, want)
			}
		})
	}
}

// TestClosedProvider: after Close nothing may look like an empty world, or
// accept what it can no longer save.
func TestClosedProvider(t *testing.T) {
	reg := testRegistry(t)
	pos := world.ChunkPos{0, 0}
	for name, opts := range map[string][]Option{"solid": nil, "append": {AppendMode()}} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			p := mustOpen(t, dir, opts...)
			mustStore(t, p, world.Overworld, pos)
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
			// The End has no file yet, which append mode used to create.
			for _, dim := range []world.Dimension{world.Overworld, world.End} {
				if err := p.StoreColumn(pos, dim, testColumn(t, reg, pos)); !errors.Is(err, ErrClosed) {
					t.Errorf("StoreColumn in %v: %v", dim, err)
				}
			}
			if err := p.SetChunkUserData(pos, world.Overworld, []byte("x")); !errors.Is(err, ErrClosed) {
				t.Errorf("SetChunkUserData: %v", err)
			}
			if err := p.Save(); err != nil {
				t.Errorf("Save with nothing pending: %v", err)
			}
			p.SetUserData([]byte("late"))
			if err := p.Save(); !errors.Is(err, ErrClosed) {
				t.Errorf("Save with something pending: %v", err)
			}
			_, loadErr := p.LoadColumn(pos, world.Overworld)
			saveErr := p.SaveAs(t.TempDir())
			for range p.Columns(world.Overworld) {
			}
			iterErr := p.IterError()
			for _, err := range []error{loadErr, saveErr, iterErr} {
				if name == "solid" && err != nil {
					t.Errorf("reading columns that are still in memory: %v", err)
				}
				if name == "append" && (!errors.Is(err, ErrClosed) || errors.Is(err, ErrNotFound)) {
					t.Errorf("reading a closed file: %v", err)
				}
			}
		})
	}
	t.Run("memory", func(t *testing.T) {
		p := NewMemory(Registry(reg))
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		mustStore(t, p, world.Overworld, pos)
		if _, err := p.LoadColumn(pos, world.Overworld); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("template", func(t *testing.T) {
		dir := t.TempDir()
		p := mustOpen(t, dir, AppendMode())
		mustStore(t, p, world.Overworld, pos)
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		tmpl, err := OpenTemplate(dir, AppendMode())
		if err != nil {
			t.Fatal(err)
		}
		inst := tmpl.Instance()
		if err := tmpl.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := inst.LoadColumn(pos, world.Overworld); !errors.Is(err, ErrClosed) {
			t.Errorf("LoadColumn: %v", err)
		}
		if err := inst.StoreColumn(pos, world.Overworld, testColumn(t, reg, pos)); !errors.Is(err, ErrClosed) {
			t.Errorf("StoreColumn: %v", err)
		}
		if err := inst.SaveAs(t.TempDir()); !errors.Is(err, ErrClosed) {
			t.Errorf("SaveAs: %v", err)
		}
	})
}

// TestCloseAfterARecoveredBackgroundSave: an old failure whose state has since
// been saved must not keep the provider open, because dragonfly closes once.
func TestCloseAfterARecoveredBackgroundSave(t *testing.T) {
	p := mustOpen(t, t.TempDir(), AppendMode())
	mustStore(t, p, world.Overworld, world.ChunkPos{0, 0})
	p.lastSaveErr = errors.New("disk full, a while ago")
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if !p.closed {
		t.Fatal("the provider is still open")
	}
}
