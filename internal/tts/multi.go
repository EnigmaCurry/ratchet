package tts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// MultiClient combines an optional Gradium Phonon client (24 kHz) and an
// optional Caramel-2 client (48 kHz) behind a single model.Synthesizer.
type MultiClient struct {
	phonon       *Client
	caramel      *CaramelClient
	defaultVoice string
}

// NewMultiClient constructs a multi-backend TTS router. Either backend may be
// nil or disabled; when both are disabled, Enabled() returns false.
func NewMultiClient(phonon *Client, caramel *CaramelClient, defaultVoice string) *MultiClient {
	return &MultiClient{
		phonon:       phonon,
		caramel:      caramel,
		defaultVoice: strings.TrimSpace(defaultVoice),
	}
}

func (m *MultiClient) phononEnabled() bool {
	return m != nil && m.phonon != nil && m.phonon.Enabled()
}

func (m *MultiClient) caramelEnabled() bool {
	return m != nil && m.caramel != nil && m.caramel.Enabled()
}

// Enabled reports whether at least one TTS backend is configured.
func (m *MultiClient) Enabled() bool {
	return m.phononEnabled() || m.caramelEnabled()
}

// DefaultVoice returns the configured non-"default" voice when set; otherwise
// "default" when Phonon is enabled, or "caramel-2-female" when Caramel-2 is the
// sole configured backend.
func (m *MultiClient) DefaultVoice() string {
	if m == nil {
		return "default"
	}
	if m.defaultVoice != "" && !strings.EqualFold(m.defaultVoice, "default") {
		return m.defaultVoice
	}
	if m.phononEnabled() {
		return "default"
	}
	if m.caramelEnabled() {
		return m.caramel.DefaultVoice()
	}
	return "default"
}

// ListVoices returns the combined voice catalog across enabled backends with
// "default" at index 0. When both backends are enabled, Phonon voices come
// first followed by Caramel voices, and a partial outage on one backend still
// returns the healthy backend's voices alongside the failed backend's fallback
// catalog.
func (m *MultiClient) ListVoices(ctx context.Context) ([]string, error) {
	pOn := m.phononEnabled()
	cOn := m.caramelEnabled()
	switch {
	case !pOn && !cOn:
		return DefaultCatalogVoices(), nil
	case pOn && !cOn:
		return m.phonon.ListVoices(ctx)
	case !pOn && cOn:
		cv, err := m.caramel.ListVoices(ctx)
		return normalizeVoices(cv), err
	default:
		var (
			wg      sync.WaitGroup
			pVoices []string
			cVoices []string
			pErr    error
			cErr    error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			pVoices, pErr = m.phonon.ListVoices(ctx)
		}()
		go func() {
			defer wg.Done()
			cVoices, cErr = m.caramel.ListVoices(ctx)
		}()
		wg.Wait()

		combined := make([]string, 0, len(pVoices)+len(cVoices)+1)
		combined = append(combined, pVoices...)
		combined = append(combined, cVoices...)
		return normalizeVoices(combined), errors.Join(pErr, cErr)
	}
}

// routeVoice resolves empty/"default" voice requests and selects whether
// Caramel-2 (true) or Phonon (false) owns synthesis for that voice.
func (m *MultiClient) routeVoice(voice string) (useCaramel bool, resolvedVoice string) {
	pOn := m.phononEnabled()
	cOn := m.caramelEnabled()

	v := strings.TrimSpace(voice)
	if v == "" || strings.EqualFold(v, "default") {
		if m != nil && m.defaultVoice != "" && !strings.EqualFold(m.defaultVoice, "default") {
			v = m.defaultVoice
		} else if pOn {
			v = "default"
		} else if cOn {
			v = m.caramel.DefaultVoice()
		} else {
			v = "default"
		}
	}

	if cOn && (!pOn || m.caramel.OwnsVoice(v)) {
		return true, v
	}
	return false, v
}

// SampleRateForVoice returns the PCM sample rate (48000 for Caramel-2, 24000
// for Phonon) of the backend that will synthesize voice.
func (m *MultiClient) SampleRateForVoice(voice string) int {
	useCaramel, resolved := m.routeVoice(voice)
	if useCaramel {
		return m.caramel.SampleRate()
	}
	if m.phononEnabled() {
		return m.phonon.SampleRateForVoice(resolved)
	}
	return PhononSampleRate
}

// StreamSpeech routes req to Caramel-2 or Phonon based on req.Voice (after
// resolving empty/"default" against DefaultVoice).
func (m *MultiClient) StreamSpeech(ctx context.Context, req model.SpeechRequest, dst io.Writer) error {
	if m == nil || !m.Enabled() {
		return fmt.Errorf("tts: not configured")
	}
	useCaramel, resolved := m.routeVoice(req.Voice)
	req.Voice = resolved
	if useCaramel {
		return m.caramel.StreamSpeech(ctx, req, dst)
	}
	return m.phonon.StreamSpeech(ctx, req, dst)
}
