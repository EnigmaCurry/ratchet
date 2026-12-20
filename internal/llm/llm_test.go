package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func chat(content string) []model.ChatMessage {
	return []model.ChatMessage{{Role: "user", Content: content}}
}

func eventually(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", timeout)
}

// gateServer records request arrival order (using the first message's content
// as an id) and holds each request until it receives a release token or the
// client disconnects.
type gateServer struct {
	mu      sync.Mutex
	order   []string
	release chan struct{}
}

func newGate() *gateServer {
	return &gateServer{release: make(chan struct{})}
}

func (g *gateServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var rb struct {
		Messages []model.ChatMessage `json:"messages"`
	}
	_ = json.Unmarshal(body, &rb)
	id := ""
	if len(rb.Messages) > 0 {
		id = rb.Messages[0].Content
	}

	g.mu.Lock()
	g.order = append(g.order, id)
	g.mu.Unlock()

	select {
	case <-g.release:
	case <-r.Context().Done():
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	content, _ := json.Marshal(id)
	fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\n", content)
	fmt.Fprint(w, "data: [DONE]\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *gateServer) orderSnapshot() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]string, len(g.order))
	copy(out, g.order)
	return out
}

func TestPriorityPreemption(t *testing.T) {
	g := newGate()
	srv := httptest.NewServer(g)
	defer srv.Close()

	c := NewClient(srv.URL, "", "test-model", 1, 128)
	ctx := context.Background()

	run := func(id string, prio model.Priority) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := c.CompleteStream(ctx, model.ChatRequest{Priority: prio, Messages: chat(id)}, nil)
			done <- err
		}()
		return done
	}

	a := run("a", model.PriorityExternal) // P2, holds the only slot
	eventually(t, 2*time.Second, func() bool { return len(g.orderSnapshot()) == 1 && g.orderSnapshot()[0] == "a" })

	b := run("b", model.PriorityCompaction) // P3
	cc := run("c", model.PriorityUI)        // P0
	d := run("d", model.PriorityExternal)   // P2

	// Queued requests must not reach the server while the slot is held.
	time.Sleep(50 * time.Millisecond)
	if got := g.orderSnapshot(); len(got) != 1 {
		t.Fatalf("queued requests leaked to server: %v", got)
	}

	g.release <- struct{}{} // release "a"
	eventually(t, 2*time.Second, func() bool { return len(g.orderSnapshot()) == 2 && g.orderSnapshot()[1] == "c" })

	g.release <- struct{}{} // release "c"
	eventually(t, 2*time.Second, func() bool { return len(g.orderSnapshot()) == 3 && g.orderSnapshot()[2] == "d" })

	g.release <- struct{}{} // release "d"
	eventually(t, 2*time.Second, func() bool { return len(g.orderSnapshot()) == 4 && g.orderSnapshot()[3] == "b" })

	g.release <- struct{}{} // release "b"

	for _, done := range []<-chan error{a, cc, d, b} {
		if err := <-done; err != nil {
			t.Fatalf("request errored: %v", err)
		}
	}

	want := []string{"a", "c", "d", "b"}
	got := g.orderSnapshot()
	if len(got) != len(want) {
		t.Fatalf("order = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

func TestContextCancellationQueuedWaiter(t *testing.T) {
	g := newGate()
	srv := httptest.NewServer(g)
	defer srv.Close()

	c := NewClient(srv.URL, "", "test-model", 1, 128)

	aDone := make(chan error, 1)
	go func() {
		_, err := c.CompleteStream(context.Background(), model.ChatRequest{Priority: model.PriorityUI, Messages: chat("a")}, nil)
		aDone <- err
	}()
	eventually(t, 2*time.Second, func() bool { return len(g.orderSnapshot()) == 1 })

	ctx2, cancel := context.WithCancel(context.Background())
	bDone := make(chan error, 1)
	go func() {
		_, err := c.CompleteStream(ctx2, model.ChatRequest{Priority: model.PriorityUI, Messages: chat("b")}, nil)
		bDone <- err
	}()

	time.Sleep(50 * time.Millisecond) // let "b" enqueue
	cancel()

	select {
	case err := <-bDone:
		if err == nil {
			t.Fatal("expected cancellation error")
		}
	case <-time.After(time.Second):
		t.Fatal("queued waiter did not abort promptly")
	}

	// The active request is unaffected and still completes cleanly.
	g.release <- struct{}{}
	select {
	case err := <-aDone:
		if err != nil {
			t.Fatalf("active request errored: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("active request did not complete")
	}
}

func TestContextCancellationInFlight(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "test-model", 1, 128)
	ctx, cancel := context.WithCancel(context.Background())

	var mu sync.Mutex
	var deltas []model.StreamDelta
	gotDelta := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		_, err := c.CompleteStream(ctx, model.ChatRequest{Priority: model.PriorityUI, Messages: chat("x")}, func(d model.StreamDelta) {
			mu.Lock()
			deltas = append(deltas, d)
			mu.Unlock()
			select {
			case gotDelta <- struct{}{}:
			default:
			}
		})
		done <- err
	}()

	<-started
	// Wait until the client has actually consumed a delta, so the stream is
	// genuinely in flight before we cancel.
	select {
	case <-gotDelta:
	case <-time.After(2 * time.Second):
		t.Fatal("no delta received before cancellation")
	}
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancellation error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight stream did not abort promptly")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(deltas) == 0 || deltas[0].ContentDelta != "partial" {
		t.Fatalf("deltas = %+v", deltas)
	}
}

func TestSSEStreamAssembly(t *testing.T) {
	big := strings.Repeat("z", 100*1024)

	var sb strings.Builder
	line := func(obj string) { fmt.Fprintf(&sb, "data: %s\n\n", obj) }
	line(`{"choices":[{"delta":{"reasoning_content":"think"}}]}`)
	line(`{"choices":[{"delta":{"reasoning_content":"ing"}}]}`)
	line(`{"choices":[{"delta":{"reasoning":" more"}}]}`)
	line(`{"choices":[{"delta":{"content":"Hello"}}]}`)
	line(`{"choices":[{"delta":{"content":" world"}}]}`)
	line(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_","arguments":""}}]}}]}`)
	line(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"weather","arguments":"{\"city\":"}}]}}]}`)
	line(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}}]}`)
	line(`{"choices":[{"delta":{"content":"` + big + `"}}]}`)
	line(`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":22}}`)
	line(`[DONE]`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sb.String())
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "test-model", 1, 128)

	var mu sync.Mutex
	var contentParts, reasoningParts []string
	resp, err := c.CompleteStream(context.Background(),
		model.ChatRequest{Priority: model.PriorityUI, Messages: chat("hi")},
		func(d model.StreamDelta) {
			mu.Lock()
			defer mu.Unlock()
			if d.ContentDelta != "" {
				contentParts = append(contentParts, d.ContentDelta)
			}
			if d.ReasoningDelta != "" {
				reasoningParts = append(reasoningParts, d.ReasoningDelta)
			}
		},
	)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}

	if resp.ReasoningContent != "thinking more" {
		t.Fatalf("reasoning = %q", resp.ReasoningContent)
	}
	wantContent := "Hello world" + big
	if resp.Content != wantContent {
		t.Fatalf("content length = %d want %d", len(resp.Content), len(wantContent))
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %+v", resp.ToolCalls)
	}
	tc := resp.ToolCalls[0]
	if tc.ID != "call_1" || tc.Type != "function" || tc.Function.Name != "get_weather" || tc.Function.Arguments != `{"city":"Paris"}` {
		t.Fatalf("tool call = %+v", tc)
	}
	if resp.FinishReason != "stop" || resp.PromptTokens != 11 || resp.CompletionTokens != 22 {
		t.Fatalf("resp meta = %+v", resp)
	}

	mu.Lock()
	defer mu.Unlock()
	if strings.Join(contentParts, "") != resp.Content {
		t.Fatalf("content deltas mismatch")
	}
	if strings.Join(reasoningParts, "") != "thinking more" {
		t.Fatalf("reasoning deltas = %v", reasoningParts)
	}
}

func TestNonStreamingJSONResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"done","reasoning_content":"thought","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":6}}`)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "test-model", 1, 128)
	resp, err := c.CompleteStream(context.Background(), model.ChatRequest{Priority: model.PriorityUI, Messages: chat("hi")}, nil)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if resp.Content != "done" || resp.ReasoningContent != "thought" || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "t1" {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestMultimodalImageURLSerializationAndFallback(t *testing.T) {
	var bodies []string
	rejectVision := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		raw := string(b)
		bodies = append(bodies, raw)
		if rejectVision && strings.Contains(raw, `"image_url"`) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"image input is not supported - server started without --mmproj"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"It is a five-pointed star."},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "Qwen4-35B-A3B", 1, 128)
	req := model.ChatRequest{
		Priority: model.PriorityUI,
		Messages: []model.ChatMessage{
			{Role: "system", Content: "sys"},
			{
				Role:      "user",
				Content:   "what shape is this?",
				ImageURLs: []string{"data:image/png;base64,iVBORw0KGgo="},
			},
		},
	}

	// 1. Vision-capable server receives OpenAI multimodal content array.
	resp, err := c.CompleteStream(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("vision CompleteStream: %v", err)
	}
	if resp.Content != "It is a five-pointed star." {
		t.Fatalf("unexpected content: %q", resp.Content)
	}
	if len(bodies) != 1 || !strings.Contains(bodies[0], `"type":"image_url"`) || !strings.Contains(bodies[0], `"data:image/png;base64,iVBORw0KGgo="`) {
		t.Fatalf("expected multimodal image_url payload, got: %s", bodies[0])
	}

	// 2. Text-only server (no --mmproj) rejects image_url and Client automatically retries with string content.
	bodies = nil
	rejectVision = true
	resp, err = c.CompleteStream(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("fallback CompleteStream: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("expected 2 attempts (vision then text fallback), got %d", len(bodies))
	}
	if strings.Contains(bodies[1], `"image_url"`) {
		t.Fatalf("fallback attempt still contained image_url: %s", bodies[1])
	}
	if !strings.Contains(bodies[1], "vision (mmproj) is not enabled") {
		t.Fatalf("fallback attempt missing the vision-not-enabled notice: %s", bodies[1])
	}
	if strings.Contains(bodies[1], "inspect the synced image file") {
		t.Fatalf("fallback attempt still contains the old python-baiting note: %s", bodies[1])
	}
	if resp.VisionFallbackError == "" {
		t.Fatalf("expected VisionFallbackError to be populated, got %+v", resp)
	}
	if !strings.Contains(resp.VisionFallbackError, "400") {
		t.Fatalf("VisionFallbackError missing status: %q", resp.VisionFallbackError)
	}
}

func TestIsUnsupportedImageErrBroadened(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{"llm: upstream 400 Bad Request: image_url is not supported", true},
		{"llm: upstream 422: multimodal input rejected", true},
		{"llm: upstream 500: server lacks --mmproj", true},
		{"llm: upstream 400: mtmd project required", true},
		{"llm: upstream 400: vision not enabled", true},
		{"llm: upstream 400: clip projector missing", true},
		{"llm: upstream 400: content must be a string", true},
		{"llm: upstream 422: content must be an array", true},
		{"llm: upstream 400: plain image decode failure", true},
		{"llm: upstream 500: internal server error", false},
		{"llm: upstream 400: unknown model", false},
	}
	for _, tc := range cases {
		if got := isUnsupportedImageErr(fmt.Errorf("%s", tc.msg)); got != tc.want {
			t.Errorf("isUnsupportedImageErr(%q) = %v, want %v", tc.msg, got, tc.want)
		}
	}
}

func TestFormatUpstreamHTTPErrorStripsRawRequest(t *testing.T) {
	msg := "Failed to parse tool call arguments as JSON: [json.exception.parse_error.101] ... missing closing quote"
	rawRequest := strings.Repeat("y", 100*1024)

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "error before extra_fields string code",
			body: `{"error":{"type":"server_error","code":"500","message":"` + msg + `"},"extra_fields":{"raw_request":"` + rawRequest + `"}}`,
			want: "llm: upstream 500 Internal Server Error (server_error): " + msg,
		},
		{
			name: "extra_fields before error string code",
			body: `{"extra_fields":{"raw_request":"` + rawRequest + `"},"error":{"type":"server_error","code":"500","message":"` + msg + `"}}`,
			want: "llm: upstream 500 Internal Server Error (server_error): " + msg,
		},
		{
			name: "numeric code",
			body: `{"error":{"type":"server_error","code":500,"message":"` + msg + `"}}`,
			want: "llm: upstream 500 Internal Server Error (server_error): " + msg,
		},
		{
			name: "truncated over 512KB with error before extra_fields",
			body: `{"error":{"type":"server_error","code":"500","message":"` + msg + `"},"extra_fields":{"raw_request":"` + strings.Repeat("z", 600*1024),
			want: "llm: upstream 500 Internal Server Error: " + msg,
		},
		{
			name: "string error shape",
			body: `{"error":"plain string error"}`,
			want: "llm: upstream 500 Internal Server Error: plain string error",
		},
		{
			name: "flat message shape",
			body: `{"message":"flat message"}`,
			want: "llm: upstream 500 Internal Server Error: flat message",
		},
		{
			name: "flat detail shape",
			body: `{"detail":"flat detail"}`,
			want: "llm: upstream 500 Internal Server Error: flat detail",
		},
	}

	for _, tc := range cases {
		err := formatUpstreamHTTPError("500 Internal Server Error", strings.NewReader(tc.body))
		if err == nil {
			t.Fatalf("%s: expected non-nil error", tc.name)
		}
		got := err.Error()
		if got != tc.want {
			t.Errorf("%s:\n got: %q\nwant: %q", tc.name, got, tc.want)
		}
		if strings.Contains(got, "raw_request") || strings.Contains(got, "extra_fields") {
			t.Errorf("%s: raw_request/extra_fields leaked into error: %q", tc.name, got)
		}
		if len(got) > 2000 {
			t.Errorf("%s: error unexpectedly long (%d bytes)", tc.name, len(got))
		}
	}
}

