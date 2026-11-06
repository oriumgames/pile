package format

import (
	"os"
	"testing"
)

// fixtureBlockVersion is the block version every committed fixture was written
// at. The suites write at it rather than at the linked dragonfly's, so a
// dependency bump cannot move a frozen format's bytes.
const fixtureBlockVersion = 18040335

func TestMain(m *testing.M) {
	writeBlockVersion = fixtureBlockVersion
	os.Exit(m.Run())
}
