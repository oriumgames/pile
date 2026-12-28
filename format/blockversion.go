package format

import "github.com/df-mc/dragonfly/server/world/chunk"

// writeBlockVersion is the Minecraft block version every writer stamps into a
// header and writes palette states against. It is a header value, not part of the
// wire layout, so a dragonfly bump moves it without moving the format. The fixture
// suites pin it to keep their goldens still across dependency upgrades.
var writeBlockVersion = chunk.CurrentBlockVersion
