package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/colabhive/colabhive/internal/mcp"
	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/pool"
	"github.com/colabhive/colabhive/internal/router"
	"github.com/colabhive/colabhive/internal/runtime"
	"github.com/colabhive/colabhive/internal/store"
)

func newBatch4TestServer(t *testing.T, adminToken string) (*Server, *httptest.Server, models.Store, models.AccountPoolService, *router.Service, models.RuntimeEngine) {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	hub := newSrvTestHub()
	poolSvc := pool.NewService(st, hub, pool.Config{MasterSecret: "batch4-master-secret"})
	rtr := router.NewServiceWithDirs(st, poolSvc, hub, t.TempDir(), "", "", "linux")
	eng := runtime.NewConcreteEngine(st, poolSvc, rtr, hub, runtime.Options{
		DemoMode:               true,
		ArtifactsDir:           t.TempDir(),
		DisableBackgroundLoops: true,
	})
	mcpSrv := mcp.NewServer(poolSvc, eng, rtr, hub)
	if adminToken != "" {
		mcpSrv.SetAdminToken(adminToken)
	}
	srv := New(st, poolSvc, eng, rtr, hub, mcpSrv, Config{
		Version:      "1.2.0-test",
		Mode:         "local",
		AdminToken:   adminToken,
		DataDir:      t.TempDir(),
		ArtifactsDir: t.TempDir(),
		DemoMode:     true,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.CloseAllStreams()
		ts.Close()
		_ = srv.Close()
		_ = eng.Close()
		_ = st.Close()
	})
	return srv, ts, st, poolSvc, rtr, eng
}

