//go:build race

package pile

// raceEnabled reports that the race detector is active. Scale tests skip their
// timing assertions under it, because it slows execution many-fold.
const raceEnabled = true
