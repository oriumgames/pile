package pile

import (
	"fmt"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
)

// Dimensions are stored by name, so that a file does not depend on the numbers a
// server gave its own dimensions.

// dimensionName returns the name a dimension is stored under. It refuses
// dimensions that are not registered, which have no name.
func dimensionName(dim world.Dimension) (string, error) {
	id, ok := world.DimensionID(dim)
	if !ok {
		return "", fmt.Errorf("pile: dimension %v is not registered", dim)
	}
	name, ok := dimensionNameByID(id)
	if !ok {
		return "", fmt.Errorf("pile: dimension %v has no name", dim)
	}
	if err := format.CheckRange(dim.Range()); err != nil {
		return "", fmt.Errorf("pile: dimension %v: %w", dim, err)
	}
	return name, nil
}

func dimensionNameByID(id int) (string, bool) {
	switch id {
	case 0:
		return format.Overworld, true
	case 1:
		return "nether", true
	case 2:
		return "end", true
	}
	for _, r := range world.CustomDimensions() {
		if r.ID == id {
			return r.Name, r.Name != ""
		}
	}
	return "", false
}

// DimensionByName returns the registered dimension that is stored under a name.
func DimensionByName(name string) (world.Dimension, bool) {
	switch name {
	case format.Overworld:
		return world.Overworld, true
	case "nether":
		return world.Nether, true
	case "end":
		return world.End, true
	}
	for _, r := range world.CustomDimensions() {
		if r.Name == name {
			return r.Dimension, true
		}
	}
	return nil, false
}
