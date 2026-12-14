// Package tone synthesizes non-speech voice output — Morse code and short
// status chimes — as raw 24 kHz 16-bit signed little-endian mono PCM, the same
// wire format the Phonon TTS endpoints stream. A bot whose voice style uses one
// of these renderers emits its cues under a reserved voice name (VoiceMorse or
// VoiceChime); the speech endpoints route those names here instead of to the
// TTS backend, so every client plays them with its existing PCM player.
package tone

import (
	"io"
	"math"
	"strings"
	"unicode"
)

const (
	// SampleRate matches the Phonon PCM stream format.
	SampleRate = 24000

	// VoiceMorse and VoiceChime are reserved voice names that select a tone
	// renderer instead of a TTS voice.
	VoiceMorse = "morse"
	VoiceChime = "chime"

	// MorseWPM is the fixed sending speed (PARIS standard: dit = 1200/WPM ms).
	MorseWPM = 20
	// MorseHz is the sidetone pitch.
	MorseHz = 650
	// MorseMaxRunes bounds a single Morse transmission (about two minutes).
	MorseMaxRunes = 200

	amplitude = 0.32
	rampMs    = 5
)

// Chime kinds.
const (
	ChimeOK   = "OK"
	ChimeFail = "FAIL"
	ChimeAsk  = "ASK"
)

// IsToneVoice reports whether voice names a tone renderer.
func IsToneVoice(voice string) bool {
	switch strings.ToLower(strings.TrimSpace(voice)) {
	case VoiceMorse, VoiceChime:
		return true
	}
	return false
}

// Render writes the PCM for text under the given tone voice. It reports false
// when voice is not a tone voice (nothing is written).
func Render(w io.Writer, voice, text string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(voice)) {
	case VoiceMorse:
		return true, WriteMorsePCM(w, text)
	case VoiceChime:
		return true, WriteChimePCM(w, text)
	}
	return false, nil
}

var morseTable = map[rune]string{
	'A': ".-", 'B': "-...", 'C': "-.-.", 'D': "-..", 'E': ".", 'F': "..-.",
	'G': "--.", 'H': "....", 'I': "..", 'J': ".---", 'K': "-.-", 'L': ".-..",
	'M': "--", 'N': "-.", 'O': "---", 'P': ".--.", 'Q': "--.-", 'R': ".-.",
	'S': "...", 'T': "-", 'U': "..-", 'V': "...-", 'W': ".--", 'X': "-..-",
	'Y': "-.--", 'Z': "--..",
	'0': "-----", '1': ".----", '2': "..---", '3': "...--", '4': "....-",
	'5': ".....", '6': "-....", '7': "--...", '8': "---..", '9': "----.",
	'.': ".-.-.-", '?': "..--..", '/': "-..-.",
}

