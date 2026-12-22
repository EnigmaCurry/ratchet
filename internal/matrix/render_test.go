package matrix

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestMarkdownHTML(t *testing.T) {
	for in, want := range map[string]string{
		"a <b>raw</b> tag":                "<p>a &lt;b&gt;raw&lt;/b&gt; tag</p>",
		"<script>alert(1)</script>":       "&lt;script&gt;",
		"[x](javascript:alert(1))":        "<p>x</p>",
		"[x](/workspace/a.txt)":           "<p>x</p>",
		"[x](https://e.com/?a=1&b=\"2)":   "",
		"![cat](https://e.com/c.png)":     `<a href="https://e.com/c.png">cat</a>`,
		"see https://e.com/a":             `<a href="https://e.com/a">`,
		"| a | b |\n|---|---|\n| 1 | 2 |": "<table>",
	} {
		got, ok := markdownHTML(in)
		if !ok || !strings.Contains(got, want) || strings.Contains(got, "<script") || strings.Contains(got, `href="javascript`) {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestLongMessagesAreSplit(t *testing.T) {
	var code strings.Builder
	for i := 0; code.Len() < 100<<10; i++ {
		fmt.Fprintf(&code, "line %d <&>\n", i)
	}
	text := "Intro\n\n```go\n" + code.String() + "```\n\nOutro ✓"
	parts := renderMarkdown("m.text", text, "link")
	if len(parts) < 4 {
		t.Fatalf("%d parts", len(parts))
	}
	for i, p := range parts {
		if n := encodedLen(p); n > maxContentBytes {
			t.Errorf("part %d is %d bytes", i, n)
		}
		if strings.Count(p.Body, "```")%2 != 0 {
			t.Errorf("part %d has an unbalanced code fence", i)
		}
		if i > 0 && i < len(parts)-1 && !strings.HasPrefix(p.Body, "```go\n") {
			t.Errorf("part %d does not reopen the fence: %.20q", i, p.Body)
		}
	}
	for i := 0; i < 5000; i += 977 {
		if line := fmt.Sprintf("line %d <&>", i); !strings.Contains(joinBodies(parts), line) {
			t.Errorf("lost %q", line)
		}
	}
	// Text that grows a lot when encoded, and has nowhere good to cut.
	for _, s := range []string{strings.Repeat("\x01", 60<<10), strings.Repeat("é", 60<<10)} {
		for i, p := range renderMarkdown("m.text", s, "link") {
			if n := encodedLen(p); n > maxContentBytes {
				t.Errorf("part %d is %d bytes", i, n)
			}
			if !json.Valid([]byte(mustJSON(p))) || strings.Contains(p.Body, "\ufffd") {
				t.Errorf("part %d cut a character in half", i)
			}
		}
	}
	if parts := renderMarkdown("m.text", strings.Repeat("word ", 400<<10), "LINK"); len(parts) != maxParts || !strings.Contains(parts[maxParts-1].Body, "LINK") {
		t.Fatalf("%d parts", len(parts))
	}
}

func joinBodies(parts []messageContent) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Body)
	}
	return b.String()
}

func mustJSON(v any) string { raw, _ := json.Marshal(v); return string(raw) }

