package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/colabhive/colabhive/internal/browserbridge"
	"github.com/colabhive/colabhive/internal/models"
)

type fakeBrowserAllocator struct {
	mu        sync.Mutex
	connected map[string]bool
	allocFn   func(ctx context.Context, req browserbridge.GrabRequest) (*browserbridge.GrabResult, error)
	releaseFn func(ctx context.Context, accountID, endpoint string) error
	allocs    []browserbridge.GrabRequest
	releases  []string
}

func (f *fakeBrowserAllocator) Connected(accountID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected[accountID]
}

func (f *fakeBrowserAllocator) Allocate(ctx context.Context, req browserbridge.GrabRequest) (*browserbridge.GrabResult, error) {
	f.mu.Lock()
	f.allocs = append(f.allocs, req)
	fn := f.allocFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return nil, &browserbridge.Error{Code: browserbridge.CodePageError, Message: "no allocator fn configured"}
}

func (f *fakeBrowserAllocator) Release(ctx context.Context, accountID, endpoint string) error {
	f.mu.Lock()
	f.releases = append(f.releases, accountID+":"+endpoint)
	fn := f.releaseFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, accountID, endpoint)
	}
	return nil
}

func (f *fakeBrowserAllocator) allocRequests() []browserbridge.GrabRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]browserbridge.GrabRequest(nil), f.allocs...)
}

func (f *fakeBrowserAllocator) releaseRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.releases...)
}

func newBrowserBridgeTestAccount(id, email string) *models.Account {
	return &models.Account{
		ID:               id,
		Email:            email,
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    1000,
		SchedulableCU:    1000,
		MaxConcurrentVMs: 5,
	}
}

