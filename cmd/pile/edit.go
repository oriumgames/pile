package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile"
	"github.com/oriumgames/pile/format"
)

// worldData is everything in a world but its chunks, as text.
type worldData struct {
	Settings settings     `json:"settings"`
	Markers  []markerJSON `json:"markers"`
	// UserData is the user data if that is JSON itself. If not, it is in
	// UserDataBase64.
	UserData       json.RawMessage `json:"userData"`
	UserDataBase64 string          `json:"userDataBase64,omitempty"`
}

type settings struct {
	Name               string `json:"name"`
	Spawn              [3]int `json:"spawn"`
	Time               int64  `json:"time"`
	TimeCycle          bool   `json:"timeCycle"`
	WeatherCycle       bool   `json:"weatherCycle"`
	RainTime           int64  `json:"rainTime"`
	Raining            bool   `json:"raining"`
	ThunderTime        int64  `json:"thunderTime"`
	Thundering         bool   `json:"thundering"`
	RequiredSleepTicks int64  `json:"requiredSleepTicks"`
	CurrentTick        int64  `json:"currentTick"`
	GameMode           int    `json:"defaultGameMode"`
	Difficulty         int    `json:"difficulty"`
	TickRange          int32  `json:"tickRange"`
}

func settingsOf(s *world.Settings) settings {
	s.Lock()
	defer s.Unlock()
	mode, _ := world.GameModeID(s.DefaultGameMode)
	difficulty, _ := world.DifficultyID(s.Difficulty)
	return settings{
		Name: s.Name, Spawn: s.Spawn, Time: s.Time, TimeCycle: s.TimeCycle, WeatherCycle: s.WeatherCycle,
		RainTime: s.RainTime, Raining: s.Raining, ThunderTime: s.ThunderTime, Thundering: s.Thundering,
		RequiredSleepTicks: s.RequiredSleepTicks, CurrentTick: s.CurrentTick,
		GameMode: mode, Difficulty: difficulty, TickRange: s.TickRange,
	}
}

func (e settings) apply(s *world.Settings) error {
	mode, ok := world.GameModeByID(e.GameMode)
	if !ok {
		return fmt.Errorf("there is no game mode %d", e.GameMode)
	}
	difficulty, ok := world.DifficultyByID(e.Difficulty)
	if !ok {
		return fmt.Errorf("there is no difficulty %d", e.Difficulty)
	}
	s.Lock()
	defer s.Unlock()
	s.Name, s.Spawn, s.Time, s.TimeCycle, s.WeatherCycle = e.Name, cube.Pos(e.Spawn), e.Time, e.TimeCycle, e.WeatherCycle
	s.RainTime, s.Raining, s.ThunderTime, s.Thundering = e.RainTime, e.Raining, e.ThunderTime, e.Thundering
	s.RequiredSleepTicks, s.CurrentTick, s.TickRange = e.RequiredSleepTicks, e.CurrentTick, e.TickRange
	s.DefaultGameMode, s.Difficulty = mode, difficulty
	return nil
}

func dataOf(p *pile.Provider) worldData {
	d := worldData{Settings: settingsOf(p.Settings()), Markers: []markerJSON{}, UserData: json.RawMessage("null")}
	for _, m := range p.AllMarkers() {
		dim := m.Dimension
		if dim == format.Overworld {
			dim = ""
		}
		d.Markers = append(d.Markers, markerJSON{Name: m.Name, Dimension: dim, Value: valueJSON{m.Value}})
	}
	switch u := p.UserData(); {
	case len(u) > 0 && json.Valid(u) && string(bytes.TrimSpace(u)) != "null":
		d.UserData = u
	case len(u) > 0:
		d.UserDataBase64 = base64.StdEncoding.EncodeToString(u)
	}
	return d
}

