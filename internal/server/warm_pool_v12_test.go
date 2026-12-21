package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/events"
	"github.com/colabhive/colabhive/internal/mcp"
	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/pool"
	"github.com/colabhive/colabhive/internal/router"
	"github.com/colabhive/colabhive/internal/runtime"
	"github.com/colabhive/colabhive/internal/store"
)

func TestWarmPoolHTTPDeleteForceReleaseAndRouterPolicyV12(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub := events.NewHub()
	poolSvc := pool.NewConcreteService(st, hub, pool.Config{MasterSecret: "warm-pool-http-test"})
	rtr := router.NewServiceWithDirs(st, poolSvc, hub, t.TempDir(), "", "", "linux")
	eng := runtime.NewConcreteEngine(st, poolSvc, rtr, hub, runtime.Options{
		DemoMode:               true,
		ArtifactsDir:           t.TempDir(),
		DisableBackgroundLoops: true,
	})
	t.Cleanup(func() { eng.Close() })

	// Seed a healthy AI Ultra Colab account.
	ownerAcc := &models.Account{
		ID:               "acc_wp_ultra_1",
		Email:            "owner-secret@warmpool.dev",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Health:           models.HealthHealthy,
		Enabled:          true,
		MaxConcurrentVMs: 5,
		PaidCUBalance:    800,
		SchedulableCU:    800,
		CreatedAt:        time.Now().UTC(),
	}
	if err := st.SaveAccount(ctx, ownerAcc); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}

	keyA, err := rtr.CreateAPIKey(ctx, models.CreateAPIKeyRequest{Name: "Key-A"})
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := rtr.CreateAPIKey(ctx, models.CreateAPIKeyRequest{Name: "Key-B"})
	if err != nil {
		t.Fatal(err)
	}

	mcpSrv := mcp.NewServer(poolSvc, eng, rtr, hub)
	srv := New(st, poolSvc, eng, rtr, hub, mcpSrv, Config{
		AdminToken: "admin-wp-token",
		DemoMode:   true,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	doJSON := func(method, path, bearer, body string) (int, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = bytes.NewBufferString(body)
		}
		req, err := http.NewRequest(method, ts.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	// 1. Router Policy PUT & PATCH preserve warm_pool_scarce_gpus and clamp warm_pool_ttl_min (5..120).
	code, raw := doJSON(http.MethodPut, "/api/v1/router/policy", "admin-wp-token", `{"warm_pool_scarce_gpus":true,"warm_pool_ttl_min":2}`)
	if code != http.StatusOK {
		t.Fatalf("PUT router/policy (clamp low) failed: %d %s", code, raw)
	}
	var pol models.RouterPolicy
	_ = json.Unmarshal(raw, &pol)
	if !pol.WarmPoolScarceGPUs || pol.WarmPoolTTLMin != 5 {
		t.Fatalf("expected warm_pool_scarce_gpus=true & clamped ttl=5, got %+v", pol)
	}

	code, raw = doJSON(http.MethodPut, "/api/v1/router/policy", "admin-wp-token", `{"warm_pool_scarce_gpus":true,"warm_pool_ttl_min":999}`)
	if code != http.StatusOK {
		t.Fatalf("PUT router/policy (clamp high) failed: %d %s", code, raw)
	}
	pol = models.RouterPolicy{}
	_ = json.Unmarshal(raw, &pol)
	if !pol.WarmPoolScarceGPUs || pol.WarmPoolTTLMin != 120 {
		t.Fatalf("expected clamped ttl=120, got %+v", pol)
	}

	code, raw = doJSON(http.MethodPatch, "/api/v1/router/policy", "admin-wp-token", `{"warm_pool_ttl_min":35}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH router/policy failed: %d %s", code, raw)
	}
	pol = models.RouterPolicy{}
	_ = json.Unmarshal(raw, &pol)
	if !pol.WarmPoolScarceGPUs || pol.WarmPoolTTLMin != 35 {
		t.Fatalf("expected PATCH to preserve warm_pool_scarce_gpus=true & set ttl=35, got %+v", pol)
	}

	if code, _ := doJSON(http.MethodPut, "/api/v1/router/policy", "admin-wp-token", `{"warm_pool_ttl_min":-5}`); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for negative warm_pool_ttl_min, got %d", code)
	}
	if code, _ := doJSON(http.MethodPatch, "/api/v1/router/policy", keyA.RawKey, `{"warm_pool_scarce_gpus":false}`); code != http.StatusForbidden {
		t.Fatalf("expected 403 for scoped API key on PATCH /api/v1/router/policy, got %d", code)
	}

	// 2. Create scarce G4 session owned by Key-A & ineligible T4 session owned by Key-A.
	g4Sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "wp-g4-a",
		Accelerator: models.AcceleratorG4,
		APIKeyID:    keyA.ID,
	})
	if err != nil {
		t.Fatalf("CreateSession(G4): %v", err)
	}
	t4Sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "wp-t4-a",
		Accelerator: models.AcceleratorT4,
		APIKeyID:    keyA.ID,
	})
	if err != nil {
		t.Fatalf("CreateSession(T4): %v", err)
	}

	// 3. POST /api/v1/sessions/{id}/release-warm:
	//    - Cross-tenant Key-B -> 403 Forbidden
	//    - Missing session -> 404 Not Found
	//    - Ineligible T4 session -> 400 Bad Request
	//    - Owner Key-A on G4 -> 200 OK with warm_pool_held=true & email redacted!
	if code, _ := doJSON(http.MethodPost, "/api/v1/sessions/"+g4Sess.ID+"/release-warm", keyB.RawKey, `{"ttl_min":25}`); code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-tenant release-warm, got %d", code)
	}
	if code, _ := doJSON(http.MethodPost, "/api/v1/sessions/sess_nonexistent/release-warm", "admin-wp-token", `{}`); code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown session release-warm, got %d", code)
	}
	if code, raw := doJSON(http.MethodPost, "/api/v1/sessions/"+t4Sess.ID+"/release-warm", keyA.RawKey, `{}`); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for ineligible T4 release-warm, got %d: %s", code, raw)
	}

	code, raw = doJSON(http.MethodPost, "/api/v1/sessions/"+g4Sess.ID+"/release-warm", keyA.RawKey, `{"ttl_min":25}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200 on Key-A G4 release-warm, got %d: %s", code, raw)
	}
	if strings.Contains(string(raw), ownerAcc.Email) {
		t.Fatalf("release-warm response leaked owner email to scoped key: %s", raw)
	}
	var warmResp models.RuntimeSession
	_ = json.Unmarshal(raw, &warmResp)
	if !warmResp.WarmPoolHeld || warmResp.WarmPoolUntil == nil {
		t.Fatalf("expected warm_pool_held=true & warm_pool_until set, got %+v", warmResp)
	}

	// 3b. POST /api/v1/sessions/{id}/extend-warm:
	//     - Cross-tenant Key-B -> 403 Forbidden
	//     - Non-warm T4 -> 400 Bad Request
	//     - Out-of-range add_min -> 400 Bad Request
	//     - Owner Key-A +30m -> 200 OK extending warm_pool_until by +30m with email redacted!
	if code, _ := doJSON(http.MethodPost, "/api/v1/sessions/"+g4Sess.ID+"/extend-warm", keyB.RawKey, `{"add_min":30}`); code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-tenant extend-warm, got %d", code)
	}
	if code, _ := doJSON(http.MethodPost, "/api/v1/sessions/"+t4Sess.ID+"/extend-warm", keyA.RawKey, `{"add_min":30}`); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-warm T4 extend-warm, got %d", code)
	}
	if code, _ := doJSON(http.MethodPost, "/api/v1/sessions/"+g4Sess.ID+"/extend-warm", keyA.RawKey, `{"add_min":999}`); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for out-of-range add_min extend-warm, got %d", code)
	}
	code, raw = doJSON(http.MethodPost, "/api/v1/sessions/"+g4Sess.ID+"/extend-warm", keyA.RawKey, `{"add_min":30}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200 on Key-A G4 extend-warm, got %d: %s", code, raw)
	}
	if strings.Contains(string(raw), ownerAcc.Email) {
		t.Fatalf("extend-warm response leaked owner email to scoped key: %s", raw)
	}
	var extResp models.RuntimeSession
	_ = json.Unmarshal(raw, &extResp)
	if !extResp.WarmPoolHeld || extResp.WarmPoolUntil == nil || !extResp.WarmPoolUntil.After(warmResp.WarmPoolUntil.Add(25*time.Minute)) {
		t.Fatalf("expected extend-warm (+30m) to advance warm_pool_until beyond %v, got %+v", warmResp.WarmPoolUntil, extResp.WarmPoolUntil)
	}

	// 4. DELETE /api/v1/sessions/{id}?force=true enforces tenant isolation & immediately destroys parked G4!
	if code, _ := doJSON(http.MethodDelete, "/api/v1/sessions/"+g4Sess.ID+"?force=true", keyB.RawKey, ""); code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-tenant DELETE ?force=true, got %d", code)
	}
	code, raw = doJSON(http.MethodDelete, "/api/v1/sessions/"+g4Sess.ID+"?force=true", keyA.RawKey, "")
	if code != http.StatusOK {
		t.Fatalf("expected 200 on owner DELETE ?force=true, got %d: %s", code, raw)
	}
	var delForceResp map[string]any
	_ = json.Unmarshal(raw, &delForceResp)
	if delForceResp["unassigned"] != true || delForceResp["warm_pool_held"] != false {
		t.Fatalf("unexpected force delete payload: %+v", delForceResp)
	}
	afterForce, _ := eng.GetSession(ctx, g4Sess.ID)
	if afterForce.Status != models.SessionStopped || afterForce.WarmPoolHeld {
		t.Fatalf("expected STOPPED & WarmPoolHeld=false after ?force=true, got status=%s held=%v", afterForce.Status, afterForce.WarmPoolHeld)
	}

	// 5. DELETE /api/v1/sessions/{id} WITHOUT force=true respects WarmPoolScarceGPUs=true -> parks G4 warm!
	g4Sess2, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "wp-g4-b",
		Accelerator: models.AcceleratorG4,
		APIKeyID:    keyA.ID,
	})
	if err != nil {
		t.Fatalf("CreateSession(G4 #2): %v", err)
	}
	code, raw = doJSON(http.MethodDelete, "/api/v1/sessions/"+g4Sess2.ID, keyA.RawKey, "")
	if code != http.StatusOK {
		t.Fatalf("expected 200 on DELETE (warm park), got %d: %s", code, raw)
	}
	var delWarmResp map[string]any
	_ = json.Unmarshal(raw, &delWarmResp)
	if delWarmResp["warm_pool_held"] != true || delWarmResp["unassigned"] != false || delWarmResp["warm_pool_until"] == nil {
		t.Fatalf("expected DELETE without force=true to park scarce G4 warm, got %+v", delWarmResp)
	}
	// Now force=1 destroys it immediately!
	code, raw = doJSON(http.MethodDelete, "/api/v1/sessions/"+g4Sess2.ID+"?force=1", keyA.RawKey, "")
	if code != http.StatusOK {
		t.Fatalf("expected 200 on DELETE ?force=1, got %d: %s", code, raw)
	}
	afterForce2, _ := eng.GetSession(ctx, g4Sess2.ID)
	if afterForce2.Status != models.SessionStopped {
		t.Fatalf("expected STOPPED after ?force=1, got %s", afterForce2.Status)
	}
}