func TestBatch4WSTicketRevocationAndStreamDisconnect(t *testing.T) {
	const adminTok = "admin-batch4-tok"
	_, ts, _, _, rtr, _ := newBatch4TestServer(t, adminTok)
	ctx := context.Background()

	key1, err := rtr.CreateAPIKey(ctx, models.CreateAPIKeyRequest{Name: "ws-revoke-1"})
	if err != nil {
		t.Fatalf("CreateAPIKey(1): %v", err)
	}
	key2, err := rtr.CreateAPIKey(ctx, models.CreateAPIKeyRequest{Name: "ws-revoke-2"})
	if err != nil {
		t.Fatalf("CreateAPIKey(2): %v", err)
	}

	issueTicket := func(rawKey string) string {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ws-ticket", nil)
		req.Header.Set("Authorization", "Bearer "+rawKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /api/v1/ws-ticket: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 from ws-ticket, got %d", resp.StatusCode)
		}
		var out struct {
			Ticket string `json:"ticket"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Ticket == "" {
			t.Fatalf("decode ticket failed: err=%v out=%+v", err, out)
		}
		return out.Ticket
	}

	// 1. Issue ticket for key1, revoke key1 via HTTP handler, then ensure ticket redemption fails with 401.
	t1 := issueTicket(key1.RawKey)
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/keys/"+key1.ID, nil)
	delReq.Header.Set("Authorization", "Bearer "+adminTok)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE key1: %v", err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent && delResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 204/200 revoking key1, got %d", delResp.StatusCode)
	}

	wsURL1 := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/events?ticket=" + t1
	if _, resp, err := websocket.DefaultDialer.Dial(wsURL1, nil); err == nil {
		t.Fatalf("expected revoked key WS ticket dial to fail, but succeeded")
	} else if resp != nil && resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on revoked WS ticket, got %d", resp.StatusCode)
	}

	// 2. Connect live WS for key2, then revoke key2 -> active WS must terminate promptly!
	t2 := issueTicket(key2.RawKey)
	wsURL2 := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/events?ticket=" + t2
	conn, _, err := websocket.DefaultDialer.Dial(wsURL2, nil)
	if err != nil {
		t.Fatalf("dial key2 WS: %v", err)
	}
	defer conn.Close()

	// Drain initial connected heartbeat.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("expected initial heartbeat: %v", err)
	}

	delReq2, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/keys/"+key2.ID, nil)
	delReq2.Header.Set("Authorization", "Bearer "+adminTok)
	delResp2, err := http.DefaultClient.Do(delReq2)
	if err != nil {
		t.Fatalf("DELETE key2: %v", err)
	}
	delResp2.Body.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatalf("expected active WS connection for revoked key2 to close, but ReadMessage succeeded")
	}
}

func TestBatch4ChunkedUploadSequenceAndIdempotentRetry(t *testing.T) {
	_, ts, st, _, _, eng := newBatch4TestServer(t, "")
	ctx := context.Background()

	_ = st.SaveAccount(ctx, &models.Account{
		ID:               "acc_up_1",
		Email:            "up@colabhive.dev",
		Health:           models.HealthHealthy,
		Enabled:          true,
		MaxConcurrentVMs: 2,
		PaidCUBalance:    100,
		SchedulableCU:    100,
	})
	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Accelerator: models.AcceleratorT4,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	postChunk := func(payload map[string]any) (*http.Response, map[string]any) {
		raw, _ := json.Marshal(payload)
		resp, err := http.Post(ts.URL+"/api/v1/sessions/"+sess.ID+"/files/upload", "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("POST files/upload: %v", err)
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		return resp, out
	}

	// 1. Out-of-order first chunk (chunk=2 without chunk=1) must return 409 Conflict.
	rBad, _ := postChunk(map[string]any{
		"remote_path":    "/content/test.bin",
		"chunk":          2,
		"content_base64": base64.StdEncoding.EncodeToString([]byte("world")),
	})
	if rBad.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for out-of-order initial chunk=2, got %d", rBad.StatusCode)
	}

	// 2. Valid chunk=1 receives a server-issued upload_id.
	chunk1 := base64.StdEncoding.EncodeToString([]byte("hello-"))
	r1, out1 := postChunk(map[string]any{
		"remote_path":    "/content/test.bin",
		"chunk":          1,
		"content_base64": chunk1,
	})
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for chunk 1, got %d (%v)", r1.StatusCode, out1)
	}
	uploadID, _ := out1["upload_id"].(string)
	if uploadID == "" {
		t.Fatalf("expected server-issued upload_id, got %+v", out1)
	}

	// 3. Idempotent retry of chunk 1 with identical bytes succeeds without duplicating bytes.
	r1Retry, out1Retry := postChunk(map[string]any{
		"upload_id":      uploadID,
		"remote_path":    "/content/test.bin",
		"chunk":          1,
		"content_base64": chunk1,
	})
	if r1Retry.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on idempotent retry of chunk 1, got %d (%v)", r1Retry.StatusCode, out1Retry)
	}
	if gotBytes, _ := out1Retry["bytes"].(float64); int(gotBytes) != len("hello-") {
		t.Fatalf("idempotent retry duplicated buffer: got %v bytes, want %d", gotBytes, len("hello-"))
	}

	// 4. Conflicting retry of chunk 1 with different bytes must return 409 Conflict.
	r1Conflict, _ := postChunk(map[string]any{
		"upload_id":      uploadID,
		"remote_path":    "/content/test.bin",
		"chunk":          1,
		"content_base64": base64.StdEncoding.EncodeToString([]byte("DIFF!!")),
	})
	if r1Conflict.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on conflicting retry of chunk 1, got %d", r1Conflict.StatusCode)
	}

	// 5. Skipping chunk 2 (sending chunk=3) must return 409 Conflict.
	rSkip, _ := postChunk(map[string]any{
		"upload_id":      uploadID,
		"remote_path":    "/content/test.bin",
		"chunk":          3,
		"content_base64": base64.StdEncoding.EncodeToString([]byte("world")),
	})
	if rSkip.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on skipped chunk=3, got %d", rSkip.StatusCode)
	}

	// 6. Sending chunk=-1 final completes upload with exact bytes "hello-world".
	r2, out2 := postChunk(map[string]any{
		"upload_id":      uploadID,
		"remote_path":    "/content/test.bin",
		"chunk":          -1,
		"content_base64": base64.StdEncoding.EncodeToString([]byte("world")),
	})
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on final chunk -1, got %d (%v)", r2.StatusCode, out2)
	}
	if size, _ := out2["bytes"].(float64); int(size) != len("hello-world") {
		t.Fatalf("expected final uploaded bytes %d, got %v", len("hello-world"), size)
	}
}

func TestBatch4LegacyProviderVerifyRefreshAndAtomicHourlyRate(t *testing.T) {
	_, ts, st, _, _, _ := newBatch4TestServer(t, "")
	ctx := context.Background()

	// Seed a legacy unsupported provider account and a valid SSH account.
	_ = st.SaveAccount(ctx, &models.Account{
		ID:       "acc_legacy_rp",
		Provider: models.ProviderType("runpod"),
		Email:    "legacy-runpod@example.com",
		Alias:    "Legacy RunPod",
		Health:   models.HealthPausedManual,
		Enabled:  false,
	})
	expTime := time.Now().UTC().Add(48 * time.Hour)
	_ = st.SaveAccount(ctx, &models.Account{
		ID:       "acc_ssh_rate",
		Provider: models.ProviderSSH,
		Email:    "ssh-node@local",
		Alias:    "AutoDL 4090",
		Notes:    "initial note",
		Health:   models.HealthHealthy,
		Enabled:  true,
		ProviderMeta: &models.ProviderAccountMeta{
			CostUSDPerHr:      3.60,
			Currency:          "CNY",
			AutoTerminateIdle: true,
			RentalExpiresAt:   &expTime,
			RemoteVendor:      "AutoDL",
		},
	})

	// 1. Legacy account verify & refresh must reject with 400 without calling Google.
	for _, ep := range []string{"/verify", "/refresh"} {
		resp, err := http.Post(ts.URL+"/api/v1/accounts/acc_legacy_rp"+ep, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatalf("POST %s: %v", ep, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 on legacy provider %s, got %d", ep, resp.StatusCode)
		}
	}

	patchAcct := func(id string, body string) *http.Response {
		req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/v1/accounts/"+id, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("PATCH %s: %v", id, err)
		}
		return resp
	}

	// 2. Legacy account rejects provider_meta mutation (400).
	rLegPatch := patchAcct("acc_legacy_rp", `{"provider_meta_patch":{"notes":"cannot mutate"}}`)
	rLegPatch.Body.Close()
	if rLegPatch.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 mutating provider_meta on legacy account, got %d", rLegPatch.StatusCode)
	}

	// 3. SSH account rejects currency-only PATCH without amount (K01).
	rCurOnly := patchAcct("acc_ssh_rate", `{"provider_meta":{"currency":"USD"}}`)
	rCurOnly.Body.Close()
	if rCurOnly.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on currency-only PATCH without amount, got %d", rCurOnly.StatusCode)
	}

	// 4. SSH account accepts atomic hourly_rate + ProviderMetaPatch (clear_rental_expires_at, auto_terminate_idle=false, clear remote_vendor & notes) (K01/K02).
	rAtomic := patchAcct("acc_ssh_rate", `{"notes":"","hourly_rate":{"amount":1.25,"currency":"USD"},"provider_meta_patch":{"remote_vendor":"","clear_rental_expires_at":true,"auto_terminate_idle":false}}`)
	var updated models.Account
	_ = json.NewDecoder(rAtomic.Body).Decode(&updated)
	rAtomic.Body.Close()
	if rAtomic.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on atomic hourly_rate + provider_meta_patch, got %d", rAtomic.StatusCode)
	}
	if updated.ProviderMeta == nil {
		t.Fatalf("expected ProviderMeta populated")
	}
	if updated.ProviderMeta.Currency != "USD" || updated.ProviderMeta.CostUSDPerHr != 1.25 {
		t.Fatalf("unexpected hourly rate after atomic update: %+v", updated.ProviderMeta)
	}
	if updated.ProviderMeta.AutoTerminateIdle {
		t.Fatalf("expected AutoTerminateIdle=false after patch")
	}
	if updated.ProviderMeta.RentalExpiresAt != nil {
		t.Fatalf("expected RentalExpiresAt cleared, got %v", updated.ProviderMeta.RentalExpiresAt)
	}
	if updated.ProviderMeta.RemoteVendor != "" {
		t.Fatalf("expected RemoteVendor cleared to empty string, got %q", updated.ProviderMeta.RemoteVendor)
	}
	if updated.Notes != "" {
		t.Fatalf("expected Notes cleared to empty string, got %q", updated.Notes)
	}

	// 5. Oversized account PATCH (>2 MiB) returns 413 Request Entity Too Large (H03).
	huge := `{"alias":"` + strings.Repeat("a", (2<<20)+1024) + `"}`
	rHuge := patchAcct("acc_ssh_rate", huge)
	rHuge.Body.Close()
	if rHuge.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on oversized account PATCH, got %d", rHuge.StatusCode)
	}
}
