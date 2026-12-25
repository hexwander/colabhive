//go:build !windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

func reportDesktopStartupError(err error) {
	if err == nil {
		return
	}
	home, hErr := os.UserHomeDir()
	if hErr != nil || home == "" {
		return
	}
	dir := filepath.Join(home, ".colabhive")
	_ = os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, "desktop-startup.log")
	line := fmt.Sprintf("[%s] startup failed: %s\n", time.Now().Format(time.RFC3339), err.Error())
	f, fErr := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if fErr != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}
