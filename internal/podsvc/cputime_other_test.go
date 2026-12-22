//go:build !unix

package podsvc

import "time"

func procCPUTime() (time.Duration, bool) {
	return 0, false
}
