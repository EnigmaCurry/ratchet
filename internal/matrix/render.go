package matrix

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/util"
)

const (
	// A Matrix event may be 65,536 bytes in all. These leave room for the
	// HTML copy, signatures and other metadata.
	maxPartBytes    = 24 << 10
	maxContentBytes = 56 << 10
	maxParts        = 20
)

// messageContent is the content of an m.room.message event.
type messageContent struct {
	MsgType       string   `json:"msgtype"`
	Body          string   `json:"body"`
	Format        string   `json:"format,omitempty"`
	FormattedBody string   `json:"formatted_body,omitempty"`
	Mentions      struct{} `json:"m.mentions"` // nobody: bot text never pings
}

func notice(text string) messageContent {
	return messageContent{MsgType: "m.notice", Body: text}
}

var (
	voiceTagRe   = regexp.MustCompile(`(?is)<voice\b[^>]*>.*?</voice\s*>`)
	eventOpenRe  = regexp.MustCompile(`^\s*<event\b[^>]*>`)
	eventCloseRe = regexp.MustCompile(`</event>\s*$`)
)

// unwrapEnvelope returns the text inside Ratchet's stored <event> envelope.
func unwrapEnvelope(s string) string {
	open := eventOpenRe.FindStringIndex(s)
	end := eventCloseRe.FindStringIndex(s)
	if open == nil || end == nil || end[0] < open[1] {
		return s
	}
	return html.UnescapeString(s[open[1]:end[0]])
}

// renderMessage turns a stored Ratchet message into Matrix messages, or nil
// when it is not bridged. link points at the bot in Ratchet's UI.
func renderMessage(m model.Message, link string) []messageContent {
	switch m.EventType {
	case model.EventAssistant:
		if len(m.ToolCalls) > 0 {
			return nil
		}
		return renderMarkdown("m.text", strings.TrimSpace(voiceTagRe.ReplaceAllString(m.Content, "")), link)
	case model.EventUserMessage:
		if m.Origin == model.MessageOriginMatrix {
			return nil
		}
		text := strings.TrimSpace(unwrapEnvelope(m.Content))
		if text == "" {
			return nil
		}
		return renderMarkdown("m.notice", "You, in Ratchet:\n\n"+text, link)
	case model.EventErrorNotice:
		return renderErrorNotice(m.Content, link)
	case model.EventUserAlert:
		var a model.UserAlert
		if json.Unmarshal([]byte(m.Content), &a) != nil || (a.Title == "" && a.Message == "") {
			return nil
		}
		return renderMarkdown("m.text", strings.TrimSpace(fmt.Sprintf("**Alert:** %s\n\n%s", a.Title, a.Message)), link)
	case model.EventInterviewPrompt:
		var p model.InterviewPrompt
		if json.Unmarshal([]byte(m.Content), &p) != nil || len(p.Questions) == 0 {
			return nil
		}
		return renderMarkdown("m.text", interviewText(p, link), link)
	case model.EventSecretPrompt:
		var p model.SecretPrompt
		if json.Unmarshal([]byte(m.Content), &p) != nil || p.ID == "" {
			return nil
		}
		return renderMarkdown("m.text", fmt.Sprintf("**Secret needed:** %s\n\n%s\n\nEnter it in Ratchet, never in this room: %s", p.Name, p.Description, link), link)
	case model.EventBashApprovalPrompt:
		var p model.BashApprovalPrompt
		if json.Unmarshal([]byte(m.Content), &p) != nil || p.ID == "" {
			return nil
		}
		text := "Command approval is needed in Ratchet."
		if link != "" {
			text = "Command approval is needed in Ratchet: " + link
		}
		return []messageContent{notice(text)}
	}
	return nil
}

// renderErrorNotice replaces internal error notices (which may contain private
// LLM base URLs, upstream error bodies, or internal control tags such as
// <llm_model_unavailable ...>) with a generic notice linking back to Ratchet.
func renderErrorNotice(content, link string) []messageContent {
	if strings.TrimSpace(content) == "" {
		return nil
	}
	text := "The bot hit an error. View details in Ratchet."
	if link != "" {
		text = "The bot hit an error. View details in Ratchet: " + link
	}
	return renderMarkdown("m.notice", text, link)
}

func interviewText(p model.InterviewPrompt, link string) string {
	var b strings.Builder
	title := p.Title
	if title == "" {
		title = "I have some questions"
	}
	fmt.Fprintf(&b, "**%s**\n\n", title)
	for i, q := range p.Questions {
		fmt.Fprintf(&b, "%d. %s\n", i+1, q.Question)
		for _, o := range q.Options {
			fmt.Fprintf(&b, "    - %s\n", o)
		}
	}
	fmt.Fprintf(&b, "\nAnswer in Ratchet: %s", link)
	return b.String()
}

