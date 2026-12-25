package server_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// beforeUserWrites is a store that calls hook once, before the next write of a user's
// settings: what a request has read by then is old.
type beforeUserWrites struct {
	*store.SQLiteStore
	hook func()
}

func (s *beforeUserWrites) EditUser(ctx context.Context, id string, edit func(model.User, int) (model.UserChange, error)) (before, after model.User, err error) {
	if hook := s.hook; hook != nil {
		s.hook = nil
		hook()
	}
	return s.SQLiteStore.EditUser(ctx, id, edit)
}

func asRyan(context.Context) string { return "ryan" }

// TestUserSettingsKeepWhatOthersStore: a request that changes a user leaves what someone
// else has stored since it read the user, also what it sends along unchanged.
func TestUserSettingsKeepWhatOthersStore(t *testing.T) {
	ctx := context.Background()
	bob := model.User{ID: "bob", Username: "bob", DisplayName: "bob", Role: model.UserRoleAdmin}
	for _, c := range []struct {
		name, path, body string
		other            model.UserChange
		code             int
		want             func(*model.User) // from bob
	}{
		{"quota, disabled meanwhile", "/api/admin/users/bob", `{"max_pods":7,"disabled":false,"role":"admin"}`, model.UserChange{Disabled: new(true), Role: new(model.UserRoleUser)}, 200,
			func(u *model.User) { u.MaxPods, u.Disabled, u.Role = 7, true, model.UserRoleUser }},
		{"disabled, quotas meanwhile", "/api/admin/users/bob", `{"disabled":true}`,
			model.UserChange{MaxPods: new(1), MaxRunningPods: new(2), MaxTotalCPUs: new(3.0), MaxTotalMemoryMB: new(int64(4096)), AllowPrivateLLMEndpoints: new(true)}, 200,
			func(u *model.User) {
				u.Disabled, u.MaxPods, u.MaxRunningPods, u.MaxTotalCPUs, u.MaxTotalMemoryMB, u.AllowPrivateLLMEndpoints = true, 1, 2, 3, 4096, true
			}},
		{"renamed, profile meanwhile", "/api/admin/users/bob", `{"username":"rob"}`, model.UserChange{DisplayName: new("Bobby"), Email: new("b@example.com")}, 200,
			func(u *model.User) { u.Username, u.DisplayName, u.Email = "rob", "Bobby", "b@example.com" }},
		{"renamed", "/api/admin/users/bob", `{"username":"rob"}`, model.UserChange{}, 200,
			func(u *model.User) { u.Username, u.DisplayName = "rob", "rob" }},
		{"profile, renamed meanwhile", "/api/account/profile", `{"display_name":"Bobby"}`, model.UserChange{Username: new("rob"), MaxPods: new(1)}, 200,
			func(u *model.User) { u.Username, u.DisplayName, u.MaxPods = "rob", "Bobby", 1 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := newTaskTestEnv(t)
			for _, u := range []model.User{bob, {ID: "ryan", Username: "ryan", Role: model.UserRoleAdmin}} {
				if _, err := env.st.CreateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			st := &beforeUserWrites{SQLiteStore: env.st}
			st.hook = func() {
				if _, _, err := env.st.EditUser(ctx, "bob", func(model.User, int) (model.UserChange, error) { return c.other, nil }); err != nil {
					t.Error(err)
				}
			}
			user := asRyan
			if c.path == "/api/account/profile" {
				user = func(context.Context) string { return "bob" }
			}
			env.srv = server.New(server.Deps{Cfg: env.cfg, Store: st, Sandbox: env.sb, Hub: env.hub, Actor: env.fa, AuthMiddleware: auth.Middleware(env.cfg.AuthUserHeader, ""), UserFromContext: user})
			if rec := env.do(t, http.MethodPut, c.path, c.body); rec.Code != c.code {
				t.Fatalf("%d: %s", rec.Code, rec.Body)
			}
			got, err := env.st.GetUser(ctx, "bob")
			want := bob
			c.want(&want)
			want.CreatedAt, want.UpdatedAt = got.CreatedAt, got.UpdatedAt
			if err != nil || got != want {
				t.Errorf("stored %+v, want %+v, %v", got, want, err)
			}
		})
	}
}

// TestLastAdminStays: of two admins who demote or disable each other at the same time, one
// is left.
func TestLastAdminStays(t *testing.T) {
	ctx := context.Background()
	for _, body := range []string{`{"role":"user"}`, `{"disabled":true}`} {
		env := newTaskTestEnv(t)
		for _, id := range []string{"ryan", "bob"} {
			if _, err := env.st.CreateUser(ctx, model.User{ID: id, Username: id, Role: model.UserRoleAdmin}); err != nil {
				t.Fatal(err)
			}
		}
		st := &beforeUserWrites{SQLiteStore: env.st, hook: func() {
			if _, _, err := env.st.EditUser(ctx, "ryan", func(model.User, int) (model.UserChange, error) {
				return model.UserChange{Role: new(model.UserRoleUser)}, nil
			}); err != nil {
				t.Error(err)
			}
		}}
		env.srv = server.New(server.Deps{Cfg: env.cfg, Store: st, Sandbox: env.sb, Hub: env.hub, Actor: env.fa, AuthMiddleware: auth.Middleware(env.cfg.AuthUserHeader, ""), UserFromContext: asRyan})
		if rec := env.do(t, http.MethodPut, "/api/admin/users/bob", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d: %s", body, rec.Code, rec.Body)
		}
		if n, err := env.st.CountActiveAdmins(ctx); err != nil || n != 1 {
			t.Errorf("%s: %d admins are left, %v", body, n, err)
		}
	}
}
