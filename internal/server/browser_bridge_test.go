package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/colabhive/colabhive/internal/browserbridge"
	"github.com/colabhive/colabhive/internal/browserhost"
	"github.com/colabhive/colabhive/internal/models"
)

func TestBrowserBridgeRESTAndWebSocketLifecycle(t *testing.T) {
	const adminTok = "admin-browser-bridge-tok"
	srv, ts, st, _, _, _ := newBatch4TestServer(t, adminTok)
	ctx := context.Background()
	acc := &models.Account{
		ID:               "acc_browser_1",
		Email:            "browser1@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	if err := st.SaveAccount(ctx, acc); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	bridge := browserbridge.NewService(browserbridge.Config{
		Version: "test",
		BaseURL: ts.URL,
		Store:   st,
	})
	srv.SetBrowserBridge(bridge)
	t.Cleanup(func() { _ = bridge.Close() })

	doJSON := func(method, path, token string, body any) (*http.Response, []byte) {
		t.Helper()
		var reader *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			reader = bytes.NewReader(raw)
		} else {
			reader = bytes.NewReader(nil)
		}
		req, err := http.NewRequest(method, ts.URL+path, reader)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(resp.Body)
		return resp, buf.Bytes()
	}

	// Pairing endpoint requires admin auth.
	resp, _ := doJSON(http.MethodPost, "/api/v1/browser-bridge/pairing", "", map[string]any{"account_id": acc.ID})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without admin token, got %d", resp.StatusCode)
	}
	// Status without admin auth also rejected.
	resp, _ = doJSON(http.MethodGet, "/api/v1/browser-bridge/status", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 status without admin token, got %d", resp.StatusCode)
	}

	// Unknown account -> 404 with structured code.
	resp, raw := doJSON(http.MethodPost, "/api/v1/browser-bridge/pairing", adminTok, map[string]any{"account_id": "acc_missing"})
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(raw), browserbridge.CodeAccountNotFound) {
		t.Fatalf("expected 404 account_not_found, got %d %s", resp.StatusCode, string(raw))
	}
	// Valid account-specific pairing succeeds.
	resp, raw = doJSON(http.MethodPost, "/api/v1/browser-bridge/pairing", adminTok, map[string]any{"account_id": acc.ID})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 pairing, got %d: %s", resp.StatusCode, string(raw))
	}
	var pair browserbridge.PairingInfo
	if err := json.Unmarshal(raw, &pair); err != nil {
		t.Fatalf("decode pairing info: %v", err)
	}
	if pair.Code == "" || pair.AccountID != acc.ID || !strings.Contains(pair.WSURL, "/api/v1/browser-bridge/ws") {
		t.Fatalf("unexpected pairing info: %+v", pair)
	}

	// Status before connection.
	resp, raw = doJSON(http.MethodGet, "/api/v1/browser-bridge/status", adminTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status failed: %d %s", resp.StatusCode, string(raw))
	}
	var snap browserbridge.StatusSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !snap.Enabled || len(snap.Connections) != 0 || snap.ProtocolVersion != browserbridge.ProtocolVersion {
		t.Fatalf("unexpected initial status: %+v", snap)
	}

	// Invalid token is rejected before upgrade.
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/browser-bridge/ws?token="
	if _, resp, err := websocket.DefaultDialer.Dial(wsBase+"bbp_invalid", http.Header{"Origin": []string{"chrome-extension://testext"}}); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid token, err=%v resp=%v", err, resp)
	}
	// Disallowed origin is rejected without burning the pairing token.
	if _, resp, err := websocket.DefaultDialer.Dial(wsBase+pair.Code, http.Header{"Origin": []string{"https://evil.example"}}); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed origin, err=%v resp=%v", err, resp)
	}

	// Valid upgrade with extension origin and hello handshake.
	conn, _, err := websocket.DefaultDialer.Dial(wsBase+pair.Code, http.Header{"Origin": []string{"chrome-extension://testext"}})
	if err != nil {
		t.Fatalf("dial browser bridge: %v", err)
	}
	defer conn.Close()
	// Reusing the same pairing token must fail (single-use).
	if _, resp, err := websocket.DefaultDialer.Dial(wsBase+pair.Code, http.Header{"Origin": []string{"chrome-extension://testext"}}); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for replayed token, err=%v resp=%v", err, resp)
	}
	if err := conn.WriteJSON(browserbridge.HelloMessage{
		Type: browserbridge.MsgHello, Protocol: browserbridge.ProtocolVersion,
		Connector: browserbridge.ConnectorExtension, Version: "test-1.0",
		Email: acc.Email, PageURL: "https://colab.research.google.com/notebooks/empty.ipynb",
		Capabilities: browserbridge.Capabilities{Accelerators: []string{"G4", "H100", "A100"}, A100Shapes: []string{"standard", "high_ram"}},
	}); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var ack browserbridge.HelloAckMessage
	if err := conn.ReadJSON(&ack); err != nil {
		t.Fatalf("read hello_ack: %v", err)
	}
	if ack.Type != browserbridge.MsgHelloAck || ack.AccountID != acc.ID || ack.ConnectionID == "" {
		t.Fatalf("unexpected hello_ack: %+v", ack)
	}

	// Status now shows the connected extension.
	resp, raw = doJSON(http.MethodGet, "/api/v1/browser-bridge/status", adminTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status after connect failed: %d", resp.StatusCode)
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("decode status after connect: %v", err)
	}
	if len(snap.Connections) != 1 || snap.Connections[0].AccountID != acc.ID || snap.Connections[0].Connector != browserbridge.ConnectorExtension {
		t.Fatalf("unexpected status after connect: %+v", snap)
	}

	// Disconnect via REST.
	resp, raw = doJSON(http.MethodPost, "/api/v1/browser-bridge/disconnect", adminTok, map[string]any{"account_id": acc.ID})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"disconnected":true`) {
		t.Fatalf("disconnect failed: %d %s", resp.StatusCode, string(raw))
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		_, raw = doJSON(http.MethodGet, "/api/v1/browser-bridge/status", adminTok, nil)
		_ = json.Unmarshal(raw, &snap)
		if len(snap.Connections) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(snap.Connections) != 0 {
		t.Fatalf("expected connection removed after disconnect, got %+v", snap)
	}
}

func TestBrowserBridgeKeylessLocalAllowsExtensionOrigin(t *testing.T) {
	// Keyless local mode (the default desktop mode) must not let the generic same-origin
	// guard block the Browser Bridge WebSocket: extension pages send Origin:
	// chrome-extension://<id> and authenticate with a single-use pairing token instead.
	srv, ts, st, _, _, _ := newBatch4TestServer(t, "")
	ctx := context.Background()
	acc := &models.Account{
		ID:               "acc_browser_keyless",
		Email:            "keyless@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	if err := st.SaveAccount(ctx, acc); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	bridge := browserbridge.NewService(browserbridge.Config{
		Version: "test",
		BaseURL: ts.URL,
		Store:   st,
	})
	srv.SetBrowserBridge(bridge)
	t.Cleanup(func() { _ = bridge.Close() })

	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/browser-bridge/ws?token="
	pair, err := bridge.CreatePairingToken(ctx, browserbridge.PairingRequest{
		AccountID: acc.ID,
		Connector: browserbridge.ConnectorExtension,
	})
	if err != nil {
		t.Fatalf("CreatePairingToken: %v", err)
	}
	// Disallowed public origins must still be rejected in keyless local mode.
	if _, resp, err := websocket.DefaultDialer.Dial(wsBase+pair.Code, http.Header{"Origin": []string{"https://evil.example"}}); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed origin, err=%v resp=%v", err, resp)
	}
	// Extension origin passes withCORS and reaches the pairing-token auth + handshake.
	conn, _, err := websocket.DefaultDialer.Dial(wsBase+pair.Code, http.Header{"Origin": []string{"chrome-extension://abcdefghijklmnop"}})
	if err != nil {
		t.Fatalf("extension origin should connect in keyless local mode: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(browserbridge.HelloMessage{
		Type:      browserbridge.MsgHello,
		Protocol:  browserbridge.ProtocolVersion,
		Connector: browserbridge.ConnectorExtension,
		Version:   "test-1.0",
		Email:     acc.Email,
		PageURL:   "https://colab.research.google.com/notebooks/empty.ipynb",
	}); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var ack browserbridge.HelloAckMessage
	if err := conn.ReadJSON(&ack); err != nil {
		t.Fatalf("read hello_ack: %v", err)
	}
	if ack.Type != browserbridge.MsgHelloAck || ack.AccountID != acc.ID || ack.ConnectionID == "" {
		t.Fatalf("unexpected hello_ack: %+v", ack)
	}
}

func TestBrowserBridgeLocalAutoPairAndDiscover(t *testing.T) {
	srv, ts, st, _, _, _ := newBatch4TestServer(t, "")
	ctx := context.Background()
	acc := &models.Account{
		ID:               "acc_browser_local",
		Email:            "local@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	if err := st.SaveAccount(ctx, acc); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	bridge := browserbridge.NewService(browserbridge.Config{Version: "test", BaseURL: ts.URL, Store: st})
	srv.SetBrowserBridge(bridge)
	t.Cleanup(func() { _ = bridge.Close() })

	const extOrigin = "chrome-extension://abcdefghijklmnop"
	doExtWithOrigin := func(origin, method, path, body string, withExtHeader bool) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if withExtHeader {
			req.Header.Set(browserBridgeExtensionHeader, "1")
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(resp.Body)
		return resp, buf.Bytes()
	}
	doExt := func(method, path, body string) (*http.Response, []byte) {
		return doExtWithOrigin(extOrigin, method, path, body, true)
	}

	// Extension requests missing the required X-ColabHive-Extension header must be blocked.
	respMissingHdr, _ := doExtWithOrigin(extOrigin, http.MethodPost, browserBridgeLocalPairPath, `{"account_id":"`+acc.ID+`"}`, false)
	if respMissingHdr.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 without X-ColabHive-Extension header, got %d", respMissingHdr.StatusCode)
	}

	// Preflight for the extension popup fetch.
	optReq, _ := http.NewRequest(http.MethodOptions, ts.URL+browserBridgeLocalPairPath, nil)
	optReq.Header.Set("Origin", extOrigin)
	optReq.Header.Set("Access-Control-Request-Method", "POST")
	optResp, err := http.DefaultClient.Do(optReq)
	if err != nil {
		t.Fatalf("OPTIONS local pair: %v", err)
	}
	_ = optResp.Body.Close()
	if optResp.StatusCode != http.StatusNoContent || optResp.Header.Get("Access-Control-Allow-Origin") != extOrigin {
		t.Fatalf("unexpected preflight status=%d acao=%q", optResp.StatusCode, optResp.Header.Get("Access-Control-Allow-Origin"))
	}

	resp, raw := doExt(http.MethodGet, browserBridgeLocalAccountsPath, "")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Access-Control-Allow-Origin") != extOrigin {
		t.Fatalf("local accounts failed status=%d acao=%q body=%s", resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"), string(raw))
	}
	if !strings.Contains(string(raw), acc.ID) || !strings.Contains(string(raw), acc.Email) {
		t.Fatalf("local accounts missing account: %s", string(raw))
	}

	resp, raw = doExt(http.MethodPost, browserBridgeLocalPairPath, `{"account_id":"`+acc.ID+`"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("local pair failed status=%d body=%s", resp.StatusCode, string(raw))
	}
	var pair browserbridge.PairingInfo
	if err := json.Unmarshal(raw, &pair); err != nil || pair.Code == "" || pair.AccountID != acc.ID {
		t.Fatalf("unexpected local pair response: %+v err=%v", pair, err)
	}
	// P0-2: Pairing token minted by extOrigin MUST reject a different extension origin on /ws
	// WITHOUT burning the legitimate token!
	const rogueOrigin = "chrome-extension://zzzzzzzzzzzzzzzz"
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/browser-bridge/ws?token=" + pair.Code
	if _, rResp, rErr := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{rogueOrigin}}); rErr == nil || rResp == nil || rResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when rogue extension tries to redeem extOrigin's token, err=%v resp=%v", rErr, rResp)
	}
	// The legitimate extension can still redeem the unburned token.
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{extOrigin}})
	if err != nil {
		t.Fatalf("dial with local auto-pair code: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(browserbridge.HelloMessage{
		Type:      browserbridge.MsgHello,
		Protocol:  browserbridge.ProtocolVersion,
		Connector: browserbridge.ConnectorExtension,
		Version:   "test-1.0",
		Email:     acc.Email,
	}); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var ack browserbridge.HelloAckMessage
	if err := conn.ReadJSON(&ack); err != nil || ack.Type != browserbridge.MsgHelloAck || ack.AccountID != acc.ID {
		t.Fatalf("unexpected hello_ack: %+v err=%v", ack, err)
	}

	// P0-2: While extOrigin holds the active connection, a different extension MUST NOT silently
	// mint a replacement local pairing token to evict it (409 Conflict).
	respConflict, rawConflict := doExtWithOrigin(rogueOrigin, http.MethodPost, browserBridgeLocalPairPath, `{"account_id":"`+acc.ID+`"}`, true)
	if respConflict.StatusCode != http.StatusConflict || !strings.Contains(string(rawConflict), "origin_conflict") {
		t.Fatalf("expected 409 origin_conflict for rogue extension takeover, got %d %s", respConflict.StatusCode, string(rawConflict))
	}
	// The same extension origin CAN re-pair cleanly.
	respSame, _ := doExtWithOrigin(extOrigin, http.MethodPost, browserBridgeLocalPairPath, `{"account_id":"`+acc.ID+`"}`, true)
	if respSame.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 when same extension re-pairs, got %d", respSame.StatusCode)
	}

	// P0-2: Optional COLABHIVE_BROWSER_BRIDGE_ALLOWED_EXTENSION_IDS env allowlist restricts origins.
	t.Setenv(envBrowserBridgeAllowedExtIDs, "abcdefghijklmnop")
	respBlockedEnv, _ := doExtWithOrigin(rogueOrigin, http.MethodGet, browserBridgeLocalAccountsPath, "", true)
	if respBlockedEnv.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for extension outside allowlist env, got %d", respBlockedEnv.StatusCode)
	}
	respAllowedEnv, _ := doExtWithOrigin(extOrigin, http.MethodGet, browserBridgeLocalAccountsPath, "", true)
	if respAllowedEnv.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for extension inside allowlist env, got %d", respAllowedEnv.StatusCode)
	}

	// Auth-required deployments must disable local auto-pairing.
	authSrv, authTS, authSt, _, _, _ := newBatch4TestServer(t, "admin-local-test")
	authAcc := &models.Account{ID: "acc_auth_local", Email: "authlocal@example.com", Provider: models.ProviderColab, Enabled: true, Health: models.HealthHealthy}
	if err := authSt.SaveAccount(ctx, authAcc); err != nil {
		t.Fatalf("SaveAccount auth: %v", err)
	}
	authBridge := browserbridge.NewService(browserbridge.Config{Version: "test", BaseURL: authTS.URL, Store: authSt})
	authSrv.SetBrowserBridge(authBridge)
	t.Cleanup(func() { _ = authBridge.Close() })
	req, _ := http.NewRequest(http.MethodGet, authTS.URL+browserBridgeLocalAccountsPath, nil)
	req.Header.Set("Origin", extOrigin)
	req.Header.Set("Authorization", "Bearer admin-local-test")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("auth local accounts: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for local auto-pair when auth is required, got %d", resp2.StatusCode)
	}
}

