package podsvc

import (
	"context"
	"time"
)

type approvalTimeKey struct{}

// WithApprovalTime notes on the context of a verified call when its owner
// approved it, which can be long before the call is made.
func WithApprovalTime(ctx context.Context, t time.Time) context.Context {
	return context.WithValue(ctx, approvalTimeKey{}, t)
}

// ApprovalTime returns the time given to WithApprovalTime, if any.
func ApprovalTime(ctx context.Context) (time.Time, bool) {
	t, ok := ctx.Value(approvalTimeKey{}).(time.Time)
	return t, ok
}
