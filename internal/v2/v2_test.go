package v2

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oriumgames/pile/format"
)

func files(t testing.TB) []string {
	t.Helper()
	var out []string
	for _, p := range []string{"testdata/*.pile", "testdata/vectors/*.pile"} {
		m, err := filepath.Glob(filepath.FromSlash(p))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, m...)
	}
	if len(out) < 50 {
		t.Fatalf("only %d example files", len(out))
	}
	return out
}

// readAll reads everything in a file and returns the first error.
func readAll(b []byte, reg *format.Registry, limit int64) (chunks []*format.Chunk, f *File, err error) {
	f, err = Read(bytes.NewReader(b), int64(len(b)), reg, limit)
	if err != nil {
		return nil, nil, err
	}
	for c, e := range f.Chunks() {
		if e != nil {
			if err == nil {
				err = e
			}
			continue
		}
		chunks = append(chunks, c)
	}
	return chunks, f, err
}

// TestExamples reads the example files of version 2. Those that start with neg_
// break a rule. Most rules are only about writing equal files, and breaking one
// leaves no doubt about the content, so the reader accepts them.
func TestExamples(t *testing.T) {
	reg := format.NewRegistry(nil)
	refused := 0
	for _, path := range files(t) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		chunks, f, err := readAll(b, reg, 0)
		name := filepath.Base(path)
		if strings.HasPrefix(name, "neg_") {
			if err != nil || f.Damage != nil {
				refused++
				continue
			}
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if len(chunks) != f.Len() {
			t.Errorf("%s: %d chunks, but it says %d", name, len(chunks), f.Len())
		}
		structure := f.World.Structure != nil
		for _, c := range chunks {
			if err := c.Check(structure); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		if _, err := Read(bytes.NewReader(b[:7]), 7, reg, 0); err == nil {
			t.Errorf("%s: seven bytes were accepted", name)
		}
	}
	if refused < 24 {
		t.Errorf("only %d broken files were refused", refused)
	}
	if _, _, err := readAll([]byte("PILE\x03\x00\x00\x00aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), reg, 0); !errors.Is(err, ErrVersion) {
		t.Errorf("version 3: %v", err)
	}
}

// FuzzRead reads any bytes. It must neither crash nor take much memory.
func FuzzRead(f *testing.F) {
	for _, path := range files(f) {
		if b, err := os.ReadFile(path); err == nil && len(b) < 20000 {
			f.Add(b)
		}
	}
	reg := format.NewRegistry(nil)
	f.Fuzz(func(t *testing.T, b []byte) {
		chunks, file, err := readAll(b, reg, 32<<20)
		if err != nil {
			return
		}
		for _, c := range chunks {
			if err := c.Check(file.World.Structure != nil); err != nil {
				t.Fatalf("a chunk that cannot be stored: %v", err)
			}
		}
	})
}
