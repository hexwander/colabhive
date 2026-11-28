package runtime

import (
	"context"
	"database/sql"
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

type warmPoolTestStore struct {
	*testStore
	keyMu   sync.RWMutex
	apiKeys map[string]*models.AgentAPIKey
}

func newWarmPoolTestStore() *warmPoolTestStore {
	return &warmPoolTestStore{
		testStore: newTestStore(),
		apiKeys:   make(map[string]*models.AgentAPIKey),
	}
}

func (s *warmPoolTestStore) SaveAPIKey(_ context.Context, key *models.AgentAPIKey) error {
	s.keyMu.Lock()
	cp := *key
	cp.AllowedGPUs = append([]models.AcceleratorType(nil), key.AllowedGPUs...)
	cp.AllowedGroups = append([]string(nil), key.AllowedGroups...)
	s.apiKeys[key.ID] = &cp
	s.keyMu.Unlock()
	return nil
}

func (s *warmPoolTestStore) GetAPIKey(_ context.Context, id string) (*models.AgentAPIKey, error) {
	s.keyMu.RLock()
	defer s.keyMu.RUnlock()
	k, ok := s.apiKeys[id]
	if !ok {
		return nil, sql.ErrNoRows
	}
	cp := *k
	cp.AllowedGPUs = append([]models.AcceleratorType(nil), k.AllowedGPUs...)
	cp.AllowedGroups = append([]string(nil), k.AllowedGroups...)
	return &cp, nil
}

func (s *warmPoolTestStore) DeleteAPIKey(_ context.Context, id string) error {
	s.keyMu.Lock()
	delete(s.apiKeys, id)
	s.keyMu.Unlock()
	return nil
}

type mockWarmPoolRouter struct {
	models.RouterService
	mu       sync.RWMutex
	policy   models.RouterPolicy
	accounts []*models.Account
	bindings map[string]models.RouteBinding
}

func newMockWarmPoolRouter(policy models.RouterPolicy, accs ...*models.Account) *mockWarmPoolRouter {
	return &mockWarmPoolRouter{
		policy:   policy,
		accounts: accs,
		bindings: make(map[string]models.RouteBinding),
	}
}

func (r *mockWarmPoolRouter) GetPolicy(_ context.Context) (*models.RouterPolicy, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	cp := r.policy
	return &cp, nil
}

func (r *mockWarmPoolRouter) UpdatePolicy(_ context.Context, p models.RouterPolicy) (*models.RouterPolicy, error) {
	r.mu.Lock()
	r.policy = p
	r.mu.Unlock()
	cp := p
	return &cp, nil
}

func (r *mockWarmPoolRouter) SelectAccountAndTier(_ context.Context, req models.SessionAllocRequest) (*models.Account, models.AcceleratorType, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, a := range r.accounts {
		if a == nil || !a.Enabled {
			continue
		}
		if req.Provider != "" && a.EffectiveProvider() != req.Provider {
			continue
		}
		if sel := strings.TrimSpace(req.AccountSelector); sel != "" {
			if strings.HasPrefix(sel, "id:") && a.ID != strings.TrimPrefix(sel, "id:") {
				continue
			}
		}
		cp := *a
		return &cp, req.Accelerator, nil
	}
	return nil, "", errors.New("no eligible account")
}

func (r *mockWarmPoolRouter) BindStickySession(_ context.Context, b models.RouteBinding) error {
	r.mu.Lock()
	r.bindings[b.APIKeyID+":"+b.StickyKey] = b
	r.mu.Unlock()
	return nil
}

func (r *mockWarmPoolRouter) ResolveStickySession(_ context.Context, _ string) (*models.RuntimeSession, bool) {
	return nil, false
}

func (r *mockWarmPoolRouter) UnbindStickySession(_ context.Context, stickyKey string) error {
	r.mu.Lock()
	for k, b := range r.bindings {
		if b.StickyKey == stickyKey {
			delete(r.bindings, k)
		}
	}
	r.mu.Unlock()
	return nil
}

func (r *mockWarmPoolRouter) ListStickyBindings(_ context.Context) ([]models.RouteBinding, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]models.RouteBinding, 0, len(r.bindings))
	for _, b := range r.bindings {
		out = append(out, b)
	}
	return out, nil
}

func (r *mockWarmPoolRouter) RecordToolTrace(_ context.Context, _ models.ToolTraceEvent) {}