func TestFormatUpstreamHTTPErrorNonJSONSnippetCap(t *testing.T) {
	// A non-JSON body is whitespace-sanitized and capped to 600 chars, never
	// echoing tens of KB of raw request.
	big := strings.Repeat("x ", 40*1024)
	err := formatUpstreamHTTPError("500 Internal Server Error", strings.NewReader(big))
	if err == nil {
		t.Fatal("expected non-nil error")
	}
	got := err.Error()
	if !strings.Contains(got, "… [truncated]") {
		t.Fatalf("expected truncated marker, got: %q", got)
	}
	if len(got) > 700 {
		t.Fatalf("snippet too long (%d bytes)", len(got))
	}
}

func TestMultiTenantFairQueueingSFQ(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var mu sync.Mutex
	var order []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		tag := ""
		if len(body.Messages) > 0 {
			tag = body.Messages[0].Content
		}
		if tag == "blocker" {
			close(firstStarted)
			<-releaseFirst
		}
		mu.Lock()
		order = append(order, tag)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "", "test-model", 1, 1024)
	ctx := context.Background()

	var wg sync.WaitGroup
	// 1. Occupy the single GPU slot with Alice's blocker job.
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = c.CompleteStream(ctx, model.ChatRequest{
			Priority: model.PriorityUI, UserID: "alice",
			Messages: []model.ChatMessage{{Role: "user", Content: "blocker"}},
		}, nil)
	}()
	<-firstStarted

	// 2. While slot is busy, Alice queues 3 interactive jobs, then Bob queues 2
	// interactive jobs, plus Alice queues a background job.
	enqueue := func(prio model.Priority, user, label string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.CompleteStream(ctx, model.ChatRequest{
				Priority: prio, UserID: user,
				Messages: []model.ChatMessage{{Role: "user", Content: label}},
			}, nil)
		}()
		// Brief yield so goroutine enters CompleteStream in deterministic order.
		time.Sleep(15 * time.Millisecond)
	}
	enqueue(model.PriorityExternal, "alice", "alice-bg")
	enqueue(model.PriorityUI, "alice", "alice-1")
	enqueue(model.PriorityUI, "alice", "alice-2")
	enqueue(model.PriorityUI, "alice", "alice-3")
	enqueue(model.PriorityUI, "bob", "bob-1")
	enqueue(model.PriorityUI, "bob", "bob-2")

	close(releaseFirst)
	wg.Wait()

	// Expected fair order:
	// blocker (alice tag 0), then bob-1 (bob tag 0) runs BEFORE alice-1 (alice tag 1)
	// because alice already consumed tag 0 with blocker! Then alice-1 (tag 1) & bob-2 (tag 1),
	// then alice-2 (tag 2), alice-3 (tag 3), and finally alice-bg (lower priority).
	want := []string{"blocker", "bob-1", "alice-1", "bob-2", "alice-2", "alice-3", "alice-bg"}
	if len(order) != len(want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order[%d] = %q, want %q (full order=%v)", i, order[i], want[i], order)
		}
	}
}

