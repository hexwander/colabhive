package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

func TestProxyBulkImportDedupRegionAutoAssignAndCleanup(t *testing.T) {
	ctx := context.Background()
	st := newSrvMemStore()

	// Seed 4 Colab accounts + 1 SSH host (SSH host must NEVER be assigned a Colab proxy).
	for i, id := range []string{"acc_c1", "acc_c2", "acc_c3", "acc_c4"} {
		_ = st.SaveAccount(ctx, &models.Account{
			ID:            id,
			Email:         id + "@example.com",
			Provider:      models.ProviderColab,
			Enabled:       true,
			Health:        models.HealthHealthy,
			SchedulableCU: float64(400 - i*50),
		})
	}
	_ = st.SaveAccount(ctx, &models.Account{
		ID:       "acc_ssh_1",
		Email:    "root@autodl",
		Provider: models.ProviderSSH,
		Enabled:  true,
		Health:   models.HealthHealthy,
	})

	srv := &Server{st: st}

	// 1. Bulk import Webshare format with leading blank line, duplicate host:port, and invalid line.
	importPayload := map[string]any{
		"raw_text":    "\n198.51.100.1:5001:user1:pass1\n198.51.100.2:5002:user1:pass1\n198.51.100.1:5001:user1:pass1\n# comment\nbadline\n198.51.100.3:5003:user1:pass1\n",
		"protocol":    "http",
		"name_prefix": "Webshare",
		"auto_test":   false,
	}
	raw, _ := json.Marshal(importPayload)
	rec := httptest.NewRecorder()
	srv.handleImportProxies(rec, httptest.NewRequest(http.MethodPost, "/api/v1/proxies/import", bytes.NewReader(raw)))
	if rec.Code != http.StatusOK {
		t.Fatalf("import HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var impResp proxyImportResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &impResp); err != nil {
		t.Fatalf("decode import resp: %v", err)
	}
	if impResp.ImportedCount != 3 || impResp.DuplicateCount != 1 || impResp.InvalidCount != 1 {
		t.Fatalf("unexpected import counts: %+v", impResp)
	}

	// Annotate 2 proxies as healthy across US & DE regions and 1 as dead.
	checkedAt := time.Now().UTC()
	list, _ := st.ListProxies(ctx)
	list[0].Region = "US · Dallas"
	list[0].LatencyMs = 80
	list[0].Healthy = true
	list[0].LastCheckedAt = &checkedAt
	_ = st.SaveProxy(ctx, list[0])

	list[1].Region = "DE · Frankfurt"
	list[1].LatencyMs = 110
	list[1].Healthy = true
	list[1].LastCheckedAt = &checkedAt
	_ = st.SaveProxy(ctx, list[1])

	list[2].Region = "GB · London"
	list[2].Healthy = false
	list[2].LastCheckedAt = &checkedAt
	list[2].LastError = "connection refused"
	_ = st.SaveProxy(ctx, list[2])

	// 2. Auto-assign healthy proxies across all Colab accounts evenly by region.
	assignRaw, _ := json.Marshal(proxyAutoAssignRequest{
		Mode:              "healthy_only",
		OverwriteExisting: true,
	})
	rec2 := httptest.NewRecorder()
	srv.handleAutoAssignProxies(rec2, httptest.NewRequest(http.MethodPost, "/api/v1/proxies/auto-assign", bytes.NewReader(assignRaw)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("auto-assign HTTP %d: %s", rec2.Code, rec2.Body.String())
	}
	var assignResp proxyAutoAssignResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &assignResp); err != nil {
		t.Fatalf("decode auto-assign resp: %v", err)
	}
	if assignResp.AssignedCount != 4 || assignResp.HealthyProxies != 2 {
		t.Fatalf("expected 4 Colab accounts assigned across 2 healthy proxies, got %+v", assignResp)
	}

	// Verify SSH account was NOT touched and Colab accounts split 2/2 across US & DE.
	sshAcc, _ := st.GetAccount(ctx, "acc_ssh_1")
	if sshAcc.ProxyID != "" {
		t.Fatalf("SSH account must never be assigned a Colab proxy, got %q", sshAcc.ProxyID)
	}
	counts := map[string]int{}
	for _, id := range []string{"acc_c1", "acc_c2", "acc_c3", "acc_c4"} {
		a, _ := st.GetAccount(ctx, id)
		if a.ProxyID == "" || a.ProxyID == list[2].ID {
			t.Fatalf("account %s got invalid/unhealthy proxy %q", id, a.ProxyID)
		}
		counts[a.ProxyID]++
	}
	if counts[list[0].ID] != 2 || counts[list[1].ID] != 2 {
		t.Fatalf("expected balanced 2/2 distribution across US & DE proxies, got %v", counts)
	}

	// 3. Delete unhealthy proxies should remove ONLY the dead proxy.
	rec3 := httptest.NewRecorder()
	srv.handleDeleteUnhealthyProxies(rec3, httptest.NewRequest(http.MethodDelete, "/api/v1/proxies/unhealthy", nil))
	if rec3.Code != http.StatusOK {
		t.Fatalf("delete unhealthy HTTP %d: %s", rec3.Code, rec3.Body.String())
	}
	afterList, _ := st.ListProxies(ctx)
	if len(afterList) != 2 {
		t.Fatalf("expected 2 healthy proxies remaining, got %d", len(afterList))
	}

	// 4. ClearAll unbinds all Colab accounts back to Direct.
	clearRaw, _ := json.Marshal(proxyAutoAssignRequest{ClearAll: true})
	rec4 := httptest.NewRecorder()
	srv.handleAutoAssignProxies(rec4, httptest.NewRequest(http.MethodPost, "/api/v1/proxies/auto-assign", bytes.NewReader(clearRaw)))
	if rec4.Code != http.StatusOK {
		t.Fatalf("clear-all HTTP %d: %s", rec4.Code, rec4.Body.String())
	}
	for _, id := range []string{"acc_c1", "acc_c2", "acc_c3", "acc_c4"} {
		a, _ := st.GetAccount(ctx, id)
		if a.ProxyID != "" {
			t.Fatalf("expected account %s unbound after ClearAll, got %q", id, a.ProxyID)
		}
	}
}