func (r *mockWarmPoolRouter) ListToolTraces(_ context.Context, _ int) ([]models.ToolTraceEvent, error) {
	return nil, nil
}

type mockColabPool struct {
	models.AccountPoolService
	mu       sync.RWMutex
	accounts map[string]*models.Account
	secrets  map[string]string
}

func newMockColabPool(accs ...*models.Account) *mockColabPool {
	p := &mockColabPool{
		accounts: make(map[string]*models.Account),
		secrets:  make(map[string]string),
	}
	for _, a := range accs {
		cp := *a
		p.accounts[a.ID] = &cp
	}
	return p
}

func (p *mockColabPool) ListAccounts(_ context.Context) ([]*models.Account, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*models.Account, 0, len(p.accounts))
	for _, a := range p.accounts {
		cp := *a
		out = append(out, &cp)
	}
	return out, nil
}

func (p *mockColabPool) GetAccount(_ context.Context, idOrEmail string) (*models.Account, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if a, ok := p.accounts[idOrEmail]; ok {
		cp := *a
		return &cp, nil
	}
	return nil, errors.New("account not found")
}

func (p *mockColabPool) AcquireAccessToken(_ context.Context, _ string) (string, string, error) {
	return "mock-oauth-access-token", "", nil
}

func (p *mockColabPool) AcquireProviderSecret(_ context.Context, accountID string) (string, string, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	sec, ok := p.secrets[accountID]
	if !ok {
		return "", "", errors.New("missing secret")
	}
	return sec, "", nil
}

func (p *mockColabPool) MarkGPUEntitlement(_ context.Context, _ string, _ models.AcceleratorType, _ models.GPUEntitlementStatus, _ string, _ time.Duration) error {
	return nil
}

func (p *mockColabPool) MarkAccountHealth(_ context.Context, _ string, _ models.AccountHealth, _ string, _ time.Duration) error {
	return nil
}

func (p *mockColabPool) RecordAccountCUBurn(_ context.Context, _ string, _ float64) error {
	return nil
}

func (p *mockColabPool) GetQuotaSummary(_ context.Context) (*models.QuotaSummary, error) {
	return &models.QuotaSummary{}, nil
}

func (p *mockColabPool) CanScheduleAccount(acc *models.Account, _ models.AcceleratorType) (bool, string) {
	if acc == nil || !acc.Enabled || acc.Guardrails.Paused {
		return false, "disabled or paused"
	}
	return true, "ok"
}

type mockColabBackend struct {
	server             *httptest.Server
	assignCalls        atomic.Int32
	unassignCalls      atomic.Int32
	restartCalls       atomic.Int32
	keepaliveCalls     atomic.Int32
	failUnassign       atomic.Bool
	kernelAlive        atomic.Bool
	endpointSeq        atomic.Int32
	unassignedMu       sync.Mutex
	unassignedTarget   []string
}