func newBrowserJupyterServer(t *testing.T, failBootstrap bool, assignHandler func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/tun/m/assign"):
			if assignHandler != nil {
				assignHandler(w, r)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case strings.HasPrefix(r.URL.Path, "/api/sessions"):
			if failBootstrap {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("bootstrap failed"))
				return
			}
			if r.Method == http.MethodPost {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"jsess_bb","kernel":{"id":"kern_bb"}}`))
				return
			}
			_, _ = w.Write([]byte(`[]`))
		case strings.HasPrefix(r.URL.Path, "/api/kernels"):
			if failBootstrap {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("bootstrap failed"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"kern_bb","name":"python3"}`))
		case strings.HasPrefix(r.URL.Path, "/api/colab/resources"):
			_, _ = w.Write([]byte(`{"gpus":[]}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv
}

func TestCreateSessionUsesBrowserAllocatorWhenConnected(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newBrowserBridgeTestAccount("acc_bb_1", "bb1@example.com")
	if err := st.SaveAccount(ctx, acc); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}
	jup := newBrowserJupyterServer(t, false, nil)
	alloc := &fakeBrowserAllocator{
		connected: map[string]bool{acc.ID: true},
		allocFn: func(_ context.Context, req browserbridge.GrabRequest) (*browserbridge.GrabResult, error) {
			return &browserbridge.GrabResult{
				Status:      "ready",
				Endpoint:    "gpu-a100-hm-browser1",
				ManagedID:   "gpu-a100-hm-browser1",
				Accelerator: "A100",
				Shape:       "high_ram",
				VRAMGB:      80,
				RuntimeProxy: &browserbridge.RuntimeProxyInfo{
					URL:               jup.URL,
					Token:             "tok_browser_1",
					TokenExpiresInSec: 3600,
				},
			}, nil
		},
	}
	rtr := &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}
	pool := &mockGrabTokenPool{st: st, tokens: map[string]string{}}
	eng := NewConcreteEngine(st, pool, rtr, nil, Options{
		DisableBackgroundLoops: true,
		PostAssignWarmup:       1 * time.Millisecond,
		BrowserAllocator:       alloc,
	})
	t.Cleanup(func() { _ = eng.Close() })

	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "browser-bridge-a100",
		Accelerator: models.AcceleratorA100,
		HighMem:     true,
		MinVRAMGB:   80,
		LeaseHolder: "tester",
		LeaseTTLMin: 30,
	})
	if err != nil {
		t.Fatalf("CreateSession via browser allocator failed: %v", err)
	}
	if sess == nil || sess.Endpoint != "gpu-a100-hm-browser1" || sess.AccountID != acc.ID ||
		sess.Accelerator != models.AcceleratorA100 || sess.Shape != models.ShapeHighRAM ||
		sess.ProxyToken != "tok_browser_1" || sess.ProxyURL != jup.URL {
		t.Fatalf("unexpected browser-provisioned session: %+v", sess)
	}
	reqs := alloc.allocRequests()
	if len(reqs) != 1 {
		t.Fatalf("expected exactly 1 browser allocation request, got %+v", reqs)
	}
	req := reqs[0]
	if req.AccountID != acc.ID || req.Accelerator != "A100" || req.MachineShape != "high_ram" ||
		req.MinVRAMGB != 80 || req.NotebookHash == "" {
		t.Fatalf("unexpected browser allocation request: %+v", req)
	}
	persisted, err := st.GetSession(ctx, sess.ID)
	if err != nil || persisted == nil || persisted.Endpoint != sess.Endpoint {
		t.Fatalf("expected session persisted, got %+v err=%v", persisted, err)
	}
}

func TestCreateSessionBrowserAllocatorFailureCooldownAndFailover(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc1 := newBrowserBridgeTestAccount("acc_bb_1", "bb1@example.com")
	acc2 := newBrowserBridgeTestAccount("acc_bb_2", "bb2@example.com")
	_ = st.SaveAccount(ctx, acc1)
	_ = st.SaveAccount(ctx, acc2)
	jup := newBrowserJupyterServer(t, false, nil)
	var failMu sync.Mutex
	failedAccID := ""
	alloc := &fakeBrowserAllocator{
		connected: map[string]bool{acc1.ID: true, acc2.ID: true},
		allocFn: func(_ context.Context, req browserbridge.GrabRequest) (*browserbridge.GrabResult, error) {
			failMu.Lock()
			if failedAccID == "" {
				failedAccID = req.AccountID
				failMu.Unlock()
				return nil, &browserbridge.Error{Code: browserbridge.CodeNoBackends, Message: "AssignFailure[4]"}
			}
			failMu.Unlock()
			return &browserbridge.GrabResult{
				Status:      "ready",
				Endpoint:    "gpu-a100-hm-browser2",
				ManagedID:   "gpu-a100-hm-browser2",
				Accelerator: "A100",
				Shape:       "high_ram",
				VRAMGB:      80,
				RuntimeProxy: &browserbridge.RuntimeProxyInfo{
					URL: jup.URL, Token: "tok_browser_2", TokenExpiresInSec: 3600,
				},
			}, nil
		},
	}
	rtr := &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}
	pool := &mockGrabTokenPool{st: st, tokens: map[string]string{}}
	eng := NewConcreteEngine(st, pool, rtr, nil, Options{
		DisableBackgroundLoops: true,
		PostAssignWarmup:       1 * time.Millisecond,
		BrowserAllocator:       alloc,
	})
	t.Cleanup(func() { _ = eng.Close() })

	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "browser-bridge-failover",
		Accelerator: models.AcceleratorA100,
		HighMem:     true,
		MinVRAMGB:   80,
	})
	if err != nil {
		t.Fatalf("expected failover to second account, got error: %v", err)
	}
	failMu.Lock()
	firstFailed := failedAccID
	failMu.Unlock()
	if sess == nil || sess.AccountID == firstFailed || sess.Endpoint != "gpu-a100-hm-browser2" {
		t.Fatalf("expected session on failover account (not %s), got %+v", firstFailed, sess)
	}
	if got := len(alloc.allocRequests()); got != 2 {
		t.Fatalf("expected browser allocation attempts on both accounts, got %d", got)
	}
	failedReload, _ := st.GetAccount(ctx, firstFailed)
	if failedReload == nil || failedReload.GPUEntitlements[models.AcceleratorA100].Status != models.EntitlementCooldown {
		t.Fatalf("expected %s:A100 cooldown after no_backends, got %+v", firstFailed, failedReload)
	}

	// Single-account failure surfaces the structured browser error and marks tier cooldown.
	st2 := newWarmPoolTestStore()
	accOnly := newBrowserBridgeTestAccount("acc_bb_only", "only@example.com")
	_ = st2.SaveAccount(ctx, accOnly)
	allocOnly := &fakeBrowserAllocator{
		connected: map[string]bool{accOnly.ID: true},
		allocFn: func(context.Context, browserbridge.GrabRequest) (*browserbridge.GrabResult, error) {
			return nil, &browserbridge.Error{Code: browserbridge.CodeNoBackends, Message: "AssignFailure[4]"}
		},
	}
	pool2 := &mockGrabTokenPool{st: st2, tokens: map[string]string{}}
	eng2 := NewConcreteEngine(st2, pool2, &fallbackAwareMockRouter{st: st2, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		BrowserAllocator:       allocOnly,
	})
	t.Cleanup(func() { _ = eng2.Close() })
	_, err = eng2.CreateSession(ctx, models.SessionAllocRequest{Accelerator: models.AcceleratorA100, HighMem: true, MinVRAMGB: 80})
	if browserbridge.ErrorCode(err) != browserbridge.CodeNoBackends {
		t.Fatalf("expected browserbridge no_backends error, got %v", err)
	}
	accOnlyReload, _ := st2.GetAccount(ctx, accOnly.ID)
	if accOnlyReload == nil || accOnlyReload.GPUEntitlements[models.AcceleratorA100].Status != models.EntitlementCooldown {
		t.Fatalf("expected single account tier cooldown, got %+v", accOnlyReload)
	}
}

func TestCreateSessionBrowserAllocatorFallsBackToLegacyOnPageError(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newBrowserBridgeTestAccount("acc_bb_legacy", "legacy@example.com")
	_ = st.SaveAccount(ctx, acc)

	var mu sync.Mutex
	legacyPosts := 0
	var jup *httptest.Server
	jup = newBrowserJupyterServer(t, false, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf_legacy"}`))
			return
		}
		mu.Lock()
		legacyPosts++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(")]}'\n" + fmt.Sprintf(
			`{"accelerator":"A100","endpoint":"gpu-a100-s-legacy1","machineShape":0,"runtimeProxyInfo":{"token":"tok_legacy_vm","tokenExpiresInSeconds":3600,"url":%q}}`,
			jup.URL,
		)))
	})
	alloc := &fakeBrowserAllocator{
		connected: map[string]bool{acc.ID: true},
		allocFn: func(context.Context, browserbridge.GrabRequest) (*browserbridge.GrabResult, error) {
			return nil, &browserbridge.Error{Code: browserbridge.CodePageError, Message: "page bridge crashed"}
		},
	}
	pool := &mockGrabTokenPool{st: st, tokens: map[string]string{acc.ID: "tok_oauth_legacy"}}
	eng := NewConcreteEngine(st, pool, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          jup.URL,
		PostAssignWarmup:       1 * time.Millisecond,
		BrowserAllocator:       alloc,
	})
	t.Cleanup(func() { _ = eng.Close() })

	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "browser-bridge-legacy-fallback",
		Accelerator: models.AcceleratorA100,
	})
	if err != nil {
		t.Fatalf("expected legacy fallback to succeed, got %v", err)
	}
	if sess == nil || sess.Endpoint != "gpu-a100-s-legacy1" || sess.ProxyToken != "tok_legacy_vm" {
		t.Fatalf("unexpected legacy fallback session: %+v", sess)
	}
	if got := len(alloc.allocRequests()); got != 1 {
		t.Fatalf("expected browser allocator to be tried once, got %d", got)
	}
	mu.Lock()
	posts := legacyPosts
	mu.Unlock()
	if posts != 1 {
		t.Fatalf("expected exactly one legacy POST /tun/m/assign, got %d", posts)
	}
}

