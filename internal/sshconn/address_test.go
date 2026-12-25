package sshconn

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseAddress(t *testing.T) {
	for in, want := range map[string][2]string{
		"host": {"host", "7"}, "host:9": {"host", "9"}, "host:": {"host", "7"}, "host:09": {"host", "9"}, "host:65535": {"host", "65535"},
		"me@host": {"me@host", "7"}, "me@host:9": {"me@host", "9"}, "me@corp@host": {"me@corp@host", "7"}, "me-x@h-1": {"me-x@h-1", "7"},
		"[::1]": {"::1", "7"}, "[::1]:": {"::1", "7"}, "[::1]:9": {"::1", "9"}, "me@[fe80::1%eth0]:9": {"me@fe80::1%eth0", "9"},
	} {
		if target, port, err := ParseAddress(in, "7"); err != nil || target != want[0] || port != want[1] {
			t.Errorf("%q: %q, %q, %v", in, target, port, err)
		}
	}
	for _, bad := range []string{
		"", ":9", "me@", "me@:9", "@host",
		"-oProxyCommand=x@host:9", "-Ffile", "-Ffile:9", "me@-Ffile", "me@-Ffile:9", "-", "a@-oX=y@-host",
		"me@ho st", " host", "host ", "me @host", "host:9 ", "ho\tst", "host\n", "ho\x00st", "ho\x7fst", "ho\u00a0st", "ho\u0085st",
		"me:pw@host", "me:pw@host:9",
		"host:-L1", "host:0", "host:65536", "host:+9", "host:9x", "host:ssh", "host:９", "host:9:9",
		"::1", "::1:9", "[::1", "[::1]9", "[::1]:-L1", "[]", "[]:9", "[host]", "[-oX]:9", "[127.0.0.1]", "[::1]]:9", "x[::1]", "[fe80::1% x]",
	} {
		if target, port, err := ParseAddress(bad, "7"); err == nil {
			t.Errorf("%q is accepted: %q, %q", bad, target, port)
		}
	}
}

func TestTrimURL(t *testing.T) {
	for in, want := range map[string]string{
		"": "", " ": "", "/": "", " ssh://h/v1// ": "ssh://h/v1", "ssh://h/": "ssh://h", "ssh://": "ssh://", "ssh:///": "ssh://", " https://// ": "https://",
		"http://h:/": "http://h:", "http://h://": "http://h:", "ssh:": "ssh:", "ssh:/": "ssh:", "http://h/a:/": "http://h/a:",
	} {
		if got := TrimURL(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestPublicError(t *testing.T) {
	const address = "ssh://me@home:9/secret/v1/"
	request := &url.Error{Op: "Get", URL: "http://ssh-x/secret/v1/models", Err: io.EOF}
	said := &sshError{"x ssh: me@home: Permission denied", io.ErrUnexpectedEOF}
	for _, c := range []struct {
		baseURL string
		err     error
		want    string // "" is the general message
	}{
		{address, request, ""},
		{" " + address, fmt.Errorf("x: %w", request), ""},
		{address, said, ""},
		{address, errors.Join(errors.New("other"), fmt.Errorf("x: %w", said)), ""},
		{address, errors.New("400: no /secret/v1/models or /secret/x"), "400: no /…/v1/models or /…/x"},
		{address, errors.New("400: bad prompt"), "400: bad prompt"},
		{"ssh://hidden@home:9/secretpath/v1", errors.New(`no {"p":"\/secretpath\/v1"} for hidden@home, %2Fsecretpath%2fv1, %252FSecretPath, secretpath, /home/HIDDEN/x`),
			`no {"p":"/…\/v1"} for …@home, /…%2fv1, /…, …, /home/…/x`},
		{"ssh://al@home/a/b%20c/é", errors.New(`also /a/b c/é, %2Fa%2Fb%20c%2F%C3%A9, b%20c or \u00e9 of AL, not a car`), `also /…, /…, … or … of …, not … car`},
		{"ssh://hid@home/hidden", errors.New("no hidden for hid"), "no … for …"},
		{"ssh://home/a", errors.New(`/api /a %2Fa %2Fapi`), `/api /… /… %2Fapi`},
		{"ssh://al@home", errors.New(`al al, also %61l, %2Fhome%2Fal%2Fx \nal \u002fal real`), `… …, also …, %2Fhome%2F…%2Fx \n… \u002f… real`},
		{"ssh://home/v1", errors.New("404: no /v1/models"), "404: no /v1/models"},
		{"ssh://home", errors.New("404: no /v1/models"), "404: no /v1/models"},
		{"http://home/secret", request, request.Error()},
		{"", request, request.Error()},
	} {
		got := PublicError(c.baseURL, c.err)
		if want := c.want; want == "" && got.Error() != PublicError(address, request).Error() || want != "" && got.Error() != want {
			t.Errorf("%q, %v: %v", c.baseURL, c.err, got)
		}
	}
	if PublicError(address, nil) != nil {
		t.Error("an error out of none")
	}
	if text := PublicError(address, said).Error(); text == said.Error() || !errors.Is(said, io.ErrUnexpectedEOF) {
		t.Errorf("%q", text)
	}
}

// TestPublicErrorIsBounded: an address or an answer of any length ends no process and takes no
// long time. What is too long to be searched is not shown.
func TestPublicErrorIsBounded(t *testing.T) {
	general := errNoDetails.Error()
	long := func(address string) string { return address + strings.Repeat("x", MaxURL-len(address)) }
	parts := "me@home/" + strings.Repeat("ab%/", MaxURL)[:MaxURL-len("me@home/")-1] + "z"
	answer := func(text string, size int) string { return strings.Repeat(text, size/len(text)+1)[:size] }
	for name, c := range map[string]struct {
		address, answer string
		general         bool
	}{
		"longest address":           {long("me@home/"), "414: /" + long("me@home/")[len("me@home/"):], false},
		"longer address":            {long("me@home/") + "x", "414", true},
		"address for no expression": {"me@home/" + strings.Repeat("🙂", 125000), "414", true},
		"longest answer":            {"me@home/secret", answer("secret me ", maxAnswer), false},
		"longer answer":             {"me@home/secret", answer("secret me ", maxAnswer+1), true},
		"huge answer":               {"me@home/" + strings.Repeat("h", 200), answer("h", 10<<20), true},
		"both, one word":            {long("me@home/"), answer("x", maxAnswer), false},
		"both, percent signs":       {long("me@home/"), answer("%25", maxAnswer), false},
		"both, many parts":          {parts, answer("/ab%25", maxAnswer), false},
	} {
		began := time.Now()
		got := PublicError("ssh://"+c.address, errors.New(c.answer)).Error()
		took := time.Since(began)
		t.Logf("%s: %v", name, took)
		if (got == general) != c.general || strings.Contains(got, "secret") || took > 10*time.Second {
			t.Errorf("%s: %v, %.80q", name, took, got)
		}
	}
	if text, err := hideAddress("me@home/"+strings.Repeat("🙂", 125000), "414"); err == nil {
		t.Errorf("%.80q", text)
	}
}
