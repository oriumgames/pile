package format

import "github.com/df-mc/dragonfly/server/world/chunk"

// writeBlockVersion is the Minecraft block version every writer stamps into a
// header and against which it writes palette states. It is a header VALUE, not
// part of the wire layout: readers upgrade states from whatever version a file
// carries, so a dragonfly bump moves it without moving the format. The fixture
// suites pin it, which is what keeps a frozen format's goldens still across
// dependency upgrades.
var writeBlockVersion = chunk.CurrentBlockVersion