func TestCreateSessionBrowserAllocatorKernelBootstrapFailureReleasesEndpoint(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newBrowserBridgeTestAccount("acc_bb_bootfail", "bootfail@example.com")
	_ = st.SaveAccount(ctx, acc)
	jup := newBrowserJupyterServer(t, true, nil)
	alloc := &fakeBrowserAllocator{
		connected: map[string]bool{acc.ID: true},
		allocFn: func(context.Context, browserbridge.GrabRequest) (*browserbridge.GrabResult, error) {
			return &browserbridge.GrabResult{
				Status:      "ready",
				Endpoint:    "gpu-g4-bootfail1",
				ManagedID:   "gpu-g4-bootfail1",
				Accelerator: "G4",
				Shape:       "high_ram",
				VRAMGB:      96,
				RuntimeProxy: &browserbridge.RuntimeProxyInfo{
					URL: jup.URL, Token: "tok_bootfail", TokenExpiresInSec: 3600,
				},
			}, nil
		},
	}
	pool := &mockGrabTokenPool{st: st, tokens: map[string]string{}}
	eng := NewConcreteEngine(st, pool, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		PostAssignWarmup:       1 * time.Millisecond,
		BrowserAllocator:       alloc,
	})
	t.Cleanup(func() { _ = eng.Close() })

	_, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "browser-bridge-bootfail",
		Accelerator: models.AcceleratorG4,
	})
	if err == nil {
		t.Fatal("expected kernel bootstrap failure")
	}
	var kbErr *kernelBootstrapError
	if !errors.As(err, &kbErr) {
		t.Fatalf("expected kernelBootstrapError, got %T %v", err, err)
	}
	rels := alloc.releaseRequests()
	if len(rels) != 1 || rels[0] != acc.ID+":gpu-g4-bootfail1" {
		t.Fatalf("expected browser release of just-created endpoint, got %v", rels)
	}
	// No session should remain persisted.
	all, _ := st.ListSessions(ctx)
	if len(all) != 0 {
		t.Fatalf("expected no persisted session after bootstrap failure, got %d", len(all))
	}
}