func newMockColabBackend(t *testing.T) *mockColabBackend {
	t.Helper()
	b := &mockColabBackend{}
	b.kernelAlive.Store(true)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/tun/m/assign"):
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-assign-tok"}`))
				return
			}
			n := b.assignCalls.Add(1)
			ep := "gpu-g4-s-warm-" + string(rune('a'+n-1))
			resp := map[string]any{
				"endpoint": ep,
				"runtimeProxyInfo": map[string]any{
					"token":            "proxy-cap-token",
					"tokenExpiresInSeconds": 3600,
					"url":              srv.URL,
				},
			}
			raw, _ := json.Marshal(resp)
			_, _ = w.Write(append([]byte(")]}'\n"), raw...))

		case strings.HasPrefix(r.URL.Path, "/tun/m/unassign/"):
			if b.failUnassign.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"transient 503"}`))
				return
			}
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-unassign-tok"}`))
				return
			}
			ep := strings.TrimPrefix(r.URL.Path, "/tun/m/unassign/")
			b.unassignCalls.Add(1)
			b.unassignedMu.Lock()
			b.unassignedTarget = append(b.unassignedTarget, ep)
			b.unassignedMu.Unlock()
			_, _ = w.Write([]byte(")]}'\n{}"))

		case strings.Contains(r.URL.Path, "/keep-alive"):
			b.keepaliveCalls.Add(1)
			_, _ = w.Write([]byte(")]}'\n{}"))

		case r.URL.Path == "/api/kernels" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"id":"kern-warm-1","name":"python3","execution_state":"idle"}`))

		case strings.HasPrefix(r.URL.Path, "/api/kernels/") && strings.HasSuffix(r.URL.Path, "/restart"):
			b.restartCalls.Add(1)
			if !b.kernelAlive.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"id":"kern-warm-1","execution_state":"idle"}`))

		case strings.HasPrefix(r.URL.Path, "/api/kernels") && r.Method == http.MethodGet:
			if !b.kernelAlive.Load() {
				w.WriteHeader(http.StatusGone)
				return
			}
			_, _ = w.Write([]byte(`{"id":"kern-warm-1","execution_state":"idle"}`))

		case strings.HasPrefix(r.URL.Path, "/api/kernels/") && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)

		case r.URL.Path == "/api/sessions" && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"id":"jsess-1","kernel":{"id":"kern-warm-1"}}`))

		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	b.server = srv
	t.Cleanup(func() { srv.Close() })
	return b
}

func TestWarmPool_ScarceG4_ZeroWaitHandoff_And_TenantIsolation(t *testing.T) {
	backend := newMockColabBackend(t)
	acc := &models.Account{
		ID:               "acc_ultra_1",
		Email:            "ultra1@example.com",
		Alias:            "Ultra-1",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Health:           models.HealthHealthy,
		Enabled:          true,
		MaxConcurrentVMs: 3,
	}
	st := newWarmPoolTestStore()
	ctx := context.Background()
	_ = st.SaveAccount(ctx, acc)
	_ = st.SaveAPIKey(ctx, &models.AgentAPIKey{ID: "key-a", Name: "Tenant A", Enabled: true})
	_ = st.SaveAPIKey(ctx, &models.AgentAPIKey{ID: "key-b", Name: "Tenant B", Enabled: true})

	pol := models.DefaultRouterPolicy()
	pol.WarmPoolScarceGPUs = true
	pol.WarmPoolTTLMin = 20

	rtr := newMockWarmPoolRouter(pol, acc)
	poolMock := newMockColabPool(acc)
	eng := NewConcreteEngine(st, poolMock, rtr, &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          backend.server.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })

	// 1. Allocate scarce G4 for tenant "key-a" -> hits AssignRuntime once.
	sess1, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "g4-job-1",
		Accelerator: models.AcceleratorG4,
		APIKeyID:    "key-a",
	})
	if err != nil {
		t.Fatalf("CreateSession(G4) failed: %v", err)
	}
	if backend.assignCalls.Load() != 1 {
		t.Fatalf("expected 1 AssignRuntime call, got %d", backend.assignCalls.Load())
	}

	// 2. StopSession with WarmPoolScarceGPUs=true parks G4 in warm pool (0 UnassignRuntime calls, 1 kernel restart!).
	if err := eng.StopSession(ctx, sess1.ID); err != nil {
		t.Fatalf("StopSession(G4 warm pool) failed: %v", err)
	}
	if backend.unassignCalls.Load() != 0 {
		t.Fatalf("expected 0 UnassignRuntime calls when parking G4 in warm pool, got %d", backend.unassignCalls.Load())
	}
	if backend.restartCalls.Load() != 1 {
		t.Fatalf("expected 1 Jupyter kernel restart to flush VRAM on warm pool release, got %d", backend.restartCalls.Load())
	}

	parked, err := eng.GetSession(ctx, sess1.ID)
	if err != nil || !parked.WarmPoolHeld || parked.WarmPoolUntil == nil || parked.Status != models.SessionIdle {
		t.Fatalf("expected parked warm-pool session, got %+v err=%v", parked, err)
	}

	// 3. STRICT TENANT ISOLATION: tenant "key-b" requesting G4 MUST NOT receive "key-a"'s warm VM!
	sessB, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "g4-tenant-b",
		Accelerator: models.AcceleratorG4,
		APIKeyID:    "key-b",
	})
	if err != nil {
		t.Fatalf("CreateSession(G4, key-b) failed: %v", err)
	}
	if sessB.ID == sess1.ID {
		t.Fatalf("TENANT ISOLATION VIOLATION: key-b received key-a's warm pool session %s!", sess1.ID)
	}
	if backend.assignCalls.Load() != 2 {
		t.Fatalf("expected tenant key-b to trigger fresh AssignRuntime (total=2), got %d", backend.assignCalls.Load())
	}

	// 4. Same tenant "key-a" requesting G4 claims the warm VM in 0ms with ZERO extra AssignRuntime calls!
	sess2, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "g4-job-2",
		Accelerator: models.AcceleratorG4,
		APIKeyID:    "key-a",
	})
	if err != nil {
		t.Fatalf("CreateSession(G4, key-a reuse) failed: %v", err)
	}
	if sess2.ID != sess1.ID {
		t.Fatalf("expected zero-wait warm handoff of session %s, got new session %s", sess1.ID, sess2.ID)
	}
	if sess2.WarmPoolHeld || sess2.WarmPoolUntil != nil {
		t.Fatalf("expected WarmPoolHeld=false and WarmPoolUntil=nil after claim, got %+v", sess2)
	}
	if sess2.WarmPoolReusedCount != 1 {
		t.Fatalf("expected WarmPoolReusedCount==1, got %d", sess2.WarmPoolReusedCount)
	}
	if sess2.Name != "g4-job-2" {
		t.Fatalf("expected session name updated to g4-job-2, got %q", sess2.Name)
	}
	if backend.assignCalls.Load() != 2 {
		t.Fatalf("expected 0 additional AssignRuntime calls on warm handoff (still 2), got %d", backend.assignCalls.Load())
	}

	// 5. ForceDestroySession destroys immediately even when WarmPoolScarceGPUs == true!
	if err := eng.ForceDestroySession(ctx, sess2.ID); err != nil {
		t.Fatalf("ForceDestroySession failed: %v", err)
	}
	if backend.unassignCalls.Load() != 1 {
		t.Fatalf("expected ForceDestroySession to call UnassignRuntime immediately, got %d", backend.unassignCalls.Load())
	}
	destroyed, _ := eng.GetSession(ctx, sess2.ID)
	if destroyed.Status != models.SessionStopped || destroyed.WarmPoolHeld {
		t.Fatalf("expected STOPPED with WarmPoolHeld=false after ForceDestroySession, got %+v", destroyed)
	}
}

func TestWarmPool_TTLExpiryReapsAutomatically_And_Clamping(t *testing.T) {
	origNow := warmPoolNow
	t.Cleanup(func() { warmPoolNow = origNow })

	baseTime := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	var curNow atomic.Value
	curNow.Store(baseTime)
	warmPoolNow = func() time.Time { return curNow.Load().(time.Time) }

	backend := newMockColabBackend(t)
	acc := &models.Account{
		ID:               "acc_ultra_ttl",
		Email:            "ttl@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Health:           models.HealthHealthy,
		Enabled:          true,
	}
	st := newWarmPoolTestStore()
	ctx := context.Background()
	_ = st.SaveAccount(ctx, acc)
	_ = st.SaveAPIKey(ctx, &models.AgentAPIKey{ID: "key-a", Name: "Tenant A", Enabled: true})
	_ = st.SaveAPIKey(ctx, &models.AgentAPIKey{ID: "key-b", Name: "Tenant B", Enabled: true})

	pol := models.DefaultRouterPolicy()
	pol.WarmPoolScarceGPUs = true
	pol.WarmPoolTTLMin = 20

	rtr := newMockWarmPoolRouter(pol, acc)
	eng := NewConcreteEngine(st, newMockColabPool(acc), rtr, &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          backend.server.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })

	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "a100-ttl",
		Accelerator: models.AcceleratorA100,
	})
	if err != nil {
		t.Fatalf("CreateSession(A100) failed: %v", err)
	}

	// Release with below-min TTL (1m) -> clamped up to 5m.
	parked, err := eng.ReleaseToWarmPool(ctx, sess.ID, 1*time.Minute)
	if err != nil {
		t.Fatalf("ReleaseToWarmPool failed: %v", err)
	}
	expectedUntil := baseTime.Add(5 * time.Minute)
	if parked.WarmPoolUntil == nil || !parked.WarmPoolUntil.Equal(expectedUntil) {
		t.Fatalf("expected TTL clamped to 5m (%s), got %v", expectedUntil, parked.WarmPoolUntil)
	}

	// Release with above-max TTL (5h) -> clamped down to 120m.
	parkedMax, err := eng.ReleaseToWarmPool(ctx, sess.ID, 5*time.Hour)
	if err != nil {
		t.Fatalf("ReleaseToWarmPool(5h) failed: %v", err)
	}
	expectedMax := baseTime.Add(120 * time.Minute)
	if parkedMax.WarmPoolUntil == nil || !parkedMax.WarmPoolUntil.Equal(expectedMax) {
		t.Fatalf("expected TTL clamped to 120m (%s), got %v", expectedMax, parkedMax.WarmPoolUntil)
	}

	// Before expiry (baseTime + 60m): watchdog keeps it warm & does NOT call UnassignRuntime!
	curNow.Store(baseTime.Add(60 * time.Minute))
	eng.SweepKeepaliveAndZombiesOnce(ctx, true)
	if backend.unassignCalls.Load() != 0 {
		t.Fatalf("expected 0 UnassignRuntime calls before TTL expiry, got %d", backend.unassignCalls.Load())
	}
	if backend.keepaliveCalls.Load() == 0 {
		t.Fatalf("expected watchdog to keep 15m tunnel keepalive active for warm-pooled session")
	}

	// Past expiry (baseTime + 121m): watchdog MUST automatically reap & call UnassignRuntime!
	curNow.Store(baseTime.Add(121 * time.Minute))
	eng.SweepKeepaliveAndZombiesOnce(ctx, false)
	if backend.unassignCalls.Load() != 1 {
		t.Fatalf("expected watchdog to reap expired warm-pool session via UnassignRuntime, got %d", backend.unassignCalls.Load())
	}
	afterReap, _ := eng.GetSession(ctx, sess.ID)
	if afterReap.Status != models.SessionStopped || afterReap.WarmPoolHeld || afterReap.WarmPoolUntil != nil {
		t.Fatalf("expected STOPPED after TTL expiry reap, got %+v", afterReap)
	}
}

func TestWarmPool_DefaultStopDestroysImmediately_And_NeverParksPaidCloudOrT4(t *testing.T) {
	ctx := context.Background()

	// Part A: Default RouterPolicy (WarmPoolScarceGPUs=false) -> StopSession MUST destroy G4 immediately!
	backend := newMockColabBackend(t)
	colabAcc := &models.Account{
		ID:               "acc_colab_default",
		Email:            "default@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Health:           models.HealthHealthy,
		Enabled:          true,
	}
	st := newTestStore()
	_ = st.SaveAccount(ctx, colabAcc)

	// Verify default policy enables scarce GPU warm pool with 20m TTL out of the box.
	defaultPol := models.DefaultRouterPolicy()
	if !defaultPol.WarmPoolScarceGPUs || defaultPol.WarmPoolTTLMin != 20 {
		t.Fatalf("expected DefaultRouterPolicy to enable WarmPoolScarceGPUs=true with 20m TTL, got %+v", defaultPol)
	}

	// Part A: When WarmPoolScarceGPUs is explicitly disabled -> StopSession MUST destroy G4 immediately!
	disabledPol := defaultPol
	disabledPol.WarmPoolScarceGPUs = false
	engDefault := NewConcreteEngine(st, newMockColabPool(colabAcc), newMockWarmPoolRouter(disabledPol, colabAcc), &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          backend.server.URL,
	})
	t.Cleanup(func() { _ = engDefault.Close() })

	sessG4, err := engDefault.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "g4-default-stop",
		Accelerator: models.AcceleratorG4,
	})
	if err != nil {
		t.Fatalf("CreateSession(G4) failed: %v", err)
	}
	if err := engDefault.StopSession(ctx, sessG4.ID); err != nil {
		t.Fatalf("StopSession(G4 disabled) failed: %v", err)
	}
	if backend.unassignCalls.Load() != 1 {
		t.Fatalf("expected StopSession with WarmPoolScarceGPUs=false to call UnassignRuntime immediately, got %d", backend.unassignCalls.Load())
	}

	// Part B: Even with WarmPoolScarceGPUs=true, T4 is NOT scarce and SSH sessions MUST NOT enter Colab warm pool!
	sshAcc := &models.Account{ID: "acc_ssh_wp", Email: "ssh://root@wp.local:22", Provider: models.ProviderSSH, Enabled: true, Health: models.HealthHealthy}
	_ = st.SaveAccount(ctx, sshAcc)

	poolMock := newMockColabPool(colabAcc, sshAcc)

	enabledPol := models.DefaultRouterPolicy()
	enabledPol.WarmPoolScarceGPUs = true

	engWarm := NewConcreteEngine(st, poolMock, newMockWarmPoolRouter(enabledPol, colabAcc, sshAcc), &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          backend.server.URL,
	})
	t.Cleanup(func() { _ = engWarm.Close() })

	// T4 is ineligible for scarce warm pool -> ReleaseToWarmPool fails, StopSession destroys immediately.
	sessT4, err := engWarm.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "t4-not-scarce",
		Accelerator: models.AcceleratorT4,
	})
	if err != nil {
		t.Fatalf("CreateSession(T4) failed: %v", err)
	}
	if _, err := engWarm.ReleaseToWarmPool(ctx, sessT4.ID, 15*time.Minute); !errors.Is(err, ErrWarmPoolIneligible) {
		t.Fatalf("expected ErrWarmPoolIneligible for T4, got %v", err)
	}
	if err := engWarm.StopSession(ctx, sessT4.ID); err != nil {
		t.Fatalf("StopSession(T4) failed: %v", err)
	}
	if backend.unassignCalls.Load() != 2 {
		t.Fatalf("expected T4 StopSession to unassign immediately (total=2), got %d", backend.unassignCalls.Load())
	}

	// SSH H100 -> ReleaseToWarmPool REFUSES (only Colab flagship GPUs enter warm pool), StopSession stops immediately!
	sshSess := &models.RuntimeSession{
		ID:          "sess_ssh_h100",
		Name:        "ssh-h100",
		AccountID:   sshAcc.ID,
		Provider:    models.ProviderSSH,
		Accelerator: models.AcceleratorH100,
		Status:      models.SessionIdle,
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}
	_ = st.SaveSession(ctx, sshSess)

	if _, err := engWarm.ReleaseToWarmPool(ctx, sshSess.ID, 15*time.Minute); !errors.Is(err, ErrWarmPoolIneligible) {
		t.Fatalf("expected ErrWarmPoolIneligible for SSH H100, got %v", err)
	}
	if err := engWarm.StopSession(ctx, sshSess.ID); err != nil {
		t.Fatalf("StopSession(SSH H100) failed: %v", err)
	}
	stoppedSSH, err := engWarm.GetSession(ctx, sshSess.ID)
	if err != nil || stoppedSSH.Status != models.SessionStopped || stoppedSSH.WarmPoolHeld {
		t.Fatalf("expected SSH StopSession to stop immediately without warm pool hold, got %+v err=%v", stoppedSSH, err)
	}
}

func TestWarmPool_DeadUpstreamEvictedBeforeHandoff(t *testing.T) {
	backend := newMockColabBackend(t)
	acc := &models.Account{
		ID:               "acc_ultra_dead",
		Email:            "dead@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Health:           models.HealthHealthy,
		Enabled:          true,
	}
	st := newWarmPoolTestStore()
	ctx := context.Background()
	_ = st.SaveAccount(ctx, acc)
	_ = st.SaveAPIKey(ctx, &models.AgentAPIKey{ID: "key-a", Name: "Tenant A", Enabled: true})
	_ = st.SaveAPIKey(ctx, &models.AgentAPIKey{ID: "key-b", Name: "Tenant B", Enabled: true})

	pol := models.DefaultRouterPolicy()
	pol.WarmPoolScarceGPUs = true
	eng := NewConcreteEngine(st, newMockColabPool(acc), newMockWarmPoolRouter(pol, acc), &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          backend.server.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })

	sess1, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "h100-orig",
		Accelerator: models.AcceleratorH100,
	})
	if err != nil {
		t.Fatalf("CreateSession(H100) failed: %v", err)
	}
	if _, err := eng.ReleaseToWarmPool(ctx, sess1.ID, 15*time.Minute); err != nil {
		t.Fatalf("ReleaseToWarmPool failed: %v", err)
	}

	// Simulate Google killing the parked VM upstream before next caller claims it.
	backend.kernelAlive.Store(false)

	sess2, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "h100-next",
		Accelerator: models.AcceleratorH100,
	})
	if err != nil {
		t.Fatalf("CreateSession after dead warm VM failed: %v", err)
	}
	if sess2.ID == sess1.ID {
		t.Fatalf("expected dead warm VM %s to be evicted instead of handed off", sess1.ID)
	}
	oldSess, _ := eng.GetSession(ctx, sess1.ID)
	if oldSess.Status != models.SessionLost || oldSess.WarmPoolHeld {
		t.Fatalf("expected dead warm VM marked LOST with WarmPoolHeld=false, got %+v", oldSess)
	}
}

func TestWarmPool_TransientUnassignFailureDrainingRetriesWithoutKeepalive(t *testing.T) {
	origNow := warmPoolNow
	t.Cleanup(func() { warmPoolNow = origNow })

	baseTime := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	var curNow atomic.Value
	curNow.Store(baseTime)
	warmPoolNow = func() time.Time { return curNow.Load().(time.Time) }

	backend := newMockColabBackend(t)
	acc := &models.Account{
		ID:               "acc_ultra_drain",
		Email:            "drain@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Health:           models.HealthHealthy,
		Enabled:          true,
	}
	st := newWarmPoolTestStore()
	ctx := context.Background()
	_ = st.SaveAccount(ctx, acc)

	pol := models.DefaultRouterPolicy()
	pol.WarmPoolScarceGPUs = true
	eng := NewConcreteEngine(st, newMockColabPool(acc), newMockWarmPoolRouter(pol, acc), &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          backend.server.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })

	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "g4-drain-retry",
		Accelerator: models.AcceleratorG4,
	})
	if err != nil {
		t.Fatalf("CreateSession(G4) failed: %v", err)
	}
	if _, err := eng.ReleaseToWarmPool(ctx, sess.ID, 5*time.Minute); err != nil {
		t.Fatalf("ReleaseToWarmPool failed: %v", err)
	}

	// Simulate transient HTTP 503 on UnassignRuntime when warm-pool TTL expires!
	backend.failUnassign.Store(true)
	curNow.Store(baseTime.Add(6 * time.Minute))
	eng.SweepKeepaliveAndZombiesOnce(ctx, true)

	draining, _ := eng.GetSession(ctx, sess.ID)
	if draining.Status != models.SessionDraining || draining.WarmPoolHeld {
		t.Fatalf("expected SessionDraining with WarmPoolHeld=false after transient 503, got %+v", draining)
	}
	if backend.keepaliveCalls.Load() != 0 {
		t.Fatalf("expected 0 keepalive calls while draining, got %d", backend.keepaliveCalls.Load())
	}

	// Second sweep while still 503: STILL sends 0 keepalives!
	eng.SweepKeepaliveAndZombiesOnce(ctx, true)
	if backend.keepaliveCalls.Load() != 0 {
		t.Fatalf("expected 0 keepalive calls on retry sweep of draining session, got %d", backend.keepaliveCalls.Load())
	}

	// Upstream recovers -> next sweep retries ForceDestroySession and converges to STOPPED!
	backend.failUnassign.Store(false)
	eng.SweepKeepaliveAndZombiesOnce(ctx, true)

	finalSess, _ := eng.GetSession(ctx, sess.ID)
	if finalSess.Status != models.SessionStopped || backend.unassignCalls.Load() != 1 {
		t.Fatalf("expected draining session to converge to STOPPED with 1 UnassignRuntime, got status=%s unassigns=%d", finalSess.Status, backend.unassignCalls.Load())
	}
}

func TestWarmPool_APIKeyLimitsAndContributorGuardrailsEnforced(t *testing.T) {
	backend := newMockColabBackend(t)
	acc := &models.Account{
		ID:               "acc_contrib_1",
		Email:            "contrib@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Health:           models.HealthHealthy,
		Enabled:          true,
		Groups:           []string{"prod"},
		PaidCUBalance:    100.0,
		IsContributor:    true,
		Guardrails: models.ContributorGuardrails{
			AllowPaidCUBurn: true,
			MinReserveCU:    10.0,
			AllowedGPUs:     []models.AcceleratorType{models.AcceleratorG4, models.AcceleratorA100},
		},
	}
	st := newWarmPoolTestStore()
	ctx := context.Background()
	_ = st.SaveAccount(ctx, acc)
	keyA := &models.AgentAPIKey{
		ID:               "key-scoped",
		Name:             "Scoped Key",
		Enabled:          true,
		AllowedGPUs:      []models.AcceleratorType{models.AcceleratorG4},
		AllowedGroups:    []string{"prod"},
		MaxBudgetCUTotal: 50.0,
		UsedCUTotal:      5.0,
	}
	_ = st.SaveAPIKey(ctx, keyA)

	pol := models.DefaultRouterPolicy()
	pol.WarmPoolScarceGPUs = true
	poolMock := newMockColabPool(acc)
	eng := NewConcreteEngine(st, poolMock, newMockWarmPoolRouter(pol, acc), &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          backend.server.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })

	sess1, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "g4-scoped-1",
		Accelerator: models.AcceleratorG4,
		APIKeyID:    "key-scoped",
	})
	if err != nil {
		t.Fatalf("CreateSession(G4) failed: %v", err)
	}
	if _, err := eng.ReleaseToWarmPool(ctx, sess1.ID, 20*time.Minute); err != nil {
		t.Fatalf("ReleaseToWarmPool failed: %v", err)
	}

	// 1. Over-budget API key MUST fail closed and NOT claim warm-pool VM!
	overBudget := *keyA
	overBudget.UsedCUTotal = 55.0
	_ = st.SaveAPIKey(ctx, &overBudget)
	if _, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Accelerator: models.AcceleratorG4,
		APIKeyID:    "key-scoped",
	}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "budget") {
		t.Fatalf("expected over-budget API key to fail closed instead of claiming warm VM, got: %v", err)
	}

	// 2. Disabled API key MUST fail closed!
	disabledKey := *keyA
	disabledKey.Enabled = false
	_ = st.SaveAPIKey(ctx, &disabledKey)
	if _, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Accelerator: models.AcceleratorG4,
		APIKeyID:    "key-scoped",
	}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "disabled") {
		t.Fatalf("expected disabled API key to fail closed, got: %v", err)
	}

	// 3. GPU removed from API key AllowedGPUs MUST fail closed when AutoFallback=false,
	// and MUST skip warm G4 (without error) so router AutoFallback can fall back to T4 when AutoFallback=true!
	noG4Key := *keyA
	noG4Key.AllowedGPUs = []models.AcceleratorType{models.AcceleratorT4}
	_ = st.SaveAPIKey(ctx, &noG4Key)
	if _, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Accelerator:  models.AcceleratorG4,
		APIKeyID:     "key-scoped",
		AutoFallback: false,
	}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "not permitted") {
		t.Fatalf("expected API key without G4 permission to fail closed when AutoFallback=false, got: %v", err)
	}
	if claimed, ok, err := eng.tryClaimWarmPoolSession(ctx, models.SessionAllocRequest{
		Accelerator:  models.AcceleratorG4,
		APIKeyID:     "key-scoped",
		AutoFallback: true,
	}, models.AcceleratorG4, "g4-autofb"); err != nil || ok || claimed != nil {
		t.Fatalf("expected AutoFallback=true with AllowedGPUs=[T4] to skip warm G4 without error so router can fall back, got claimed=%v ok=%v err=%v", claimed, ok, err)
	}

	// Restore healthy keyA.
	_ = st.SaveAPIKey(ctx, keyA)

	// 4. Contributor guardrail change (e.g. AllowPaidCUBurn flipped false or MinReserveCU breached) MUST prevent warm-pool handoff!
	restrictedAcc := *acc
	restrictedAcc.Guardrails.AllowPaidCUBurn = false
	poolMock.mu.Lock()
	poolMock.accounts[acc.ID] = &restrictedAcc
	poolMock.mu.Unlock()
	_ = st.SaveAccount(ctx, &restrictedAcc)

	sessFresh, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:            "g4-guardrail-blocked",
		Accelerator:     models.AcceleratorG4,
		APIKeyID:        "key-scoped",
		AccountSelector: "group:prod",
	})
	if err != nil {
		t.Fatalf("CreateSession fallback failed: %v", err)
	}
	if sessFresh.ID == sess1.ID {
		t.Fatalf("expected contributor guardrail (AllowPaidCUBurn=false) to block warm-pool handoff of %s!", sess1.ID)
	}

	// 5. Restore contributor guardrail and confirm `group:prod` and `provider:colab` selectors DO match warm-pool handoff!
	poolMock.mu.Lock()
	poolMock.accounts[acc.ID] = acc
	poolMock.mu.Unlock()
	_ = st.SaveAccount(ctx, acc)

	sessClaimed, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:            "g4-group-selector-claim",
		Accelerator:     models.AcceleratorG4,
		APIKeyID:        "key-scoped",
		AccountSelector: "group:prod",
	})
	if err != nil {
		t.Fatalf("CreateSession(group:prod) failed: %v", err)
	}
	if sessClaimed.ID != sess1.ID || sessClaimed.WarmPoolReusedCount != 1 {
		t.Fatalf("expected warm-pool handoff via group:prod selector of %s, got %+v", sess1.ID, sessClaimed)
	}
}
