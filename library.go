package pile

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// StructureLibrary holds the structures of a directory by the names of their
// files, without .pile.
type StructureLibrary struct {
	m map[string]*Structure
}

// LoadStructureLibrary loads all .pile files in a directory. It fails if one of
// them is not a structure. The options apply to each.
func LoadStructureLibrary(dir string, opts ...StructureOption) (*StructureLibrary, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("pile: load library: %w", err)
	}
	l := &StructureLibrary{m: map[string]*Structure{}}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), fileExt)
		if !ok || e.IsDir() {
			continue
		}
		s, err := LoadStructure(filepath.Join(dir, e.Name()), opts...)
		if err != nil {
			return nil, fmt.Errorf("pile: load library: %w", err)
		}
		l.m[name] = s
	}
	return l, nil
}

// Get returns a structure by name.
func (l *StructureLibrary) Get(name string) (*Structure, bool) {
	s, ok := l.m[name]
	return s, ok
}

// Names returns the names of all structures, sorted.
func (l *StructureLibrary) Names() []string { return slices.Sorted(maps.Keys(l.m)) }

// Len returns the number of structures.
func (l *StructureLibrary) Len() int { return len(l.m) }
