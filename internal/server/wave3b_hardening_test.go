package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/colabhive/colabhive/internal/appstore"
	"github.com/colabhive/colabhive/internal/mcp"
	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/pool"
	"github.com/colabhive/colabhive/internal/router"
	"github.com/colabhive/colabhive/internal/store"
)

// wave3bTestServer builds a lightweight control plane (SQLite + pool + router, no runtime engine).
func wave3bTestServer(t *testing.T, cfg Config) (*Server, *pool.Service, models.Store, models.RouterService) {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	hub := newSrvTestHub()
	poolSvc := pool.NewConcreteService(st, hub, pool.Config{MasterSecret: "wave3b-server-test-master"})
	rtr := router.NewServiceWithDirs(st, poolSvc, hub, t.TempDir(), "", "", "linux")
	mcpSrv := mcp.NewServer(poolSvc, nil, rtr, hub)
	if cfg.DataDir == "" {
		cfg.DataDir = t.TempDir()
	}
	if cfg.ArtifactsDir == "" {
		cfg.ArtifactsDir = t.TempDir()
	}
	srv := New(st, poolSvc, nil, rtr, hub, mcpSrv, cfg)
	t.Cleanup(func() { _ = srv.Close() })
	return srv, poolSvc, st, rtr
}

func loopbackRequest(method, target string, body string) *http.Request {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, target, nil)
	}
	req.Host = "127.0.0.1:7860"
	return req
}

// ---------------------------------------------------------------------------
// M-P0-08: workspace wipe error mapping
// ---------------------------------------------------------------------------

