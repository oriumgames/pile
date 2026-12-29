package pile

import (
	"fmt"
	"math"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
)

// defaultSettings returns the settings of a new world, the same as dragonfly's. But
// the first rain and thunder come at a fixed time, so that equal worlds have equal
// files.
func defaultSettings() *world.Settings {
	return &world.Settings{
		Name:            "World",
		DefaultGameMode: world.GameModeSurvival,
		Difficulty:      world.DifficultyNormal,
		TimeCycle:       true,
		WeatherCycle:    true,
		RainTime:        96000, // ticks: 80 minutes
		ThunderTime:     144000,
		TickRange:       6,
	}
}

// storeSettings copies settings into the form they are stored in. It takes the
// mutex of s, which dragonfly also holds while it loads chunks, so callers must
// not hold a lock of the provider.
func storeSettings(s *world.Settings, w *format.World) error {
	s.Lock()
	defer s.Unlock()
	mode, _ := world.GameModeID(s.DefaultGameMode)
	difficulty, _ := world.DifficultyID(s.Difficulty)
	w.Settings = format.Settings{
		Name: s.Name, TimeCycle: s.TimeCycle, WeatherCycle: s.WeatherCycle,
		RequiredSleepTicks: s.RequiredSleepTicks,
		GameMode:           int32(mode), Difficulty: int32(difficulty), TickRange: s.TickRange,
	}
	for i, v := range s.Spawn {
		if v < math.MinInt32 || v > math.MaxInt32 {
			return fmt.Errorf("pile: the world spawn %v is out of range", s.Spawn)
		}
		w.Settings.Spawn[i] = int32(v)
	}
	w.Clock = format.Clock{
		Time: s.Time, Tick: s.CurrentTick, RainTime: s.RainTime, ThunderTime: s.ThunderTime,
		Raining: s.Raining, Thundering: s.Thundering,
	}
	return nil
}

// loadSettings is the reverse of storeSettings. Game modes and difficulties that
// are not registered take their default.
func loadSettings(w *format.World) *world.Settings {
	s := defaultSettings()
	f, c := w.Settings, w.Clock
	s.Name, s.TimeCycle, s.WeatherCycle = f.Name, f.TimeCycle, f.WeatherCycle
	s.RequiredSleepTicks, s.TickRange = f.RequiredSleepTicks, f.TickRange
	s.Spawn = cube.Pos{int(f.Spawn[0]), int(f.Spawn[1]), int(f.Spawn[2])}
	if m, ok := world.GameModeByID(int(f.GameMode)); ok {
		s.DefaultGameMode = m
	}
	if d, ok := world.DifficultyByID(int(f.Difficulty)); ok {
		s.Difficulty = d
	}
	s.Time, s.CurrentTick, s.RainTime, s.ThunderTime = c.Time, c.Tick, c.RainTime, c.ThunderTime
	s.Raining, s.Thundering = c.Raining, c.Thundering
	return s
}

// cloneSettings copies settings, which cannot be done by assignment because they
// hold a mutex.
func cloneSettings(s *world.Settings) *world.Settings {
	s.Lock()
	defer s.Unlock()
	return &world.Settings{
		Name:               s.Name,
		Spawn:              s.Spawn,
		Time:               s.Time,
		TimeCycle:          s.TimeCycle,
		RainTime:           s.RainTime,
		Raining:            s.Raining,
		ThunderTime:        s.ThunderTime,
		Thundering:         s.Thundering,
		WeatherCycle:       s.WeatherCycle,
		RequiredSleepTicks: s.RequiredSleepTicks,
		CurrentTick:        s.CurrentTick,
		DefaultGameMode:    s.DefaultGameMode,
		Difficulty:         s.Difficulty,
		TickRange:          s.TickRange,
	}
}

// The numbers of what unknown game modes and difficulties load as.
var (
	defaultGameMode   = gameModeID(world.GameModeSurvival)
	defaultDifficulty = difficultyID(world.DifficultyNormal)
)

func gameModeID(m world.GameMode) int32 { id, _ := world.GameModeID(m); return int32(id) }

func difficultyID(d world.Difficulty) int32 { id, _ := world.DifficultyID(d); return int32(id) }
