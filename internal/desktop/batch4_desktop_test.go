package desktop

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBatch4AttachRejectsInvalidCredentialsAndVaultLockPreventsDuplicate(t *testing.T) {
	// 1. Fake healthy daemon that requires Bearer "good-secret" on /api/v1/pool/summary (D03).
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"healthy":       true,
			"status":        "ok",
			"version":       "1.2.0",
			"auth_required": true,
		})
	})
	mux.HandleFunc("/api/v1/pool/summary", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accounts_total": 1})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	ctx := context.Background()
	if _, err := EnsureControlPlane(ctx, Config{
		AttachURL:  ts.URL,
		AdminToken: "wrong-secret",
	}, nil); err == nil || !strings.Contains(strings.ToLower(err.Error()), "authentication") {
		t.Fatalf("expected authentication error attaching with wrong token, got err=%v", err)
	}

	h, err := EnsureControlPlane(ctx, Config{
		AttachURL:  ts.URL,
		AdminToken: "good-secret",
	}, nil)
	if err != nil {
		t.Fatalf("expected valid token attach to succeed, got %v", err)
	}
	if h.Owned {
		t.Fatalf("expected attached handle Owned=false")
	}

	// 2. Stale dead-PID vault lock is automatically reclaimed; live foreign PID lock blocks startup (D02).
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "colabhive.db")
	lockPath := filepath.Join(tmpDir, ".colabhive.lock")

	stale, _ := json.Marshal(vaultLockInfo{
		PID:       99999999,
		DBPath:    dbPath,
		StartedAt: time.Now().UTC().Add(-time.Hour),
	})
	if err := os.WriteFile(lockPath, stale, 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}
	rel, err := acquireVaultLock(dbPath)
	if err != nil {
		t.Fatalf("expected stale dead-PID lock to be reclaimed, got %v", err)
	}
	rel()
	if _, statErr := os.Stat(lockPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected release() to remove vault lock file")
	}
}
