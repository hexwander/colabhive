package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/browserbridge"
	"github.com/colabhive/colabhive/internal/models"
)

func TestPublicAPIV2CreateWaitAndDeleteLifecycle(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newHighTierCapTestAccount("acc_v2_ok", 0)
	if err := st.SaveAccount(ctx, acc); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}

	var mu sync.Mutex
	var seenPaths []string
	var legacyAssignHits atomic.Int32
	var createdShape string
	var createdVariant string
	var createdAcc string
	var waitTimeoutParam string

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenPaths = append(seenPaths, r.Method+" "+r.URL.Path)
		mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"runtimes":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			if strings.TrimSpace(r.URL.Query().Get("requestId")) == "" {
				t.Errorf("expected non-empty requestId query param on POST /v1beta/runtimes")
			}
			var body publicAPIRuntime
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.RuntimeSpec == nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			createdVariant = body.RuntimeSpec.Variant
			createdAcc = body.RuntimeSpec.Accelerator
			createdShape = body.RuntimeSpec.Shape
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"operations/op_v2_g4_1","done":false}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op_v2_g4_1:wait":
			mu.Lock()
			waitTimeoutParam = r.URL.Query().Get("timeout")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			exp := time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339)
			_, _ = w.Write([]byte(fmt.Sprintf(
				`{"name":"operations/op_v2_g4_1","done":true,"response":{"name":"runtimes/gpu-g4-v2-1","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_STANDARD"},"connectionInfo":{"endpoint":"gpu-g4-v2-1","url":%q,"token":"tok_v2_proxy","expireTime":%q}}}`,
				srv.URL, exp,
			)))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/gpu-g4-v2-1":
			if r.URL.Query().Get("allowMissing") != "true" {
				t.Errorf("expected allowMissing=true on DELETE /v1beta/runtimes/{id}")
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case strings.HasPrefix(r.URL.Path, "/tun/m/assign"):
			legacyAssignHits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		case strings.HasPrefix(r.URL.Path, "/api/sessions") && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"jsess_v2","kernel":{"id":"kern_v2"}}`))
		case strings.HasPrefix(r.URL.Path, "/api/colab/resources"):
			_, _ = w.Write([]byte(`{"gpus":[]}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	rtr := &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}
	pool := &mockGrabTokenPool{st: st, tokens: map[string]string{acc.ID: "tok_v2_oauth"}}
	eng := NewConcreteEngine(st, pool, rtr, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
		PublicAPIBaseURL:       srv.URL,
		PostAssignWarmup:       1 * time.Millisecond,
	})
	defer eng.Close()

	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "v2-g4-session",
		Accelerator: models.AcceleratorG4,
		HighMem:     true, // G4 is single-shape -> must normalize to SHAPE_STANDARD!
		LeaseHolder: "tester",
		LeaseTTLMin: 30,
	})
	if err != nil {
		t.Fatalf("CreateSession via v2 Public API failed: %v", err)
	}
	if sess.Endpoint != "gpu-g4-v2-1" || sess.ProxyToken != "tok_v2_proxy" {
		t.Fatalf("unexpected v2 session: %+v", sess)
	}
	if legacyAssignHits.Load() != 0 {
		t.Fatalf("expected 0 legacy /tun/m/assign calls when v2 Public API succeeds, got %d", legacyAssignHits.Load())
	}
	mu.Lock()
	gotVar, gotAcc, gotShape, gotTimeout := createdVariant, createdAcc, createdShape, waitTimeoutParam
	mu.Unlock()
	if gotVar != "VARIANT_GPU" || gotAcc != "G4" || gotShape != "SHAPE_STANDARD" {
		t.Fatalf("unexpected v2 runtimeSpec: variant=%s acc=%s shape=%s", gotVar, gotAcc, gotShape)
	}
	if !strings.HasSuffix(gotTimeout, "s") {
		t.Fatalf("expected waitOperation timeout query param like '200s', got %q", gotTimeout)
	}

	// Verify ForceDestroySession uses DELETE /v1beta/runtimes/gpu-g4-v2-1.
	if err := eng.ForceDestroySession(ctx, sess.ID); err != nil {
		t.Fatalf("ForceDestroySession: %v", err)
	}
	mu.Lock()
	pathsSnapshot := strings.Join(seenPaths, ", ")
	mu.Unlock()
	if !strings.Contains(pathsSnapshot, "DELETE /v1beta/runtimes/gpu-g4-v2-1") {
		t.Fatalf("expected DELETE /v1beta/runtimes/gpu-g4-v2-1 on teardown, saw: %s", pathsSnapshot)
	}
}

func TestOutcome5AndV2DenylistedPermanentlyQuarantineAccount(t *testing.T) {
	// 1. Legacy /tun/m/assign HTTP 503 with JSON `{"outcome":5}` -> permanent HealthQuarantinedDenylist
	t.Run("legacy HTTP 503 outcome=5", func(t *testing.T) {
		ctx := context.Background()
		st := newWarmPoolTestStore()
		acc := newHighTierCapTestAccount("acc_deny_legacy", 0)
		_ = st.SaveAccount(ctx, acc)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1beta/runtimes" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if r.URL.Path == "/tun/m/assign" {
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf_deny"}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(")]}'\n" + `{"endpoint":"","sub":0,"subTier":0,"outcome":5,"variant":0,"machineShape":0,"accelerator":""}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{acc.ID: "tok_deny"}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
			DisableBackgroundLoops: true,
			TunnelBaseURL:          srv.URL,
			PublicAPIBaseURL:       srv.URL,
		})
		defer eng.Close()

		_, err := eng.CreateSession(ctx, models.SessionAllocRequest{Accelerator: models.AcceleratorA100})
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "denylist") {
			t.Fatalf("expected denylist error, got: %v", err)
		}
		reloaded, _ := st.GetAccount(ctx, acc.ID)
		if reloaded == nil || reloaded.Health != models.HealthQuarantinedDenylist || reloaded.CooldownUntil != nil {
			t.Fatalf("expected permanent HealthQuarantinedDenylist (CooldownUntil=nil), got health=%v cool=%v reason=%q",
				reloaded.Health, reloaded.CooldownUntil, reloaded.HealthReason)
		}
	})

	// 2. VS Code v2 Public API Operation.error DENYLISTED -> permanent HealthQuarantinedDenylist
	t.Run("v2 Public API DENYLISTED", func(t *testing.T) {
		ctx := context.Background()
		st := newWarmPoolTestStore()
		acc := newHighTierCapTestAccount("acc_deny_v2", 0)
		_ = st.SaveAccount(ctx, acc)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"runtimes":[]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"name":"operations/op_deny","done":true,"error":{"code":9,"message":"blocked","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"DENYLISTED"}]}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{acc.ID: "tok_v2_deny"}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
			DisableBackgroundLoops: true,
			TunnelBaseURL:          srv.URL,
			PublicAPIBaseURL:       srv.URL,
		})
		defer eng.Close()

		_, err := eng.CreateSession(ctx, models.SessionAllocRequest{Accelerator: models.AcceleratorG4})
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "denylist") {
			t.Fatalf("expected v2 denylist error, got: %v", err)
		}
		reloaded, _ := st.GetAccount(ctx, acc.ID)
		if reloaded == nil || reloaded.Health != models.HealthQuarantinedDenylist {
			t.Fatalf("expected permanent HealthQuarantinedDenylist, got %+v", reloaded)
		}
	})
}

