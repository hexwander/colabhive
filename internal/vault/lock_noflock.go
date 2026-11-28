//go:build !windows && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd

package vault

import "os"

// Platforms without flock(2) fall back to PID + process-liveness lock semantics.
func tryLockFile(_ *os.File) (bool, error) {
	return false, errOSLockUnsupported
}

func unlockFile(_ *os.File) error {
	return nil
}