// apply changes a world to hold d. before is what d was made from.
func (d worldData) apply(p *pile.Provider, before worldData) error {
	s := p.Settings()
	if err := d.Settings.apply(s); err != nil {
		return err
	}
	p.SaveSettings(s)
	var markers []pile.Marker
	for _, m := range d.Markers {
		if m.Dimension == "" {
			m.Dimension = format.Overworld
		}
		markers = append(markers, pile.Marker{Name: m.Name, Dimension: m.Dimension, Value: m.Value.v})
	}
	if err := p.SetAllMarkers(markers); err != nil {
		return err
	}
	switch null := len(d.UserData) == 0 || string(bytes.TrimSpace(d.UserData)) == "null"; {
	case d.UserDataBase64 != "" && !null:
		return errors.New("both userData and userDataBase64 are set")
	case d.UserDataBase64 != "":
		b, err := base64.StdEncoding.DecodeString(d.UserDataBase64)
		if err != nil {
			return fmt.Errorf("userDataBase64: %w", err)
		}
		p.SetUserData(b)
	case null:
		p.SetUserData(nil)
	case !sameJSON(d.UserData, before.UserData):
		// Data that did not change keeps its exact bytes.
		p.SetUserData(d.UserData)
	}
	return nil
}

// sameJSON compares JSON without regard to spaces between values.
func sameJSON(a, b []byte) bool {
	var ca, cb bytes.Buffer
	return json.Compact(&ca, a) == nil && json.Compact(&cb, b) == nil && bytes.Equal(ca.Bytes(), cb.Bytes())
}

// encodeJSON indents v, but keeps short lists such as positions on one line.
func encodeJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return shortLists(b.Bytes()), nil
}

// shortLists puts lists and objects that hold only numbers, or one place such as
// {"$pos": [1, 2, 3]}, on one line. The text comes from encodeJSON, so it is valid.
func shortLists(in []byte) []byte {
	var out []byte
	for i := 0; i < len(in); {
		c := in[i]
		if c == '"' {
			end := textEnd(in, i)
			out = append(out, in[i:end]...)
			i = end
			continue
		}
		if c == '[' || c == '{' {
			end, nested, text := closing(in, i)
			rest := bytes.TrimLeft(in[i+1:end], " \n")
			place := c == '{' && bytes.HasPrefix(rest, []byte(`"$`)) && !bytes.HasPrefix(rest, []byte(`"$$`))
			if !nested && !text || place && end-i < 1000 {
				out = append(out, oneLine(in[i:end])...)
				i = end
				continue
			}
		}
		out = append(out, c)
		i++
	}
	return out
}

// textEnd returns the index after the text that starts at i.
func textEnd(in []byte, i int) int {
	for i++; in[i] != '"'; i++ {
		if in[i] == '\\' {
			i++
		}
	}
	return i + 1
}

// closing returns the index after the list or object that starts at i, and whether it
// holds others, or text.
func closing(in []byte, i int) (end int, nested, text bool) {
	for depth := 0; ; {
		switch in[i] {
		case '"':
			i, text = textEnd(in, i), true
			continue
		case '[', '{':
			depth++
			nested = nested || depth > 1
		case ']', '}':
			if depth--; depth == 0 {
				return i + 1, nested, text
			}
		}
		i++
	}
}

// oneLine removes line breaks and indentation, but nothing inside of text.
func oneLine(in []byte) []byte {
	var out []byte
	for i := 0; i < len(in); {
		switch c := in[i]; c {
		case '"':
			end := textEnd(in, i)
			out = append(out, in[i:end]...)
			i = end
			continue
		case ' ', '\n':
		case ',', ':':
			out = append(out, c, ' ')
		default:
			out = append(out, c)
		}
		i++
	}
	return out
}

func decodeJSON(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			return fmt.Errorf("line %d: %w", 1+bytes.Count(b[:min(int(syntax.Offset), len(b))], []byte("\n")), err)
		}
		return err
	}
	return nil
}