func TestWipeEndpointUnsupportedProvider400AndDrainFailure409(t *testing.T) {
	ctx := context.Background()
	const adminTok = "ch_adm_wave3b_wipe_token"
	srv, poolSvc, st, _ := wave3bTestServer(t, Config{Mode: "local", AdminToken: adminTok})
	handler := srv.Handler()

	if err := st.SaveAccount(ctx, &models.Account{ID: "acc_legacy_runpod", Email: "r@example.com", Provider: models.ProviderType("runpod_legacy"), Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAccount(ctx, &models.Account{ID: "acc_colab_busy", Email: "c@example.com", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	var drainCalls atomic.Int32
	var drainShouldFail atomic.Bool
	poolSvc.SetSessionDrainer(func(_ context.Context, id string) error {
		drainCalls.Add(1)
		if drainShouldFail.Load() {
			return fmt.Errorf("session sess_busy on %s refused to stop", id)
		}
		return nil
	})

	doWipe := func(id string) *httptest.ResponseRecorder {
		req := loopbackRequest(http.MethodPost, "/api/v1/accounts/"+id+"/wipe", "")
		req.Header.Set("Authorization", "Bearer "+adminTok)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	// (a) Unsupported provider -> 400, drainer NEVER called.
	rr := doWipe("acc_legacy_runpod")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported provider wipe, got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(strings.ToLower(rr.Body.String()), "unsupported provider") {
		t.Fatalf("expected unsupported provider message, got %s", rr.Body.String())
	}
	if n := drainCalls.Load(); n != 0 {
		t.Fatalf("unsupported provider wipe MUST NOT drain sessions, drainer called %d times", n)
	}

	// (b) Drain failure -> 409 Conflict with the aborted wipe report.
	drainShouldFail.Store(true)
	rr = doWipe("acc_colab_busy")
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 when sessions cannot be drained, got %d: %s", rr.Code, rr.Body.String())
	}
	var payload struct {
		Error  string                     `json:"error"`
		Result *models.ProviderWipeResult `json:"result"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("invalid JSON: %v (%s)", err, rr.Body.String())
	}
	if payload.Result == nil || payload.Result.Success || !strings.Contains(payload.Error, "sess_busy") {
		t.Fatalf("expected failed wipe result carrying the drain error, got %+v", payload)
	}

	// Healthy Colab wipe still succeeds.
	drainShouldFail.Store(false)
	if rr := doWipe("acc_colab_busy"); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for successful Colab wipe, got %d: %s", rr.Code, rr.Body.String())
	}

	if got := mapServiceErrorStatus(fmt.Errorf("op: %w", models.ErrUnsupportedProvider)); got != http.StatusBadRequest {
		t.Fatalf("mapServiceErrorStatus(ErrUnsupportedProvider)=%d, want 400", got)
	}
	if got := mapV12ProviderErrorStatus(fmt.Errorf("%w: x", pool.ErrWorkspaceDrainFailed)); got != http.StatusConflict {
		t.Fatalf("mapV12ProviderErrorStatus(ErrWorkspaceDrainFailed)=%d, want 409", got)
	}
}

// ---------------------------------------------------------------------------
// M-P0-10 / AGY-16 / CLAUDE-01 / XCODEX-02: apps API contract
// ---------------------------------------------------------------------------

type fakeOptionStopper struct {
	gotID   string
	gotOpts models.AppStopOptions
}

func (f *fakeOptionStopper) StopInstance(_ context.Context, id string, opts models.AppStopOptions) (*models.AppInstance, error) {
	f.gotID = id
	f.gotOpts = opts
	return &models.AppInstance{ID: id}, nil
}

func (f *fakeOptionStopper) StopWithOptions(context.Context, string, bool) (*models.AppInstance, error) {
	return nil, errors.New("legacy stop must not be used when StopInstance exists")
}

type fakeLegacyStopper struct {
	inst      *models.AppInstance
	stopped   bool
	gotForce  bool
	getterErr error
}

func (f *fakeLegacyStopper) StopWithOptions(_ context.Context, id string, force bool) (*models.AppInstance, error) {
	f.stopped = true
	f.gotForce = force
	return &models.AppInstance{ID: id}, nil
}

func (f *fakeLegacyStopper) GetInstance(string) (*models.AppInstance, error) {
	return f.inst, f.getterErr
}

type lockedHolderErr struct{ holder string }

func (e *lockedHolderErr) Error() string        { return "session held by " + e.holder }
func (e *lockedHolderErr) LockedHolder() string { return e.holder }

func TestAppsStopOptionsParsingAndDispatch(t *testing.T) {
	ctx := context.Background()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/apps/instances/app_1/stop?force=yes&release_gpu=1&launch_op_id=%20op_42%20", nil)
	opts := parseAppStopOptions(req)
	if !opts.Force || !opts.ReleaseGPU || opts.ExpectedLaunchOpID != "op_42" {
		t.Fatalf("unexpected parsed stop options: %+v", opts)
	}
	if def := parseAppStopOptions(httptest.NewRequest(http.MethodDelete, "/api/v1/apps/instances/app_1?release_gpu=no", nil)); def.Force || def.ReleaseGPU || def.ExpectedLaunchOpID != "" {
		t.Fatalf("expected default stop options, got %+v", def)
	}

	// Option-aware StopInstance is preferred and receives all options.
	opt := &fakeOptionStopper{}
	if _, err := stopAppInstanceWithOptions(ctx, opt, "app_1", opts); err != nil {
		t.Fatalf("StopInstance dispatch: %v", err)
	}
	if opt.gotID != "app_1" || opt.gotOpts != opts {
		t.Fatalf("StopInstance received id=%q opts=%+v, want %+v", opt.gotID, opt.gotOpts, opts)
	}

	// Legacy fallback: launch-op fence refuses a newer launch, honours a matching one.
	legacy := &fakeLegacyStopper{inst: &models.AppInstance{ID: "app_1", LaunchOpID: "op_newer"}}
	_, err := stopAppInstanceWithOptions(ctx, legacy, "app_1", models.AppStopOptions{ExpectedLaunchOpID: "op_42"})
	if !errors.Is(err, errAppLaunchOpMismatch) || legacy.stopped {
		t.Fatalf("expected launch-op mismatch without stopping, got err=%v stopped=%v", err, legacy.stopped)
	}
	if got := mapV11AppsErrorStatus(err); got != http.StatusConflict {
		t.Fatalf("launch-op mismatch must map to 409, got %d", got)
	}
	legacy.inst.LaunchOpID = "op_42"
	if _, err := stopAppInstanceWithOptions(ctx, legacy, "app_1", models.AppStopOptions{Force: true, ExpectedLaunchOpID: "op_42"}); err != nil || !legacy.stopped || !legacy.gotForce {
		t.Fatalf("expected legacy stop with force, got err=%v stopped=%v force=%v", err, legacy.stopped, legacy.gotForce)
	}
	if _, err := stopAppInstanceWithOptions(ctx, struct{}{}, "app_1", opts); err == nil {
		t.Fatalf("expected error when the manager cannot stop instances")
	}
}

func TestAppsErrorStatusTypedMapping(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("launch: %w", models.ErrSessionNotFound), http.StatusNotFound},
		{fmt.Errorf("launch: %w", models.ErrSessionBusy), http.StatusConflict},
		{fmt.Errorf("launch: %w", models.ErrSessionNotReusable), http.StatusConflict},
		{fmt.Errorf("stop: %w", models.ErrSessionLeaseMismatch), http.StatusConflict},
		{fmt.Errorf("launch: %w", models.ErrSessionCleanupPending), http.StatusConflict},
		{fmt.Errorf("launch: %w", &lockedHolderErr{holder: "orca:w2"}), http.StatusConflict},
		{fmt.Errorf("launch: %w", models.ErrUnsupportedProvider), http.StatusBadRequest},
		// Existing sentinel / prefix fallbacks stay intact.
		{errors.New("session sess_1 is exclusively locked by \"x\""), http.StatusConflict},
		{errors.New("invalid template id"), http.StatusBadRequest},
		{errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		if got := mapV11AppsErrorStatus(tc.err); got != tc.want {
			t.Fatalf("mapV11AppsErrorStatus(%v)=%d, want %d", tc.err, got, tc.want)
		}
	}
}

func TestAppsLaunchRejectsSessionIDWithQueueRetryAndStopParsesParams(t *testing.T) {
	srv, _, _, _ := wave3bTestServer(t, Config{Mode: "local"})
	handler := srv.Handler()

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, loopbackRequest(http.MethodPost, "/api/v1/apps/launch",
		`{"template_id":"comfyui","session_id":"sess_grabbed_a100","queue_retry_enabled":true}`))
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "queue_retry_enabled") {
		t.Fatalf("expected 400 for session_id + queue_retry_enabled, got %d: %s", rr.Code, rr.Body.String())
	}

	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/apps/instances/app_missing/stop?release_gpu=true&launch_op_id=op_1"},
		{http.MethodDelete, "/api/v1/apps/instances/app_missing?force=1&release_gpu=yes"},
	} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, loopbackRequest(tc.method, tc.path, ""))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("%s %s: expected 404 for unknown instance, got %d: %s", tc.method, tc.path, rr.Code, rr.Body.String())
		}
	}
}

// ---------------------------------------------------------------------------
// CLAUDE-09: /api/v1/health auth probing is rate-limited symmetrically
// ---------------------------------------------------------------------------

type countingAuthRouter struct {
	models.RouterService
	lookups atomic.Int32
}

func (c *countingAuthRouter) AuthenticateAPIKey(ctx context.Context, raw string) (*models.AgentAPIKey, error) {
	c.lookups.Add(1)
	return c.RouterService.AuthenticateAPIKey(ctx, raw)
}

func TestHealthProbeTokenBruteForceIsRateLimited(t *testing.T) {
	const adminTok = "ch_adm_wave3b_health_token"
	srv, _, _, rtr := wave3bTestServer(t, Config{Mode: "local", AdminToken: adminTok, AuthFailLimitPerMin: 3})
	counting := &countingAuthRouter{RouterService: rtr}
	srv.router = counting
	handler := srv.Handler()

	probe := func(token string) (*http.Request, *httptest.ResponseRecorder) {
		req := loopbackRequest(http.MethodGet, "/api/v1/health?fast=1", "")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return req, rr
	}

	// Anonymous probes: always 200, constant work, never recorded as auth failures.
	var anonReq *http.Request
	for i := 0; i < 10; i++ {
		req, rr := probe("")
		anonReq = req
		if rr.Code != http.StatusOK {
			t.Fatalf("anonymous health probe must stay 200, got %d", rr.Code)
		}
	}
	ip := srv.clientIP(anonReq)
	if srv.authFailLimiter.isExceeded(ip) || counting.lookups.Load() != 0 {
		t.Fatalf("anonymous probes must not consume the auth-failure budget or hit the DB (lookups=%d)", counting.lookups.Load())
	}

	// Invalid ch_sk_ tokens are looked up and recorded until the budget is exhausted ...
	for i := 0; i < 3; i++ {
		if _, rr := probe(fmt.Sprintf("ch_sk_live_bogus_%d", i)); rr.Code != http.StatusOK {
			t.Fatalf("health must stay 200 for invalid tokens, got %d", rr.Code)
		}
	}
	if n := counting.lookups.Load(); n != 3 {
		t.Fatalf("expected 3 DB lookups before lockout, got %d", n)
	}
	if !srv.authFailLimiter.isExceeded(ip) {
		t.Fatalf("invalid health tokens must be recorded as auth failures")
	}

	// ... after which NO further DB lookups happen, while liveness stays 200.
	for i := 0; i < 5; i++ {
		if _, rr := probe("ch_sk_live_bogus_more"); rr.Code != http.StatusOK {
			t.Fatalf("health must stay 200 after lockout, got %d", rr.Code)
		}
	}
	if n := counting.lookups.Load(); n != 3 {
		t.Fatalf("expected no DB lookups once rate-limited, got %d", n)
	}
	// Non-ch_sk garbage tokens are recorded too (no DB work at all).
	req, _ := probe("totally-garbage-token")
	if srv.isCallerAuthenticatedOnHealthProbe(req) {
		t.Fatalf("garbage token must not authenticate")
	}

	// The shared limiter now also locks this IP out of authenticated endpoints.
	lockedReq := loopbackRequest(http.MethodGet, "/api/v1/pool/summary", "")
	lockedReq.Header.Set("Authorization", "Bearer ch_sk_live_bogus_x")
	lockedRR := httptest.NewRecorder()
	handler.ServeHTTP(lockedRR, lockedReq)
	if lockedRR.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on protected endpoint after health brute force, got %d", lockedRR.Code)
	}

	// The valid admin token is never locked out on health.
	adminReq := loopbackRequest(http.MethodGet, "/api/v1/health?fast=1", "")
	adminReq.Header.Set("Authorization", "Bearer "+adminTok)
	if !srv.isCallerAuthenticatedOnHealthProbe(adminReq) {
		t.Fatalf("valid admin token must authenticate on health even while the IP is rate-limited")
	}
}

// ---------------------------------------------------------------------------
// CLAUDE-10: opt-in strict opaque-origin guard on keyless LLM wire routes
// ---------------------------------------------------------------------------

func TestOpaqueOriginLLMGuardStrictModeAndDefaults(t *testing.T) {
	t.Setenv(envBlockOpaqueLLMOrigin, "")
	srv, _, _, _ := wave3bTestServer(t, Config{Mode: "local"})
	handler := srv.Handler()

	send := func(method, origin string) *httptest.ResponseRecorder {
		req := loopbackRequest(method, "/v1/chat/completions", "")
		if method == http.MethodPost {
			req = loopbackRequest(method, "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
		}
		req.Header.Set("Authorization", "Bearer colabhive-local")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		if method == http.MethodOptions {
			req.Header.Set("Access-Control-Request-Method", "POST")
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	// Default: Cherry Studio style `Origin: null` keeps working, with Vary: Origin.
	rr := send(http.MethodOptions, "null")
	if rr.Code == http.StatusForbidden || rr.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("default mode must allow Origin: null preflight, got %d ACAO=%q", rr.Code, rr.Header().Get("Access-Control-Allow-Origin"))
	}
	if !strings.Contains(strings.Join(rr.Header().Values("Vary"), ","), "Origin") {
		t.Fatalf("expected Vary: Origin on the Origin: null branch, got %v", rr.Header().Values("Vary"))
	}
	if rr := send(http.MethodPost, "null"); rr.Code == http.StatusForbidden {
		t.Fatalf("default mode must not 403 Origin: null on /v1/chat/completions")
	}

	// Strict mode: Origin: null is rejected with 403 (preflight + actual request) ...
	srv.SetBlockOpaqueLLMOrigin(true)
	for _, m := range []string{http.MethodOptions, http.MethodPost} {
		rr := send(m, "null")
		if rr.Code != http.StatusForbidden {
			t.Fatalf("strict mode %s: expected 403 for Origin: null, got %d", m, rr.Code)
		}
		if rr.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("strict mode %s: must not emit ACAO for blocked opaque origin", m)
		}
		if !strings.Contains(strings.Join(rr.Header().Values("Vary"), ","), "Origin") {
			t.Fatalf("strict mode %s: expected Vary: Origin on rejection", m)
		}
	}
	// ... while named local desktop origins and origin-less SDK calls keep working.
	for _, origin := range []string{"app://cherry-studio", "http://localhost:3000", ""} {
		if rr := send(http.MethodPost, origin); rr.Code == http.StatusForbidden {
			t.Fatalf("strict mode must still allow origin %q, got 403: %s", origin, rr.Body.String())
		}
	}
	if rr := send(http.MethodPost, "https://evil.example.com"); rr.Code != http.StatusForbidden {
		t.Fatalf("public origins must stay blocked, got %d", rr.Code)
	}

	// Env switch enables strict mode at construction time.
	t.Setenv(envBlockOpaqueLLMOrigin, "1")
	envSrv, _, _, _ := wave3bTestServer(t, Config{Mode: "local"})
	if !envSrv.blockOpaqueLLMOrigin.Load() {
		t.Fatalf("expected %s=1 to enable strict opaque-origin guard", envBlockOpaqueLLMOrigin)
	}

	// Protected mode: Origin: null is never trusted (no keyless/loopback privileges, token still required).
	t.Setenv(envBlockOpaqueLLMOrigin, "")
	protSrv, _, _, _ := wave3bTestServer(t, Config{Mode: "local", AdminToken: "ch_adm_wave3b_origin"})
	if protSrv.isTrustedLLMClientOriginForRequest("null") {
		t.Fatalf("Origin: null must never be trusted when auth is required")
	}
	protReq := loopbackRequest(http.MethodPost, "/v1/chat/completions", `{"model":"m","messages":[]}`)
	protReq.Header.Set("Origin", "null")
	protReq.Header.Set("Authorization", "Bearer colabhive-local")
	protRR := httptest.NewRecorder()
	protSrv.Handler().ServeHTTP(protRR, protReq)
	if protRR.Code != http.StatusUnauthorized {
		t.Fatalf("protected mode must require a real token for Origin: null, got %d", protRR.Code)
	}
}

// ---------------------------------------------------------------------------
// CLAUDE-12: resolved web_dir surfaced in /api/v1/desktop/state
// ---------------------------------------------------------------------------

func TestDesktopStateReportsResolvedWebDir(t *testing.T) {
	webDir := t.TempDir()
	srv, _, _, _ := wave3bTestServer(t, Config{Mode: "local", WebDir: webDir})
	handler := srv.Handler()

	getState := func(h http.Handler) map[string]any {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, loopbackRequest(http.MethodGet, "/api/v1/desktop/state", ""))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/desktop/state: %d %s", rr.Code, rr.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out
	}

	if got, _ := getState(handler)["web_dir"].(string); got != webDir {
		t.Fatalf("expected web_dir=%q without desktop bridge, got %q", webDir, got)
	}
	srv.SetDesktopBridge(func(_ context.Context, _ DesktopActionRequest) (DesktopState, error) {
		return DesktopState{DesktopShell: true, AutoStartEnabled: true}, nil
	})
	state := getState(handler)
	if got, _ := state["web_dir"].(string); got != webDir || state["desktop_shell"] != true || state["autostart"] != true {
		t.Fatalf("expected bridged state to include web_dir=%q, got %+v", webDir, state)
	}

	var roundTrip DesktopState
	raw, _ := json.Marshal(DesktopState{WebDir: "/opt/colabhive/web/dist"})
	if err := json.Unmarshal(raw, &roundTrip); err != nil || roundTrip.WebDir != "/opt/colabhive/web/dist" {
		t.Fatalf("DesktopState web_dir JSON round-trip failed: %v %+v", err, roundTrip)
	}
}

// TestAppstoreManagerSatisfiesOptionAwareStop guards the interface-assertion dispatch: if the real
// *appstore.Manager drifts from StopInstance(ctx, id, models.AppStopOptions), release_gpu / launch_op_id
// would silently fall back to the legacy force-only stop.
func TestAppstoreManagerSatisfiesOptionAwareStop(t *testing.T) {
	if _, ok := any((*appstore.Manager)(nil)).(appInstanceStopper); !ok {
		t.Fatalf("*appstore.Manager must implement StopInstance(ctx, id, models.AppStopOptions)")
	}
}
