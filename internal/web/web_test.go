package web

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestSearcherEnabled(t *testing.T) {
	if NewSearcher("", "", nil).Enabled() {
		t.Fatal("empty URL should be disabled")
	}
	if NewSearcher("  ", "", nil).Enabled() {
		t.Fatal("whitespace URL should be disabled")
	}
	if !NewSearcher("http://searxng:8080", "", nil).Enabled() {
		t.Fatal("non-empty URL should be enabled")
	}
}

func TestSearcherSearch(t *testing.T) {
	var gotQuery url.Values
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[
			{"title":"Result 1","url":"https://a.com","content":"snippet one","engine":"google","publishedDate":"2026-01-01"},
			{"title":"Result 2","url":"https://b.com","content":"snippet two","engine":"bing","publishedDate":"2026-01-02"},
			{"title":"Result 3","url":"https://c.com","content":"snippet three","engine":"ddg","publishedDate":"2026-01-03"}
		]}`)
	}))
	defer srv.Close()

	s := NewSearcher(srv.URL, "token123", nil)
	results, err := s.Search(context.Background(), "hello world", "general", "week", 2)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if gotQuery.Get("format") != "json" {
		t.Fatalf("format=%q", gotQuery.Get("format"))
	}
	if gotQuery.Get("q") != "hello world" {
		t.Fatalf("q=%q", gotQuery.Get("q"))
	}
	if gotQuery.Get("categories") != "general" {
		t.Fatalf("categories=%q", gotQuery.Get("categories"))
	}
	if gotQuery.Get("time_range") != "week" {
		t.Fatalf("time_range=%q", gotQuery.Get("time_range"))
	}
	if gotAuth != "token123" {
		t.Fatalf("Authorization=%q", gotAuth)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results (limit), got %d", len(results))
	}
	if results[0].Title != "Result 1" || results[0].Snippet != "snippet one" ||
		results[0].URL != "https://a.com" || results[0].Engine != "google" ||
		results[0].PublishedDate != "2026-01-01" {
		t.Fatalf("unexpected result: %+v", results[0])
	}
}

func TestSearcherDefaultLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var b strings.Builder
		b.WriteString(`{"results":[`)
		for i := 0; i < 30; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `{"title":"t%d","url":"https://x/%d","content":"c"}`, i, i)
		}
		b.WriteString(`]}`)
		fmt.Fprint(w, b.String())
	}))
	defer srv.Close()

	s := NewSearcher(srv.URL, "", nil)
	results, err := s.Search(context.Background(), "q", "", "", 0)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != defaultSearchLimit {
		t.Fatalf("default limit expected %d, got %d", defaultSearchLimit, len(results))
	}

	results, err = s.Search(context.Background(), "q", "", "", 999)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != maxSearchLimit {
		t.Fatalf("max limit expected %d, got %d", maxSearchLimit, len(results))
	}
}

func TestParseAuthHeader(t *testing.T) {
	for in, want := range map[string][2]string{
		" X-API-Key: secret123 ": {"X-API-Key", "secret123"}, "BearerToken": {"Authorization", "BearerToken"}, "   ": {},
	} {
		if name, value := parseAuthHeader(in); name != want[0] || value != want[1] {
			t.Errorf("%q: %q, %q", in, name, value)
		}
	}
}

// TestFetchTellsNoOtherServerTheURL: a redirect to another server sends it no Referer, which
// has the first URL with its query.
func TestFetchTellsNoOtherServerTheURL(t *testing.T) {
	var to string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/first" {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		fmt.Fprintf(w, "referer=%s", r.Referer())
	})
	home, away := httptest.NewServer(h), httptest.NewServer(h)
	defer home.Close()
	defer away.Close()
	for target, want := range map[string]string{home.URL + "/x": "referer=" + home.URL + "/first?token=SECRET", away.URL + "/x": "referer="} {
		to = target
		res, err := NewFetcher(true).Fetch(t.Context(), home.URL+"/first?token=SECRET", "text", 0, 0)
		if err != nil || strings.TrimSpace(res.Content) != want {
			t.Errorf("%s: %q, %v", target, res.Content, err)
		}
	}
}

func TestRenderMarkdown(t *testing.T) {
	raw := `<html><head><title>Test Page</title></head><body>
		<nav>skip me</nav>
		<h1>Heading One</h1>
		<p>Hello <strong>bold</strong> and <a href="https://example.com">a link</a>.</p>
		<ul><li>item one</li><li>item two</li></ul>
		<pre><code>func main() {
    fmt.Println("hi")
}</code></pre>
		<script>alert('x')</script>
	</body></html>`
	doc, err := parseHTML(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := extractTitle(doc); got != "Test Page" {
		t.Fatalf("title = %q", got)
	}
	md := renderMarkdown(contentRoot(doc))
	for _, want := range []string{
		"# Heading One",
		"**bold**",
		"[a link](https://example.com)",
		"- item one",
		"- item two",
		"```",
		`fmt.Println("hi")`,
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q:\n%s", want, md)
		}
	}
	for _, bad := range []string{"skip me", "alert('x')"} {
		if strings.Contains(md, bad) {
			t.Errorf("markdown should not contain %q:\n%s", bad, md)
		}
	}
	if strings.Contains(md, "\n\n\n\n") {
		t.Errorf("blank lines not collapsed:\n%s", md)
	}
}

