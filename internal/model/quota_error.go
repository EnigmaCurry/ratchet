package model

import (
	"errors"
	"fmt"
	"strings"
)

// UserQuotaError is an ErrUserQuotaExceeded that depends on the other running Pods of the
// quota's owner. Error does not name them: those who see it, such as an editor of a shared
// Pod, its bots, and logs, need not have access to them. TextFor names one for the owner.
type UserQuotaError struct {
	OwnerUserID string
	// Reason and Advice say what is wrong and what to do; OtherPodMark stands in them for
	// the Pod with the slug OtherPod.
	Reason, Advice string
	OtherPod       string
}

const OtherPodMark = "{pod}"

func (e *UserQuotaError) Error() string { return e.text("another Pod of its owner") }

func (e *UserQuotaError) text(other string) string {
	return strings.ReplaceAll(e.Reason+": "+e.Advice, OtherPodMark, other)
}

func (e *UserQuotaError) Unwrap() error { return ErrUserQuotaExceeded }

// QuotaErrorText is err's text for this user, which names the other Pod if err is about
// their own quota.
func QuotaErrorText(err error, userID string) string {
	var q *UserQuotaError
	if !errors.As(err, &q) || q.OtherPod == "" || q.OwnerUserID == "" || q.OwnerUserID != userID {
		return err.Error()
	}
	return strings.Replace(err.Error(), q.Error(), q.text(fmt.Sprintf("Pod %q", q.OtherPod)), 1)
}
