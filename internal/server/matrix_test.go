package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/matrix"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func TestMatrixRoutesFollowTheServerSetting(t *testing.T) {
	hsToken := strings.Repeat("b", 64)
	for _, enabled := range []bool{false, true} {
		st, err := store.Open(t.TempDir() + "/ratchet.db")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		srv := server.New(server.Deps{
			Cfg:             config.Config{AuthMode: "dev", DevUser: "me", TLSMode: "selfsigned", MatrixEnabled: enabled, MatrixHSToken: hsToken},
			Store:           st,
			Matrix:          matrix.New(config.Config{}, st, nil, nil),
			AuthMiddleware:  auth.DevMiddleware("me"),
			UserFromContext: auth.UserFromContext,
		})
		serve := func(method, path, token string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, path, strings.NewReader(`{"events":[]}`))
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, req)
			return rr
		}
		me := serve(http.MethodGet, "/api/me", "").Body.String()
		if strings.Contains(me, `"matrix_enabled":true`) != enabled || strings.Contains(me, `"matrix_enabled":false`) == enabled {
			t.Fatalf("enabled=%v: /api/me = %s", enabled, me)
		}
		if strings.Contains(me, hsToken) {
			t.Fatal("/api/me leaks a token")
		}
		const txn = "/_matrix/app/v1/transactions/1"
		if got := serve(http.MethodPut, txn, hsToken); (strings.TrimSpace(got.Body.String()) == "{}") != enabled {
			t.Fatalf("enabled=%v: transaction = %d %s", enabled, got.Code, got.Body)
		}
		if enabled {
			if got := serve(http.MethodPut, txn, "wrong"); got.Code != http.StatusForbidden {
				t.Fatalf("wrong token = %d", got.Code)
			}
		}
	}
}

func TestMatrixManagementAPI(t *testing.T) {
	ctx := context.Background()
	for _, enabled := range []bool{false, true} {
		st, err := store.Open(t.TempDir() + "/ratchet.db")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		cfg := config.Config{AuthMode: "dev", DevUser: "me", TLSMode: "selfsigned", MatrixEnabled: enabled,
			MatrixServerName: "example.com", MatrixPrefix: "ratchet", MatrixHomeserverURL: "http://127.0.0.1:1"}
		deps := server.Deps{Cfg: cfg, Store: st, AuthMiddleware: auth.DevMiddleware("me"), UserFromContext: auth.UserFromContext}
		if enabled {
			deps.Matrix = matrix.New(cfg, st, nil, nil)
		}
		srv := server.New(deps)
		call := func(method, path, body string) (int, string) {
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, req)
			return rr.Code, rr.Body.String()
		}
		if !enabled {
			if _, body := call("GET", "/api/account/matrix", ""); strings.Contains(body, "example.com") {
				t.Fatalf("API exists while disabled: %s", body)
			}
			continue
		}

		call("GET", "/api/me", "") // creates the account
		users, err := st.ListUsers(ctx)
		if err != nil || len(users) != 1 {
			t.Fatalf("users = %v, %v", users, err)
		}
		mine, _ := st.CreatePod(ctx, model.Pod{Slug: "mine", OwnerUserID: users[0].ID})
		if _, err := st.EnsureUser(ctx, "other", "other", model.UserRoleUser); err != nil {
			t.Fatal(err)
		}
		theirs, _ := st.CreatePod(ctx, model.Pod{Slug: "theirs", OwnerUserID: "other"})
		if err := st.SetPodMember(ctx, theirs.ID, users[0].ID, model.PodRoleOwner); err != nil {
			t.Fatal(err)
		}
		vault, err := st.CreatePod(ctx, model.Pod{Slug: "vault", OwnerUserID: users[0].ID, Encrypted: true, EncryptedDEK: "x"})
		if err != nil {
			t.Fatal(err)
		}

		for _, c := range []struct {
			method, path, body string
			code               int
			want               string
		}{
			{"GET", "/api/account/matrix", "", 200, `"linked":false`},
			{"POST", "/api/account/matrix/link", `{"mxid":"@me:elsewhere.example"}`, 400, "example.com"},
			{"POST", "/api/account/matrix/verify", `{"code":"AAAA-AAAA"}`, 410, "expired"},
			{"GET", "/api/pods/" + mine.ID + "/matrix", "", 200, `"enabled":false`},
			{"PUT", "/api/pods/" + mine.ID + "/matrix", `{}`, 400, "enabled"},
			{"PUT", "/api/pods/" + mine.ID + "/matrix", `{"enabled":true}`, 409, "Link your Matrix account"},
			{"GET", "/api/pods/" + theirs.ID + "/matrix", "", 403, "owner"},
			{"PUT", "/api/pods/" + theirs.ID + "/matrix", `{"enabled":true}`, 403, "owner"},
			{"GET", "/api/pods/" + vault.ID + "/matrix", "", 200, "unavailable"},
			{"PUT", "/api/pods/" + vault.ID + "/matrix", `{"enabled":true}`, 409, "Encrypted"},
			{"POST", "/api/pods/" + mine.ID + "/matrix/invite", "", 200, `"enabled":false`},
			{"DELETE", "/api/pods/" + mine.ID + "/matrix", "", 200, `"provisioned":false`},
		} {
			if code, body := call(c.method, c.path, c.body); code != c.code || !strings.Contains(body, c.want) {
				t.Errorf("%s %s = %d %s; want %d with %q", c.method, c.path, code, body, c.code, c.want)
			}
		}
		// Every request counts, including case variants of the same MXID, so
		// nobody can be flooded with codes or bypass limits via capitalization.
		last := 0
		variants := []string{
			`@victim:example.com`, `@Victim:example.com`, `@VICTIM:example.com`,
			`@viCTim:example.com`, `@victim:Example.com`, `@VICTIM:EXAMPLE.COM`,
		}
		for _, v := range variants {
			last, _ = call("POST", "/api/account/matrix/link", `{"mxid":"`+v+`"}`)
		}
		if last != http.StatusTooManyRequests {
			t.Errorf("sixth link request across case variants = %d, want 429", last)
		}
	}
}
