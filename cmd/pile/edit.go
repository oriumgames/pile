package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile"
)

// editData is what pile edit puts in front of the editor: a world's metadata,
// without chunks. Every field is always present, so the reader can see what can
// be changed; null means the world has none. UserDataBase64 is the exception:
// it appears only when the blob is not JSON, because two keys for one value
// would invite setting both.
type editData struct {
	Settings exportSettings `json:"settings"`

	// UserData is the world's metadata blob: inline when it is valid JSON,
	// base64 otherwise.
	UserData       json.RawMessage `json:"userData"`
	UserDataBase64 string          `json:"userDataBase64,omitempty"`
}

func cmdEdit(args []string) error {
	fs := flag.NewFlagSet("edit", flag.ContinueOnError)
	print := fs.Bool("print", false, "write the JSON to stdout and make no changes")
	apply := fs.String("apply", "", "read the JSON from this file instead of opening an editor")
	noBackup := fs.Bool("no-backup", false, "skip the snapshot taken before writing")
	limit := addDecodeLimit(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: pile edit [--print] [--apply file.json] [--no-backup] [--max-decoded n] <world>")
	}
	dir := fs.Arg(0)
	// pile.Open also creates worlds, so it does not fail on a directory holding
	// none. Without this check a mistyped path would show, and --apply would
	// write, a default world.
	if !pile.IsPile(dir) {
		return fmt.Errorf("%s holds no pile world (no .pile files)", dir)
	}

	p, err := pile.Open(dir, append(limit.providerOpts(), pile.ReadOnly())...)
	if err != nil {
		return err
	}
	before := readEditData(p)
	_ = p.Close()

	original, err := json.MarshalIndent(before, "", "  ")
	if err != nil {
		return err
	}
	original = append(original, '\n')
	if *print {
		_, err := os.Stdout.Write(original)
		return err
	}

	edited := original
	if *apply != "" {
		if edited, err = os.ReadFile(*apply); err != nil {
			return err
		}
	} else if edited, err = editInEditor(original); err != nil {
		return err
	}

	if bytes.Equal(bytes.TrimSpace(original), bytes.TrimSpace(edited)) {
		fmt.Println("no changes")
		return nil
	}
	var after editData
	dec := json.NewDecoder(bytes.NewReader(edited))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&after); err != nil {
		// Keep the edit, so that a typo costs only fixing the typo.
		kept := filepath.Join(os.TempDir(), "pile-edit-failed.json")
		if werr := os.WriteFile(kept, edited, 0o600); werr == nil {
			return fmt.Errorf("%w\nyour edit was kept at %s; fix it and re-run with --apply %s", err, kept, kept)
		}
		return err
	}

	return applyEditData(dir, after, before, *noBackup, limit)
}

// readEditData collects a world's metadata into the editable form.
func readEditData(p *pile.Provider) editData {
	d := editData{Settings: exportSettingsOf(p.Settings())}
	if ud := p.UserData(); len(ud) > 0 {
		if json.Valid(ud) {
			d.UserData = ud
		} else {
			d.UserDataBase64 = base64.StdEncoding.EncodeToString(ud)
		}
	}
	if len(d.UserData) == 0 {
		// Explicit null rather than {}: an empty object is a stored two-byte
		// blob, not the absence of one.
		d.UserData = json.RawMessage("null")
	}
	return d
}

// applyEditData writes the edited metadata back. It does not modify chunks.
func applyEditData(dir string, d, before editData, noBackup bool, limit decodeLimit) error {
	// Resolve everything that can be rejected before opening the world: Close
	// saves, so a later rejection would still write the fields already applied.
	userData, err := editUserData(d, before)
	if err != nil {
		return err
	}

	p, err := pile.Open(dir, limit.providerOpts()...)
	if err != nil {
		return err
	}
	if !noBackup {
		// The snapshot is the only way back from an edit that turns out to be
		// wrong.
		if err := p.Snapshot("pre-edit"); err != nil {
			_ = p.Close()
			return fmt.Errorf("taking the pre-edit snapshot: %w", err)
		}
	}

	s := p.Settings()
	applyExportSettings(s, d.Settings)
	p.SaveSettings(s)
	p.SetUserData(userData)

	// Close is where the write happens and where the settings schema (§7.1) is
	// checked. A refusal here means nothing was written.
	if err := p.Close(); err != nil {
		return fmt.Errorf("the edit was refused and the world is unchanged: %w", err)
	}
	fmt.Printf("%s updated\n", dir)
	return nil
}

