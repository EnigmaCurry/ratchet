package sandbox

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestQuotaRefusalSaysWhatToDo: once, and with the name of another Pod only for the owner.
func TestQuotaRefusalSaysWhatToDo(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		quota UserQuota // from when the other Pod runs
		other podCaps
		pod   podCaps
		raise bool // the Pod runs, and this is what it is to get
		want  string
	}{
		{name: "no CPU left", other: podCaps{0, 256},
			want: "nothing is left of the aggregate CPU quota for a Pod without a CPU limit (2.00 of 2.00 cores in use): stop {pod} or give it a limit"},
		{name: "no memory left", other: podCaps{1, 1000},
			want: "too little is left of the aggregate memory quota for a Pod without a memory limit (1000 of 1024 MiB in use, it needs 128): stop {pod} or give it a lower limit"},
		{name: "limit too high", other: podCaps{1.5, 256}, pod: podCaps{1, 256},
			want: "aggregate CPU quota exceeded (1.50 + 1.00 > 2.00 cores): stop {pod} or give it a lower limit"},
		{name: "memory limit too high", other: podCaps{1, 0}, pod: podCaps{1, 256},
			want: "aggregate memory quota exceeded (1024 + 256 > 1024 MiB): stop {pod} or give it a limit"},
		{name: "raised", other: podCaps{1, 256}, pod: podCaps{1.5, 256}, raise: true,
			want: "aggregate CPU quota exceeded (1.00 + 1.50 > 2.00 cores); this Pod is running, so its limits were not changed: stop {pod} or give it a lower limit"},
		{name: "raised beside one without a cap", quota: UserQuota{}, other: podCaps{0, 256}, pod: podCaps{1.5, 256}, raise: true,
			want: "{pod} runs without a CPU limit, so it counts as all of the aggregate CPU quota; this Pod is running, so its limits were not changed: restart it, or set a limit for it, first"},
		{name: "alone", other: podCaps{-1, 0}, pod: podCaps{3, 256},
			want: "aggregate CPU quota exceeded (0.00 + 3.00 > 2.00 cores): set a lower limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newLimitsBench(t)
			quota := b.quota
			if tc.raise && tc.other.cpus <= 0 {
				b.quota = tc.quota
			}
			if tc.other.cpus >= 0 {
				b.start(withLimits(b.b, tc.other.cpus, tc.other.memoryMB))
			}
			b.quota = quota
			pod := withLimits(b.a, tc.pod.cpus, tc.pod.memoryMB)
			var err error
			if tc.raise {
				b.quota = UserQuota{}
				b.start(withLimits(b.a, 1, 256))
				b.quota = quota
				_, err = b.change(b.a, tc.pod.cpus, tc.pod.memoryMB)
			} else {
				err = b.m.EnsurePodResources(ctx, pod)
			}
			if err == nil {
				t.Fatal("not refused")
			}
			for user, other := range map[string]string{"u": `Pod "b"`, "editor": "another Pod of its owner", "": "another Pod of its owner"} {
				if got, want := model.QuotaErrorText(err, user), strings.ReplaceAll(tc.want, "{pod}", other); got != want {
					t.Errorf("%q reads %q, want %q", user, got, want)
				}
			}
			if strings.Contains(err.Error(), `"b"`) {
				t.Errorf("the error itself names it: %v", err)
			}
		})
	}
}

// TestQuotaRefusalNamesTheLargest: stopping that one helps most.
func TestQuotaRefusalNamesTheLargest(t *testing.T) {
	b := newLimitsBench(t)
	b.quota = UserQuota{MaxTotalCPUs: 1, MaxTotalMemoryMB: 1024}
	for i := range 10 {
		pod := testPodOf(fmt.Sprintf("p%d", i), "u")
		cpus, memMB := 0.01, int64(10)
		switch i {
		case 4:
			cpus = 0.9
		case 5:
			memMB = 900
		}
		b.start(withLimits(pod, cpus, memMB))
	}
	for want, pod := range map[string]model.Pod{`stop Pod "p4"`: withLimits(b.a, 1, 1), `stop Pod "p5"`: withLimits(b.a, 0.01, 1000)} {
		if err := b.m.EnsurePodResources(context.Background(), pod); err == nil || !strings.Contains(model.QuotaErrorText(err, "u"), want) {
			t.Errorf("%v, want %s", err, want)
		}
	}
}
