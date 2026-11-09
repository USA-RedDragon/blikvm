//go:build race

package rtc

// raceEnabled is true under the race detector, which slows the network
// stack several times; the real-time link tests skip then, because they
// would measure the detector instead of the link.
const raceEnabled = true