func TestBrowserBridgeConnectPageEscapesCodeAndRendersInstructions(t *testing.T) {
	const adminTok = "admin-browser-bridge-page-tok"
	_, ts, _, _, _, _ := newBatch4TestServer(t, adminTok)
	code := `bbp_<script>alert("x")</script>&"test"`
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/connect/browser?code="+url.QueryEscape(code), nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /connect/browser: %v", err)
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	body := buf.String()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("expected text/html content type, got %q", ct)
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing security headers: cache=%q referrer=%q", resp.Header.Get("Cache-Control"), resp.Header.Get("Referrer-Policy"))
	}
	if strings.Contains(body, `<script>alert("x")</script>`) {
		t.Fatal("pairing code must be HTML-escaped")
	}
	if !strings.Contains(body, "&lt;script&gt;") || !strings.Contains(body, "ColabHive Browser Connector") || !strings.Contains(body, "browser-host --server") {
		t.Fatalf("connect page missing expected escaped content/instructions: %s", body[:min(len(body), 400)])
	}
	if !strings.Contains(body, "Accounts &amp; Pool") || !strings.Contains(body, "full pairing link") || !strings.Contains(body, "single-use") {
		t.Fatalf("connect page missing onboarding guidance: %s", body[:min(len(body), 800)])
	}
	// Missing code still renders a helpful page rather than an SPA 404.
	resp2, err := http.Get(ts.URL + "/connect/browser")
	if err != nil {
		t.Fatalf("GET /connect/browser (no code): %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 without code, got %d", resp2.StatusCode)
	}
}

