package model

import (
	"math"
	"testing"
)

func TestCheckPodLimits(t *testing.T) {
	for _, tc := range []struct {
		cpus  float64
		memMB int64
		ok    bool
	}{
		{0, 0, true}, {0.01, 1, true}, {MaxCPULimit, MaxMemoryLimitMB, true},
		{-0.01, 0, false}, {MaxCPULimit + 0.01, 0, false}, {1e300, 0, false},
		{math.NaN(), 0, false}, {math.Inf(1), 0, false}, {math.Inf(-1), 0, false},
		{0, -1, false}, {0, MaxMemoryLimitMB + 1, false}, {0, math.MaxInt64, false},
	} {
		if err := CheckPodLimits(tc.cpus, tc.memMB); (err == nil) != tc.ok {
			t.Errorf("%v CPUs, %d MiB: %v, want ok %v", tc.cpus, tc.memMB, err, tc.ok)
		}
	}
}
