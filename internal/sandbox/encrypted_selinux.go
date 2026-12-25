package sandbox

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Encrypted Pods are refused on SELinux hosts for now: the crypt helper's
// FUSE mount carries a label the Pod's confined type may not use, and the
// stop-gap, label=disable on the Pod, would run it as spc_t, unconfined.
// They stay refused until a context= mount option is tested on a real
// SELinux host.
const selinuxEncryptedRefusal = "Encrypted Pods are not yet supported on SELinux hosts."

// selinuxCacheTTL is how long a probe answers EncryptedPodsStatus (GET
// /api/me); creates, unlocks and boots always probe afresh.
const selinuxCacheTTL = 30 * time.Second

type encryptedPodsUnavailableError struct{ reason string }

func (e *encryptedPodsUnavailableError) Error() string { return e.reason }

func (e *encryptedPodsUnavailableError) Unwrap() error { return model.ErrEncryptedPodsUnavailable }

// probeSELinux asks the engine afresh whether its host has SELinux enabled
// and records the answer (a failed probe keeps the last answer and records
// the failure).
func (m *SandboxManager) probeSELinux(ctx context.Context) (bool, error) {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runtimeProbeTimeout)
	defer cancel()
	enabled, err := m.docker.ProbeSELinux(pctx, m.RuntimeInfo(pctx).IsPodman())
	m.selinuxMu.Lock()
	defer m.selinuxMu.Unlock()
	m.selinuxAt = time.Now()
	m.selinuxErr = err
	if err == nil {
		if enabled && !m.selinuxEnabled {
			log.Printf("ratchet [WARN] the container host at %s has SELinux enabled: encrypted Pods are refused there", m.cfg.DockerHost)
		}
		m.selinuxEnabled = enabled
	}
	return enabled, err
}

// selinuxVerdict turns a probe's answer into nil or the refusal.
func selinuxVerdict(enabled bool, err error) error {
	if engineUnreachable(err) {
		return &encryptedPodsUnavailableError{reason: "Encrypted Pods cannot start or be unlocked: Ratchet cannot reach the container engine (Docker or Podman). Try again when the engine runs."}
	}
	if err != nil {
		return &encryptedPodsUnavailableError{reason: "Encrypted Pods cannot start: Ratchet could not check whether the container host has SELinux enabled (allow GET /info on the engine's API)."}
	}
	if enabled {
		return &encryptedPodsUnavailableError{reason: selinuxEncryptedRefusal}
	}
	return nil
}

// engineUnreachable reports whether err says that the engine gave no answer, or that a proxy
// before it got none.
func engineUnreachable(err error) bool {
	var answer *DockerError
	if errors.As(err, &answer) {
		return answer.Status >= http.StatusBadGateway && answer.Status <= http.StatusGatewayTimeout
	}
	var network net.Error // also a time limit
	return errors.As(err, &network)
}

// EncryptedPodsAvailable asks the engine afresh whether a new encrypted Pod
// may be created or unlocked: nil when its host has SELinux disabled, else
// an error wrapping model.ErrEncryptedPodsUnavailable whose message is the
// user-facing reason (SELinux enabled, the engine not reachable, or the host could not be checked).
func (m *SandboxManager) EncryptedPodsAvailable(ctx context.Context) error {
	return selinuxVerdict(m.probeSELinux(ctx))
}

// EncryptedPodsStatus is EncryptedPodsAvailable answered from a probe made
// in the last selinuxCacheTTL, for frequent reads (GET /api/me).
func (m *SandboxManager) EncryptedPodsStatus(ctx context.Context) error {
	m.selinuxMu.Lock()
	if !m.selinuxAt.IsZero() && time.Since(m.selinuxAt) < selinuxCacheTTL {
		enabled, err := m.selinuxEnabled, m.selinuxErr
		m.selinuxMu.Unlock()
		return selinuxVerdict(enabled, err)
	}
	m.selinuxMu.Unlock()
	return m.EncryptedPodsAvailable(ctx)
}

// selinuxKnownEnabled reports whether the last successful probe found
// SELinux enabled (no request is made).
func (m *SandboxManager) selinuxKnownEnabled() bool {
	m.selinuxMu.Lock()
	defer m.selinuxMu.Unlock()
	return m.selinuxEnabled
}