func TestBrowserBridgeDesktopLaunchStatusStopAndCloudReject(t *testing.T) {
	const adminTok = "admin-browser-host-tok"
	srv, ts, st, _, _, _ := newBatch4TestServer(t, adminTok)
	ctx := context.Background()
	acc := &models.Account{ID: "acc_host_desktop", Email: "desktop@example.com", Provider: models.ProviderColab, Enabled: true, Health: models.HealthHealthy}
	if err := st.SaveAccount(ctx, acc); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	// Server-side browser launch is unavailable while Browser Bridge is disabled.
	{
		rawReq, _ := json.Marshal(map[string]any{"account_id": acc.ID})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/browser-bridge/desktop/launch", bytes.NewReader(rawReq))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+adminTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("launch without bridge: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 when browser bridge is disabled, got %d", resp.StatusCode)
		}
	}
	bridge := browserbridge.NewService(browserbridge.Config{Version: "test", BaseURL: ts.URL, Store: st})
	srv.SetBrowserBridge(bridge)
	t.Cleanup(func() { _ = bridge.Close() })
	launched := make(chan browserhost.Config, 1)
	srv.SetBrowserHostLauncher(func(runCtx context.Context, cfg browserhost.Config) error {
		launched <- cfg
		<-runCtx.Done()
		return nil
	})
	doJSON := func(method, path, token string, body any) (*http.Response, []byte) {
		t.Helper()
		var reader *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			reader = bytes.NewReader(raw)
		} else {
			reader = bytes.NewReader(nil)
		}
		req, err := http.NewRequest(method, ts.URL+path, reader)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(resp.Body)
		return resp, buf.Bytes()
	}

	resp, raw := doJSON(http.MethodGet, "/api/v1/browser-bridge/desktop/status", adminTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("desktop status failed: %d %s", resp.StatusCode, string(raw))
	}
	var st0 BrowserHostStatus
	if err := json.Unmarshal(raw, &st0); err != nil || !st0.Available || st0.Running {
		t.Fatalf("unexpected initial desktop status: %+v err=%v", st0, err)
	}
	resp, _ = doJSON(http.MethodPost, "/api/v1/browser-bridge/desktop/launch", adminTok, map[string]any{"account_id": "acc_missing"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown account, got %d", resp.StatusCode)
	}
	resp, raw = doJSON(http.MethodPost, "/api/v1/browser-bridge/desktop/launch", adminTok, map[string]any{"account_email": acc.Email})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("desktop launch failed: %d %s", resp.StatusCode, string(raw))
	}
	select {
	case cfg := <-launched:
		if cfg.AccountID != acc.ID || cfg.AccountEmail != acc.Email || cfg.ServerURL == "" {
			t.Fatalf("unexpected launched browser host config: %+v", cfg)
		}
		if cfg.ProfileDir == "" || !strings.Contains(cfg.ProfileDir, "acc_host_desktop-") {
			t.Fatalf("expected per-account browser profile dir, got %q", cfg.ProfileDir)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fake browser host launcher was not invoked")
	}
	// Second launch for the same account while running is rejected.
	resp, _ = doJSON(http.MethodPost, "/api/v1/browser-bridge/desktop/launch", adminTok, map[string]any{"account_id": acc.ID})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 while same account running, got %d", resp.StatusCode)
	}
	// Launching a second distinct account simultaneously succeeds with its own isolated profile.
	acc2 := &models.Account{
		ID:               "acc_host_desktop_2",
		Email:            "desktop-host-2@example.com",
		Provider:         models.ProviderColab,
		Enabled:          true,
		Health:           models.HealthHealthy,
		SubscriptionTier: models.TierAIUltra,
	}
	_ = st.SaveAccount(ctx, acc2)
	resp, raw = doJSON(http.MethodPost, "/api/v1/browser-bridge/desktop/launch", adminTok, map[string]any{"account_id": acc2.ID})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected second distinct desktop browser host to launch concurrently, got %d %s", resp.StatusCode, string(raw))
	}
	select {
	case cfg2 := <-launched:
		if cfg2.AccountID != acc2.ID || !strings.Contains(cfg2.ProfileDir, "acc_host_desktop_2-") {
			t.Fatalf("unexpected second host config: %+v", cfg2)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second fake browser host launcher was not invoked")
	}
	resp, raw = doJSON(http.MethodGet, "/api/v1/browser-bridge/desktop/status", adminTok, nil)
	_ = json.Unmarshal(raw, &st0)
	if !st0.Running || st0.RunningCount != 2 || len(st0.Instances) != 2 {
		t.Fatalf("expected 2 concurrent desktop host instances, got %+v", st0)
	}
	// Stopping only account 2 leaves account 1 running.
	resp, raw = doJSON(http.MethodPost, "/api/v1/browser-bridge/desktop/stop", adminTok, map[string]any{"account_id": acc2.ID})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"stopped":true`) {
		t.Fatalf("targeted stop failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doJSON(http.MethodGet, "/api/v1/browser-bridge/desktop/status", adminTok, nil)
	_ = json.Unmarshal(raw, &st0)
	if !st0.Running || st0.RunningCount != 1 || st0.AccountEmail != acc.Email {
		t.Fatalf("expected %s still running after stopping acc2, got %+v", acc.Email, st0)
	}
	resp, raw = doJSON(http.MethodPost, "/api/v1/browser-bridge/desktop/stop", adminTok, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"stopped":true`) {
		t.Fatalf("stop failed: %d %s", resp.StatusCode, string(raw))
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, raw = doJSON(http.MethodGet, "/api/v1/browser-bridge/desktop/status", adminTok, nil)
		_ = json.Unmarshal(raw, &st0)
		if !st0.Running {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if st0.Running {
		t.Fatalf("expected desktop host stopped, got %+v", st0)
	}

	// Cloud mode refuses server-side browser launch.
	srv.cfg.Mode = "cloud"
	resp, _ = doJSON(http.MethodPost, "/api/v1/browser-bridge/desktop/launch", adminTok, map[string]any{"account_id": acc.ID})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 in cloud mode, got %d", resp.StatusCode)
	}
}

