package pile

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/df-mc/dragonfly/server/world"
)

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
