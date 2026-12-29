package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/oriumgames/pile"
)

// markerJSON is a marker as text.
type markerJSON struct {
	Name      string    `json:"name"`
	Dimension string    `json:"dimension,omitempty"`
	Value     valueJSON `json:"value"`
}

// valueJSON writes the value of a marker as JSON and reads it back without losing
// anything. What JSON does not have is an object with one field that starts with
// a dollar sign:
//
//	{"$pos": [0.5, 64, 0.5]}  {"$block": [1, 2, 3]}  {"$box": [[1, 2, 3], [4, 5, 6]]}
//	{"$facing": [90, 0]}      {"$vector": [0, 1, 0]} {"$bytes": "AAEC"}  {"$uint": 5}
//
// A number with a point or exponent is a fraction, any other a whole number.
// Fields of the user's own that start with a dollar sign get a second one.
type valueJSON struct{ v any }

func (j valueJSON) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	err := writeValue(&b, j.v)
	return b.Bytes(), err
}

func writeJSON(b *bytes.Buffer, v any) error {
	enc := json.NewEncoder(b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	b.Truncate(b.Len() - 1) // the line break
	return err
}

func writeValue(b *bytes.Buffer, v any) error {
	place := func(name string, v any) error { return writeJSON(b, map[string]any{"$" + name: v}) }
	switch v := v.(type) {
	case float64:
		s := strconv.FormatFloat(v, 'g', -1, 64)
		if !strings.ContainsAny(s, ".e") {
			s += ".0"
		}
		b.WriteString(s)
		return nil
	case uint64:
		return place("uint", v)
	case []byte:
		return place("bytes", v)
	case pile.Pos:
		return place("pos", v)
	case pile.Block:
		return place("block", v)
	case pile.Box:
		return place("box", [2]pile.Block{v.Min, v.Max})
	case pile.Facing:
		return place("facing", v)
	case pile.Vector:
		return place("vector", v)
	case []any:
		b.WriteByte('[')
		for i, e := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeValue(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
		return nil
	case map[string]any:
		b.WriteByte('{')
		for i, k := range slices.Sorted(maps.Keys(v)) {
			if i > 0 {
				b.WriteByte(',')
			}
			name := k
			if strings.HasPrefix(k, "$") {
				name = "$" + k
			}
			if err := writeJSON(b, name); err != nil {
				return err
			}
			b.WriteByte(':')
			if err := writeValue(b, v[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
		return nil
	}
	return writeJSON(b, v)
}

func (j *valueJSON) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return err
	}
	var err error
	j.v, err = readValue(v)
	return err
}

func readValue(v any) (any, error) {
	switch v := v.(type) {
	case json.Number:
		if strings.ContainsAny(string(v), ".eE") {
			return v.Float64()
		}
		if n, err := strconv.ParseUint(string(v), 10, 64); err == nil && n > math.MaxInt64 {
			return n, nil
		}
		return v.Int64()
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			var err error
			if out[i], err = readValue(e); err != nil {
				return nil, err
			}
		}
		return out, nil
	case map[string]any:
		if len(v) == 1 {
			for k, e := range v {
				if strings.HasPrefix(k, "$") && !strings.HasPrefix(k, "$$") {
					return readPlace(k, e)
				}
			}
		}
		out := map[string]any{}
		for k, e := range v {
			if strings.HasPrefix(k, "$") {
				if !strings.HasPrefix(k, "$$") {
					return nil, fmt.Errorf("%s must be the only field; write $%s for a field with that name", k, k)
				}
				k = k[1:]
			}
			var err error
			if out[k], err = readValue(e); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return v, nil
}

func readPlace(kind string, v any) (any, error) {
	list := func(v any, n int) ([]json.Number, error) {
		l, ok := v.([]any)
		out := make([]json.Number, 0, n)
		for _, e := range l {
			if x, isNumber := e.(json.Number); isNumber {
				out = append(out, x)
			}
		}
		if !ok || len(l) != n || len(out) != n {
			return nil, fmt.Errorf("%s takes a list of %d numbers", kind, n)
		}
		return out, nil
	}
	floats := func(out []float64) error {
		l, err := list(v, len(out))
		for i, x := range l {
			var e error
			out[i], e = x.Float64()
			err = errors.Join(err, e)
		}
		return err
	}
	block := func(v any) (b pile.Block, err error) {
		l, err := list(v, 3)
		for i, x := range l {
			n, e := x.Int64()
			b[i], err = int(n), errors.Join(err, e)
		}
		return b, err
	}
	switch kind {
	case "$pos":
		var p pile.Pos
		err := floats(p[:])
		return p, err
	case "$facing":
		var p pile.Facing
		err := floats(p[:])
		return p, err
	case "$vector":
		var p pile.Vector
		err := floats(p[:])
		return p, err
	case "$block":
		return block(v)
	case "$box":
		l, ok := v.([]any)
		if !ok || len(l) != 2 {
			return nil, errors.New("$box takes a list of two corners")
		}
		a, err := block(l[0])
		if err != nil {
			return nil, err
		}
		b, err := block(l[1])
		if err != nil {
			return nil, err
		}
		var x pile.Box
		for i := range 3 {
			x.Min[i], x.Max[i] = min(a[i], b[i]), max(a[i], b[i])
		}
		return x, nil
	case "$bytes":
		s, ok := v.(string)
		if !ok {
			return nil, errors.New("$bytes takes a text in base64")
		}
		return base64.StdEncoding.DecodeString(s)
	case "$uint":
		n, _ := v.(json.Number)
		return strconv.ParseUint(string(n), 10, 64)
	}
	return nil, fmt.Errorf("%s is not a kind of value; write $%s for a field with that name", kind, kind)
}
