//go:build race

package h264enc

// raceEnabled is true under the race detector, which makes the code
// several times slower; real-time tests skip then, because they would
// measure the detector.
const raceEnabled = true
