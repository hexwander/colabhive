package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/colabhive/colabhive/internal/server"
	"github.com/colabhive/colabhive/internal/vault"
)

func TestEnsureControlPlaneSharedVaultLockWebDirLogAndState(t *testing.T) {
	tmpRoot := t.TempDir()
	dbPath := filepath.Join(tmpRoot, "data", "colabhive.db")
	webDist := filepath.Join(tmpRoot, "web", "dist")
	if err := os.MkdirAll(webDist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webDist, "index.html"), []byte("<!doctype html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	// NEVER touch the real ~/.colabhive/daemon.json of a running desktop.
	t.Setenv("COLABHIVE_DAEMON_INFO_PATH", filepath.Join(tmpRoot, "daemon.json"))

	var (
		logMu    sync.Mutex
		logLines []string
	)
	prevLogf := controlPlaneLogf
	controlPlaneLogf = func(format string, args ...any) {
		logMu.Lock()
		logLines = append(logLines, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	t.Cleanup(func() { controlPlaneLogf = prevLogf })

	ctx := context.Background()
	cp, err := EnsureControlPlane(ctx, Config{
		Host:   "127.0.0.1",
		Port:   0,
		DBPath: dbPath,
		WebDir: webDist,
	}, func(_ context.Context, req server.DesktopActionRequest) (server.DesktopState, error) {
		return server.DesktopState{DesktopShell: true, LastAction: req.Action}, nil
	})
	if err != nil {
		t.Fatalf("EnsureControlPlane: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = cp.Close()
		}
	}()
	if !cp.Owned {
		t.Fatalf("expected in-process control plane")
	}

	// 1. Resolved web_dir is logged at startup.
	logMu.Lock()
	joined := strings.Join(logLines, "\n")
	logMu.Unlock()
	if !strings.Contains(joined, "web_dir="+webDist) || !strings.Contains(joined, cp.BaseURL) {
		t.Fatalf("expected startup log with web_dir=%s and %s, got:\n%s", webDist, cp.BaseURL, joined)
	}

	// 2. The shared vault lock is held by this process and advertises the live URL.
	lockDir := filepath.Dir(dbPath)
	info, alive := vault.InspectVaultLockInfo(lockDir)
	if !alive || info == nil || info.PID != os.Getpid() || info.BaseURL != cp.BaseURL {
		t.Fatalf("expected live vault lock (pid=%d, base_url=%s), got info=%+v alive=%v", os.Getpid(), cp.BaseURL, info, alive)
	}

	// 3. A second control plane on the same vault is refused (explicit --db never attaches).
	if _, err2 := EnsureControlPlane(ctx, Config{Host: "127.0.0.1", Port: 0, DBPath: dbPath}, nil); err2 == nil || !errors.Is(err2, vault.ErrVaultLocked) {
		t.Fatalf("expected second control plane on the same vault to fail with ErrVaultLocked, got %v", err2)
	}

	// 4. /api/v1/desktop/state reports web_dir.
	resp, err := http.Get(cp.BaseURL + "/api/v1/desktop/state")
	if err != nil {
		t.Fatalf("GET desktop state: %v", err)
	}
	var state map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&state)
	_ = resp.Body.Close()
	if got, _ := state["web_dir"].(string); !strings.EqualFold(got, webDist) {
		t.Fatalf("expected desktop state web_dir=%s, got %+v", webDist, state)
	}

	// 5. Close releases the lock so the next boot (restart) can acquire it.
	if err := cp.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closed = true
	if _, alive := vault.InspectVaultLock(lockDir); alive {
		t.Fatalf("expected vault lock released after Close")
	}
	release, err := acquireVaultLock(dbPath)
	if err != nil {
		t.Fatalf("expected vault lock to be re-acquirable after Close, got %v", err)
	}
	release()
}
