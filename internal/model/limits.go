package model

import "fmt"

// The most that a Pod's CPU and memory limits can be, whatever the operator allows: far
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
