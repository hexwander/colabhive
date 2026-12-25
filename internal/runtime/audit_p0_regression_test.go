package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

func TestAuditP0_V2BodyReadAndLongWaitNotCutByClientTimeout(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newHighTierCapTestAccount("acc_p0_1", 0)
	acc.QuotaProject = "colabhive-public-api-p01"
	acc.PublicAPISupported = true
	_ = st.SaveAccount(ctx, acc)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl, _ := w.(http.Flusher)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			// Flush headers first, then stream body after a short delay to catch premature cancelCreate().
			_, _ = w.Write([]byte(`{"name":"operations/op_p0_1",`))
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(40 * time.Millisecond)
			_, _ = w.Write([]byte(`"done":false}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/v1/operations/op_p0_1:wait"):
			// Exceed the base http.Client.Timeout (150ms) to verify waitClient clones with Timeout=0.
			time.Sleep(260 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			exp := time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339)
			part1 := `{"name":"operations/op_p0_1","done":true,"response":{"name":"runtimes/r-p0-1","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_HIGHMEM"},`
			part2 := `"connectionInfo":{"endpoint":"r-p0-1","url":"` + srv.URL + `","token":"tok_p0_1","expireTime":"` + exp + `"}}}`
			_, _ = w.Write([]byte(part1))
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(40 * time.Millisecond)
			_, _ = w.Write([]byte(part2))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
		PublicAPIBaseURL:       srv.URL,
	})
	defer eng.Close()

	spec, _ := models.GetHardwareSpec(models.AcceleratorG4)
	shortClient := &http.Client{Timeout: 150 * time.Millisecond}
	wire, err := eng.createRuntimeViaPublicAPI(ctx, acc, models.AcceleratorG4, spec, true, shortClient, "tok", 15*time.Second)
	if err != nil {
		t.Fatalf("createRuntimeViaPublicAPI failed: %v", err)
	}
	if wire == nil || wire.Endpoint != "r-p0-1" || wire.RuntimeProxyInfo == nil || wire.RuntimeProxyInfo.Token != "tok_p0_1" {
		t.Fatalf("unexpected wire result: %+v", wire)
	}
}

func TestAuditP0_CanceledV2OperationReconcilesAndDeletesOrphan(t *testing.T) {
	st := newWarmPoolTestStore()
	acc := newHighTierCapTestAccount("acc_p0_2", 0)
	acc.QuotaProject = "colabhive-public-api-p02"
	acc.PublicAPISupported = true
	_ = st.SaveAccount(context.Background(), acc)

	var waitCalls atomic.Int32
	var deletedCh = make(chan string, 1)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			_, _ = w.Write([]byte(`{"name":"operations/op_cancel_orphan","done":false}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/v1/operations/op_cancel_orphan:wait"):
			n := waitCalls.Add(1)
			if n == 1 {
				// First call blocks until caller cancels its context.
				<-r.Context().Done()
				return
			}
			// Background reconciler call receives the late-committed runtime.
			exp := time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339)
			_, _ = w.Write([]byte(`{"name":"operations/op_cancel_orphan","done":true,"response":{"name":"runtimes/r-late-orphan","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_HIGHMEM"},"connectionInfo":{"endpoint":"r-late-orphan","url":"` + srv.URL + `","token":"tok_late","expireTime":"` + exp + `"}}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/r-late-orphan":
			select {
			case deletedCh <- r.URL.Path:
			default:
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
		PublicAPIBaseURL:       srv.URL,
	})
	defer eng.Close()

	reqCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	spec, _ := models.GetHardwareSpec(models.AcceleratorG4)
	_, err := eng.createRuntimeViaPublicAPI(reqCtx, acc, models.AcceleratorG4, spec, true, srv.Client(), "tok", 15*time.Second)
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation error, got %v", err)
	}

	select {
	case delPath := <-deletedCh:
		if delPath != "/v1beta/runtimes/r-late-orphan" {
			t.Fatalf("unexpected delete path %q", delPath)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for canceled v2 LRO reconciler to delete /v1beta/runtimes/r-late-orphan")
	}
}

func TestAuditP0_CrossChannelTeardownRoutingAndPendingSweep(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newHighTierCapTestAccount("acc_p0_3", 0)
	acc.QuotaProject = "colabhive-public-api-p03"
	acc.PublicAPISupported = true
	_ = st.SaveAccount(ctx, acc)

	var mu sync.Mutex
	var calls []string
	var failFirstV2Delete atomic.Bool
	failFirstV2Delete.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/unassign/gpu-g4-legacy-1":
			_, _ = w.Write([]byte(`{"token":"xsrf_1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/tun/m/unassign/gpu-g4-legacy-1":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/r-v2-only-1":
			if failFirstV2Delete.Swap(false) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":13,"message":"temporary backend error"}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
		case strings.HasPrefix(r.URL.Path, "/tun/m/unassign/r-"):
			// Legacy tunnel returns 404 for r-... IDs, which previously masked v2 delete failures!
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{acc.ID: "tok_3"}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
		PublicAPIBaseURL:       srv.URL,
	})
	defer eng.Close()

	// 1. Legacy endpoint on a v2-enabled account MUST use /tun/m/unassign and NEVER DELETE /v1beta/runtimes.
	if err := eng.unassignProvisionedEndpoint(ctx, acc, "gpu-g4-legacy-1", srv.Client(), "tok_3"); err != nil {
		t.Fatalf("legacy unassign failed: %v", err)
	}
	mu.Lock()
	legacyCalls := strings.Join(calls, "; ")
	calls = nil
	mu.Unlock()
	if strings.Contains(legacyCalls, "/v1beta/runtimes/") {
		t.Fatalf("legacy endpoint MUST NOT call v2 DELETE, saw: %s", legacyCalls)
	}
	if !strings.Contains(legacyCalls, "POST /tun/m/unassign/gpu-g4-legacy-1") {
		t.Fatalf("expected legacy POST /tun/m/unassign/gpu-g4-legacy-1, saw: %s", legacyCalls)
	}

	// 2. Pure v2 `r-...` endpoint failing DELETE with 500 MUST return error (NOT fall back to /tun/m/unassign 404!).
	if err := eng.unassignProvisionedEndpointWithMeta(ctx, acc, "r-v2-only-1", "runtimes/r-v2-only-1", models.BackendPublicAPI, srv.Client(), "tok_3"); err == nil {
		t.Fatalf("expected error on transient 500 DELETE for r-v2-only-1, got nil (false success!)")
	}
	mu.Lock()
	v2FailCalls := strings.Join(calls, "; ")
	calls = nil
	mu.Unlock()
	if strings.Contains(v2FailCalls, "/tun/m/unassign/") {
		t.Fatalf("pure v2 endpoint MUST NOT fall back to legacy /tun/m/unassign, saw: %s", v2FailCalls)
	}

	// 3. Pending unassign sweep MUST retry via v2 DELETE and clear the entry once succeeded.
	eng.recordPendingUnassignWithMeta(acc.ID, "r-v2-only-1", "runtimes/r-v2-only-1", models.BackendPublicAPI)
	eng.sweepPendingUnassignEndpoints(ctx)
	mu.Lock()
	sweepCalls := strings.Join(calls, "; ")
	mu.Unlock()
	if !strings.Contains(sweepCalls, "DELETE /v1beta/runtimes/r-v2-only-1") {
		t.Fatalf("expected sweepPendingUnassignEndpoints to call v2 DELETE, saw: %s", sweepCalls)
	}
	eng.inFlightMu.Lock()
	remPending := len(eng.pendingUnassign)
	eng.inFlightMu.Unlock()
	if remPending != 0 {
		t.Fatalf("expected pendingUnassign to be cleared after successful v2 DELETE, got %d", remPending)
	}
}

func TestAuditP0_OrphanReclaimDedupsByProxyURLAndRespectsKnownOK(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newHighTierCapTestAccount("acc_p0_4", 0)
	acc.QuotaProject = "colabhive-public-api-p04"
	acc.PublicAPISupported = true
	_ = st.SaveAccount(ctx, acc)

	// Existing active session stored under legacy `gpu-g4-live-1` with a ProxyURL.
	sharedProxy := "https://abc123.prod.r.colab.dev"
	_ = st.SaveSession(ctx, &models.RuntimeSession{
		ID:          "sess_existing_1",
		AccountID:   acc.ID,
		Endpoint:    "gpu-g4-live-1",
		ProxyURL:    sharedProxy + "/",
		Accelerator: models.AcceleratorG4,
		Status:      models.SessionIdle,
		CreatedAt:   time.Now().UTC(),
	})

	exp := time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1beta/runtimes" {
			_, _ = w.Write([]byte(`{"runtimes":[{"name":"runtimes/r-same-vm-1","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_HIGHMEM"},"connectionInfo":{"endpoint":"r-same-vm-1","url":"` + sharedProxy + `","token":"tok_same","expireTime":"` + exp + `"}}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
		PublicAPIBaseURL:       srv.URL,
	})
	defer eng.Close()
	eng.setCachedPublicAPICap(acc.ID, acc.QuotaProject, true, 200, "ok", time.Now().UTC())

	knownEps, knownProxies, ok := eng.snapshotAccountKnownRuntimes(ctx, acc.ID)
	if !ok {
		t.Fatalf("expected snapshotAccountKnownRuntimes ok=true")
	}
	if orphan := eng.findOrphanMatchingAssignment(ctx, acc, models.AcceleratorG4, true, 0, knownEps, knownProxies, ok, srv.Client(), "tok"); orphan != nil {
		t.Fatalf("expected existing VM matched by ProxyURL to be skipped, but reclaimed: %+v", orphan)
	}
	if orphan := eng.findOrphanMatchingAssignment(ctx, acc, models.AcceleratorG4, true, 0, nil, nil, false, srv.Client(), "tok"); orphan != nil {
		t.Fatalf("expected knownOK=false to skip orphan reclaim completely, got: %+v", orphan)
	}
}

func TestAuditP1_RefreshV2TokenTransientErrorDoesNotMarkGone(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newHighTierCapTestAccount("acc_p1_jup", 0)
	acc.QuotaProject = "colabhive-public-api-jup"
	acc.PublicAPISupported = true
	_ = st.SaveAccount(ctx, acc)

	var tunHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1beta/runtimes":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":14,"message":"transient unavailable"}}`))
		case "/tun/m/assignments":
			tunHits.Add(1)
			_, _ = w.Write([]byte(`{"assignments":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
		PublicAPIBaseURL:       srv.URL,
	})
	defer eng.Close()

	_, _, _, err := eng.refreshEndpointToken(ctx, acc, srv.Client(), "tok", "r-live-vm-123")
	if err == nil {
		t.Fatalf("expected transient error from /v1beta/runtimes")
	}
	if strings.Contains(strings.ToLower(err.Error()), "no longer present") {
		t.Fatalf("transient v2 error MUST NOT report 'no longer present', got: %v", err)
	}
	if tunHits.Load() != 0 {
		t.Fatalf("v2 r-... session MUST NOT fall through to /tun/m/assignments on transient error, got %d hits", tunHits.Load())
	}
}

func TestAuditP1_InitDoesNotHijackUnrelatedProjectAndBatchAccountsShareErrors(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newHighTierCapTestAccount("acc_p1_noprod", 0)
	_ = st.SaveAccount(ctx, acc)

	host := newHighTierCapTestAccount("acc_p1_host", 0)
	host.QuotaProject = "colabhive-public-api-host01"
	host.PublicAPISupported = true
	_ = st.SaveAccount(ctx, host)

	target := newHighTierCapTestAccount("acc_p1_target", 0)
	_ = st.SaveAccount(ctx, target)

	var enableCalledOnProd atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
			_, _ = w.Write([]byte(`{"projects":[{"projectId":"my-company-prod-db","lifecycleState":"ACTIVE"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/projects":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"UREQ_TOS_NOT_ACCEPTED: Terms of Service not accepted"}}`))
		case strings.Contains(r.URL.Path, "my-company-prod-db"):
			enableCalledOnProd.Store(true)
			w.WriteHeader(http.StatusOK)
		case strings.Contains(r.URL.Path, ":getIamPolicy"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"IAM permission denied on shared host"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{
		acc.ID:    "tok_acc",
		host.ID:   "tok_host",
		target.ID: "tok_target",
	}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
		PublicAPIBaseURL:            srv.URL,
		CloudResourceManagerBaseURL: srv.URL,
		ServiceUsageBaseURL:         srv.URL,
	})
	defer eng.Close()

	// 1. InitPublicAPIForAccount MUST NOT fall back to unrelated `my-company-prod-db`!
	res, err := eng.InitPublicAPIForAccount(ctx, acc.ID, "")
	if err == nil {
		t.Fatalf("expected error when dedicated project creation fails, got res=%+v", res)
	}
	if enableCalledOnProd.Load() {
		t.Fatalf("InitPublicAPIForAccount MUST NOT touch unrelated user GCP project my-company-prod-db")
	}
	if res == nil || !res.NeedsTermsAcceptance {
		t.Fatalf("expected NeedsTermsAcceptance=true in init result, got %+v", res)
	}

	// 2. BatchInitPublicAPI in shared mode when host IAM fails MUST account for nil slots as failures!
	batchRes, bErr := eng.BatchInitPublicAPI(ctx, PublicAPIBatchInitRequest{
		AccountIDs:    []string{target.ID},
		HostAccountID: host.ID,
		Mode:          "shared",
	})
	if bErr != nil {
		t.Fatalf("BatchInitPublicAPI unexpected top-level err: %v", bErr)
	}
	if batchRes.FailedCount != 1 {
		bJSON, _ := json.Marshal(batchRes)
		t.Fatalf("expected FailedCount=1 when shared host IAM fails with nil slots, got %s", string(bJSON))
	}
	if len(batchRes.Results) != 1 || batchRes.Results[0] == nil || batchRes.Results[0].Error == "" {
		t.Fatalf("expected populated error result for target account, got %+v", batchRes.Results)
	}
}
