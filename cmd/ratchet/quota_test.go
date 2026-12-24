package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
)

func TestUserQuotaLookup(t *testing.T) {
	broken := errors.New("the database is locked")
	for _, tc := range []struct {
		name string
		user model.User
		err  error
		want sandbox.UserQuota
		fail error
	}{
		{name: "their own", user: model.User{MaxRunningPods: 3, MaxTotalCPUs: 1.5}, want: sandbox.UserQuota{MaxRunningPods: 3, MaxTotalCPUs: 1.5}},
		{name: "no such user", err: fmt.Errorf("store: %w", model.ErrNotFound)},
		{name: "cannot be read", err: broken, fail: broken},
	} {
		q, err := userQuotaLookup(func(context.Context, string) (model.User, error) { return tc.user, tc.err })(context.Background(), "u")
		if q != tc.want || !errors.Is(err, tc.fail) {
			t.Errorf("%s: %+v, %v", tc.name, q, err)
		}
	}
}
