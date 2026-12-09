//go:build !race

package outagecheck

// RaceEnabled is whether the binary was built with -race.
const RaceEnabled = false