// renderMarkdown converts Markdown to one or more messages, each small enough
// for a Matrix event.
func renderMarkdown(msgType, text, link string) []messageContent {
	if text == "" {
		return nil
	}
	for limit := maxPartBytes; ; limit /= 2 {
		var out []messageContent
		fits := true
		for _, part := range splitMarkdown(text, limit) {
			c := messageContent{MsgType: msgType, Body: part}
			if h, ok := markdownHTML(part); ok {
				c.Format, c.FormattedBody = "org.matrix.custom.html", h
			}
			if encodedLen(c) > maxContentBytes {
				c.Format, c.FormattedBody = "", ""
				fits = fits && encodedLen(c) <= maxContentBytes
			}
			out = append(out, c)
		}
		if !fits && limit > 1024 {
			continue
		}
		if len(out) > maxParts {
			out = append(out[:maxParts-1], notice("This message is too long for Matrix. Read the rest in Ratchet: "+link))
		}
		return out
	}
}

func encodedLen(c messageContent) int {
	raw, _ := json.Marshal(c)
	return len(raw)
}

// splitMarkdown cuts text into parts of about limit bytes, at paragraph
// boundaries when possible, closing and reopening code fences across a cut.
func splitMarkdown(text string, limit int) []string {
	var parts []string
	fence := "" // opening line of the code block the cut falls in
	for {
		prefix := ""
		if fence != "" {
			prefix = fence + "\n"
		}
		if len(prefix)+len(text) <= limit {
			return append(parts, prefix+text)
		}
		cut := cutPoint(text, max(limit-len(prefix)-8, 1))
		chunk := text[:cut]
		text = strings.TrimLeft(text[cut:], "\n")
		fence = openFence(prefix + chunk)
		chunk = prefix + strings.TrimRight(chunk, "\n")
		if fence != "" {
			chunk += "\n" + fenceMarker(fence)
		}
		parts = append(parts, chunk)
		if text == "" {
			return parts
		}
	}
}

// cutPoint picks where to cut text, at most limit bytes in.
func cutPoint(text string, limit int) int {
	window := text[:limit]
	for _, sep := range []string{"\n\n", "\n", " "} {
		if i := strings.LastIndex(window, sep); i > limit/2 {
			return i + len(sep)
		}
	}
	for limit > 1 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return limit
}

// openFence returns the opening line of a code fence left open in s, if any.
// Very long opening lines are cut to their marker so they always fit.
func openFence(s string) string {
	open := ""
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		marker := fenceMarker(t)
		switch {
		case marker == "":
		case open == "":
			open = t
			if len(open) > 40 {
				open = marker
			}
		case t == marker && marker[0] == open[0] && len(marker) >= len(fenceMarker(open)):
			open = ""
		}
	}
	return open
}

// fenceMarker returns the run of backticks or tildes that starts a fence line.
func fenceMarker(line string) string {
	if line == "" || (line[0] != '`' && line[0] != '~') {
		return ""
	}
	n := 0
	for n < len(line) && line[n] == line[0] {
		n++
	}
	if n < 3 {
		return ""
	}
	if n > 16 {
		n = 16
	}
	return line[:n]
}

var markdown = goldmark.New(
	goldmark.WithExtensions(extension.Table, extension.Strikethrough, extension.Linkify),
	goldmark.WithRendererOptions(renderer.WithNodeRenderers(util.Prioritized(safeRenderer{}, 100))),
)

// markdownHTML renders Markdown as HTML for Matrix clients.
func markdownHTML(text string) (string, bool) {
	var b bytes.Buffer
	if err := markdown.Convert([]byte(text), &b); err != nil {
		return "", false
	}
	return strings.TrimSpace(b.String()), true
}

// safeRenderer shows raw HTML as text instead of dropping it, and keeps only
// web and mail links. Images become links: a Matrix client cannot load them.
type safeRenderer struct{}

func (r safeRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindRawHTML, r.rawHTML)
	reg.Register(ast.KindHTMLBlock, r.htmlBlock)
	reg.Register(ast.KindLink, r.link)
	reg.Register(ast.KindImage, r.link)
}

func (safeRenderer) rawHTML(w util.BufWriter, src []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		segs := n.(*ast.RawHTML).Segments
		for i := 0; i < segs.Len(); i++ {
			seg := segs.At(i)
			_, _ = w.WriteString(html.EscapeString(string(seg.Value(src))))
		}
	}
	return ast.WalkSkipChildren, nil
}

func (safeRenderer) htmlBlock(w util.BufWriter, src []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	b := n.(*ast.HTMLBlock)
	_, _ = w.WriteString("<p>")
	for i := 0; i < b.Lines().Len(); i++ {
		seg := b.Lines().At(i)
		_, _ = w.WriteString(html.EscapeString(string(seg.Value(src))))
	}
	if b.HasClosure() {
		_, _ = w.WriteString(html.EscapeString(string(b.ClosureLine.Value(src))))
	}
	_, _ = w.WriteString("</p>\n")
	return ast.WalkContinue, nil
}

func (safeRenderer) link(w util.BufWriter, _ []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
	var dest string
	switch l := n.(type) {
	case *ast.Link:
		dest = string(l.Destination)
	case *ast.Image:
		dest = string(l.Destination)
	}
	low := strings.ToLower(dest)
	if !strings.HasPrefix(low, "https://") && !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "mailto:") {
		return ast.WalkContinue, nil // keep the text, drop the link
	}
	if entering {
		_, _ = w.WriteString(`<a href="` + html.EscapeString(dest) + `">`)
	} else {
		_, _ = w.WriteString("</a>")
	}
	return ast.WalkContinue, nil
}
