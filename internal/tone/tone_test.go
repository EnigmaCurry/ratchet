package tone

import (
	"bytes"
	"testing"
)

func TestSanitizeMorse(t *testing.T) {
	cases := map[string]string{
		"Build ok, 2 tests skipped.": "BUILD OK 2 TESTS SKIPPED",
		"v3.5 is out — don't panic!": "V3.5 IS OUT DONT PANIC",
		"ready? yes/no":              "READY? YES/NO",
		"  café  ":                   "CAF",
		"":                           "",
	}
	for in, want := range cases {
		if got := SanitizeMorse(in); got != want {
			t.Errorf("SanitizeMorse(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMorseTimingIsFarnsworth20Over15(t *testing.T) {
	// Characters are keyed at 20 WPM: a 60 ms dit.
	if ditMs() != 60 {
		t.Fatalf("dit = %d ms, want 60", ditMs())
	}
	// Gaps are stretched so the overall speed is 15 WPM (ARRL Farnsworth
	// timing): 337 ms between characters and 788 ms between words.
	charGap, wordGap := morseGapsMs()
	if charGap != 337 || wordGap != 788 {
		t.Fatalf("gaps = %d/%d ms, want 337/788", charGap, wordGap)
	}
	// PARIS has 31 units of keying and four character gaps. With its word
	// gap it must last one fifteenth of a minute, within integer rounding.
	paris := 31*60 + 4*charGap
	if got := MorseDuration("PARIS"); got != paris {
		t.Fatalf("MorseDuration(PARIS) = %d ms, want %d", got, paris)
	}
	if word := paris + wordGap; word < 3990 || word > 4000 {
		t.Fatalf("one PARIS word takes %d ms, want about 4000 (15 WPM)", word)
	}
	if got, want := MorseDuration("PARIS PARIS"), 2*paris+wordGap; got != want {
		t.Fatalf("MorseDuration(PARIS PARIS) = %d ms, want %d", got, want)
	}
}

func TestWriteMorsePCMLength(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteMorsePCM(&buf, "e"); err != nil {
		t.Fatal(err)
	}
	// 120 ms lead-in + one 60 ms dit + 150 ms tail, 16-bit mono at 24 kHz.
	if want := SampleRate * (120 + 60 + 150) / 1000 * 2; buf.Len() != want {
		t.Fatalf("PCM length = %d bytes, want %d", buf.Len(), want)
	}
	// The lead-in is silent and the dit is not.
	pcm := buf.Bytes()
	lead := SampleRate * 120 / 1000 * 2
	if !bytes.Equal(pcm[:lead], make([]byte, lead)) {
		t.Fatal("lead-in is not silent")
	}
	if bytes.Equal(pcm[lead:lead+SampleRate*60/1000*2], make([]byte, SampleRate*60/1000*2)) {
		t.Fatal("dit is silent")
	}
}

func TestChime(t *testing.T) {
	cases := map[string]string{
		"ok": ChimeOK, "Done.": ChimeOK, "FAIL": ChimeFail, "the build failed": ChimeFail,
		"ask": ChimeAsk, "Which one?": ChimeAsk, "": ChimeOK,
	}
	for in, want := range cases {
		if got := ClassifyChime(in); got != want {
			t.Errorf("ClassifyChime(%q) = %q, want %q", in, got, want)
		}
	}
	for _, kind := range []string{ChimeOK, ChimeFail, ChimeAsk} {
		var buf bytes.Buffer
		ok, err := Render(&buf, VoiceChime, kind)
		if !ok || err != nil || buf.Len() == 0 || buf.Len()%2 != 0 {
			t.Errorf("Render chime %s: ok=%v err=%v len=%d", kind, ok, err, buf.Len())
		}
	}
	var buf bytes.Buffer
	if ok, _ := Render(&buf, "Harper", "hello"); ok || buf.Len() != 0 {
		t.Error("Render handled an ordinary TTS voice")
	}
}
