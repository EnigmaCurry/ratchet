//go:build race

package podsvc

// The race detector slows the decoder about twentyfold; time limits in the
// bound tests scale by this, allocation limits do not.
const raceSlowdown = 20
