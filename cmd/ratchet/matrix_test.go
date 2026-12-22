package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

func matrixTestConfig(homeserver string) config.Config {
	return config.Config{
		PublicURL:           "https://ratchet.example.com",
		MatrixEnabled:       true,
		MatrixHomeserverURL: homeserver,
		MatrixServerName:    "example.com",
		MatrixASToken:       strings.Repeat("a", 64),
		MatrixHSToken:       strings.Repeat("b", 64),
		MatrixPrefix:        "ratchet",
	}
}

func TestMatrixRegistrationCommand(t *testing.T) {
	cfg := matrixTestConfig("https://matrix.example.com")
	cfg.MatrixEnabled = false // may be generated before switching the bridge on
	var out, errs bytes.Buffer
	if code := runMatrixRegistration(cfg, &out, &errs); code != 0 {
		t.Fatalf("exit %d: %s", code, errs.String())
	}
	if !strings.HasPrefix(out.String(), "id: ratchet\n") || !strings.Contains(errs.String(), "RATCHET_MATRIX_ENABLED=true") {
		t.Fatalf("stdout:\n%s\nstderr:\n%s", out.String(), errs.String())
	}
	out.Reset()
	cfg.MatrixHSToken = ""
	if code := runMatrixRegistration(cfg, &out, &errs); code != 1 || out.Len() != 0 {
		t.Fatalf("incomplete settings: exit %d, stdout %q", code, out.String())
	}
}

func TestMatrixDoctorChecks(t *testing.T) {
	who, whoStatus := `{"user_id":"@ratchet:example.com"}`, 200
	whoDate := ""
	ping, pingStatus := `{"duration_ms":12}`, 200
	requests := 0
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if strings.HasSuffix(r.URL.Path, "/whoami") {
			if whoDate != "" {
				w.Header().Set("Date", whoDate)
			}
			w.WriteHeader(whoStatus)
			_, _ = w.Write([]byte(who))
			return
		}
		w.WriteHeader(pingStatus)
		_, _ = w.Write([]byte(ping))
	}))
	defer hs.Close()
	cfg := matrixTestConfig(hs.URL)
	statuses := func() string {
		var s []string
		for _, c := range matrixDoctorChecks(context.Background(), cfg, nil) {
			s = append(s, c.Name+"="+c.Status)
		}
		return strings.Join(s, " ")
	}
	expect := func(what, want string) {
		t.Helper()
		if got := statuses(); got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}
	expect("healthy", "matrix-homeserver=PASS matrix-callback=PASS")
	whoDate = time.Now().Add(-30 * time.Second).UTC().Format(http.TimeFormat)
	expect("clock skew", "matrix-homeserver=PASS matrix-clock=WARN matrix-callback=PASS")
	whoDate = ""
	ping, pingStatus = `{"errcode":"M_CONNECTION_FAILED","error":"certificate verify failed"}`, 502
	expect("callback broken", "matrix-homeserver=PASS matrix-callback=FAIL")
	ping, pingStatus = `{"errcode":"M_UNRECOGNIZED"}`, 404
	expect("old homeserver", "matrix-homeserver=PASS matrix-callback=WARN")
	who = `{"user_id":"@ratchet:other.example"}`
	expect("wrong server name", "matrix-homeserver=FAIL")
	who, whoStatus = `{"errcode":"M_UNKNOWN_TOKEN"}`, 401
	expect("not registered", "matrix-homeserver=FAIL")

	requests = 0
	cfg.MatrixEnabled = false
	expect("disabled", "")
	if requests != 0 {
		t.Fatal("a disabled bridge contacted the homeserver")
	}
	cfg.MatrixEnabled = true
	hs.Close()
	expect("homeserver down", "matrix-homeserver=WARN")
}
