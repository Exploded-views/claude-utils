//go:build !race

package sync

// raceEnabled says the test binary was built with -race, which slows the
// redaction loop by an order of magnitude.
const raceEnabled = false
