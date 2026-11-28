package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/events"
	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/pool"
	"github.com/colabhive/colabhive/internal/router"
	"github.com/colabhive/colabhive/internal/runtime"
	"github.com/colabhive/colabhive/internal/store"
)

func TestBatch4JSONRPCValidationAndDeletedSession404(t *testing.T) {
	ctx := context.Background()
	st := newMCPTestStore()
	rtr := router.NewServiceWithDirs(st, nil, nil, t.TempDir(), "", "", "linux")
	eng := runtime.NewConcreteEngine(st, nil, rtr, nil, runtime.Options{
		DemoMode:               true,
		ArtifactsDir:           t.TempDir(),
		DisableBackgroundLoops: true,
	})
	defer eng.Close()

	srv := NewServer(nil, eng, rtr, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	postRPC := func(sessID string, body string) (*http.Response, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if sessID != "" {
			req.Header.Set("Mcp-Session-Id", sessID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		return resp, out
	}

	// 1. Syntax error -> -32700
	_, outSyntax := postRPC("", `{bad-json`)
	if errObj, _ := outSyntax["error"].(map[string]any); errObj == nil || int(errObj["code"].(float64)) != -32700 {
		t.Fatalf("expected -32700 parse error, got %+v", outSyntax)
	}

	// 2. Valid JSON with invalid jsonrpc version -> -32600
	_, outBadVer := postRPC("", `{"jsonrpc":"1.0","id":1,"method":"ping"}`)
	if errObj, _ := outBadVer["error"].(map[string]any); errObj == nil || int(errObj["code"].(float64)) != -32600 {
		t.Fatalf("expected -32600 for jsonrpc=1.0, got %+v", outBadVer)
	}

	// 3. Valid JSON with object id -> -32600
	_, outBadID := postRPC("", `{"jsonrpc":"2.0","id":{},"method":"ping"}`)
	if errObj, _ := outBadID["error"].(map[string]any); errObj == nil || int(errObj["code"].(float64)) != -32600 {
		t.Fatalf("expected -32600 for object id, got %+v", outBadID)
	}

	// 4. Valid JSON with missing method and no result/error -> -32600
	_, outNoMethod := postRPC("", `{"jsonrpc":"2.0","id":7}`)
	if errObj, _ := outNoMethod["error"].(map[string]any); errObj == nil || int(errObj["code"].(float64)) != -32600 {
		t.Fatalf("expected -32600 for missing method, got %+v", outNoMethod)
	}

	// 5. Invalid initialize params -> -32602
	_, outBadInit := postRPC("", `{"jsonrpc":"2.0","id":2,"method":"initialize","params":"not-an-object"}`)
	if errObj, _ := outBadInit["error"].(map[string]any); errObj == nil || int(errObj["code"].(float64)) != -32602 {
		t.Fatalf("expected -32602 for bad initialize params, got %+v", outBadInit)
	}

	// 6. Initialize, DELETE session, then reuse session -> HTTP 404 (M06)
	respInit, _ := postRPC("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"t","version":"1"}}}`)
	sid := respInit.Header.Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatalf("expected Mcp-Session-Id header")
	}

	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/mcp", nil)
	delReq.Header.Set("Mcp-Session-Id", sid)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE /mcp: %v", err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 from DELETE /mcp, got %d", delResp.StatusCode)
	}

	respReuse, _ := postRPC(sid, `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	if respReuse.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 when reusing deleted Mcp-Session-Id, got %d", respReuse.StatusCode)
	}
	_ = ctx
}

func TestBatch4ResourcesReadGroupFilteredSSEAndScopedDailyBudget(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	hub := events.NewHub()
	poolSvc := pool.NewService(st, hub, pool.Config{MasterSecret: "batch4-mcp-secret"})
	rtr := router.NewServiceWithDirs(st, poolSvc, hub, t.TempDir(), "", "", "linux")
	eng := runtime.NewConcreteEngine(st, poolSvc, rtr, hub, runtime.Options{
		DemoMode:               true,
		ArtifactsDir:           t.TempDir(),
		DisableBackgroundLoops: true,
	})
	defer eng.Close()

	// Seed accounts: groupA healthy Colab (100 CU), groupB Colab (200 CU), legacy runpod in groupA (500 CU).
	_ = st.SaveAccount(ctx, &models.Account{
		ID:               "acc_grp_a",
		Provider:         models.ProviderColab,
		Email:            "a@example.com",
		Health:           models.HealthHealthy,
		Enabled:          true,
		Groups:           []string{"groupA"},
		MaxConcurrentVMs: 2,
		PaidCUBalance:    100,
		SchedulableCU:    100,
		GPUEntitlements: map[models.AcceleratorType]models.GPUEntitlement{
			models.AcceleratorH100: {Status: models.EntitlementIneligible},
			models.AcceleratorT4:   {Status: models.EntitlementAvailable},
		},
	})
	_ = st.SaveAccount(ctx, &models.Account{
		ID:               "acc_grp_b",
		Provider:         models.ProviderColab,
		Email:            "b@example.com",
		Health:           models.HealthHealthy,
		Enabled:          true,
		Groups:           []string{"groupB"},
		MaxConcurrentVMs: 2,
		PaidCUBalance:    200,
		SchedulableCU:    200,
	})
	_ = st.SaveAccount(ctx, &models.Account{
		ID:               "acc_legacy_a",
		Provider:         models.ProviderType("runpod"),
		Email:            "rp@example.com",
		Health:           models.HealthHealthy,
		Enabled:          true,
		Groups:           []string{"groupA"},
		MaxConcurrentVMs: 4,
		PaidCUBalance:    500,
		SchedulableCU:    500,
	})

	keyA, err := rtr.CreateAPIKey(ctx, models.CreateAPIKeyRequest{
		Name:             "scoped-groupA",
		AllowedGroups:    []string{"groupA"},
		MaxBudgetCUDaily: 10,
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	// Leave 0.50 CU remaining in daily budget (far below the 100 CU pool balance) so
	// AuthenticateAPIKey succeeds while SchedulableCU & GPUEquivalence are capped to 0.50 CU!
	storedKey, _ := st.GetAPIKey(ctx, keyA.ID)
	storedKey.UsedCUToday = 9.5
	storedKey.DailyUsageDate = time.Now().UTC().Format("2006-01-02")
	_ = st.SaveAPIKey(ctx, storedKey)

	srv := NewServer(poolSvc, eng, rtr, hub)
	srv.SetAdminToken("admin-b4")
	ts := httptest.NewServer(srv.Handler())
	defer func() {
		srv.CloseAllStreams()
		ts.Close()
	}()

	postAsKeyA := func(body string) map[string]any {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+keyA.RawKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}

	// 1. resources/list advertises colabhive://pool/summary (M09)
	listOut := postAsKeyA(`{"jsonrpc":"2.0","id":1,"method":"resources/list"}`)
	resList, _ := listOut["result"].(map[string]any)
	resources, _ := resList["resources"].([]any)
	if len(resources) != 1 || resources[0].(map[string]any)["uri"] != "colabhive://pool/summary" {
		t.Fatalf("expected colabhive://pool/summary in resources/list, got %+v", listOut)
	}

	// 2. resources/read returns scoped summary: excludes legacy runpod (100 CU total, NOT 600),
	//    caps SchedulableCU to 0 due to exhausted daily budget, and GPU hours == 0 + H100 eligible_accounts == 0 (M08/M09)!
	readOut := postAsKeyA(`{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"colabhive://pool/summary"}}`)
	readRes, _ := readOut["result"].(map[string]any)
	contents, _ := readRes["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("expected 1 content item from resources/read, got %+v", readOut)
	}
	var payload struct {
		Summary models.QuotaSummary `json:"summary"`
	}
	if err := json.Unmarshal([]byte(contents[0].(map[string]any)["text"].(string)), &payload); err != nil {
		t.Fatalf("unmarshal resources/read text: %v", err)
	}
	if payload.Summary.AccountsTotal != 1 || payload.Summary.TotalAvailableCU != 100 {
		t.Fatalf("legacy/out-of-group leaked into scoped summary: total=%d cu=%.2f", payload.Summary.AccountsTotal, payload.Summary.TotalAvailableCU)
	}
	if payload.Summary.SchedulableCU != 0.5 {
		t.Fatalf("expected daily budget to cap SchedulableCU to 0.50, got %.2f", payload.Summary.SchedulableCU)
	}
	if t4Eq := payload.Summary.GPUEquivalence[models.AcceleratorT4]; t4Eq.SchedulableHours <= 0 || t4Eq.SchedulableHours >= 1.0 {
		t.Fatalf("expected T4 SchedulableHours derived from capped 0.50 CU (<1.0h, not 100 CU), got %.2f", t4Eq.SchedulableHours)
	}
	if h100Eq := payload.Summary.GPUEquivalence[models.AcceleratorH100]; h100Eq.EligibleAccounts != 0 {
		t.Fatalf("expected H100 EligibleAccounts == 0 (ineligible), got %d", h100Eq.EligibleAccounts)
	}

	// 3. SSE filtering: connect SSE as keyA (groupA), publish groupB and legacy account updates, then groupA update.
	//    Only groupA should trigger notifications/resources/updated (M09).
	sseCtx, sseCancel := context.WithTimeout(ctx, 4*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/mcp", nil)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("MCP-Protocol-Version", ProtocolVersion20250326)
	sseReq.Header.Set("Authorization", "Bearer "+keyA.RawKey)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /mcp SSE: %v", err)
	}
	defer sseResp.Body.Close()

	lineCh := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data: ") {
				lineCh <- line
			}
		}
	}()

	time.Sleep(80 * time.Millisecond)
	hub.Publish(models.WSEvent{
		Type: models.WSEventAccountUpdated,
		Payload: &models.Account{
			ID: "acc_grp_b", Provider: models.ProviderColab, Groups: []string{"groupB"}, Enabled: true, Health: models.HealthHealthy,
		},
	})
	hub.Publish(models.WSEvent{
		Type: models.WSEventAccountUpdated,
		Payload: &models.Account{
			ID: "acc_legacy_a", Provider: models.ProviderType("runpod"), Groups: []string{"groupA"}, Enabled: true, Health: models.HealthHealthy,
		},
	})
	select {
	case leaked := <-lineCh:
		t.Fatalf("SSE leaked out-of-group or legacy account update to keyA: %s", leaked)
	case <-time.After(150 * time.Millisecond):
	}

	hub.Publish(models.WSEvent{
		Type: models.WSEventAccountUpdated,
		Payload: &models.Account{
			ID: "acc_grp_a", Provider: models.ProviderColab, Groups: []string{"groupA"}, Enabled: true, Health: models.HealthHealthy,
		},
	})
	select {
	case got := <-lineCh:
		if !strings.Contains(got, "notifications/resources/updated") {
			t.Fatalf("unexpected SSE payload: %s", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("expected groupA update to reach keyA SSE stream")
	}
}

func TestBatch4StrictToolArgsNoV28AndTraceRedaction(t *testing.T) {
	ctx := context.Background()
	st := newMCPTestStore()
	_ = st.SaveAccount(ctx, &models.Account{
		ID:               "acc_tr_1",
		Email:            "tr@colabhive.dev",
		Health:           models.HealthHealthy,
		Enabled:          true,
		MaxConcurrentVMs: 2,
		PaidCUBalance:    100,
		SchedulableCU:    100,
	})
	rtr := router.NewServiceWithDirs(st, nil, nil, t.TempDir(), "", "", "linux")
	eng := runtime.NewConcreteEngine(st, nil, rtr, nil, runtime.Options{
		DemoMode:               true,
		ArtifactsDir:           t.TempDir(),
		DisableBackgroundLoops: true,
	})
	defer eng.Close()

	srv := NewServer(nil, eng, rtr, nil)

	// 1. colab_grab_gpu schema must NOT advertise invalid accelerator "V28" (M07).
	for _, td := range srv.Tools() {
		if td.Name == "colab_grab_gpu" {
			props := td.InputSchema["properties"].(map[string]any)
			gpuProp := props["gpu"].(map[string]any)
			for _, v := range gpuProp["enum"].([]string) {
				if v == "V28" {
					t.Fatalf("colab_grab_gpu schema must not include invalid accelerator V28")
				}
			}
		}
	}

	// 2. Fractional integer arg on colab_grab_gpu must be rejected cleanly instead of truncating (M07).
	cctx := callContext{stickyKey: "sess-strict-1", transport: models.TransportMCPHTTP}
	rawBadInt := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"colab_grab_gpu","arguments":{"gpu":"T4","max_wait_min":1.5}}}`)
	respBytes, _, _ := srv.processRawJSONRPC(ctx, &cctx, rawBadInt)
	if !strings.Contains(string(respBytes), `"isError":true`) || !strings.Contains(string(respBytes), "max_wait_min") {
		t.Fatalf("expected isError rejecting fractional max_wait_min, got %s", string(respBytes))
	}

	// 3. Tool trace redacts sensitive code/content fields from RequestPreview and avoids storing raw stdout in ResponsePreview (M13).
	rawExec := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"execute_code","arguments":{"code":"SECRET_TOKEN_XYZ_999 = 'topsecret'\nprint('LEAK_OUT_777')"}}}`)
	_, _, _ = srv.processRawJSONRPC(ctx, &cctx, rawExec)

	traces, _ := st.ListToolTraces(ctx, 10)
	var execTrace *models.ToolTraceEvent
	for i := range traces {
		if traces[i].ToolOrEndpoint == "execute_code" {
			execTrace = &traces[i]
			break
		}
	}
	if execTrace == nil {
		t.Fatalf("expected execute_code trace recorded")
	}
	if strings.Contains(execTrace.RequestPreview, "SECRET_TOKEN_XYZ_999") || !strings.Contains(execTrace.RequestPreview, "[redacted:") {
		t.Fatalf("expected code redacted in RequestPreview, got %s", execTrace.RequestPreview)
	}
	if strings.Contains(execTrace.ResponsePreview, "LEAK_OUT_777") {
		t.Fatalf("expected raw response output omitted from ResponsePreview, got %s", execTrace.ResponsePreview)
	}
}
