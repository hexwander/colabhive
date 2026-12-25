//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

var (
	user32StartupAlert = syscall.NewLazyDLL("user32.dll")
	procMessageBoxW    = user32StartupAlert.NewProc("MessageBoxW")
)

const (
	mbOK       = 0x00000000
	mbIconStop = 0x00000010
)

func reportDesktopStartupError(err error) {
	if err == nil {
		return
	}
	msg := err.Error()
	logPath := writeStartupErrorLog(msg)
	if os.Getenv("COLABHIVE_NO_GUI_ALERT") == "1" {
		return
	}
	body := "ColabHive Desktop 启动失败：\n\n" + msg
	if logPath != "" {
		body += "\n\n日志已记录至：\n" + logPath
	}
	titlePtr, _ := syscall.UTF16PtrFromString("ColabHive 启动错误")
	bodyPtr, _ := syscall.UTF16PtrFromString(body)
	_, _, _ = procMessageBoxW.Call(
		0,
		uintptr(unsafe.Pointer(bodyPtr)),
		uintptr(unsafe.Pointer(titlePtr)),
		uintptr(mbOK|mbIconStop),
	)
}

func writeStartupErrorLog(msg string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	dir := filepath.Join(home, ".colabhive")
	_ = os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, "desktop-startup.log")
	line := fmt.Sprintf("[%s] startup failed: %s\n", time.Now().Format(time.RFC3339), msg)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return ""
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
	return p
}
