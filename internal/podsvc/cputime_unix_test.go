//go:build unix

package podsvc

import (
	"syscall"
	"time"
)

// procCPUTime returns the current process's cumulative user+system CPU time so
// bound tests measure work done by this process rather than OS run-queue
// preemption under parallel host load.
func procCPUTime() (time.Duration, bool) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0, false
	}
	return time.Duration(ru.Utime.Nano()) + time.Duration(ru.Stime.Nano()), true
}
