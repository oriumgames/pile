package format

import "testing"

// TestAirOnlyLayerSeesEveryEntry: §4.3's trailing all-air trim must treat a storage
// holding air in several palette slots as air, else the writer emits a file its own
// reader refuses.
func TestAirOnlyLayerSeesEveryEntry(t *testing.T) {
	const air, stone = uint32(0), uint32(1)
	for _, c := range []struct {
		name string
		rs   rawBlockSec
		want bool
	}{
		{"one air entry", rawBlockSec{rids: []uint32{air}}, true},
		{"two air entries", rawBlockSec{rids: []uint32{air, air}}, true},
		{"five air entries", rawBlockSec{rids: []uint32{air, air, air, air, air}}, true},
		{"one stone entry", rawBlockSec{rids: []uint32{stone}}, false},
		{"air then stone", rawBlockSec{rids: []uint32{air, stone}}, false},
		{"stone then air", rawBlockSec{rids: []uint32{stone, air}}, false},

		// A preserved state's placeholder may be air, so it is content in any slot.
		{"air with a preserved state in slot 0",
			rawBlockSec{rids: []uint32{air}, states: []int32{0}}, false},
		{"air with a preserved state in slot 1",
			rawBlockSec{rids: []uint32{air, air}, states: []int32{-1, 0}}, false},
		{"two air slots, neither preserved",
			rawBlockSec{rids: []uint32{air, air}, states: []int32{-1, -1}}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := airOnlyLayer(c.rs, air); got != c.want {
				t.Errorf("airOnlyLayer = %v, want %v", got, c.want)
			}
		})
	}
}
