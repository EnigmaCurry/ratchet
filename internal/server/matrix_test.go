package server_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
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