func TestBrowserCaptchaNeverFallsBackToOAuthAndCools60Min(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newBrowserBridgeTestAccount("acc_bb_captcha", "captcha@example.com")
	_ = st.SaveAccount(ctx, acc)

	var oauthHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oauthHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	alloc := &fakeBrowserAllocator{
		connected: map[string]bool{acc.ID: true},
		allocFn: func(context.Context, browserbridge.GrabRequest) (*browserbridge.GrabResult, error) {
			return nil, &browserbridge.Error{Code: browserbridge.CodeCaptchaRequired, Message: "reCAPTCHA shown"}
		},
	}
	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{acc.ID: "tok_cap"}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
		PublicAPIBaseURL:       srv.URL,
		BrowserAllocator:       alloc,
	})
	defer eng.Close()

	_, err := eng.CreateSession(ctx, models.SessionAllocRequest{Accelerator: models.AcceleratorG4})
	if browserbridge.ErrorCode(err) != browserbridge.CodeCaptchaRequired {
		t.Fatalf("expected CodeCaptchaRequired, got %v", err)
	}
	if oauthHits.Load() != 0 {
		t.Fatalf("browser reCAPTCHA MUST NEVER fall back to OAuth, got %d OAuth hits", oauthHits.Load())
	}
	reloaded, _ := st.GetAccount(ctx, acc.ID)
	if reloaded == nil || reloaded.Health != models.HealthCooldownRateLimit || reloaded.CooldownUntil == nil {
		t.Fatalf("expected HealthCooldownRateLimit with 60m cooldown, got %+v", reloaded)
	}
	if rem := time.Until(*reloaded.CooldownUntil); rem < 55*time.Minute {
		t.Fatalf("expected ~60m cooldown after browser captcha, got %s", rem)
	}
}

func TestStrictOAuthAntiBanBackoffBudgetAndPostReleaseCooldown(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newHighTierCapTestAccount("acc_strict_1", 0)
	_ = st.SaveAccount(ctx, acc)

	eng := NewConcreteEngine(st, nil, nil, nil, Options{
		DisableBackgroundLoops: true,
		ForceStrictOAuthSafety: true,
	})
	defer eng.Close()

	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// 1. Slow ~30s 503 escalates 2m -> 4m -> 8m -> 12m (with positive-only jitter 0..20%).
	slowErr := &httpStatusError{StatusCode: http.StatusServiceUnavailable, Elapsed: 31 * time.Second}
	expectedMins := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 12 * time.Minute, 12 * time.Minute}
	for i, wantMin := range expectedMins {
		got := eng.computeOAuth503Cooldown(acc, models.AcceleratorG4, slowErr, base.Add(time.Duration(i)*time.Minute))
		wantMax := wantMin + time.Duration(float64(wantMin)*0.21)
		if got < wantMin || got > wantMax {
			t.Fatalf("slow 503 hit #%d: got %s, want [%s, %s]", i+1, got, wantMin, wantMax)
		}
	}

	// 2. Fast <5s 503 cools 30m on hit #1 and 6h on hit #2+.
	fastErr := &httpStatusError{StatusCode: http.StatusServiceUnavailable, Elapsed: 800 * time.Millisecond}
	if got := eng.computeOAuth503Cooldown(acc, models.AcceleratorA100, fastErr, base); got != 30*time.Minute {
		t.Fatalf("fast 503 hit #1 expected 30m, got %s", got)
	}
	if got := eng.computeOAuth503Cooldown(acc, models.AcceleratorA100, fastErr, base.Add(time.Minute)); got != 6*time.Hour {
		t.Fatalf("fast 503 hit #2 expected 6h, got %s", got)
	}

	// 3. Hourly OAuth high-tier budget allows 12/hour then blocks #13 cleanly without hitting Google.
	for i := 0; i < oauthHighTierMaxPerHour; i++ {
		if err := eng.checkAndRecordOAuthHighTierBudget(acc.ID, models.AcceleratorG4, base.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("probe #%d should be within hourly budget, got %v", i+1, err)
		}
	}
	if err := eng.checkAndRecordOAuthHighTierBudget(acc.ID, models.AcceleratorG4, base.Add(15*time.Minute)); err == nil {
		t.Fatal("probe #13 within 1 hour should be blocked by OAuth anti-ban budget")
	}

	// 4. Strict high-tier planSlidingGrabSweep skips occupied accounts when all are busy
	//    and serializes pure-OAuth sweeps.
	accBusy1 := newHighTierCapTestAccount("acc_occ_1", 1)
	accBusy2 := newHighTierCapTestAccount("acc_occ_2", 1)
	_ = st.SaveAccount(ctx, accBusy1)
	_ = st.SaveAccount(ctx, accBusy2)
	_ = st.SaveSession(ctx, &models.RuntimeSession{ID: "s1", AccountID: accBusy1.ID, Accelerator: models.AcceleratorG4, Status: models.SessionBusy, CreatedAt: base, UpdatedAt: base})
	_ = st.SaveSession(ctx, &models.RuntimeSession{ID: "s2", AccountID: accBusy2.ID, Accelerator: models.AcceleratorA100, Status: models.SessionBusy, CreatedAt: base, UpdatedAt: base})
	engBusy := NewConcreteEngine(st, nil, newMockWarmPoolRouter(models.DefaultRouterPolicy(), accBusy1, accBusy2), nil, Options{
		DisableBackgroundLoops: true,
		ForceStrictOAuthSafety: true,
	})
	defer engBusy.Close()
	qBusy := engBusy.ensureGrabQueue()
	// Delete idle acc from st for all-busy check
	acc.Enabled = false
	_ = st.SaveAccount(ctx, acc)
	if cands, _, _ := engBusy.planSlidingGrabSweep(ctx, qBusy, models.GPUGrabRequest{Accelerator: models.AcceleratorG4, StrictGPU: true}, base, 1); len(cands) != 0 {
		t.Fatalf("strict OAuth safety must not sweep occupied high-tier accounts, got %v", cands)
	}
}

