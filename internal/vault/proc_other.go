//go:build !windows && !unix

package vault

import (
	"os"
	"time"
)

func isProcessAlive(pid int) bool {
	return pid > 0 && pid == os.Getpid()
}

func processCreateTime(_ int) (time.Time, bool) {
	return time.Time{}, false
}