func TestRenderPrompts(t *testing.T) {
	render := func(eventType string, v any) string {
		return joinBodies(renderMessage(model.Message{EventType: eventType, Content: mustJSON(v)}, "https://r/#/bot/1"))
	}
	if got := render(model.EventUserAlert, model.UserAlert{Title: "Disk full", Message: "95% used"}); got != "**Alert:** Disk full\n\n95% used" {
		t.Errorf("alert = %q", got)
	}
	got := render(model.EventInterviewPrompt, model.InterviewPrompt{Title: "Setup", Questions: []model.InterviewQuestion{{Question: "Which DB?", Options: []string{"SQLite", "Postgres"}}}})
	for _, want := range []string{"Setup", "1. Which DB?", "- Postgres", "https://r/#/bot/1"} {
		if !strings.Contains(got, want) {
			t.Errorf("questions %q lack %q", got, want)
		}
	}
	if got := render(model.EventSecretPrompt, model.SecretPrompt{ID: "sec-1", Name: "API key"}); !strings.Contains(got, "never in this room") || !strings.Contains(got, "API key") {
		t.Errorf("secret = %q", got)
	}
	if got := render(model.EventBashApprovalPrompt, model.BashApprovalPrompt{ID: "apr-1", Command: "rm -rf /super-secret", Cwd: "/workspace/private"}); !strings.Contains(got, "approval is needed in Ratchet") || !strings.Contains(got, "https://r/#/bot/1") || strings.Contains(got, "super-secret") || strings.Contains(got, "private") {
		t.Errorf("bash approval notice = %q (must mention Ratchet link and omit command/cwd)", got)
	}
	for _, ev := range []string{model.EventToolResult, model.EventSecretResponse, model.EventBashApprovalDecision, model.EventBashApprovalResponse, model.EventBotMessage, model.EventTaskEvent} {
		if got := renderMessage(model.Message{EventType: ev, Content: "x"}, ""); got != nil {
			t.Errorf("%s was bridged", ev)
		}
	}
	if m := renderMessage(model.Message{EventType: model.EventUserMessage, Origin: model.MessageOriginMatrix, Content: "x"}, ""); m != nil {
		t.Error("a message from Matrix was echoed")
	}
}

func TestRenderErrorNoticeSanitized(t *testing.T) {
	const link = "https://ratchet.example.com/#/bot/b1"
	cases := []struct {
		name      string
		content   string
		forbidden []string
	}{
		{
			name:      "llm endpoint and upstream body",
			content:   "**LLM request failed (model=qwen, endpoint=http://10.42.0.5:8080/v1)**\n\n```\nHTTP 500: internal upstream stacktrace\n```",
			forbidden: []string{"10.42.0.5", "8080", "upstream stacktrace", "endpoint="},
		},
		{
			name:      "llm_model_unavailable tag from master",
			content:   `<llm_model_unavailable bot_id="b1" model_id="m1" purpose="chat">**Selected LLM model unavailable** at http://192.168.1.50:11434</llm_model_unavailable>`,
			forbidden: []string{"llm_model_unavailable", "192.168.1.50", "bot_id=", "model_id=", "<"},
		},
		{
			name:      "unknown angle-bracket control tag",
			content:   `<internal_notice secret="xyz">raw internal detail</internal_notice>`,
			forbidden: []string{"internal_notice", "secret", "raw internal detail", "<"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parts := renderMessage(model.Message{EventType: model.EventErrorNotice, Content: tc.content}, link)
			if len(parts) != 1 {
				t.Fatalf("got %d parts, want 1", len(parts))
			}
			p := parts[0]
			if p.MsgType != "m.notice" {
				t.Errorf("msgtype = %q, want m.notice", p.MsgType)
			}
			if !strings.Contains(p.Body, "hit an error") || !strings.Contains(p.Body, link) {
				t.Errorf("body = %q, want generic notice with link %q", p.Body, link)
			}
			for _, bad := range tc.forbidden {
				if strings.Contains(p.Body, bad) {
					t.Errorf("body leaked %q: %q", bad, p.Body)
				}
				if bad != "<" && strings.Contains(p.FormattedBody, bad) {
					t.Errorf("formatted_body leaked %q: %q", bad, p.FormattedBody)
				}
			}
		})
	}
	if got := renderMessage(model.Message{EventType: model.EventErrorNotice, Content: "   "}, link); got != nil {
		t.Fatalf("empty error notice rendered as %+v, want nil", got)
	}
}

func TestAvatarPictures(t *testing.T) {
	for style := range avatarColors {
		if data, err := avatarPNG(style); err != nil || len(data) == 0 {
			t.Errorf("%s: %v", style, err)
		}
	}
}
