package server_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestLimitsOverTheQuotaAreNotStored: a settings request that would take the owner of a
// running Pod over their quota is answered with 429 and the reason, and changes nothing,
// whoever sends it and whatever else it asks for.
func TestLimitsOverTheQuotaAreNotStored(t *testing.T) {
	b := newBootAPI(t)
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":1,"memory_limit_mb":512}`, http.StatusOK)
	b.sb.limitsErr = fmt.Errorf("%w: aggregate CPU quota exceeded (1.00 + 8.00 > 2.00 cores)", model.ErrUserQuotaExceeded)
	stored := func() model.Pod {
		pod, err := b.st.GetPod(context.Background(), "p1")
		if err != nil {
			t.Fatal(err)
		}
		return pod
	}
	for _, body := range []string{
		`{"display_name":"Two","cpu_limit":8}`,
		`{"display_name":"Two","memory_limit_mb":8192}`,
		`{"display_name":"Two","cpu_limit":8,"bash_approval_policy":{"mode":"all"}}`,
	} {
		answer := b.do("owner", http.MethodPut, "/api/pods/p1", body, http.StatusTooManyRequests)
		if !strings.Contains(string(answer), "aggregate CPU quota exceeded") {
			t.Errorf("%s: %s", body, answer)
		}
		if pod := stored(); pod.CPULimit != 1 || pod.MemoryLimitMB != 512 || pod.DisplayName != "One" || pod.BashApprovalPolicy != nil {
			t.Errorf("%s: stored %+v", body, pod)
		}
	}
	// Other settings do not depend on the quota.
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"Two","cpu_limit":1}`, http.StatusOK)
	if pod := stored(); pod.DisplayName != "Two" {
		t.Errorf("stored %+v", pod)
	}
}