// editUserData resolves the edited form's user data to the bytes to store. The
// base64 field must be consulted first: a non-JSON blob is shown as "userData":
// null plus a base64 string, so testing the JSON field first would erase it.
func editUserData(d, before editData) ([]byte, error) {
	if d.UserDataBase64 != "" {
		b, err := base64.StdEncoding.DecodeString(d.UserDataBase64)
		if err != nil {
			return nil, fmt.Errorf("userDataBase64: %w", err)
		}
		return b, nil
	}
	if isJSONNull(d.UserData) || len(d.UserData) == 0 {
		return nil, nil
	}
	// Keep the original bytes if the content did not change: MarshalIndent
	// reflows the blob, and new bytes would change the world's ContentHash.
	if sameJSON(before.UserData, d.UserData) {
		return before.UserData, nil
	}
	return d.UserData, nil
}

// editInEditor opens the JSON in the user's editor and returns what came back.
func editInEditor(content []byte) ([]byte, error) {
	f, err := os.CreateTemp("", "pile-edit-*.json")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	defer func() { _ = os.Remove(path) }()
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}

	name, args := editorCommand()
	cmd := exec.Command(name, append(args, path)...)
	// The editor owns the terminal while it runs, so terminal editors such as
	// vi work.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w (nothing was written)", name, err)
	}
	return os.ReadFile(path)
}

// editorCommand picks the editor: VISUAL, then EDITOR, then one that exists.
// The value may carry arguments, as "code --wait" does; an editor that returns
// before the file is saved silently discards the edit.
func editorCommand() (string, []string) {
	for _, env := range []string{"VISUAL", "EDITOR"} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			parts := strings.Fields(v)
			return parts[0], parts[1:]
		}
	}
	if runtime.GOOS == "windows" {
		return "notepad", nil
	}
	for _, cand := range []string{"hx", "vim", "vi", "nano"} {
		if _, err := exec.LookPath(cand); err == nil {
			return cand, nil
		}
	}
	return "vi", nil
}

// exportSettingsOf converts world.Settings to the JSON form.
func exportSettingsOf(s *world.Settings) exportSettings {
	gm, _ := world.GameModeID(s.DefaultGameMode)
	diff, _ := world.DifficultyID(s.Difficulty)
	return exportSettings{
		Name:               s.Name,
		Spawn:              [3]int{s.Spawn.X(), s.Spawn.Y(), s.Spawn.Z()},
		Time:               s.Time,
		TimeCycle:          s.TimeCycle,
		RainTime:           s.RainTime,
		Raining:            s.Raining,
		ThunderTime:        s.ThunderTime,
		Thundering:         s.Thundering,
		WeatherCycle:       s.WeatherCycle,
		RequiredSleepTicks: s.RequiredSleepTicks,
		CurrentTick:        s.CurrentTick,
		DefaultGameMode:    gm,
		Difficulty:         diff,
		TickRange:          s.TickRange,
	}
}

// applyExportSettings applies the JSON form to s. A game mode or difficulty the
// runtime does not know is left unchanged rather than reset.
func applyExportSettings(s *world.Settings, es exportSettings) {
	s.Name = es.Name
	s.Spawn = cube.Pos{es.Spawn[0], es.Spawn[1], es.Spawn[2]}
	s.Time = es.Time
	s.TimeCycle = es.TimeCycle
	s.RainTime = es.RainTime
	s.Raining = es.Raining
	s.ThunderTime = es.ThunderTime
	s.Thundering = es.Thundering
	s.WeatherCycle = es.WeatherCycle
	s.RequiredSleepTicks = es.RequiredSleepTicks
	s.CurrentTick = es.CurrentTick
	if gm, ok := world.GameModeByID(es.DefaultGameMode); ok {
		s.DefaultGameMode = gm
	}
	if d, ok := world.DifficultyByID(es.Difficulty); ok {
		s.Difficulty = d
	}
	s.TickRange = es.TickRange
}

// sameJSON reports whether two JSON documents have the same content, ignoring
// whitespace.
func sameJSON(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	var ca, cb bytes.Buffer
	if json.Compact(&ca, a) != nil || json.Compact(&cb, b) != nil {
		return false
	}
	return bytes.Equal(ca.Bytes(), cb.Bytes())
}

// isJSONNull reports whether a raw message is the literal null, meaning no user
// data.
func isJSONNull(b []byte) bool {
	return string(bytes.TrimSpace(b)) == "null"
}