// complete reports settings that are missing in a text. They would be set to 0.
func complete(b []byte) error {
	var top struct {
		Settings map[string]json.RawMessage `json:"settings"`
		Markers  json.RawMessage            `json:"markers"`
		UserData json.RawMessage            `json:"userData"`
		Base64   *string                    `json:"userDataBase64"`
	}
	if err := json.Unmarshal(b, &top); err != nil {
		return err
	}
	var missing []string
	for f := range reflect.TypeFor[settings]().Fields() {
		if name := f.Tag.Get("json"); top.Settings[name] == nil {
			missing = append(missing, name)
		}
	}
	if top.Markers == nil {
		missing = append(missing, "markers")
	}
	if top.UserData == nil && top.Base64 == nil {
		missing = append(missing, "userData")
	}
	if len(missing) > 0 {
		return fmt.Errorf("the text has no %s; `pile edit --print` prints all that belongs in it", strings.Join(missing, ", "))
	}
	return nil
}

func cmdEdit(c *call) error {
	show := c.Bool("print", false, "only print the text")
	apply := c.String("apply", "", "take the text from this file instead of opening an editor")
	noBackup := c.Bool("no-backup", false, "do not keep the world as snapshot pre-edit")
	if err := c.parse(1, 1); err != nil {
		return err
	}
	p, err := c.read(c.path[0])
	if err != nil {
		return err
	}
	before := dataOf(p)
	if err := p.Close(); err != nil {
		return err
	}
	text, err := encodeJSON(before)
	if err != nil {
		return err
	}
	if *show {
		_, err := stdout.Write(text)
		return err
	}
	var edited []byte
	if *apply != "" {
		edited, err = os.ReadFile(*apply)
	} else {
		edited, err = editText(text)
	}
	if err != nil {
		return err
	}
	if bytes.Equal(text, edited) {
		printf("nothing changed\n")
		return nil
	}
	err = func() error {
		var after worldData
		if err := decodeJSON(edited, &after); err != nil {
			return err
		}
		if err := complete(edited); err != nil {
			return err
		}
		if p, err = c.open(c.path[0], pile.ManualSave()); err != nil {
			return err
		}
		defer p.Discard() // if something fails
		if now, err := encodeJSON(dataOf(p)); err != nil {
			return err
		} else if !bytes.Equal(now, text) {
			return errors.New("another program changed the world in the meantime")
		}
		if err := after.apply(p, before); err != nil {
			return err
		}
		if !*noBackup {
			if err := c.snapshot("pre-edit"); err != nil {
				return err
			}
		}
		return p.Close()
	}()
	if err != nil {
		if *apply == "" {
			kept := filepath.Join(os.TempDir(), "pile-edit-failed.json")
			if os.WriteFile(kept, edited, 0o600) == nil {
				return fmt.Errorf("%w\nyour text is in %s; correct it and use --apply %s", err, kept, kept)
			}
		}
		return err
	}
	printf("changed %s\n", c.path[0])
	return nil
}