func TestCompleteStreamRequestsUsageAndReadsTrailingUsageChunk(t *testing.T) {
	for _, tc := range []struct {
		name       string
		chunks     []string
		wantPrompt int
	}{
		{
			name: "trailing usage chunk",
			chunks: []string{
				`{"choices":[{"delta":{"content":"hi"}}],"usage":null}`,
				`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0}}`,
				`{"choices":[],"usage":{"prompt_tokens":4321,"completion_tokens":7}}`,
			},
			wantPrompt: 4321,
		},
		{
			name: "real usage then a zero usage object",
			chunks: []string{
				`{"choices":[{"delta":{"content":"hi"}}]}`,
				`{"choices":[],"usage":{"prompt_tokens":987,"completion_tokens":3}}`,
				`{"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}`,
			},
			wantPrompt: 987,
		},
		{
			name: "no usage",
			chunks: []string{
				`{"choices":[{"delta":{"content":"hi"}}]}`,
				`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
			},
			wantPrompt: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&gotBody)
				w.Header().Set("Content-Type", "text/event-stream")
				for _, c := range tc.chunks {
					_, _ = io.WriteString(w, "data: "+c+"\n\n")
				}
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()
			c := NewClient(srv.URL, "", "test-model", 1, 128)
			resp, err := c.CompleteStream(context.Background(), model.ChatRequest{Priority: model.PriorityUI, Messages: chat("hi")}, nil)
			if err != nil {
				t.Fatalf("complete: %v", err)
			}
			if resp.Content != "hi" || resp.PromptTokens != tc.wantPrompt {
				t.Fatalf("content=%q prompt_tokens=%d want %d", resp.Content, resp.PromptTokens, tc.wantPrompt)
			}
			so, _ := gotBody["stream_options"].(map[string]any)
			if so["include_usage"] != true {
				t.Fatalf("stream_options = %#v, want include_usage=true", gotBody["stream_options"])
			}
		})
	}
}

func TestCompleteStreamDropsRejectedStreamOptions(t *testing.T) {
	var mu sync.Mutex
	var withOpts, without int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		_, has := body["stream_options"]
		if has {
			withOpts++
		} else {
			without++
		}
		mu.Unlock()
		if has {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"Unrecognized request argument supplied: stream_options","type":"invalid_request_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "", "test-model", 1, 128)
	for i := 0; i < 2; i++ {
		resp, err := c.CompleteStream(context.Background(), model.ChatRequest{Priority: model.PriorityUI, Messages: chat("hi")}, nil)
		if err != nil || resp.Content != "ok" {
			t.Fatalf("call %d: content=%q err=%v", i, resp.Content, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if withOpts != 1 || without != 2 {
		t.Fatalf("requests with stream_options=%d without=%d, want 1 and 2 (dropped after the first rejection)", withOpts, without)
	}
}
