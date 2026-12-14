package voicestyle

import (
	"regexp"
	"strings"
)

// Read-aloud (the "verbose" voice style): the written reply itself is spoken,
// paragraph by paragraph, as it streams. No <voice> cues and no LLM pass are
// involved, so the spoken words can never diverge from the chat log.

const (
	// readAloudChunkRunes is the target size of one spoken chunk (one TTS
	// request). Paragraphs are batched up to this size and split above it.
	readAloudChunkRunes = 700
	// readAloudBatchRunes is how much text is gathered before a chunk is
	// released once speech has started (the first paragraph goes immediately).
	readAloudBatchRunes = 280
	// readAloudMaxRunes bounds how much of a single message is read aloud.
	readAloudMaxRunes = 8000

	readAloudTruncatedNotice = "The rest of this reply is on screen."
)

var (
	reReadAloudHTMLTag = regexp.MustCompile(`</?[A-Za-z][^>]*>`)
	reReadAloudRule    = regexp.MustCompile(`^(?:[-*_]\s*){3,}$`)
	reImage            = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	reLink             = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	reURL              = regexp.MustCompile(`(?i)\b(?:https?://|www\.)[^\s]+`)
	reNumberedItem     = regexp.MustCompile(`^\d+[.)]\s`)
	reWS               = regexp.MustCompile(`\s+`)
)

// ReadAloudChunker converts streamed Markdown into speakable chunks.
type ReadAloudChunker struct {
	emit func(string)

	line      strings.Builder // current partial line
	para      []string        // cleaned lines of the paragraph being built
	pending   strings.Builder // finished paragraphs not yet emitted
	inFence   bool
	fence     string
	inTable   bool
	started   bool // first chunk already emitted
	spoken    int  // runes emitted so far
	truncated bool
}

// NewReadAloudChunker returns a chunker that calls emit for each spoken chunk.
func NewReadAloudChunker(emit func(string)) *ReadAloudChunker {
	return &ReadAloudChunker{emit: emit}
}

// Write consumes an arbitrary chunk of streamed Markdown.
func (c *ReadAloudChunker) Write(s string) {
	for _, r := range s {
		if r == '\n' {
			c.processLine(c.line.String())
			c.line.Reset()
			continue
		}
		c.line.WriteRune(r)
	}
}

// Flush handles end-of-stream and releases everything still buffered.
func (c *ReadAloudChunker) Flush() {
	if c.line.Len() > 0 {
		c.processLine(c.line.String())
		c.line.Reset()
	}
	c.endParagraph()
	c.release(true)
}

func (c *ReadAloudChunker) processLine(line string) {
	t := strings.TrimSpace(line)
	if c.inFence {
		if strings.HasPrefix(t, c.fence) {
			c.inFence = false
		}
		return
	}
	if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
		c.inTable = false
		c.para = append(c.para, "Code block.")
		c.endParagraph()
		c.inFence = true
		c.fence = t[:3]
		return
	}
	if strings.HasPrefix(t, "|") {
		if !c.inTable {
			c.inTable = true
			c.para = append(c.para, "Table.")
			c.endParagraph()
		}
		return
	}
	c.inTable = false
	if t == "" || reReadAloudRule.MatchString(t) {
		c.endParagraph()
		return
	}
	if spoken := readAloudLine(t); spoken != "" {
		c.para = append(c.para, spoken)
	}
}

func (c *ReadAloudChunker) endParagraph() {
	if len(c.para) == 0 {
		return
	}
	text := strings.Join(c.para, " ")
	c.para = c.para[:0]
	if c.pending.Len() > 0 {
		c.pending.WriteByte(' ')
	}
	c.pending.WriteString(text)
	c.release(false)
}

// release emits buffered text: immediately for the first chunk (so speech
// starts with the first paragraph), afterwards in batches.
func (c *ReadAloudChunker) release(final bool) {
	text := strings.TrimSpace(c.pending.String())
	if text == "" {
		return
	}
	if !final && c.started && len([]rune(text)) < readAloudBatchRunes {
		return
	}
	c.pending.Reset()
	for _, chunk := range splitSpeechChunks(text, readAloudChunkRunes) {
		if c.truncated {
			return
		}
		n := len([]rune(chunk))
		if c.spoken+n > readAloudMaxRunes {
			c.truncated = true
			c.emit(readAloudTruncatedNotice)
			return
		}
		c.spoken += n
		c.started = true
		c.emit(chunk)
	}
}

// readAloudLine turns one Markdown line into speakable prose. Headings and
// list items get a terminal period so they are spoken as separate phrases.
func readAloudLine(t string) string {
	block := false
	if strings.HasPrefix(t, "#") {
		t = strings.TrimSpace(strings.TrimLeft(t, "#"))
		block = true
	}
	for strings.HasPrefix(t, ">") {
		t = strings.TrimSpace(strings.TrimPrefix(t, ">"))
	}
	for _, p := range []string{"- [ ] ", "- [x] ", "- [X] ", "- ", "* ", "+ "} {
		if strings.HasPrefix(t, p) {
			t = strings.TrimSpace(t[len(p):])
			block = true
			break
		}
	}
	if loc := reNumberedItem.FindStringIndex(t); loc != nil {
		t = strings.TrimSpace(t[loc[1]:])
		block = true
	}

	t = reImage.ReplaceAllString(t, " image ")
	t = reLink.ReplaceAllString(t, "$1")
	t = reURL.ReplaceAllString(t, " link ")
	t = reReadAloudHTMLTag.ReplaceAllString(t, " ")
	t = strings.NewReplacer(
		"**", "",
		"__", "",
		"~~", "",
		"*", "",
		"`", "",
	).Replace(t)
	t = strings.TrimSpace(reWS.ReplaceAllString(t, " "))
	if t == "" {
		return ""
	}
	if block {
		switch t[len(t)-1] {
		case '.', '!', '?', ':', ';', ',':
		default:
			t += "."
		}
	}
	return t
}

// ReadAloudChunks converts a complete Markdown message into the text the
// verbose style speaks, split into chunks.
func ReadAloudChunks(content string) []string {
	var out []string
	c := NewReadAloudChunker(func(s string) { out = append(out, s) })
	c.Write(content)
	c.Flush()
	return out
}

// splitSpeechChunks splits text into pieces of at most max runes, preferring
// sentence boundaries and falling back to word boundaries.
func splitSpeechChunks(text string, max int) []string {
	var out []string
	runes := []rune(strings.TrimSpace(text))
	for len(runes) > max {
		cut := -1
		for i := max - 1; i >= max/3; i-- {
			if (runes[i] == '.' || runes[i] == '!' || runes[i] == '?') && i+1 < len(runes) && runes[i+1] == ' ' {
				cut = i + 1
				break
			}
		}
		if cut < 0 {
			for i := max - 1; i >= max/3; i-- {
				if runes[i] == ' ' {
					cut = i
					break
				}
			}
		}
		if cut < 0 {
			cut = max
		}
		if piece := strings.TrimSpace(string(runes[:cut])); piece != "" {
			out = append(out, piece)
		}
		runes = []rune(strings.TrimSpace(string(runes[cut:])))
	}
	if len(runes) > 0 {
		out = append(out, string(runes))
	}
	return out
}