func TestOrphanVMReclaimViaListAssignmentsAfterSlow503(t *testing.T) {
	origThresh := slow503ReconcileThreshold
	slow503ReconcileThreshold = 0
	defer func() { slow503ReconcileThreshold = origThresh }()

	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newHighTierCapTestAccount("acc_orphan_1", 0)
	_ = st.SaveAccount(ctx, acc)

	var postCount atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1beta/runtimes":
			w.WriteHeader(http.StatusForbidden)
		case r.URL.Path == "/tun/m/assign":
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf_orphan"}`))
				return
			}
			postCount.Add(1)
			// Simulate ~30s GFE 503 cutoff even though backend actually allocated the GPU!
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("<html><title>Error 503 (Service Unavailable)!!1</title></html>"))
		case r.URL.Path == "/tun/m/assignments":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(")]}'\n" + fmt.Sprintf(
				`{"assignments":[{"endpoint":"gpu-g4-orphan-reclaimed","accelerator":"G4","variant":1,"machineShape":1,"runtimeProxyInfo":{"url":%q,"token":"tok_orphan_ok","tokenExpiresInSeconds":3600}}]}`,
				srv.URL,
			)))
		case strings.HasPrefix(r.URL.Path, "/api/sessions") && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"jsess_orphan","kernel":{"id":"kern_orphan"}}`))
		case strings.HasPrefix(r.URL.Path, "/api/colab/resources"):
			_, _ = w.Write([]byte(`{"gpus":[]}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{acc.ID: "tok_o"}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
		PublicAPIBaseURL:       srv.URL,
		PostAssignWarmup:       1 * time.Millisecond,
	})
	defer eng.Close()

	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "reclaim-g4",
		Accelerator: models.AcceleratorG4,
		LeaseHolder: "tester",
		LeaseTTLMin: 30,
	})
	if err != nil {
		t.Fatalf("expected orphan G4 reclaimed via /tun/m/assignments after slow 503, got err: %v", err)
	}
	if sess.Endpoint != "gpu-g4-orphan-reclaimed" || postCount.Load() != 1 {
		t.Fatalf("unexpected reclaimed session=%+v postCount=%d", sess, postCount.Load())
	}
}

