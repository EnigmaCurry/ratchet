package server

import (
	"context"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// OpenRequests returns for how many users requests are registered.
func (s *Server) OpenRequests() int {
	s.openRequests.mu.Lock()
	defer s.openRequests.mu.Unlock()
	return len(s.openRequests.byUser)
}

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

// SetFidoClock replaces the clock used for FIDO challenge expiry and pruning.
func (s *Server) SetFidoClock(now func() time.Time) {
	s.fidoChals.mu.Lock()
	defer s.fidoChals.mu.Unlock()
	s.fidoChals.now = now
}

// SetFidoChallengeLimits overrides the per-source and global caps on live
// unauthenticated FIDO challenges (test hook).
func (s *Server) SetFidoChallengeLimits(perSource, global int) {
	s.fidoChals.mu.Lock()
	defer s.fidoChals.mu.Unlock()
	s.fidoChals.unauth.maxPerSource = perSource
	s.fidoChals.unauth.maxGlobal = global
}

// FidoChallengeCount returns the total number of live FIDO challenges currently
// held in memory across both unauthenticated and authenticated pools.
func (s *Server) FidoChallengeCount() int {
	s.fidoChals.mu.Lock()
	defer s.fidoChals.mu.Unlock()
	return len(s.fidoChals.unauth.chals) + len(s.fidoChals.authed.chals)
}

// FidoUnauthChallengeCount returns the number of live unauthenticated FIDO
// challenges currently held in memory.
func (s *Server) FidoUnauthChallengeCount() int {
	s.fidoChals.mu.Lock()
	defer s.fidoChals.mu.Unlock()
	return len(s.fidoChals.unauth.chals)
}

// FidoAuthedChallengeCount returns the number of live authenticated ("user:")
// FIDO challenges currently held in memory.
func (s *Server) FidoAuthedChallengeCount() int {
	s.fidoChals.mu.Lock()
	defer s.fidoChals.mu.Unlock()
	return len(s.fidoChals.authed.chals)
}

// SetImportTurnLimit shortens how long an import that hangs keeps its Pod, and
// returns a function that restores it.
func SetImportTurnLimit(d time.Duration) func() {
	old := importTurnLimit
	importTurnLimit = d
	return func() { importTurnLimit = old }
}

// SetImportRepeatWait shortens how long a repeated upload waits for the first one, and
// returns a function that restores it.
func SetImportRepeatWait(d time.Duration) func() {
	old := importRepeatWait
	importRepeatWait = d
	return func() { importRepeatWait = old }
}

// SetImportStageLimit shortens how long the manifest of a backup may be read, and
// returns a function that restores it.
func SetImportStageLimit(d time.Duration) func() {
	old := importStageLimit
	importStageLimit = d
	return func() { importStageLimit = old }
}

// MergePodArchiveSettings is the part of an import that fills the Pod's limits.
func (s *Server) MergePodArchiveSettings(ctx context.Context, podID string, cpus float64, memMB int64, disabledSkills ...string) error {
	_, err := s.mergePodArchiveSettings(ctx, podID, podArchivePodMeta{CPULimit: cpus, MemoryLimitMB: memMB, DisabledSkills: disabledSkills}, nil)
	return err
}

const BootAskReadTimeout = bootAskReadTimeout

// OpenFirewallWrites is how many firewall policies wait to be applied, over all Pods.
func (s *Server) OpenFirewallWrites() (n int) {
	s.firewallWrites.mu.Lock()
	defer s.firewallWrites.mu.Unlock()
	for _, p := range s.firewallWrites.pods {
		n += len(p.open)
	}
	return n
}

// FirewallWritePods is how many Pods something is kept for about their firewall policies.
func (s *Server) FirewallWritePods() int {
	s.firewallWrites.mu.Lock()
	defer s.firewallWrites.mu.Unlock()
	return len(s.firewallWrites.pods)
}

// HoldPodPolicy and HoldPodLimits are a change of those settings of a Pod that takes until unlock.
func (s *Server) HoldPodPolicy(podID string) (unlock func()) { return s.lockPodPolicy(podID) }
func (s *Server) HoldPodLimits(podID string) (unlock func()) { return s.lockPodLimits(podID) }

// CacheTTSSummary puts the summary of a bot's message into the cache.
func (s *Server) CacheTTSSummary(pod model.Pod, botID, summary string) error {
	return s.cacheTTSSummary(pod, botID+":1", summary)
}

// HoldTTSSummaries holds the cache until release.
func (s *Server) HoldTTSSummaries() (release func()) {
	s.ttsSummaryMu.Lock()
	return s.ttsSummaryMu.Unlock
}

// CachedTTSSummary is what the cache has for that message.
func (s *Server) CachedTTSSummary(botID string) string {
	summary, _ := s.cachedTTSSummary(botID + ":1")
	return summary
}

func (s *Server) DeletePodAndResources(ctx context.Context, pod model.Pod) error {
	return s.deletePodAndResources(ctx, pod, nil)
}