type browserProxyTestStore struct {
	*warmPoolTestStore
	proxies map[string]*models.ProxyConfig
}

func (s *browserProxyTestStore) GetProxy(_ context.Context, id string) (*models.ProxyConfig, error) {
	if p, ok := s.proxies[id]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, errors.New("proxy not found")
}

func TestCreateSessionBrowserAllocatorG4FallbackToA10080GBAndUnmaskedProxy(t *testing.T) {
	ctx := context.Background()
	st := &browserProxyTestStore{
		warmPoolTestStore: newWarmPoolTestStore(),
		proxies: map[string]*models.ProxyConfig{
			"px_sg_1": {
				ID:        "px_sg_1",
				Name:      "SG SOCKS5",
				URL:       "http://user:pass@10.20.30.40:8080",
				MaskedURL: "http://***@10.20.30.40:8080",
			},
		},
	}
	// Simulate SQLiteStore.hydrateAccountProxy: ProxyID is set, while acc.Proxy.URL is scrubbed to "".
	acc := newBrowserBridgeTestAccount("acc_bb_fb_proxy", "fbproxy@example.com")
	acc.ProxyID = "px_sg_1"
	acc.Proxy = &models.ProxyConfig{ID: "px_sg_1", Name: "SG SOCKS5", URL: "", MaskedURL: "http://***@10.20.30.40:8080"}
	if err := st.SaveAccount(ctx, acc); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}

	jup := newBrowserJupyterServer(t, false, nil)
	alloc := &fakeBrowserAllocator{
		connected: map[string]bool{acc.ID: true},
		allocFn: func(_ context.Context, req browserbridge.GrabRequest) (*browserbridge.GrabResult, error) {
			// Verify G4 auto-fallback passed A100 in AllowedAccelerators (and did NOT include L4/T4).
			hasG4, hasA100, hasL4 := false, false, false
			for _, a := range req.AllowedAccelerators {
				switch a {
				case "G4":
					hasG4 = true
				case "A100":
					hasA100 = true
				case "L4", "T4":
					hasL4 = true
				}
			}
			if !hasG4 || !hasA100 || hasL4 {
				return nil, fmt.Errorf("unexpected AllowedAccelerators %v", req.AllowedAccelerators)
			}
			// Simulate Google browser auto-fallback from G4 -> A100 80GB High-RAM.
			return &browserbridge.GrabResult{
				Status:      "ready",
				Endpoint:    "gpu-a100-hm-g4fallback",
				ManagedID:   "gpu-a100-hm-g4fallback",
				Accelerator: "A100",
				Shape:       "high_ram",
				VRAMGB:      80,
				RuntimeProxy: &browserbridge.RuntimeProxyInfo{
					URL: jup.URL, Token: "tok_fb_a100", TokenExpiresInSec: 3600,
				},
			}, nil
		},
	}

	var mu sync.Mutex
	var seenProxyURLs []string
	rtr := &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}
	pool := &mockGrabTokenPool{st: st, tokens: map[string]string{}}
	eng := NewConcreteEngine(st, pool, rtr, nil, Options{
		DisableBackgroundLoops: true,
		PostAssignWarmup:       1 * time.Millisecond,
		BrowserAllocator:       alloc,
		HTTPClientFactory: func(proxyURL string) (*http.Client, *websocket.Dialer, error) {
			mu.Lock()
			seenProxyURLs = append(seenProxyURLs, proxyURL)
			mu.Unlock()
			return jup.Client(), websocket.DefaultDialer, nil
		},
	})
	t.Cleanup(func() { _ = eng.Close() })

	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:         "g4-browser-fallback-a100",
		Accelerator:  models.AcceleratorG4,
		AutoFallback: true,
		HighMem:      true,
		MinVRAMGB:    40,
	})
	if err != nil {
		t.Fatalf("CreateSession G4->A100 browser fallback failed: %v", err)
	}
	if sess == nil || sess.RequestedAccelerator != models.AcceleratorG4 || sess.Accelerator != models.AcceleratorA100 ||
		sess.Shape != models.ShapeHighRAM || !sess.FallbackApplied {
		t.Fatalf("expected session to record actual A100 HIGH_RAM fallback from G4, got %+v", sess)
	}
	mu.Lock()
	proxiesCopy := append([]string(nil), seenProxyURLs...)
	mu.Unlock()
	if len(proxiesCopy) == 0 || proxiesCopy[0] != "http://user:pass@10.20.30.40:8080" {
		t.Fatalf("expected Browser Bridge session to resolve unmasked proxy URL from store, got %v", proxiesCopy)
	}
}