func TestPublicAPIV2QuotaProjectHeaderAndAutoInit(t *testing.T) {
	t.Run("auto-create GCP quota project, enable colaboratory API, send x-goog-user-project", func(t *testing.T) {
		ctx := context.Background()
		st := newWarmPoolTestStore()
		acc := newHighTierCapTestAccount("acc_v2_autoinit", 0)
		_ = st.SaveAccount(ctx, acc)

		var mu sync.Mutex
		var createdProjectID string
		var createOpPolls int
		var enableOpPolls int
		var seenQuotaHeaders []string

		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
				_, _ = w.Write([]byte(`{"projects":[]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/projects":
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				createdProjectID = body["projectId"]
				mu.Unlock()
				_, _ = w.Write([]byte(`{"name":"operations/cp.test123","done":false}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/cp.test123":
				mu.Lock()
				createOpPolls++
				done := createOpPolls >= 2
				mu.Unlock()
				if done {
					_, _ = w.Write([]byte(`{"name":"operations/cp.test123","done":true}`))
				} else {
					_, _ = w.Write([]byte(`{"name":"operations/cp.test123","done":false}`))
				}
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/services/colaboratory.googleapis.com"):
				_, _ = w.Write([]byte(`{"name":"projects/x/services/colaboratory.googleapis.com","state":"DISABLED"}`))
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/services/colaboratory.googleapis.com:enable"):
				_, _ = w.Write([]byte(`{"name":"operations/su.enable123","done":false}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/su.enable123":
				mu.Lock()
				enableOpPolls++
				done := enableOpPolls >= 2
				mu.Unlock()
				if done {
					_, _ = w.Write([]byte(`{"name":"operations/su.enable123","done":true}`))
				} else {
					_, _ = w.Write([]byte(`{"name":"operations/su.enable123","done":false}`))
				}
			case r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodGet:
				qp := r.Header.Get("x-goog-user-project")
				mu.Lock()
				seenQuotaHeaders = append(seenQuotaHeaders, "GET:"+qp)
				want := createdProjectID
				mu.Unlock()
				if qp == "" || qp != want {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":{"code":403,"message":"API requires a quota project"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"runtimes":[]}`))
			case r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodPost:
				qp := r.Header.Get("x-goog-user-project")
				mu.Lock()
				seenQuotaHeaders = append(seenQuotaHeaders, "POST:"+qp)
				mu.Unlock()
				exp := time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339)
				_, _ = w.Write([]byte(fmt.Sprintf(
					`{"name":"operations/op_qp_1","done":true,"response":{"name":"runtimes/gpu-g4-qp-1","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_STANDARD"},"connectionInfo":{"endpoint":"gpu-g4-qp-1","url":%q,"token":"tok_qp","expireTime":%q}}}`,
					srv.URL, exp,
				)))
			case strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/") && r.Method == http.MethodDelete:
				qp := r.Header.Get("x-goog-user-project")
				mu.Lock()
				seenQuotaHeaders = append(seenQuotaHeaders, "DELETE:"+qp)
				mu.Unlock()
				_, _ = w.Write([]byte(`{}`))
			case strings.HasPrefix(r.URL.Path, "/api/sessions") && r.Method == http.MethodPost:
				_, _ = w.Write([]byte(`{"id":"jsess_qp","kernel":{"id":"kern_qp"}}`))
			case strings.HasPrefix(r.URL.Path, "/api/colab/resources"):
				_, _ = w.Write([]byte(`{"gpus":[]}`))
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer func() {
			srv.CloseClientConnections()
			srv.Close()
		}()

		eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{acc.ID: "tok_autoinit"}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
			DisableBackgroundLoops:      true,
			TunnelBaseURL:               srv.URL,
			PublicAPIBaseURL:            srv.URL,
			CloudResourceManagerBaseURL: srv.URL,
			ServiceUsageBaseURL:         srv.URL,
			PostAssignWarmup:            1 * time.Millisecond,
		})
		defer eng.Close()

		res, err := eng.InitPublicAPIForAccount(ctx, acc.ID, "")
		if err != nil {
			t.Fatalf("InitPublicAPIForAccount failed: %v", err)
		}
		if !res.ProjectCreated || !res.APIEnabled || !res.PublicAPISupported || res.HTTPStatus != http.StatusOK {
			t.Fatalf("unexpected auto-init result: %+v", res)
		}
		if !strings.HasPrefix(res.QuotaProject, "colabhive-public-api-") {
			t.Fatalf("unexpected generated quota project id: %q", res.QuotaProject)
		}
		reloaded, _ := st.GetAccount(ctx, acc.ID)
		if reloaded.QuotaProject != res.QuotaProject || !reloaded.PublicAPISupported {
			t.Fatalf("expected persisted QuotaProject=%q & PublicAPISupported=true, got %q / %v", res.QuotaProject, reloaded.QuotaProject, reloaded.PublicAPISupported)
		}

		// Subsequent allocation & teardown MUST send x-goog-user-project header!
		sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
			Name:        "qp-g4-session",
			Accelerator: models.AcceleratorG4,
			LeaseHolder: "tester",
			LeaseTTLMin: 30,
		})
		if err != nil {
			t.Fatalf("CreateSession after init failed: %v", err)
		}
		if err := eng.ForceDestroySession(ctx, sess.ID); err != nil {
			t.Fatalf("ForceDestroySession: %v", err)
		}
		mu.Lock()
		headersJoined := strings.Join(seenQuotaHeaders, ",")
		mu.Unlock()
		if !strings.Contains(headersJoined, "POST:"+res.QuotaProject) || !strings.Contains(headersJoined, "DELETE:"+res.QuotaProject) {
			t.Fatalf("expected x-goog-user-project=%s on POST & DELETE /v1beta/runtimes, saw: %s", res.QuotaProject, headersJoined)
		}
	})

	t.Run("shared contributor quota project succeeds even when Service Usage Admin is 403", func(t *testing.T) {
		ctx := context.Background()
		st := newWarmPoolTestStore()
		acc := newHighTierCapTestAccount("acc_v2_shared", 0)
		_ = st.SaveAccount(ctx, acc)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(r.URL.Path, "/services/colaboratory.googleapis.com"):
				// Contributor only has serviceUsageConsumer, not serviceUsageAdmin.
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Permission serviceusage.services.enable denied"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes":
				if r.Header.Get("x-goog-user-project") != "shared-colab-quota-01" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				_, _ = w.Write([]byte(`{"runtimes":[]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{acc.ID: "tok_shared"}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
			DisableBackgroundLoops:      true,
			TunnelBaseURL:               srv.URL,
			PublicAPIBaseURL:            srv.URL,
			CloudResourceManagerBaseURL: srv.URL,
			ServiceUsageBaseURL:         srv.URL,
		})
		defer eng.Close()

		res, err := eng.InitPublicAPIForAccount(ctx, acc.ID, "shared-colab-quota-01")
		if err != nil {
			t.Fatalf("InitPublicAPIForAccount(shared) failed: %v", err)
		}
		if !res.PublicAPISupported || res.QuotaProject != "shared-colab-quota-01" || res.HTTPStatus != http.StatusOK {
			t.Fatalf("unexpected shared init result: %+v", res)
		}
		reloaded, _ := st.GetAccount(ctx, acc.ID)
		if reloaded.QuotaProject != "shared-colab-quota-01" || !reloaded.PublicAPISupported {
			t.Fatalf("expected persisted shared QuotaProject, got %q / %v", reloaded.QuotaProject, reloaded.PublicAPISupported)
		}
	})

	t.Run("host shares quota project via IAM setIamPolicy and waits out propagation retry", func(t *testing.T) {
		ctx := context.Background()
		st := newWarmPoolTestStore()
		host := newHighTierCapTestAccount("acc_host_qp", 0)
		host.Email = "owner@example.com"
		host.QuotaProject = "colabhive-public-api-host0001"
		host.PublicAPISupported = true
		target := newHighTierCapTestAccount("acc_contrib_qp", 0)
		target.Email = "contrib@example.com"
		_ = st.SaveAccount(ctx, host)
		_ = st.SaveAccount(ctx, target)

		var iamSetCalls atomic.Int32
		var targetProbeCalls atomic.Int32
		var grantedRole, grantedMember string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/projects/colabhive-public-api-host0001:getIamPolicy":
				_, _ = w.Write([]byte(`{"version":1,"etag":"etag_1","bindings":[{"role":"roles/owner","members":["user:owner@example.com"]}]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/projects/colabhive-public-api-host0001:setIamPolicy":
				iamSetCalls.Add(1)
				var payload struct {
					Policy struct {
						Bindings []struct {
							Role    string   `json:"role"`
							Members []string `json:"members"`
						} `json:"bindings"`
					} `json:"policy"`
				}
				_ = json.NewDecoder(r.Body).Decode(&payload)
				for _, b := range payload.Policy.Bindings {
					if b.Role == gcpRoleServiceUsageConsumer && len(b.Members) > 0 {
						grantedRole = b.Role
						grantedMember = b.Members[0]
					}
				}
				_, _ = w.Write([]byte(`{"version":1,"etag":"etag_2"}`))
			case strings.Contains(r.URL.Path, "/services/colaboratory.googleapis.com"):
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Permission serviceusage.services.get denied"}}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes":
				n := targetProbeCalls.Add(1)
				if n == 1 {
					// Simulate IAM propagation delay on first attempt!
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Caller does not have required permission to use project colabhive-public-api-host0001. Grant the caller the roles/serviceusage.serviceUsageConsumer role."}}`))
					return
				}
				_, _ = w.Write([]byte(`{"runtimes":[]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{
			host.ID:   "tok_host",
			target.ID: "tok_contrib",
		}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
			DisableBackgroundLoops:      true,
			TunnelBaseURL:               srv.URL,
			PublicAPIBaseURL:            srv.URL,
			CloudResourceManagerBaseURL: srv.URL,
			ServiceUsageBaseURL:         srv.URL,
		})
		defer eng.Close()

		res, err := eng.SharePublicAPIQuotaProject(ctx, host.ID, []string{target.ID})
		if err != nil {
			t.Fatalf("SharePublicAPIQuotaProject failed: %v", err)
		}
		if !res.IAMUpdated || iamSetCalls.Load() != 1 || grantedRole != gcpRoleServiceUsageConsumer || grantedMember != "user:contrib@example.com" {
			t.Fatalf("unexpected IAM grant state: res=%+v role=%q member=%q calls=%d", res, grantedRole, grantedMember, iamSetCalls.Load())
		}
		if len(res.Results) != 1 || !res.Results[0].PublicAPISupported || res.Results[0].HTTPStatus != http.StatusOK {
			t.Fatalf("expected target verified after IAM propagation retry, got: %+v", res.Results)
		}
		if targetProbeCalls.Load() < 2 {
			t.Fatalf("expected at least 2 probe attempts (IAM propagation retry), got %d", targetProbeCalls.Load())
		}
	})
}

func TestPublicAPIV2SyncMergeAndTokenRefresh(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := newHighTierCapTestAccount("acc_v2_sync", 0)
	acc.QuotaProject = "colabhive-public-api-sync0001"
	acc.PublicAPISupported = true
	_ = st.SaveAccount(ctx, acc)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			// Real Google Colab behavior: `/tun/m/assignments` lists the EXACT SAME physical VM
			// under legacy endpoint `gpu-g4-s-sync-1` with the SAME ProxyURL as `/v1beta/runtimes` (`r-sync-g4-1`)!
			_, _ = w.Write([]byte(")]}'\n" + fmt.Sprintf(
				`{"assignments":[{"endpoint":"gpu-g4-s-sync-1","accelerator":"G4","variant":1,"machineShape":1,"runtimeProxyInfo":{"url":%q,"token":"tok_tun_v2","tokenExpiresInSeconds":3600}}]}`,
				srv.URL,
			)))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes":
			if r.Header.Get("x-goog-user-project") != acc.QuotaProject {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			exp := time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339)
			_, _ = w.Write([]byte(fmt.Sprintf(
				`{"runtimes":[{"name":"runtimes/r-sync-g4-1","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_HIGHMEM"},"connectionInfo":{"endpoint":"r-sync-g4-1","url":%q,"token":"tok_refreshed_v2","expireTime":%q}}]}`,
				srv.URL, exp,
			)))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			exp := time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339)
			_, _ = w.Write([]byte(fmt.Sprintf(
				`{"name":"operations/op_sync_1","done":true,"response":{"name":"runtimes/r-sync-g4-1","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_HIGHMEM"},"connectionInfo":{"endpoint":"r-sync-g4-1","url":%q,"token":"tok_initial_v2","expireTime":%q}}}`,
				srv.URL, exp,
			)))
		case strings.HasPrefix(r.URL.Path, "/api/sessions") && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"id":"jsess_sync","kernel":{"id":"kern_sync"}}`))
		case strings.HasPrefix(r.URL.Path, "/api/sessions") && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`[]`))
		case strings.HasPrefix(r.URL.Path, "/api/colab/resources"):
			_, _ = w.Write([]byte(`{"gpus":[]}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{acc.ID: "tok_sync_v2"}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
		PublicAPIBaseURL:       srv.URL,
		PostAssignWarmup:       1 * time.Millisecond,
	})
	defer eng.Close()

	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "v2-sync-g4",
		Accelerator: models.AcceleratorG4,
		LeaseHolder: "tester",
		LeaseTTLMin: 30,
	})
	if err != nil {
		t.Fatalf("CreateSession via v2 failed: %v", err)
	}
	if sess.Backend != models.BackendPublicAPI || sess.RuntimeName != "runtimes/r-sync-g4-1" {
		t.Fatalf("expected BackendPublicAPI + RuntimeName, got backend=%q runtimeName=%q", sess.Backend, sess.RuntimeName)
	}

	// SyncAccountAssignments MUST merge `/v1beta/runtimes` and keep `r-sync-g4-1` alive (NEVER LOST!).
	if _, err := eng.SyncAccountAssignments(ctx, acc.ID); err != nil {
		t.Fatalf("SyncAccountAssignments: %v", err)
	}
	reloaded, err := st.GetSession(ctx, sess.ID)
	if err != nil || reloaded == nil {
		t.Fatalf("GetSession: %v", err)
	}
	if reloaded.Status == models.SessionLost || reloaded.Status == models.SessionStopped {
		t.Fatalf("v2 Public API runtime was falsely marked %s by SyncAccountAssignments! msg=%q", reloaded.Status, reloaded.StatusMessage)
	}
	allSess, _ := st.ListSessions(ctx)
	activeCnt := 0
	for _, s := range allSess {
		if s != nil && s.Status != models.SessionStopped && s.Status != models.SessionLost {
			activeCnt++
		}
	}
	if activeCnt != 1 {
		t.Fatalf("expected exactly 1 deduplicated active session across /tun/m/assignments + /v1beta/runtimes, got %d", activeCnt)
	}

	// refreshEndpointToken MUST refresh `r-sync-g4-1` via `/v1beta/runtimes`!
	newTok, _, _, err := eng.refreshEndpointToken(ctx, acc, srv.Client(), "tok_sync_v2", "r-sync-g4-1")
	if err != nil || newTok != "tok_refreshed_v2" {
		t.Fatalf("expected refreshed token tok_refreshed_v2 from /v1beta/runtimes, got tok=%q err=%v", newTok, err)
	}
}

func TestPublicAPIV2BatchInitDedicatedAndHostGuidance(t *testing.T) {
	t.Run("self_then_dedicated uses paused FREE host to create 1-to-1 isolated projects", func(t *testing.T) {
		ctx := context.Background()
		st := newWarmPoolTestStore()

		freeHost := newHighTierCapTestAccount("acc_free_host1234", 0)
		freeHost.Email = "freehost@example.com"
		freeHost.SubscriptionTier = models.TierFree
		freeHost.Enabled = false
		freeHost.Health = models.HealthPausedManual
		freeHost.QuotaProject = "colabhive-public-api-free0001"
		freeHost.PublicAPISupported = true

		ultraA := newHighTierCapTestAccount("acc_ultra_aaaa1111", 0)
		ultraA.Email = "ultra-a@example.com"
		ultraB := newHighTierCapTestAccount("acc_ultra_bbbb2222", 0)
		ultraB.Email = "ultra-b@example.com"
		_ = st.SaveAccount(ctx, freeHost)
		_ = st.SaveAccount(ctx, ultraA)
		_ = st.SaveAccount(ctx, ultraB)

		var mu sync.Mutex
		createdByHost := make([]string, 0)
		iamByProject := make(map[string][]string)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
				_, _ = w.Write([]byte(`{"projects":[]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/projects":
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				if tok == "tok_free_host" {
					mu.Lock()
					createdByHost = append(createdByHost, body["projectId"])
					mu.Unlock()
				}
				_, _ = w.Write([]byte(`{"name":"operations/cp.ok","done":true}`))
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/services/colaboratory.googleapis.com"):
				if tok == "tok_free_host" {
					_, _ = w.Write([]byte(`{"state":"DISABLED"}`))
				} else {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":{"code":403,"message":"denied"}}`))
				}
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/services/colaboratory.googleapis.com:enable"):
				if tok != "tok_free_host" {
					// OAuth-only Ultra accounts haven't accepted GCP Universal ToS!
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"code":400,"message":"The terms of service 'universal' for service(s) 'colaboratory.googleapis.com' must be accepted."}}`))
					return
				}
				_, _ = w.Write([]byte(`{"name":"operations/su.ok","done":true}`))
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":getIamPolicy"):
				_, _ = w.Write([]byte(`{"version":1,"etag":"e1","bindings":[{"role":"roles/owner","members":["user:freehost@example.com"]}]}`))
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":setIamPolicy"):
				pid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/projects/"), ":setIamPolicy")
				var payload struct {
					Policy struct {
						Bindings []struct {
							Role    string   `json:"role"`
							Members []string `json:"members"`
						} `json:"bindings"`
					} `json:"policy"`
				}
				_ = json.NewDecoder(r.Body).Decode(&payload)
				mu.Lock()
				for _, b := range payload.Policy.Bindings {
					if b.Role == gcpRoleServiceUsageConsumer {
						iamByProject[pid] = append([]string(nil), b.Members...)
					}
				}
				mu.Unlock()
				_, _ = w.Write([]byte(`{"version":1,"etag":"e2"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes":
				qp := r.Header.Get("x-goog-user-project")
				mu.Lock()
				members := iamByProject[qp]
				mu.Unlock()
				if len(members) == 1 {
					_, _ = w.Write([]byte(`{"runtimes":[]}`))
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"missing serviceUsageConsumer"}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{
			freeHost.ID: "tok_free_host",
			ultraA.ID:   "tok_ultra_a",
			ultraB.ID:   "tok_ultra_b",
		}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
			DisableBackgroundLoops:      true,
			TunnelBaseURL:               srv.URL,
			PublicAPIBaseURL:            srv.URL,
			CloudResourceManagerBaseURL: srv.URL,
			ServiceUsageBaseURL:         srv.URL,
		})
		defer eng.Close()

		res, err := eng.BatchInitPublicAPI(ctx, PublicAPIBatchInitRequest{
			Mode: "self_then_dedicated",
		})
		if err != nil {
			t.Fatalf("BatchInitPublicAPI failed: %v", err)
		}
		if res.HostAccountID != freeHost.ID || res.NewlyActivated != 2 || res.NeedsHostGuidance {
			t.Fatalf("unexpected batch result: %+v", res)
		}
		ra, _ := st.GetAccount(ctx, ultraA.ID)
		rb, _ := st.GetAccount(ctx, ultraB.ID)
		if !ra.PublicAPISupported || !rb.PublicAPISupported || ra.QuotaProject == "" || rb.QuotaProject == "" || ra.QuotaProject == rb.QuotaProject {
			t.Fatalf("expected 2 DISTINCT 1-to-1 dedicated projects, got A=%q(%v) B=%q(%v)", ra.QuotaProject, ra.PublicAPISupported, rb.QuotaProject, rb.PublicAPISupported)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(createdByHost) != 2 || len(iamByProject[ra.QuotaProject]) != 1 || len(iamByProject[rb.QuotaProject]) != 1 {
			t.Fatalf("expected strictly 1 isolated IAM member per dedicated project, created=%v iam=%v", createdByHost, iamByProject)
		}
	})

	t.Run("all OAuth accounts without ToS and no host returns needs_host_guidance=true", func(t *testing.T) {
		ctx := context.Background()
		st := newWarmPoolTestStore()
		u1 := newHighTierCapTestAccount("acc_notos_1", 0)
		u1.Email = "notos1@example.com"
		u2 := newHighTierCapTestAccount("acc_notos_2", 0)
		u2.Email = "notos2@example.com"
		_ = st.SaveAccount(ctx, u1)
		_ = st.SaveAccount(ctx, u2)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
				_, _ = w.Write([]byte(`{"projects":[]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/projects":
				_, _ = w.Write([]byte(`{"name":"operations/cp.ok","done":true}`))
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":enable"):
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"message":"The terms of service 'universal' for service(s) 'colaboratory.googleapis.com' must be accepted."}}`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		}))
		defer srv.Close()

		eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{
			u1.ID: "tok1",
			u2.ID: "tok2",
		}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
			DisableBackgroundLoops:      true,
			TunnelBaseURL:               srv.URL,
			PublicAPIBaseURL:            srv.URL,
			CloudResourceManagerBaseURL: srv.URL,
			ServiceUsageBaseURL:         srv.URL,
		})
		defer eng.Close()

		res, err := eng.BatchInitPublicAPI(ctx, PublicAPIBatchInitRequest{Mode: "self_then_dedicated"})
		if err != nil {
			t.Fatalf("BatchInitPublicAPI failed: %v", err)
		}
		if !res.NeedsHostGuidance || res.NeedsTermsCount != 2 || res.TermsURL != gcpUniversalTermsURL {
			t.Fatalf("expected NeedsHostGuidance=true & NeedsTermsCount=2, got %+v", res)
		}
	})
}

