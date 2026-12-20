package server

import "time"

// SetPreviewClock replaces the clock preview tickets and sessions use.
func (s *Server) SetPreviewClock(now func() time.Time) {
	s.preview.auth.mu.Lock()
	defer s.preview.auth.mu.Unlock()
	s.preview.auth.now = now
}

// PreviewSessionCount returns the number of live preview sessions.
func (s *Server) PreviewSessionCount() int {
	s.preview.auth.mu.Lock()
	defer s.preview.auth.mu.Unlock()
	return len(s.preview.auth.sessions)
}

// SetPodTerminalTimeouts shortens the terminal status and stop exec timeouts
// and returns a function that restores them.
func SetPodTerminalTimeouts(status, stop time.Duration) func() {
	oldStatus, oldStop := podTerminalStatusTimeout, podTerminalStopTimeout
	podTerminalStatusTimeout, podTerminalStopTimeout = status, stop
	return func() { podTerminalStatusTimeout, podTerminalStopTimeout = oldStatus, oldStop }
}
