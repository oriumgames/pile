package pile

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/df-mc/dragonfly/server/world/mcdb"
	"github.com/oriumgames/pile/format"
)

// TestSettingsMutexIsNotTakenUnderTheProviderLock: dragonfly's tick loads a
// chunk while it holds the settings mutex, so anything that waits for that
// mutex must not hold the provider lock the load needs.
func TestSettingsMutexIsNotTakenUnderTheProviderLock(t *testing.T) {
	dir := t.TempDir()
	p := mustOpen(t, dir)
	mustStore(t, p, world.Overworld, world.ChunkPos{0, 0})
	if err := p.Save(); err != nil {
		t.Fatal(err)
	}
	tmpl, err := OpenTemplate(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer tmpl.Close()
	for _, c := range []struct {
		name string
		p    *Provider
		run  func() error
	}{
		{"Save", p, p.Save},
		{"SaveAs", p, func() error { return p.SaveAs(t.TempDir()) }},
		{"Instance", tmpl.Provider(), func() error { tmpl.Instance(); return nil }},
	} {
		t.Run(c.name, func(t *testing.T) {
			set := c.p.Settings()
			set.Lock()
			done, loaded := make(chan error, 1), make(chan error, 1)
			go func() { done <- c.run() }()
			time.Sleep(50 * time.Millisecond) // until it waits for the settings
			go func() {
				_, err := c.p.LoadColumn(world.ChunkPos{0, 0}, world.Overworld)
				loaded <- err
			}()
			select {
			case err := <-loaded:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(5 * time.Second):
				t.Error("the load is blocked by a call waiting for the settings")
			}
			set.Unlock()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
}

// TestSettingsReplacedDuringASaveAreSaved: the settings are encoded without the
// provider lock, so the save must notice that they were replaced meanwhile
// rather than mark the new ones saved.
func TestSettingsReplacedDuringASaveAreSaved(t *testing.T) {
	dir := t.TempDir()
	p := mustOpen(t, dir)
	mustStore(t, p, world.Overworld, world.ChunkPos{0, 0})
	old := p.Settings()
	old.Lock()
	done := make(chan error, 1)
	go func() { done <- p.Save() }()
	time.Sleep(50 * time.Millisecond)
	p.SaveSettings(&world.Settings{Name: "new", DefaultGameMode: world.GameModeSurvival, Difficulty: world.DifficultyNormal})
	old.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := mustOpen(t, dir, ReadOnly()).Settings().Name; got != "new" {
		t.Fatalf("the save wrote the settings of %q", got)
	}
}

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

// TestInstanceKeepsUnknownSettings: settings written by a newer build survive
// SaveAs on an instance, as they do on the template itself.
func TestInstanceKeepsUnknownSettings(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	p := mustOpen(t, dir)
	p.settingsExtra = map[string]any{"future": int32(5)}
	p.SetUserData([]byte("x"))
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	tmpl, err := OpenTemplate(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer tmpl.Close()
	if err := tmpl.Instance().SaveAs(out); err != nil {
		t.Fatal(err)
	}
	if got := mustOpen(t, out, ReadOnly()).settingsExtra["future"]; got != int32(5) {
		t.Fatalf("got %v", got)
	}
}

// exportDim is a dimension of a server's own.
type exportDim struct{ world.Dimension }

func (exportDim) Range() cube.Range { return cube.Range{0, 63} }
func (exportDim) String() string    { return "pile export test" }

// TestExportKeepsUnknownStatesAndDimensions: states the registry does not know
// used to be exported as info_update, and custom dimensions not at all, both
// with a nil error.
func TestExportKeepsUnknownStatesAndDimensions(t *testing.T) {
	reg := testRegistry(t)
	custom := exportDim{world.Overworld}
	if err := world.RegisterDimension(1077, "pile:export_test", custom); err != nil {
		t.Fatal(err)
	}
	pos := world.ChunkPos{0, 0}
	placeholder, ok := reg.StateToRuntimeID("minecraft:info_update", map[string]any{})
	if !ok {
		t.Fatal("no placeholder")
	}
	states := []format.BlockState{
		{Name: "cube:thing", Properties: map[string]any{"a": int32(1)}, Version: chunk.CurrentBlockVersion},
		{Name: "cube:thing", Properties: map[string]any{"a": int32(2)}, Version: chunk.CurrentBlockVersion},
		// Known to dragonfly by name, which then answers with plain stone.
		{Name: "minecraft:stone", Properties: map[string]any{"future": "x"}, Version: chunk.CurrentBlockVersion},
	}
	for name, opts := range map[string][]Option{"solid": nil, "append": {AppendMode()}} {
		t.Run(name, func(t *testing.T) {
			src, dst := t.TempDir(), filepath.Join(t.TempDir(), "out")
			p := mustOpen(t, src, opts...)
			ch := chunk.New(reg, custom.Range())
			side := &sidecar{states: states}
			for i := range states {
				ch.SetBlock(uint8(i), 0, 0, 0, placeholder)
				// Sections index x, z, y from the high bits down.
				side.unknown = append(side.unknown, format.UnknownBlock{Index: uint16(i) << 8, State: uint32(i)})
			}
			tick := chunk.ScheduledBlockUpdate{Pos: cube.Pos{1, 0, 0}, Block: placeholder, Tick: 9}
			side.ticks = []format.UnknownTick{{Pos: [3]int32{1, 0, 0}, At: 9, State: 1}}
			col := &chunk.Column{Chunk: ch, ScheduledBlocks: []chunk.ScheduledBlockUpdate{tick}}
			if err := p.storeColumn(pos, custom, col, side); err != nil {
				t.Fatal(err)
			}
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
			if n, err := ExportMCDB(src, dst, append(opts, Registry(reg))...); err != nil || n != 1 {
				t.Fatalf("got %d, %v", n, err)
			}

			back := newExportRegistry(reg)
			db, err := mcdb.Config{Blocks: back}.Open(dst)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			got, err := db.LoadColumn(pos, custom)
			if err != nil {
				t.Fatal(err)
			}
			check := func(what string, rid uint32, want format.BlockState) {
				t.Helper()
				name, props, _ := back.RuntimeIDToState(rid)
				if name != want.Name || exportKey(props) != exportKey(want.Properties) {
					t.Errorf("%s came back as %s%v, want %s%v", what, name, props, want.Name, want.Properties)
				}
			}
			for i, want := range states {
				check("block", got.Chunk.Block(uint8(i), 0, 0, 0), want)
			}
			if len(got.ScheduledBlocks) != 1 {
				t.Fatalf("got %d scheduled updates", len(got.ScheduledBlocks))
			}
			check("scheduled update", got.ScheduledBlocks[0].Block, states[1])
		})
	}
}

// TestExportRefusesAnUnknownBiome: there is no number to write for it, and a
// failed export leaves nothing behind that looks like a world.
func TestExportRefusesAnUnknownBiome(t *testing.T) {
	reg := testRegistry(t)
	src, parent := t.TempDir(), t.TempDir()
	p := mustOpen(t, src)
	pos := world.ChunkPos{0, 0}
	side := &sidecar{
		bioUnknown: []format.UnknownBlock{{Section: 0, Index: format.WholeStorage}},
		bioNames:   []string{"cube:swamp"},
	}
	col := testColumn(t, reg, pos)
	for i := range 4096 {
		// Plains, which an unknown biome loads as.
		col.Chunk.SetBiome(uint8(i&15), int16(i>>4&15), uint8(i>>8), 1)
	}
	if err := p.storeColumn(pos, world.Overworld, col, side); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := ExportMCDB(src, filepath.Join(parent, "out"), Registry(reg)); err == nil {
		t.Fatalf("exported %d columns without the biome", n)
	} else {
		t.Log(err)
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Fatalf("a failed export left %v", entries)
	}
}