func TestBrowserBridgeCloseAllStreamsClosesConnector(t *testing.T) {
	const adminTok = "admin-browser-bridge-close-tok"
	srv, ts, st, _, _, _ := newBatch4TestServer(t, adminTok)
	ctx := context.Background()
	acc := &models.Account{ID: "acc_browser_close", Email: "close@example.com", Provider: models.ProviderColab, Enabled: true, Health: models.HealthHealthy}
	_ = st.SaveAccount(ctx, acc)
	bridge := browserbridge.NewService(browserbridge.Config{Version: "test", BaseURL: ts.URL, Store: st, HeartbeatInterval: time.Second})
	srv.SetBrowserBridge(bridge)
	t.Cleanup(func() { _ = bridge.Close() })
	info, err := bridge.CreatePairingToken(ctx, browserbridge.PairingRequest{AccountID: acc.ID, Connector: browserbridge.ConnectorDesktopCDP})
	if err != nil {
		t.Fatalf("CreatePairingToken: %v", err)
	}
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/browser-bridge/ws?token=" + info.Code
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteJSON(browserbridge.HelloMessage{
		Type: browserbridge.MsgHello, Protocol: browserbridge.ProtocolVersion,
		Connector: browserbridge.ConnectorDesktopCDP, Version: "test", Email: acc.Email,
	}); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	var ack browserbridge.HelloAckMessage
	if err := conn.ReadJSON(&ack); err != nil {
		t.Fatalf("read ack: %v", err)
	}
	srv.CloseAllStreams()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
	}
}

