package model

import "fmt"

// The most that a Pod's CPU and memory limits, and a user's quotas for them, can be,
// whatever the operator allows: far
// more than any host has, and far from where a sum of them, or the number of bytes or
// nano CPUs that the engine is sent, would overflow.
const (
	MaxCPULimit      = 8192.0           // cores
	MaxMemoryLimitMB = 64 * 1024 * 1024 // 64 TiB
)

// CheckPodLimits refuses limits below 0 (0 is none) or above the most there can be.
func CheckPodLimits(cpus float64, memoryMB int64) error {
	if !(cpus >= 0 && cpus <= MaxCPULimit) {
		return fmt.Errorf("cpu_limit must be from 0 (unlimited) to %g cores", MaxCPULimit)
	}
	if memoryMB < 0 || memoryMB > MaxMemoryLimitMB {
		return fmt.Errorf("memory_limit_mb must be from 0 (unlimited) to %d MB", MaxMemoryLimitMB)
	}
	return nil
}

// CheckUserQuota refuses a user's quotas for CPUs and memory above the most there can be,
// where 0 means none.
func CheckUserQuota(cpus float64, memoryMB int64) error {
	if !(cpus <= MaxCPULimit) {
		return fmt.Errorf("the CPU quota must be from 0 (none) to %g cores", MaxCPULimit)
	}
	if memoryMB > MaxMemoryLimitMB {
		return fmt.Errorf("the memory quota must be from 0 (none) to %d MiB", MaxMemoryLimitMB)
	}
	return nil
}
