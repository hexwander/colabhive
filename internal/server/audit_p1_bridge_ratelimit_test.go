package server

import (
	"net/http"
	"testing"

	"github.com/colabhive/colabhive/internal/browserbridge"
)

func TestAuditP1_BridgeWSFailureFloodDoesNotLockOutLocalAPI(t *testing.T) {
	adminTok := "ch_admin_audit_p1_token"
	srv, ts, st, _, _, _ := newBatch4TestServer(t, adminTok)
	bridge := browserbridge.NewService(browserbridge.Config{
		Version: "test",
		BaseURL: ts.URL,
		Store:   st,
	})
	srv.SetBrowserBridge(bridge)
	t.Cleanup(func() { _ = bridge.Close() })

	// Simulate an untrusted webpage flooding /api/v1/browser-bridge/ws with disallowed Origin
	// well past AuthFailLimitPerMin (default 25).
	var saw429 bool
	for i := 0; i < 35; i++ {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/browser-bridge/ws?token=invalid", nil)
		req.Header.Set("Origin", "https://malicious.example")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			saw429 = true
		}
	}
	if !saw429 {
		t.Fatalf("expected bridgeWSFailLimiter to rate-limit flooded WS handshake probes with 429")
	}

	// Regular control-plane auth endpoints from the same loopback IP MUST NOT be locked out!
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/accounts", nil)
	req.Header.Set("Authorization", "Bearer wrong_key_probe")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("accounts probe failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		t.Fatalf("bridge WS probe flood MUST NOT poison global authFailLimiter and return 429 on /api/v1/accounts")
	}
}