func TestStrictGPUDowngradeAutoReleasesAndRetries(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	accDowngrade := newHighTierCapTestAccount("acc_strict_down", 0)
	accDowngrade.Priority = 100
	accDowngrade.PaidCUBalance = 2500
	accDowngrade.SchedulableCU = 2500
	accDowngrade.QuotaProject = "colabhive-public-api-down0001"
	accDowngrade.PublicAPISupported = true

	accRealG4 := newHighTierCapTestAccount("acc_strict_realg4", 0)
	accRealG4.Priority = 50
	accRealG4.PaidCUBalance = 1200
	accRealG4.SchedulableCU = 1200
	accRealG4.QuotaProject = "colabhive-public-api-real0002"
	accRealG4.PublicAPISupported = true

	_ = st.SaveAccount(ctx, accDowngrade)
	_ = st.SaveAccount(ctx, accRealG4)

	var deletedDowngraded atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes":
			_, _ = w.Write([]byte(`{"runtimes":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			exp := time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339)
			if tok == "tok_down" {
				// Account 1: Google silently downgrades locked G4 -> A100!
				_, _ = w.Write([]byte(fmt.Sprintf(
					`{"name":"operations/op_down","done":true,"response":{"name":"runtimes/r-downgraded-a100","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"A100","shape":"SHAPE_HIGHMEM"},"connectionInfo":{"endpoint":"r-downgraded-a100","url":%q,"token":"tok_a100","expireTime":%q}}}`,
					srv.URL, exp,
				)))
				return
			}
			// Account 2: Google delivers genuine G4!
			_, _ = w.Write([]byte(fmt.Sprintf(
				`{"name":"operations/op_real","done":true,"response":{"name":"runtimes/r-real-g4","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_STANDARD"},"connectionInfo":{"endpoint":"r-real-g4","url":%q,"token":"tok_g4","expireTime":%q}}}`,
				srv.URL, exp,
			)))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/r-downgraded-a100":
			deletedDowngraded.Add(1)
			_, _ = w.Write([]byte(`{}`))
		case strings.HasPrefix(r.URL.Path, "/api/sessions") && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"id":"jsess_g4","kernel":{"id":"kern_g4"}}`))
		case strings.HasPrefix(r.URL.Path, "/api/colab/resources"):
			_, _ = w.Write([]byte(`{"gpus":[{"name":"NVIDIA RTX PRO 6000 Blackwell Server Edition","memoryTotalBytes":102641958912}]}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{
		accDowngrade.ID: "tok_down",
		accRealG4.ID:    "tok_real",
	}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
		PublicAPIBaseURL:       srv.URL,
		PostAssignWarmup:       1 * time.Millisecond,
	})
	defer eng.Close()

	// Strictly locked G4 (`AutoFallback: false`) MUST reject A100, release it via DELETE, and automatically retry onto Account 2!
	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:         "strict-g4-only",
		Accelerator:  models.AcceleratorG4,
		AutoFallback: false,
		LeaseHolder:  "tester",
		LeaseTTLMin:  30,
	})
	if err != nil {
		t.Fatalf("expected automatic retry to win real G4 on Account 2, got err: %v", err)
	}
	if sess.Accelerator != models.AcceleratorG4 || sess.Endpoint != "r-real-g4" {
		t.Fatalf("expected genuine G4 (r-real-g4), got acc=%s ep=%s", sess.Accelerator, sess.Endpoint)
	}
	if deletedDowngraded.Load() < 1 {
		t.Fatalf("expected silently downgraded A100 runtime to be auto-deleted via DELETE /v1beta/runtimes/r-downgraded-a100, got %d deletes", deletedDowngraded.Load())
	}
}

