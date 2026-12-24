//go:build race

package bashgate

// raceDetector makes random tests smaller that take minutes with it. Without it they are
// whole.
const raceDetector = true