// SanitizeMorse reduces text to what is actually keyed: uppercase A–Z, digits,
// "?" and "/", plus a "." only between two digits (a decimal point). Everything
// else becomes a word gap. The result is capped at MorseMaxRunes on a word
// boundary where possible.
func SanitizeMorse(text string) string {
	src := []rune(strings.ToUpper(text))
	var b strings.Builder
	for i, r := range src {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '?', r == '/':
			b.WriteRune(r)
		case r == '.' && i > 0 && i+1 < len(src) && unicode.IsDigit(src[i-1]) && unicode.IsDigit(src[i+1]):
			b.WriteRune(r)
		case r == '\'' || r == '’':
			// Drop apostrophes so "DON'T" keys as one word.
		default:
			b.WriteRune(' ')
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	return capWords(out, MorseMaxRunes)
}

func capWords(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	cut := string(r[:max])
	if i := strings.LastIndex(cut, " "); i > 0 {
		cut = cut[:i]
	}
	return strings.TrimSpace(cut)
}

// MorseDuration returns how long text takes to send at MorseWPM, in
// milliseconds (excluding the short lead-in and tail silence).
func MorseDuration(text string) int {
	return morseUnits(SanitizeMorse(text)) * ditMs()
}

func ditMs() int { return 1200 / MorseWPM }

func morseUnits(clean string) int {
	units := 0
	for wi, word := range strings.Fields(clean) {
		if wi > 0 {
			units += 7
		}
		for ci, r := range word {
			if ci > 0 {
				units += 3
			}
			for ei, e := range morseTable[r] {
				if ei > 0 {
					units++
				}
				if e == '-' {
					units += 3
				} else {
					units++
				}
			}
		}
	}
	return units
}

// WriteMorsePCM keys text as Morse code at MorseWPM.
func WriteMorsePCM(w io.Writer, text string) error {
	clean := SanitizeMorse(text)
	dit := ditMs()
	p := &pcmWriter{w: w}
	p.silence(120)
	for wi, word := range strings.Fields(clean) {
		if wi > 0 {
			p.silence(7 * dit)
		}
		for ci, r := range word {
			if ci > 0 {
				p.silence(3 * dit)
			}
			for ei, e := range morseTable[r] {
				if ei > 0 {
					p.silence(dit)
				}
				if e == '-' {
					p.tone(MorseHz, 3*dit)
				} else {
					p.tone(MorseHz, dit)
				}
			}
		}
		// Flush per word so playback starts while the rest is generated.
		if err := p.flush(); err != nil {
			return err
		}
	}
	p.silence(150)
	return p.flush()
}

// ClassifyChime maps free text to one of the three chime kinds.
func ClassifyChime(text string) string {
	t := strings.ToUpper(strings.TrimSpace(text))
	switch {
	case strings.Contains(t, "FAIL") || strings.Contains(t, "ERROR") || strings.Contains(t, "BLOCK"):
		return ChimeFail
	case strings.Contains(t, "ASK") || strings.Contains(t, "QUESTION") || strings.HasSuffix(t, "?"):
		return ChimeAsk
	}
	return ChimeOK
}

// WriteChimePCM plays the chime for text (classified with ClassifyChime):
// OK is a rising two-note figure, FAIL a falling low one, ASK a three-note
// figure that ends high.
func WriteChimePCM(w io.Writer, text string) error {
	p := &pcmWriter{w: w}
	p.silence(80)
	switch ClassifyChime(text) {
	case ChimeFail:
		p.tone(392.00, 170) // G4
		p.silence(40)
		p.tone(261.63, 340) // C4
	case ChimeAsk:
		p.tone(587.33, 110) // D5
		p.silence(40)
		p.tone(587.33, 110) // D5
		p.silence(40)
		p.tone(880.00, 240) // A5
	default:
		p.tone(659.25, 120) // E5
		p.silence(30)
		p.tone(987.77, 240) // B5
	}
	p.silence(150)
	return p.flush()
}

// pcmWriter accumulates 16-bit LE mono samples and writes them on flush.
type pcmWriter struct {
	w   io.Writer
	buf []byte
}

func (p *pcmWriter) silence(ms int) {
	n := SampleRate * ms / 1000
	p.buf = append(p.buf, make([]byte, n*2)...)
}

// tone appends a sine burst with raised-cosine attack and release so keying
// does not click.
func (p *pcmWriter) tone(hz float64, ms int) {
	n := SampleRate * ms / 1000
	ramp := SampleRate * rampMs / 1000
	if ramp*2 > n {
		ramp = n / 2
	}
	for i := 0; i < n; i++ {
		env := 1.0
		if i < ramp {
			env = 0.5 * (1 - math.Cos(math.Pi*float64(i)/float64(ramp)))
		} else if i >= n-ramp {
			env = 0.5 * (1 - math.Cos(math.Pi*float64(n-1-i)/float64(ramp)))
		}
		v := math.Sin(2*math.Pi*hz*float64(i)/SampleRate) * amplitude * env
		s := int16(v * math.MaxInt16)
		p.buf = append(p.buf, byte(s), byte(s>>8))
	}
}

func (p *pcmWriter) flush() error {
	if len(p.buf) == 0 {
		return nil
	}
	_, err := p.w.Write(p.buf)
	p.buf = p.buf[:0]
	return err
}