func TestBrowserBridgeExtensionExportAndDownload(t *testing.T) {
	srv, ts, _, _, _, _ := newBatch4TestServer(t, "")
	exportDir := t.TempDir()
	openedPath := ""
	srv.browserExtExportDir = exportDir
	srv.browserExtDirOpener = func(dir string) error {
		openedPath = dir
		return nil
	}

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/browser-bridge/extension/export", strings.NewReader(`{"open_folder":true}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST extension/export: %v", err)
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 export, got %d %s", resp.StatusCode, buf.String())
	}
	var out browserbridge.ExtensionExportResult
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("decode export result: %v", err)
	}
	if out.Path == "" || !out.Opened || openedPath != out.Path || out.Version == "" || len(out.Files) < 9 {
		t.Fatalf("unexpected export response: %+v (opened=%q)", out, openedPath)
	}

	// Download zip works in both local and cloud mode.
	dlResp, err := http.Get(ts.URL + "/api/v1/browser-bridge/extension/download")
	if err != nil {
		t.Fatalf("GET extension/download: %v", err)
	}
	defer dlResp.Body.Close()
	dlBuf := new(bytes.Buffer)
	_, _ = dlBuf.ReadFrom(dlResp.Body)
	if dlResp.StatusCode != http.StatusOK || dlResp.Header.Get("Content-Type") != "application/zip" || dlBuf.Len() < 10000 {
		t.Fatalf("unexpected zip download status=%d ct=%q len=%d", dlResp.StatusCode, dlResp.Header.Get("Content-Type"), dlBuf.Len())
	}

	// Cloud mode requires auth AND blocks local folder export with 400 even for authenticated admins.
	srv.cfg.Mode = "cloud"
	srv.cfg.AdminToken = "cloud-ext-admin-tok"
	reqCloud, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/browser-bridge/extension/export", strings.NewReader(`{}`))
	reqCloud.Header.Set("Content-Type", "application/json")
	reqCloud.Header.Set("Authorization", "Bearer cloud-ext-admin-tok")
	cloudResp, err := http.DefaultClient.Do(reqCloud)
	if err != nil {
		t.Fatalf("cloud export: %v", err)
	}
	_ = cloudResp.Body.Close()
	if cloudResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 in cloud mode, got %d", cloudResp.StatusCode)
	}
}

