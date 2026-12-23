package server_test

import (
	"context"
	"encoding/json"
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

// TestSettingsReachTheSandbox: other settings go to it too, as what it knows of the Pod;
// new limits, or a new slug, once only, together with what the container is called now.
func TestSettingsReachTheSandbox(t *testing.T) {
	b := newBootAPI(t)
	for _, tc := range []struct {
		body             string
		changed, applied int
	}{
		{`{"display_name":"Two","idle_reap_seconds":77}`, 0, 1},
		{`{"display_name":"Two","cpu_limit":1}`, 1, 1},
		{`{"display_name":"Two","slug":"other"}`, 1, 1},
	} {
		b.sb.changedPods, b.sb.appliedPods = nil, nil
		before := b.pod.Slug
		if err := json.Unmarshal(b.do("owner", http.MethodPut, "/api/pods/p1", tc.body, http.StatusOK), &b.pod); err != nil {
			t.Fatal(err)
		}
		if len(b.sb.changedPods) != tc.changed || len(b.sb.appliedPods) != tc.applied {
			t.Fatalf("%s: %d changes, applied %d times", tc.body, len(b.sb.changedPods), len(b.sb.appliedPods))
		}
		if tc.changed > 0 && b.sb.changedPods[0].Slug != before {
			t.Errorf("%s: changed as %q, its container is still called %q", tc.body, b.sb.changedPods[0].Slug, before)
		}
		if got := b.sb.appliedPods[0]; got.IdleReapSeconds != 77 || got.Slug != b.pod.Slug || got.CPULimit != b.pod.CPULimit {
			t.Errorf("%s: applied %+v", tc.body, got)
		}
	}
}

// TestLimitsOutOfRangeAreNotStored: with no maximum set by the operator.
func TestLimitsOutOfRangeAreNotStored(t *testing.T) {
	b := newBootAPI(t)
	for _, limit := range []string{
		`"memory_limit_mb":9223372036854775807`, `"memory_limit_mb":8796093022208`, `"memory_limit_mb":67108865`, `"memory_limit_mb":-1`,
		`"cpu_limit":1e300`, `"cpu_limit":8193`, `"cpu_limit":-1`,
	} {
		answer := b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One",`+limit+`}`, http.StatusBadRequest)
		if !strings.Contains(string(answer), "unlimited") {
			t.Errorf("%s: %s", limit, answer)
		}
		b.do("owner", http.MethodPost, "/api/pods", `{"slug":"new",`+limit+`}`, http.StatusBadRequest)
	}
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":8192,"memory_limit_mb":67108864}`, http.StatusOK)

	// A backup with such limits is restored without them, and says so.
	b.do("owner", http.MethodPut, "/api/pods/p1", `{"display_name":"One","cpu_limit":0,"memory_limit_mb":0}`, http.StatusOK)
	b.sb.gate = b.srv
	rec := b.importAs(context.Background(), "", archive(`{"pod":{"cpu_percent":2,"memory_mb":9223372036854775807}}`, map[string]string{"a.txt": "a"}))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "limits of the backup are not valid") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if pod, err := b.st.GetPod(context.Background(), "p1"); err != nil || pod.CPULimit != 0 || pod.MemoryLimitMB != 0 {
		t.Errorf("stored %v CPUs, %d MiB (%v)", pod.CPULimit, pod.MemoryLimitMB, err)
	}
}