func TestRenderTextStripsBoilerplate(t *testing.T) {
	raw := `<html><body><main><h1>Title</h1><p>First paragraph.</p><p>Second paragraph.</p></main></body></html>`
	doc, _ := parseHTML(raw)
	root := contentRoot(doc)
	if root.Data != "main" {
		t.Fatalf("expected <main> root, got %q", root.Data)
	}
	txt := renderText(root)
	if strings.Contains(txt, "Title") && strings.Contains(txt, "First paragraph.") && strings.Contains(txt, "Second paragraph.") {
		// ok
	} else {
		t.Fatalf("unexpected text: %q", txt)
	}
}

func TestPageContent(t *testing.T) {
	full := "abcdefghij" // 10 runes
	content, total, trunc, next := pageContent(full, 4, 0)
	if content != "abcd" || total != 10 || !trunc || next != 4 {
		t.Fatalf("got %q total=%d trunc=%v next=%d", content, total, trunc, next)
	}
	content, total, trunc, next = pageContent(full, 4, 8)
	if content != "ij" || total != 10 || trunc || next != 0 {
		t.Fatalf("got %q total=%d trunc=%v next=%d", content, total, trunc, next)
	}

	// UTF-8: slicing must land on rune boundaries.
	uni := "héllo wörld" // 11 runes, 13 bytes
	content, total, _, _ = pageContent(uni, 4, 0)
	if content != "héll" {
		t.Fatalf("utf8 page = %q", content)
	}
	if total != 11 {
		t.Fatalf("utf8 total = %d", total)
	}
}

func TestFetchSSRFLoopbackBlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "secret internal")
	}))
	defer srv.Close()

	f := NewFetcher(false)
	_, err := f.Fetch(context.Background(), srv.URL, "text", 0, 0)
	if err == nil {
		t.Fatalf("expected SSRF block for loopback %s", srv.URL)
	}
}

func TestFetchSSRFLoopbackAllowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "allowed content")
	}))
	defer srv.Close()

	f := NewFetcher(true)
	res, err := f.Fetch(context.Background(), srv.URL, "text", 0, 0)
	if err != nil {
		t.Fatalf("Fetch allowed: %v", err)
	}
	if res.Content != "allowed content" {
		t.Fatalf("content = %q", res.Content)
	}
	if res.TotalChars != len([]rune("allowed content")) {
		t.Fatalf("total chars = %d", res.TotalChars)
	}
}

func TestFetchHTMLMarkdownEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><head><title>Docs</title></head><body><main><h1>API</h1><p>Read <code>GET /healthz</code> now.</p></main></body></html>`)
	}))
	defer srv.Close()

	f := NewFetcher(true)
	res, err := f.Fetch(context.Background(), srv.URL, "", 0, 0)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.Title != "Docs" {
		t.Fatalf("title = %q", res.Title)
	}
	if res.Format != "markdown" {
		t.Fatalf("format = %q", res.Format)
	}
	if !strings.Contains(res.Content, "# API") || !strings.Contains(res.Content, "`GET /healthz`") {
		t.Fatalf("markdown content = %q", res.Content)
	}
}

func TestIsDisallowedIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "127.1.2.3", // loopback v4
		"::1",                                                     // loopback v6
		"10.0.0.1", "172.16.0.1", "172.31.255.255", "192.168.1.1", // private v4
		"fc00::1", "fd12:3456::1", // private/ULA v6
		"169.254.169.254", "169.254.0.1", // link-local / cloud metadata
		"fe80::1",       // link-local v6
		"0.0.0.0", "::", // unspecified
		"224.0.0.1", "ff02::1", // multicast
	}
	for _, ip := range blocked {
		if !isDisallowedIP(net.ParseIP(ip)) {
			t.Errorf("expected %s to be blocked", ip)
		}
	}

	allowed := []string{
		"8.8.8.8", "1.1.1.1", "93.184.216.34", // public v4
		"2606:4700:4700::1111", // public v6
	}
	for _, ip := range allowed {
		if isDisallowedIP(net.ParseIP(ip)) {
			t.Errorf("expected %s to be allowed", ip)
		}
	}
	if !isDisallowedIP(nil) {
		t.Error("nil IP should be blocked")
	}
}

func TestFetchRejectsNonHTTPScheme(t *testing.T) {
	f := NewFetcher(true)
	if _, err := f.Fetch(context.Background(), "file:///etc/passwd", "text", 0, 0); err == nil {
		t.Fatal("expected file:// scheme rejection")
	}
	if _, err := f.Fetch(context.Background(), "gopher://example.com", "text", 0, 0); err == nil {
		t.Fatal("expected gopher:// scheme rejection")
	}
}