func TestEmbeddedWebFSServingAndSPAFallback(t *testing.T) {
	srv, ts, _, _, _, _ := newBatch4TestServer(t, "")
	srv.cfg.WebDir = ""
	srv.cfg.WebFS = fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: []byte("<!doctype html><html><body>COLABHIVE_EMBED_OK</body></html>")},
		"assets/app.js": &fstest.MapFile{Data: []byte("console.log('embedded');")},
	}

	// 1. Root serves embedded index.html
	resRoot, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	rootBuf := new(bytes.Buffer)
	_, _ = rootBuf.ReadFrom(resRoot.Body)
	_ = resRoot.Body.Close()
	if resRoot.StatusCode != http.StatusOK || !strings.Contains(rootBuf.String(), "COLABHIVE_EMBED_OK") {
		t.Fatalf("GET /: status=%d body=%q", resRoot.StatusCode, rootBuf.String())
	}

	// 2. SPA route falls back to embedded index.html
	resSPA, err := http.Get(ts.URL + "/apps/llm")
	if err != nil {
		t.Fatalf("GET /apps/llm: %v", err)
	}
	spaBuf := new(bytes.Buffer)
	_, _ = spaBuf.ReadFrom(resSPA.Body)
	_ = resSPA.Body.Close()
	if resSPA.StatusCode != http.StatusOK || !strings.Contains(spaBuf.String(), "COLABHIVE_EMBED_OK") {
		t.Fatalf("GET /apps/llm: status=%d body=%q", resSPA.StatusCode, spaBuf.String())
	}

	// 3. Static asset serves embedded JS with JS content-type
	resJS, err := http.Get(ts.URL + "/assets/app.js")
	if err != nil {
		t.Fatalf("GET /assets/app.js: %v", err)
	}
	jsBuf := new(bytes.Buffer)
	_, _ = jsBuf.ReadFrom(resJS.Body)
	_ = resJS.Body.Close()
	if resJS.StatusCode != http.StatusOK || !strings.Contains(jsBuf.String(), "console.log('embedded')") {
		t.Fatalf("GET /assets/app.js: status=%d body=%q", resJS.StatusCode, jsBuf.String())
	}

	// 4. Missing static asset with extension returns 404 (not index.html)
	resMiss, err := http.Get(ts.URL + "/assets/missing.js")
	if err != nil {
		t.Fatalf("GET /assets/missing.js: %v", err)
	}
	_ = resMiss.Body.Close()
	if resMiss.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /assets/missing.js: expected 404, got %d", resMiss.StatusCode)
	}
}
