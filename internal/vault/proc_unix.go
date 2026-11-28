//go:build unix

package vault

import (
	"errors"
	"syscall"
	"time"
)

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// processCreateTime is not portable across POSIX kernels; callers treat (zero, false) as unknown.
func processCreateTime(_ int) (time.Time, bool) {
	return time.Time{}, false
}