func TestP1DistinctNotebookHashPerAccountAndConnectorBusyNoMaxConcPenalty(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc1 := newBrowserBridgeTestAccount("acc_nbh_1", "nbh1@example.com")
	acc2 := newBrowserBridgeTestAccount("acc_nbh_2", "nbh2@example.com")
	_ = st.SaveAccount(ctx, acc1)
	_ = st.SaveAccount(ctx, acc2)

	jup := newBrowserJupyterServer(t, false, nil)
	var mu sync.Mutex
	nbhByAcc := map[string]string{}
	firstSeen := ""
	alloc := &fakeBrowserAllocator{
		connected: map[string]bool{acc1.ID: true, acc2.ID: true},
		allocFn: func(_ context.Context, req browserbridge.GrabRequest) (*browserbridge.GrabResult, error) {
			mu.Lock()
			nbhByAcc[req.AccountID] = req.NotebookHash
			if firstSeen == "" {
				firstSeen = req.AccountID
				mu.Unlock()
				return nil, &browserbridge.Error{Code: browserbridge.CodeNoBackends, Message: "AssignFailure[4]"}
			}
			mu.Unlock()
			return &browserbridge.GrabResult{
				Status:      "ready",
				Endpoint:    "gpu-a100-hm-nbh-ok",
				ManagedID:   "gpu-a100-hm-nbh-ok",
				Accelerator: "A100",
				Shape:       "high_ram",
				VRAMGB:      80,
				RuntimeProxy: &browserbridge.RuntimeProxyInfo{
					URL: jup.URL, Token: "tok_nbh_ok", TokenExpiresInSec: 3600,
				},
			}, nil
		},
	}
	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		PostAssignWarmup:       1 * time.Millisecond,
		BrowserAllocator:       alloc,
	})
	t.Cleanup(func() { _ = eng.Close() })

	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "nbh-isolation-test",
		Accelerator: models.AcceleratorA100,
		HighMem:     true,
	})
	if err != nil || sess == nil {
		t.Fatalf("CreateSession failed: %v", err)
	}
	mu.Lock()
	h1, h2 := nbhByAcc[acc1.ID], nbhByAcc[acc2.ID]
	mu.Unlock()
	if h1 == "" || h2 == "" || h1 == h2 {
		t.Fatalf("P1-2: two distinct Google accounts MUST receive distinct NotebookHash values, got acc1=%q acc2=%q", h1, h2)
	}

	// P1-4: CodeConnectorBusy MUST NOT poison the account with 10m HealthMaxConcurrency!
	req := models.SessionAllocRequest{Accelerator: models.AcceleratorA100}
	eng.classifyAndRecordProvisionFailure(ctx, acc1, models.AcceleratorA100, acc1.ID+":A100",
		&browserbridge.Error{Code: browserbridge.CodeConnectorBusy, Message: "browser tab busy"}, &req)
	acc1After, _ := st.GetAccount(ctx, acc1.ID)
	if acc1After == nil || acc1After.Health == models.HealthMaxConcurrency {
		t.Fatalf("P1-4: CodeConnectorBusy must NOT mark account HealthMaxConcurrency, got %+v", acc1After)
	}
}