// editText lets the user change a text in their editor.
func editText(text []byte) ([]byte, error) {
	f, err := os.CreateTemp("", "pile-edit-*.json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(text)
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	name, args := editor()
	cmd := exec.Command(name, append(args, f.Name())...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return os.ReadFile(f.Name())
}

func editor() (name string, args []string) {
	for _, env := range []string{"VISUAL", "EDITOR"} {
		if parts := strings.Fields(os.Getenv(env)); len(parts) > 0 {
			return parts[0], parts[1:] // such as code --wait
		}
	}
	if runtime.GOOS == "windows" {
		return "notepad", nil
	}
	for _, name := range []string{"hx", "vim", "nano"} {
		if _, err := exec.LookPath(name); err == nil {
			return name, nil
		}
	}
	return "vi", nil
}

// exported is the text file of an export.
type exported struct {
	// Dimension is where the structure comes from and Origin the position of its
	// lowest corner.
	Dimension string `json:"dimension"`
	Origin    [3]int `json:"origin"`
	// Height is the lowest and the highest Y of the dimension.
	Height [2]int `json:"height"`
	worldData
}

func cmdExport(c *call) error {
	dim := c.String("dim", format.Overworld, "the dimension to export")
	if err := c.parse(2, 2); err != nil {
		return err
	}
	dir := c.path[1]
	p, err := c.read(c.path[0])
	if err != nil {
		return err
	}
	defer p.Close()
	d, err := dimension(p, *dim)
	if err != nil {
		return err
	}
	lo, hi, ok, err := bounds(d)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("the world has no blocks in %s", *dim)
	}
	s, err := d.Extract(lo, hi)
	if err != nil {
		return err
	}
	// The markers are in the text file.
	if err := s.SetAllMarkers(nil); err != nil {
		return err
	}
	var height [2]int
	for c, err := range d.Chunks() {
		if err != nil {
			return err
		}
		height = [2]int{c.MinSection << 4, (c.MinSection+c.Sections)<<4 - 1}
		break
	}
	text, err := encodeJSON(exported{Dimension: *dim, Origin: lo, Height: height, worldData: dataOf(p)})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := s.Save(filepath.Join(dir, "structure.pile")); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "data.json"), text, 0o644); err != nil {
		return err
	}
	lost := map[string]int{}
	entities := 0
	for c, err := range d.Chunks() {
		if err != nil {
			return err
		}
		entities += len(c.Entities)
		if len(c.Biomes.Sections) > 0 {
			lost["biomes"]++
		}
		if len(c.Updates) > 0 {
			lost["scheduled updates"]++
		}
		if len(c.UserData) > 0 {
			lost["user data"]++
		}
	}
	for _, what := range slices.Sorted(maps.Keys(lost)) {
		printf("not exported: %s of %s\n", what, plural(lost[what], "chunk"))
	}
	for _, c := range s.Chunks() {
		entities -= len(c.Entities)
	}
	if entities > 0 {
		printf("not exported: %d entities outside of the area with blocks\n", entities)
	}
	for _, name := range p.Dimensions() {
		if n := p.Dimension(name).Count(); name != *dim && n > 0 {
			printf("not exported: %s in %s\n", plural(n, "chunk"), name)
		}
	}
	size := s.Dimensions()
	printf("exported %d x %d x %d blocks to %s\n", size[0], size[1], size[2], dir)
	return nil
}

func cmdImport(c *call) error {
	if err := c.parse(2, 2); err != nil {
		return err
	}
	dir, path := c.path[0], c.path[1]
	if err := newFile(path); err != nil {
		return err
	}
	text, err := os.ReadFile(filepath.Join(dir, "data.json"))
	if err != nil {
		return err
	}
	var data exported
	if err := errors.Join(decodeJSON(text, &data), complete(text)); err != nil {
		return fmt.Errorf("data.json: %w", err)
	}
	s, err := pile.LoadStructure(filepath.Join(dir, "structure.pile"), c.structureOptions()...)
	if err != nil {
		return err
	}
	p := pile.NewMemory(c.options()...)
	if err := s.SetOrigin(cube.Pos{}); err != nil {
		return err
	}
	d := p.Dimension(data.Dimension)
	if _, ok := pile.DimensionByName(data.Dimension); !ok {
		// This program does not know how high the dimension is, but a chunk tells.
		lowest, highest := data.Height[0]>>4, data.Height[1]>>4
		c, err := format.NewEditor(int32(data.Origin[0]>>4), int32(data.Origin[2]>>4), lowest, highest-lowest+1, p.Registry()).Chunk()
		if err != nil {
			return fmt.Errorf("data.json: height: %w", err)
		}
		if err := d.StoreChunk(c); err != nil {
			return err
		}
	}
	if err := d.Paste(s, data.Origin); err != nil {
		return err
	}
	// The structure covers a rectangle, also where the world had no chunks.
	for _, pos := range d.Positions() {
		ch, err := d.Chunk(pos[0], pos[1])
		if err == nil && ch.Empty() {
			err = d.DeleteChunk(pos[0], pos[1])
		}
		if err != nil {
			return err
		}
	}
	if err := data.worldData.apply(p, worldData{}); err != nil {
		return err
	}
	if err := p.SaveAs(path); err != nil {
		return err
	}
	printf("made %s\n", path)
	return nil
}