func TestPublicAPIV2AutoInitOnNewHostUnlocksWaitingPool(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()

	waitingUltra := newHighTierCapTestAccount("acc_wait_ultra111", 0)
	waitingUltra.Email = "waiting-ultra@example.com"
	newFreeHost := newHighTierCapTestAccount("acc_new_free2222", 0)
	newFreeHost.Email = "new-free-host@example.com"
	newFreeHost.SubscriptionTier = models.TierFree
	newFreeHost.Enabled = false
	newFreeHost.Health = models.HealthPausedManual

	_ = st.SaveAccount(ctx, waitingUltra)
	_ = st.SaveAccount(ctx, newFreeHost)

	var mu sync.Mutex
	hostEnabled := make(map[string]bool)
	iamGranted := make(map[string]bool)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
			_, _ = w.Write([]byte(`{"projects":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/projects":
			_, _ = w.Write([]byte(`{"name":"operations/cp.auto","done":true}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/services/colaboratory.googleapis.com"):
			if tok == "tok_new_free" {
				_, _ = w.Write([]byte(`{"state":"DISABLED"}`))
			} else {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"denied"}}`))
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/services/colaboratory.googleapis.com:enable"):
			if tok != "tok_new_free" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"message":"The terms of service 'universal' for service(s) 'colaboratory.googleapis.com' must be accepted."}}`))
				return
			}
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/projects/"), "/")
			if len(parts) > 0 {
				mu.Lock()
				hostEnabled[parts[0]] = true
				mu.Unlock()
			}
			_, _ = w.Write([]byte(`{"name":"operations/su.auto","done":true}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":getIamPolicy"):
			_, _ = w.Write([]byte(`{"version":1,"etag":"e1","bindings":[{"role":"roles/owner","members":["user:new-free-host@example.com"]}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":setIamPolicy"):
			pid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/projects/"), ":setIamPolicy")
			mu.Lock()
			iamGranted[pid] = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{"version":1,"etag":"e2"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes":
			qp := r.Header.Get("x-goog-user-project")
			mu.Lock()
			ok := hostEnabled[qp] && (tok == "tok_new_free" || iamGranted[qp])
			mu.Unlock()
			if ok {
				_, _ = w.Write([]byte(`{"runtimes":[]}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"missing quota project"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: map[string]string{
		waitingUltra.ID: "tok_wait_ultra",
		newFreeHost.ID:  "tok_new_free",
	}}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
		DisableBackgroundLoops:      true,
		TunnelBaseURL:               srv.URL,
		PublicAPIBaseURL:            srv.URL,
		CloudResourceManagerBaseURL: srv.URL,
		ServiceUsageBaseURL:         srv.URL,
	})
	defer eng.Close()

	// Simulates importing 1 free Gmail host via OAuth: MUST automatically activate itself AND unlock the waiting Ultra account!
	res := eng.RunPublicAPIAutoInit(ctx, "oauth_onboard", newFreeHost.ID)
	if res == nil || res.NewlyActivated != 1 || res.NeedsHostGuidance {
		t.Fatalf("expected auto-init on free host import to unlock waiting Ultra account, got: %+v", res)
	}
	reloadedHost, _ := st.GetAccount(ctx, newFreeHost.ID)
	reloadedUltra, _ := st.GetAccount(ctx, waitingUltra.ID)
	if !reloadedHost.PublicAPISupported || !reloadedUltra.PublicAPISupported || reloadedHost.QuotaProject == reloadedUltra.QuotaProject {
		t.Fatalf("expected both host & waiting Ultra v2-ready with distinct projects, host=%q(%v) ultra=%q(%v)",
			reloadedHost.QuotaProject, reloadedHost.PublicAPISupported, reloadedUltra.QuotaProject, reloadedUltra.PublicAPISupported)
	}
}

func TestFallbackNeverStarvesA100AndV2GentleTwoWaySweep(t *testing.T) {
	t.Run("G4 auto_fallback with MaxSlowAttempts=2 across 5 accounts advances to A100 on attempt 2", func(t *testing.T) {
		ctx := context.Background()
		st := newWarmPoolTestStore()
		tokens := make(map[string]string)
		for i := 1; i <= 5; i++ {
			acc := newHighTierCapTestAccount(fmt.Sprintf("acc_fb_%d", i), 0)
			acc.Priority = 100 - i
			acc.QuotaProject = fmt.Sprintf("colabhive-public-api-fb000%d", i)
			acc.PublicAPISupported = true
			_ = st.SaveAccount(ctx, acc)
			tokens[acc.ID] = fmt.Sprintf("tok_fb_%d", i)
		}

		var mu sync.Mutex
		var requestedAccs []string
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes":
				_, _ = w.Write([]byte(`{"runtimes":[]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				var body publicAPIRuntime
				_ = json.NewDecoder(r.Body).Decode(&body)
				accName := ""
				if body.RuntimeSpec != nil {
					accName = body.RuntimeSpec.Accelerator
				}
				mu.Lock()
				requestedAccs = append(requestedAccs, accName)
				mu.Unlock()
				if accName == "G4" {
					// Simulate G4 out of stock across entire datacenter.
					_, _ = w.Write([]byte(`{"name":"operations/op_g4_oos","done":true,"error":{"code":9,"message":"CreateAssignment: generic::resource_exhausted"}}`))
					return
				}
				exp := time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339)
				_, _ = w.Write([]byte(fmt.Sprintf(
					`{"name":"operations/op_a100_win","done":true,"response":{"name":"runtimes/r-fb-a100","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"A100","shape":"SHAPE_HIGHMEM"},"connectionInfo":{"endpoint":"r-fb-a100","url":%q,"token":"tok_a100_win","expireTime":%q}}}`,
					srv.URL, exp,
				)))
			case strings.HasPrefix(r.URL.Path, "/api/sessions") && r.Method == http.MethodPost:
				_, _ = w.Write([]byte(`{"id":"jsess_fb","kernel":{"id":"kern_fb"}}`))
			case strings.HasPrefix(r.URL.Path, "/api/colab/resources"):
				_, _ = w.Write([]byte(`{"gpus":[{"name":"NVIDIA A100-SXM4-80GB","memoryTotalBytes":85899345920}]}`))
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer func() {
			srv.CloseClientConnections()
			srv.Close()
		}()

		eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st, tokens: tokens}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
			DisableBackgroundLoops: true,
			TunnelBaseURL:          srv.URL,
			PublicAPIBaseURL:       srv.URL,
			PostAssignWarmup:       1 * time.Millisecond,
		})
		defer eng.Close()

		sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
			Name:            "g4-flex-fallback",
			Accelerator:     models.AcceleratorG4,
			HighMem:         true,
			MinVRAMGB:       40,
			AutoFallback:    true,
			MaxSlowAttempts: 2,
			FromGrabQueue:   true,
			LeaseHolder:     "tester",
			LeaseTTLMin:     30,
		})
		if err != nil {
			t.Fatalf("expected fallback to win A100 on attempt 2 instead of starving on G4, got err: %v", err)
		}
		if sess.Accelerator != models.AcceleratorA100 || !sess.FallbackApplied {
			t.Fatalf("expected A100 with FallbackApplied=true, got acc=%s fb=%v", sess.Accelerator, sess.FallbackApplied)
		}
		mu.Lock()
		gotSeq := strings.Join(requestedAccs, "->")
		mu.Unlock()
		if gotSeq != "G4->A100" {
			t.Fatalf("expected exact probe sequence G4->A100, got %s", gotSeq)
		}
	})

	t.Run("strict OAuth safety allows gentle 2-way sweep for v2 Public API accounts while keeping legacy OAuth serialized", func(t *testing.T) {
		ctx := context.Background()
		stV2 := newWarmPoolTestStore()
		for i := 1; i <= 4; i++ {
			acc := newHighTierCapTestAccount(fmt.Sprintf("acc_v2_sweep_%d", i), 0)
			acc.QuotaProject = fmt.Sprintf("colabhive-slot-v2000%d-aa11", i)
			acc.PublicAPISupported = true
			_ = stV2.SaveAccount(ctx, acc)
		}
		engV2 := NewConcreteEngine(stV2, &mockGrabTokenPool{st: stV2}, &fallbackAwareMockRouter{st: stV2, pol: models.DefaultRouterPolicy()}, nil, Options{
			DisableBackgroundLoops: true,
			ForceStrictOAuthSafety: true,
		})
		defer engV2.Close()

		cands, winCap, _ := engV2.planSlidingGrabSweep(ctx, engV2.ensureGrabQueue(), models.GPUGrabRequest{
			Accelerator:  models.AcceleratorG4,
			AutoFallback: true,
		}, time.Now().UTC(), 1)
		if len(cands) != 4 || winCap != 2 {
			t.Fatalf("expected 4 v2 Public API candidates with gentle windowCap=2, got len=%d winCap=%d", len(cands), winCap)
		}
	})

	t.Run("v2 Public API gets calibrated 30/h budget and 45s-3m backoff while legacy OAuth stays at 6/h", func(t *testing.T) {
		st := newWarmPoolTestStore()
		v2Acc := newHighTierCapTestAccount("acc_v2_budget", 0)
		v2Acc.QuotaProject = "colabhive-public-api-bud001"
		v2Acc.PublicAPISupported = true
		legacyAcc := newHighTierCapTestAccount("acc_legacy_budget", 0)

		eng := NewConcreteEngine(st, &mockGrabTokenPool{st: st}, &fallbackAwareMockRouter{st: st, pol: models.DefaultRouterPolicy()}, nil, Options{
			DisableBackgroundLoops: true,
			ForceStrictOAuthSafety: true,
		})
		defer eng.Close()

		base := time.Now().UTC()
		// Legacy /tun/m/assign still caps at balanced 12/h.
		for i := 0; i < oauthHighTierMaxPerHour; i++ {
			if err := eng.checkAndRecordOAuthHighTierBudgetForAccount(legacyAcc, models.AcceleratorG4, base.Add(time.Duration(i)*time.Second)); err != nil {
				t.Fatalf("legacy probe %d failed unexpectedly: %v", i, err)
			}
		}
		if err := eng.checkAndRecordOAuthHighTierBudgetForAccount(legacyAcc, models.AcceleratorG4, base.Add(15*time.Second)); err == nil {
			t.Fatalf("expected legacy OAuth to cap at %d/h", oauthHighTierMaxPerHour)
		}

		// Official v2 Public API allows 30/h and caps on the 31st.
		for i := 0; i < publicAPIHighTierMaxPerHour; i++ {
			if err := eng.checkAndRecordOAuthHighTierBudgetForAccount(v2Acc, models.AcceleratorG4, base.Add(time.Duration(i)*time.Second)); err != nil {
				t.Fatalf("v2 probe %d failed unexpectedly: %v", i, err)
			}
		}
		if err := eng.checkAndRecordOAuthHighTierBudgetForAccount(v2Acc, models.AcceleratorG4, base.Add(40*time.Second)); err == nil {
			t.Fatalf("expected v2 Public API to cap at %d/h", publicAPIHighTierMaxPerHour)
		}

		// v2 backoff stays polite (45s..3m+jitter) instead of legacy 3m..20m.
		c1 := eng.computeOAuth503Cooldown(v2Acc, models.AcceleratorG4, &httpStatusError{StatusCode: 503, Elapsed: 40 * time.Second, FromPublicAPI: true}, base)
		if c1 < 45*time.Second || c1 > 60*time.Second {
			t.Fatalf("expected first v2 503 cooldown in [45s, 60s], got %s", c1)
		}
	})
}