func TestPlanSlidingGrabSweepPrioritizesBrowserConnectedAccounts(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	accOAuthRich := newBrowserBridgeTestAccount("acc_oauth_rich", "rich@example.com")
	accOAuthRich.SchedulableCU = 2500
	accOAuthMid := newBrowserBridgeTestAccount("acc_oauth_mid", "mid@example.com")
	accOAuthMid.SchedulableCU = 1500
	accBrowser := newBrowserBridgeTestAccount("acc_browser_low", "browser@example.com")
	accBrowser.SchedulableCU = 400
	_ = st.SaveAccount(ctx, accOAuthRich)
	_ = st.SaveAccount(ctx, accOAuthMid)
	_ = st.SaveAccount(ctx, accBrowser)

	alloc := &fakeBrowserAllocator{
		connected: map[string]bool{accBrowser.ID: true},
	}
	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		BrowserAllocator:       alloc,
	})
	t.Cleanup(func() { _ = eng.Close() })

	q := eng.ensureGrabQueue()
	now := time.Now().UTC()
	for _, attempt := range []int{1, 2, 3} {
		cands, _, _ := eng.planSlidingGrabSweep(ctx, q, models.GPUGrabRequest{
			Accelerator: models.AcceleratorG4,
			StrictGPU:   true,
		}, now, attempt)
		if len(cands) != 3 {
			t.Fatalf("attempt %d: expected 3 candidates, got %v", attempt, cands)
		}
		if cands[0] != accBrowser.ID {
			t.Fatalf("attempt %d: expected browser-connected account %s first ahead of higher-CU OAuth accounts, got %v", attempt, accBrowser.ID, cands)
		}
	}

	// Non-browser tiers (L4) must not force browser priority over higher-CU accounts.
	l4Cands, _, _ := eng.planSlidingGrabSweep(ctx, q, models.GPUGrabRequest{
		Accelerator: models.AcceleratorL4,
		StrictGPU:   true,
	}, now, 1)
	if len(l4Cands) != 3 || l4Cands[0] == accBrowser.ID {
		t.Fatalf("expected L4 sweep to follow normal CU priority instead of browser priority, got %v", l4Cands)
	}
}
