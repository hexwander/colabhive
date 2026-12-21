package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

type grabberMockRuntime struct {
	models.RuntimeEngine

	mu               sync.Mutex
	createReqs       []models.SessionAllocRequest
	createHandler    func(ctx context.Context, attempt int, req models.SessionAllocRequest) (*models.RuntimeSession, error)
	sessions         map[string]*models.RuntimeSession
	execHandler      func(ctx context.Context, req models.KernelExecRequest) (*models.KernelExecResult, error)
	stopHandler      func(ctx context.Context, idOrName string) error
	forceStopHandler func(ctx context.Context, idOrName string) error
	stopCalls        []string
	forceStopCalls   []string
}

func (m *grabberMockRuntime) StopSession(ctx context.Context, idOrName string) error {
	m.mu.Lock()
	m.stopCalls = append(m.stopCalls, idOrName)
	h := m.stopHandler
	m.mu.Unlock()
	if h != nil {
		return h(ctx, idOrName)
	}
	return nil
}

func (m *grabberMockRuntime) ForceDestroySession(ctx context.Context, idOrName string) error {
	m.mu.Lock()
	m.forceStopCalls = append(m.forceStopCalls, idOrName)
	h := m.forceStopHandler
	m.mu.Unlock()
	if h != nil {
		return h(ctx, idOrName)
	}
	return nil
}

func newGrabberMockRuntime() *grabberMockRuntime {
	return &grabberMockRuntime{
		sessions: make(map[string]*models.RuntimeSession),
	}
}

func (m *grabberMockRuntime) CreateSession(ctx context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
	m.mu.Lock()
	m.createReqs = append(m.createReqs, req)
	attempt := len(m.createReqs)
	h := m.createHandler
	m.mu.Unlock()

	var sess *models.RuntimeSession
	var err error
	if h != nil {
		sess, err = h(ctx, attempt, req)
	} else {
		sess = &models.RuntimeSession{
			ID:                   fmt.Sprintf("sess_mock_%d", attempt),
			Name:                 firstStr(req.Name, fmt.Sprintf("mock-%d", attempt)),
			AccountID:            "acc_1",
			AccountEmail:         "ultra1@example.com",
			Endpoint:             "gpu-g4-s-mock",
			Variant:              models.VariantGPU,
			RequestedAccelerator: req.Accelerator,
			Accelerator:          req.Accelerator,
			Shape:                models.ShapeHighRAM,
			Status:               models.SessionIdle,
			BurnRateCUHr:         9.66,
			Provider:             req.Provider,
			GPUIndices:           append([]int(nil), req.GPUIndices...),
		}
	}
	if err == nil && sess != nil {
		m.mu.Lock()
		cp := *sess
		m.sessions[sess.ID] = &cp
		m.mu.Unlock()
	}
	return sess, err
}

func (m *grabberMockRuntime) GetSession(_ context.Context, idOrName string) (*models.RuntimeSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[idOrName]; ok {
		cp := *s
		return &cp, nil
	}
	for _, s := range m.sessions {
		if s.Name == idOrName {
			cp := *s
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", models.ErrSessionNotFound, idOrName)
}

func (m *grabberMockRuntime) ListSessions(_ context.Context, _ models.SessionFilter) ([]*models.RuntimeSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*models.RuntimeSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		cp := *s
		out = append(out, &cp)
	}
	return out, nil
}

func (m *grabberMockRuntime) ExecuteCode(ctx context.Context, req models.KernelExecRequest) (*models.KernelExecResult, error) {
	if m.execHandler != nil {
		return m.execHandler(ctx, req)
	}
	return &models.KernelExecResult{
		Session:        req.SessionID,
		ExecutionID:    "exec_1",
		ExecutionCount: 1,
		Status:         "ok",
		Stdout:         "hello gpu\n",
		DurationMs:     12,
	}, nil
}

func (m *grabberMockRuntime) recordedRequests() []models.SessionAllocRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]models.SessionAllocRequest, len(m.createReqs))
	copy(out, m.createReqs)
	return out
}

type mockWaitlistPool struct {
	models.AccountPoolService
	mu         sync.Mutex
	accounts   []*models.Account
	resetCalls []string
}

func (p *mockWaitlistPool) ListAccounts(_ context.Context) ([]*models.Account, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*models.Account, len(p.accounts))
	for i, a := range p.accounts {
		cp := *a
		out[i] = &cp
	}
	return out, nil
}

func (p *mockWaitlistPool) CanScheduleAccount(acc *models.Account, requested models.AcceleratorType) (bool, string) {
	if ent, ok := acc.GPUEntitlements[requested]; ok && ent.Status == models.EntitlementCooldown {
		return false, "cooldown"
	}
	return true, "ok"
}

func (p *mockWaitlistPool) ResetTransientCooldowns(_ context.Context, accountID string) (*models.Account, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resetCalls = append(p.resetCalls, accountID)
	for _, a := range p.accounts {
		if a.ID == accountID {
			for gpu, ent := range a.GPUEntitlements {
				if ent.Status == models.EntitlementCooldown {
					ent.Status = models.EntitlementAvailable
					ent.CooldownUntil = nil
					a.GPUEntitlements[gpu] = ent
				}
			}
			cp := *a
			return &cp, nil
		}
	}
	return nil, errors.New("not found")
}

func TestMCPGrabberToolSchemasAndDescriptions(t *testing.T) {
	srv := NewServer(nil, newGrabberMockRuntime(), nil, nil)
	toolByName := make(map[string]ToolDefinition)
	for _, td := range srv.Tools() {
		toolByName[td.Name] = td
	}

	requiredParams := []string{
		"strict_gpu",
		"auto_fallback",
		"waitlist_timeout_sec",
		"provider",
		"gpu_count",
		"gpu_indices",
		"max_price_usd_hr",
		"allow_external_fallback",
	}

	for _, name := range []string{"create_runtime", "colab_session_create", "execute_code", "colab_exec"} {
		td, ok := toolByName[name]
		if !ok {
			t.Fatalf("missing tool %q", name)
		}
		props, _ := td.InputSchema["properties"].(map[string]any)
		for _, param := range requiredParams {
			if _, has := props[param]; !has {
				t.Fatalf("tool %q missing schema property %q", name, param)
			}
		}
		for _, hint := range []string{"strict_gpu", "waitlist_timeout_sec", "allow_external_fallback", "ssh"} {
			if !strings.Contains(td.Description, hint) {
				t.Fatalf("tool %q description missing guidance for %q: %s", name, hint, td.Description)
			}
		}
	}
}

func TestMCPStrictFlagshipGPUDefaultPreventsSilentDowngrade(t *testing.T) {
	ctx := context.Background()
	cctx := callContext{stickyKey: "sk-strict", clientName: "claude-code", transport: models.TransportMCPHTTP}

	for _, tc := range []struct {
		name             string
		tool             string
		args             map[string]any
		wantAutoFallback bool
		wantAccel        models.AcceleratorType
	}{
		{
			name:             "create_runtime explicit G4 defaults browser auto_fallback=true (G4 -> A100)",
			tool:             "create_runtime",
			args:             map[string]any{"gpu": "G4"},
			wantAutoFallback: true,
			wantAccel:        models.AcceleratorG4,
		},
		{
			name:             "create_runtime explicit H100 defaults strict",
			tool:             "create_runtime",
			args:             map[string]any{"gpu": "H100"},
			wantAutoFallback: false,
			wantAccel:        models.AcceleratorH100,
		},
		{
			name:             "colab_session_create explicit A100 defaults strict",
			tool:             "colab_session_create",
			args:             map[string]any{"session": "train-a100", "gpu": "A100"},
			wantAutoFallback: false,
			wantAccel:        models.AcceleratorA100,
		},
		{
			name:             "execute_code explicit G4 defaults browser auto_fallback=true",
			tool:             "execute_code",
			args:             map[string]any{"code": "print(1)", "gpu": "G4"},
			wantAutoFallback: true,
			wantAccel:        models.AcceleratorG4,
		},
		{
			name:             "colab_exec explicit G4 defaults browser auto_fallback=true",
			tool:             "colab_exec",
			args:             map[string]any{"session": "new-g4", "code": "print(1)", "gpu": "G4"},
			wantAutoFallback: true,
			wantAccel:        models.AcceleratorG4,
		},
		{
			name:             "create_runtime empty gpu defaults auto_fallback=true",
			tool:             "create_runtime",
			args:             map[string]any{},
			wantAutoFallback: true,
			wantAccel:        models.AcceleratorG4,
		},
		{
			name:             "create_runtime explicit G4 with auto_fallback=true opts in",
			tool:             "create_runtime",
			args:             map[string]any{"gpu": "G4", "auto_fallback": true},
			wantAutoFallback: true,
			wantAccel:        models.AcceleratorG4,
		},
		{
			name:             "create_runtime explicit G4 with strict_gpu=false allows fallback",
			tool:             "create_runtime",
			args:             map[string]any{"gpu": "G4", "strict_gpu": false},
			wantAutoFallback: true,
			wantAccel:        models.AcceleratorG4,
		},
		{
			name:             "create_runtime strict_gpu=true overrides auto_fallback=true",
			tool:             "create_runtime",
			args:             map[string]any{"gpu": "G4", "strict_gpu": true, "auto_fallback": true},
			wantAutoFallback: false,
			wantAccel:        models.AcceleratorG4,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := newGrabberMockRuntime()
			srv := NewServer(nil, rt, nil, nil)
			handler := srv.toolMap[tc.tool]
			res, _, err := handler(ctx, cctx, tc.args)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res == nil || res.IsError {
				t.Fatalf("unexpected error tool result: %+v", res)
			}
			reqs := rt.recordedRequests()
			if len(reqs) != 1 {
				t.Fatalf("expected 1 CreateSession call, got %d", len(reqs))
			}
			if reqs[0].Accelerator != tc.wantAccel {
				t.Fatalf("expected Accelerator=%s, got %s", tc.wantAccel, reqs[0].Accelerator)
			}
			if reqs[0].AutoFallback != tc.wantAutoFallback {
				t.Fatalf("expected AutoFallback=%v, got %v", tc.wantAutoFallback, reqs[0].AutoFallback)
			}
		})
	}
}

func TestMCPGrabGPUExplicitG4DefaultsBrowserAutoFallback(t *testing.T) {
	ctx := context.Background()
	cctx := callContext{stickyKey: "sk-g4-fb", clientName: "claude-code", transport: models.TransportMCPHTTP}

	for _, tc := range []struct {
		name             string
		args             map[string]any
		wantAutoFallback bool
		wantStrict       bool
	}{
		{
			name:             "G4 default opts into browser G4->A100 fallback",
			args:             map[string]any{"gpu": "G4"},
			wantAutoFallback: true,
			wantStrict:       false,
		},
		{
			name:             "G4 explicit strict_gpu=true stays strict",
			args:             map[string]any{"gpu": "G4", "strict_gpu": true},
			wantAutoFallback: false,
			wantStrict:       true,
		},
		{
			name:             "G4 explicit auto_fallback=false stays strict",
			args:             map[string]any{"gpu": "G4", "auto_fallback": false},
			wantAutoFallback: false,
			wantStrict:       true,
		},
		{
			name:             "H100 default remains strict",
			args:             map[string]any{"gpu": "H100"},
			wantAutoFallback: false,
			wantStrict:       true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var captured []models.GPUGrabRequest
			rt := &grabberAndQueueMockRuntime{
				grabberMockRuntime: newGrabberMockRuntime(),
				submitFn: func(_ context.Context, req models.GPUGrabRequest) (*models.GPUGrabTicket, bool, error) {
					captured = append(captured, req)
					return &models.GPUGrabTicket{ID: "grab_g4", Accelerator: req.Accelerator, Status: models.GrabTicketQueued, MaxWaitMin: 30}, false, nil
				},
			}
			srv := NewServer(nil, rt, nil, nil)
			res, _, err := srv.toolGrabGPU(ctx, cctx, tc.args)
			if err != nil || res == nil || res.IsError {
				t.Fatalf("unexpected toolGrabGPU result: res=%+v err=%v", res, err)
			}
			if len(captured) != 1 {
				t.Fatalf("expected 1 SubmitGPUGrab call, got %d", len(captured))
			}
			if captured[0].AutoFallback != tc.wantAutoFallback || captured[0].StrictGPU != tc.wantStrict {
				t.Fatalf("expected AutoFallback=%v StrictGPU=%v, got %+v", tc.wantAutoFallback, tc.wantStrict, captured[0])
			}
		})
	}
}

func TestMCPPoliteWaitlistRetryRotationAndImmediateCancel(t *testing.T) {
	origInterval := mcpWaitlistRetryInterval
	mcpWaitlistRetryInterval = 2 * time.Millisecond
	t.Cleanup(func() { mcpWaitlistRetryInterval = origInterval })

	// 1. Transient HTTP 503 on attempt 1 -> polite retry rotates cooled accounts -> succeeds on attempt 2!
	t.Run("transient 503 succeeds on retry with account cooldown rotation", func(t *testing.T) {
		until := time.Now().Add(90 * time.Second)
		mockPool := &mockWaitlistPool{
			accounts: []*models.Account{
				{
					ID:       "acc_a",
					Enabled:  true,
					Provider: models.ProviderColab,
					GPUEntitlements: map[models.AcceleratorType]models.GPUEntitlement{
						models.AcceleratorG4: {Status: models.EntitlementCooldown, CooldownUntil: &until},
					},
				},
				{
					ID:       "acc_b",
					Enabled:  true,
					Provider: models.ProviderColab,
					GPUEntitlements: map[models.AcceleratorType]models.GPUEntitlement{
						models.AcceleratorG4: {Status: models.EntitlementCooldown, CooldownUntil: &until},
					},
				},
			},
		}
		rt := newGrabberMockRuntime()
		rt.createHandler = func(_ context.Context, attempt int, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
			if attempt == 1 {
				return nil, errors.New("no eligible pooled account available (prior attempt: HTTP 503 transient capacity/backend error)")
			}
			return &models.RuntimeSession{
				ID:                   "sess_g4_ok",
				Name:                 "g4-retry-ok",
				AccountID:            "acc_a",
				AccountEmail:         "ultra1@example.com",
				RequestedAccelerator: models.AcceleratorG4,
				Accelerator:          models.AcceleratorG4,
				Status:               models.SessionIdle,
				Provider:             models.ProviderColab,
			}, nil
		}

		srv := NewServer(mockPool, rt, nil, nil)
		start := time.Now()
		res, _, err := srv.toolCreateRuntime(context.Background(), callContext{clientName: "codex"}, map[string]any{
			"gpu": "G4",
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("expected waitlist retry to succeed on attempt 2, got err=%v", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("waitlist retry took unexpectedly long in test: %v", elapsed)
		}
		reqs := rt.recordedRequests()
		if len(reqs) != 2 {
			t.Fatalf("expected 2 CreateSession attempts, got %d", len(reqs))
		}
		if reqs[1].Strategy != models.StrategyRoundRobin {
			t.Fatalf("expected retry attempt to rotate strategy=round-robin when unspecified, got %s", reqs[1].Strategy)
		}
		if len(mockPool.resetCalls) != 1 || mockPool.resetCalls[0] != "acc_a" {
			t.Fatalf("expected waitlist to rotate ResetTransientCooldowns on acc_a, got %v", mockPool.resetCalls)
		}
		sc, _ := res.StructuredContent.(map[string]any)
		if sc["waitlist_attempts"] != 2 {
			t.Fatalf("expected waitlist_attempts=2, got %+v", sc["waitlist_attempts"])
		}
		if sc["was_downgraded"] != false {
			t.Fatalf("expected was_downgraded=false, got %+v", sc["was_downgraded"])
		}
	})

	// 2. Non-transient ACL/auth error fails immediately without waiting!
	t.Run("non-transient ACL error fails fast without retry", func(t *testing.T) {
		rt := newGrabberMockRuntime()
		rt.createHandler = func(_ context.Context, _ int, _ models.SessionAllocRequest) (*models.RuntimeSession, error) {
			return nil, errors.New("API key compute unit budget or concurrency limit exceeded: H100 is not permitted")
		}
		srv := NewServer(nil, rt, nil, nil)
		_, _, err := srv.toolCreateRuntime(context.Background(), callContext{}, map[string]any{
			"gpu":                  "H100",
			"waitlist_timeout_sec": 60,
		})
		if err == nil {
			t.Fatal("expected ACL error")
		}
		if len(rt.recordedRequests()) != 1 {
			t.Fatalf("expected 1 attempt on non-transient ACL error, got %d", len(rt.recordedRequests()))
		}
	})

	// 3. waitlist_timeout_sec=0 disables retries even on transient 503.
	t.Run("waitlist_timeout_sec=0 disables retries", func(t *testing.T) {
		rt := newGrabberMockRuntime()
		rt.createHandler = func(_ context.Context, _ int, _ models.SessionAllocRequest) (*models.RuntimeSession, error) {
			return nil, errors.New("HTTP 503 capacity unavailable")
		}
		srv := NewServer(nil, rt, nil, nil)
		_, _, err := srv.toolCreateRuntime(context.Background(), callContext{}, map[string]any{
			"gpu":                  "G4",
			"waitlist_timeout_sec": 0,
		})
		if err == nil {
			t.Fatal("expected 503 error")
		}
		if len(rt.recordedRequests()) != 1 {
			t.Fatalf("expected 1 attempt with waitlist_timeout_sec=0, got %d", len(rt.recordedRequests()))
		}
	})

	// 4. Context cancellation aborts waitlist sleep IMMEDIATELY (even with long retry interval)!
	t.Run("ctx cancel aborts waitlist immediately", func(t *testing.T) {
		mcpWaitlistRetryInterval = 5 * time.Second
		defer func() { mcpWaitlistRetryInterval = 2 * time.Millisecond }()

		attempt1Done := make(chan struct{})
		rt := newGrabberMockRuntime()
		rt.createHandler = func(_ context.Context, attempt int, _ models.SessionAllocRequest) (*models.RuntimeSession, error) {
			if attempt == 1 {
				close(attempt1Done)
			}
			return nil, errors.New("HTTP 412 MAX_CONCURRENCY")
		}

		srv := NewServer(nil, rt, nil, nil)
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		start := time.Now()
		go func() {
			_, _, err := srv.toolCreateRuntime(ctx, callContext{}, map[string]any{
				"gpu":                  "G4",
				"waitlist_timeout_sec": 120,
			})
			errCh <- err
		}()

		<-attempt1Done
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Fatalf("expected immediate cancellation (<500ms), took %v", elapsed)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("waitlist did not abort on ctx.Done()")
		}
	})

	// 5. Verify production backoff schedule bounds (6s -> 12s -> 20s + <=25% jitter).
	t.Run("production backoff schedule 6s->12s->20s with jitter", func(t *testing.T) {
		mcpWaitlistRetryInterval = 0
		defer func() { mcpWaitlistRetryInterval = 2 * time.Millisecond }()

		d1 := nextWaitlistBackoff(1)
		d2 := nextWaitlistBackoff(2)
		d3 := nextWaitlistBackoff(3)
		d4 := nextWaitlistBackoff(4)
		if d1 < 6*time.Second || d1 >= 7500*time.Millisecond {
			t.Fatalf("attempt 1 backoff out of [6s, 7.5s): %v", d1)
		}
		if d2 < 12*time.Second || d2 >= 15*time.Second {
			t.Fatalf("attempt 2 backoff out of [12s, 15s): %v", d2)
		}
		if d3 < 20*time.Second || d3 >= 25*time.Second || d4 < 20*time.Second || d4 >= 25*time.Second {
			t.Fatalf("attempt 3/4 backoff out of [20s, 25s): %v / %v", d3, d4)
		}
	})

	// 6. CreateSession MUST receive parent ctx without a 45s waitlist deadline attached (so 60-180s
	//    RunPod/Vast.ai cold boots and 6-account Colab failover are never cut off mid-flight),
	//    explicit external providers default waitlist_timeout_sec to 0, and id: selector rotates cleanly.
	t.Run("in-flight CreateSession keeps parent ctx deadline, external provider defaults 0 waitlist, id selector rotates", func(t *testing.T) {
		var sawDeadline bool
		rt := newGrabberMockRuntime()
		rt.createHandler = func(callCtx context.Context, attempt int, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
			_, sawDeadline = callCtx.Deadline()
			if attempt == 1 {
				return nil, errors.New("HTTP 503 capacity")
			}
			return &models.RuntimeSession{
				ID:                   "sess_id_ok",
				Name:                 "id-sel-ok",
				AccountID:            "acc_b",
				RequestedAccelerator: req.Accelerator,
				Accelerator:          req.Accelerator,
				Status:               models.SessionIdle,
				Provider:             models.ProviderColab,
			}, nil
		}
		until := time.Now().Add(90 * time.Second)
		mockPool := &mockWaitlistPool{
			accounts: []*models.Account{
				{
					ID:       "acc_a",
					Enabled:  true,
					Provider: models.ProviderColab,
					GPUEntitlements: map[models.AcceleratorType]models.GPUEntitlement{
						models.AcceleratorG4: {Status: models.EntitlementCooldown, CooldownUntil: &until},
					},
				},
				{
					ID:       "acc_b",
					Enabled:  true,
					Provider: models.ProviderColab,
					GPUEntitlements: map[models.AcceleratorType]models.GPUEntitlement{
						models.AcceleratorG4: {Status: models.EntitlementCooldown, CooldownUntil: &until},
					},
				},
			},
		}
		srv := NewServer(mockPool, rt, nil, nil)
		_, _, err := srv.toolCreateRuntime(context.Background(), callContext{}, map[string]any{
			"gpu":     "G4",
			"account": "id:acc_b",
		})
		if err != nil {
			t.Fatalf("expected id:acc_b waitlist retry to succeed, got %v", err)
		}
		if sawDeadline {
			t.Fatal("CreateSession must receive parent ctx without a 45s waitlist deadline attached")
		}
		if len(mockPool.resetCalls) != 1 || mockPool.resetCalls[0] != "acc_b" {
			t.Fatalf("expected id:acc_b selector to reset acc_b, got %v", mockPool.resetCalls)
		}

		// Explicit external provider (ssh) defaults waitlist_timeout_sec to 0 (single attempt).
		rtExt := newGrabberMockRuntime()
		rtExt.createHandler = func(_ context.Context, _ int, _ models.SessionAllocRequest) (*models.RuntimeSession, error) {
			return nil, errors.New("HTTP 503 capacity")
		}
		srvExt := NewServer(nil, rtExt, nil, nil)
		if _, _, err := srvExt.toolCreateRuntime(context.Background(), callContext{}, map[string]any{
			"gpu":      "H100",
			"provider": "ssh",
		}); err == nil {
			t.Fatal("expected error from mock ssh")
		}
		if len(rtExt.recordedRequests()) != 1 {
			t.Fatalf("expected explicit external provider to default waitlist_timeout_sec=0 (1 attempt), got %d", len(rtExt.recordedRequests()))
		}
		// Legacy removed providers ("runpod", "vastai") must fail cleanly as unsupported.
		for _, legacyProv := range []string{"runpod", "vastai"} {
			if _, _, err := srvExt.toolCreateRuntime(context.Background(), callContext{}, map[string]any{
				"gpu":      "H100",
				"provider": legacyProv,
			}); err == nil || !strings.Contains(err.Error(), "unsupported provider") {
				t.Fatalf("expected unsupported provider error for %q, got %v", legacyProv, err)
			}
		}
	})
}

func TestMCPExplicitAutoFallbackEmitsLoudDowngradeWarning(t *testing.T) {
	ctx := context.Background()

	t.Run("create_runtime G4 -> T4 downgrade warning and VRAM fields", func(t *testing.T) {
		rt := newGrabberMockRuntime()
		rt.createHandler = func(_ context.Context, _ int, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
			return &models.RuntimeSession{
				ID:                   "sess_t4_fb",
				Name:                 "fb-t4",
				AccountID:            "acc_1",
				AccountEmail:         "ultra1@example.com",
				RequestedAccelerator: req.Accelerator,
				Accelerator:          models.AcceleratorT4,
				FallbackApplied:      true,
				Shape:                models.ShapeHighRAM,
				Status:               models.SessionIdle,
				Provider:             models.ProviderColab,
			}, nil
		}
		srv := NewServer(nil, rt, nil, nil)
		res, tr, err := srv.toolCreateRuntime(ctx, callContext{}, map[string]any{
			"gpu":           "G4",
			"auto_fallback": true,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if tr.fallback != "G4 -> T4" {
			t.Fatalf("expected trace fallback 'G4 -> T4', got %q", tr.fallback)
		}
		sc, _ := res.StructuredContent.(map[string]any)
		if sc["was_downgraded"] != true {
			t.Fatalf("expected was_downgraded=true, got %+v", sc)
		}
		if sc["requested_gpu"] != "G4" || sc["actual_gpu"] != "T4" {
			t.Fatalf("expected requested_gpu=G4 actual_gpu=T4, got req=%v act=%v", sc["requested_gpu"], sc["actual_gpu"])
		}
		if sc["requested_vram_gb"] != 96 || sc["actual_vram_gb"] != 16 {
			t.Fatalf("expected requested_vram_gb=96 actual_vram_gb=16, got req=%v act=%v", sc["requested_vram_gb"], sc["actual_vram_gb"])
		}
		warn, _ := sc["downgrade_warning"].(string)
		if !strings.Contains(warn, "GPU DOWNGRADED") || !strings.Contains(warn, "G4 (96GB)") || !strings.Contains(warn, "T4 (16GB") || !strings.Contains(warn, "~6x slower") {
			t.Fatalf("unexpected downgrade_warning: %q", warn)
		}
		if len(res.Content) == 0 || !strings.HasPrefix(res.Content[0].Text, warn) {
			t.Fatalf("expected downgrade_warning prepended to Content[0].Text, got: %q", res.Content[0].Text)
		}
	})

	t.Run("execute_code G4 -> CPU downgrade preserves actual_vram_gb=0 and prepends banner", func(t *testing.T) {
		rt := newGrabberMockRuntime()
		rt.createHandler = func(_ context.Context, _ int, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
			return &models.RuntimeSession{
				ID:                   "sess_cpu_fb",
				Name:                 "fb-cpu",
				AccountID:            "acc_1",
				RequestedAccelerator: req.Accelerator,
				Accelerator:          models.AcceleratorCPU,
				FallbackApplied:      true,
				Status:               models.SessionIdle,
				Provider:             models.ProviderColab,
			}, nil
		}
		srv := NewServer(nil, rt, nil, nil)
		res, _, err := srv.toolExecuteCode(ctx, callContext{}, map[string]any{
			"code":          "print('hi')",
			"gpu":           "G4",
			"auto_fallback": true,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		sc, _ := res.StructuredContent.(map[string]any)
		if sc["was_downgraded"] != true || sc["actual_gpu"] != "CPU" || sc["actual_vram_gb"] != 0 || sc["requested_vram_gb"] != 96 {
			t.Fatalf("unexpected CPU downgrade metadata: %+v", sc)
		}
		warn, _ := sc["downgrade_warning"].(string)
		if !strings.Contains(warn, "NO GPU acceleration") || !strings.HasPrefix(res.Content[0].Text, warn) {
			t.Fatalf("expected loud CPU downgrade banner, got warn=%q text=%q", warn, res.Content[0].Text)
		}
	})

	t.Run("colab_exec explicit auto_fallback emits loud downgrade warning", func(t *testing.T) {
		rt := newGrabberMockRuntime()
		rt.createHandler = func(_ context.Context, _ int, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
			return &models.RuntimeSession{
				ID:                   "sess_exec_t4",
				Name:                 "exec-t4",
				AccountID:            "acc_1",
				RequestedAccelerator: req.Accelerator,
				Accelerator:          models.AcceleratorT4,
				FallbackApplied:      true,
				Status:               models.SessionIdle,
				Provider:             models.ProviderColab,
			}, nil
		}
		srv := NewServer(nil, rt, nil, nil)
		res, _, err := srv.toolColabExec(ctx, callContext{}, map[string]any{
			"session":       "exec-t4",
			"code":          "print('ok')",
			"gpu":           "A100",
			"auto_fallback": true,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		sc, _ := res.StructuredContent.(map[string]any)
		if sc["was_downgraded"] != true || sc["requested_gpu"] != "A100" || sc["actual_gpu"] != "T4" {
			t.Fatalf("unexpected colab_exec downgrade payload: %+v", sc)
		}
		if !strings.HasPrefix(res.Content[0].Text, "⚠️ GPU DOWNGRADED:") {
			t.Fatalf("expected prepended downgrade banner in colab_exec text, got: %q", res.Content[0].Text)
		}
	})
}

func TestMCPExternalProviderAndMultiGPUForwarding(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{
			tool: "create_runtime",
			args: map[string]any{
				"name":                    "ssh-8x-a100",
				"gpu":                     "A100",
				"provider":                "ssh",
				"gpu_count":               float64(2),
				"gpu_indices":             []any{float64(0), float64(3)},
				"max_price_usd_hr":        3.25,
				"allow_external_fallback": true,
			},
		},
		{
			tool: "colab_session_create",
			args: map[string]any{
				"session":                 "burst-ssh",
				"gpu":                     "G4",
				"provider":                "ssh",
				"gpu_count":               float64(1),
				"gpu_indices":             []any{float64(0)},
				"max_price_usd_hr":        2.50,
				"allow_external_fallback": true,
			},
		},
		{
			tool: "execute_code",
			args: map[string]any{
				"code":                    "import torch; print(torch.cuda.device_count())",
				"gpu":                     "H100",
				"provider":                "ssh",
				"gpu_count":               float64(4),
				"gpu_indices":             []any{float64(0), float64(1), float64(2), float64(3)},
				"max_price_usd_hr":        9.99,
				"allow_external_fallback": true,
			},
		},
		{
			tool: "colab_exec",
			args: map[string]any{
				"session":                 "exec-ssh-multi",
				"code":                    "print('multi-gpu')",
				"gpu":                     "A100",
				"provider":                "ssh",
				"gpu_count":               float64(2),
				"gpu_indices":             []any{float64(1), float64(2)},
				"max_price_usd_hr":        4.00,
				"allow_external_fallback": true,
			},
		},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			rt := newGrabberMockRuntime()
			rt.createHandler = func(_ context.Context, _ int, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
				return &models.RuntimeSession{
					ID:                   "sess_ext_1",
					Name:                 firstStr(req.Name, "ext-1"),
					AccountID:            "acc_ext_1",
					RequestedAccelerator: req.Accelerator,
					Accelerator:          req.Accelerator,
					Status:               models.SessionIdle,
					Provider:             req.Provider,
					RemoteGPUName:        "NVIDIA A100-SXM4-80GB",
					GPUIndices:           append([]int(nil), req.GPUIndices...),
					HourlyCostUSD:        1.85,
				}, nil
			}
			srv := NewServer(nil, rt, nil, nil)
			res, _, err := srv.toolMap[tc.tool](ctx, callContext{}, tc.args)
			if err != nil {
				t.Fatalf("%s failed: %v", tc.tool, err)
			}
			reqs := rt.recordedRequests()
			if len(reqs) != 1 {
				t.Fatalf("expected 1 CreateSession request, got %d", len(reqs))
			}
			got := reqs[0]
			wantProv := models.NormalizeProviderType(tc.args["provider"].(string))
			if got.Provider != wantProv {
				t.Fatalf("expected Provider=%s, got %s", wantProv, got.Provider)
			}
			if got.GPUCount != int(tc.args["gpu_count"].(float64)) {
				t.Fatalf("expected GPUCount=%v, got %d", tc.args["gpu_count"], got.GPUCount)
			}
			wantIndices := tc.args["gpu_indices"].([]any)
			if len(got.GPUIndices) != len(wantIndices) {
				t.Fatalf("expected GPUIndices len %d, got %v", len(wantIndices), got.GPUIndices)
			}
			for i, raw := range wantIndices {
				if got.GPUIndices[i] != int(raw.(float64)) {
					t.Fatalf("GPUIndices[%d]=%d, want %v", i, got.GPUIndices[i], raw)
				}
			}
			if got.MaxPriceUSDHr != tc.args["max_price_usd_hr"].(float64) {
				t.Fatalf("expected MaxPriceUSDHr=%v, got %v", tc.args["max_price_usd_hr"], got.MaxPriceUSDHr)
			}
			if !got.AllowExternalFallback {
				t.Fatalf("expected AllowExternalFallback=true")
			}

			// Verify v1.2 response metadata fields are surfaced!
			sc, _ := res.StructuredContent.(map[string]any)
			if sc["provider"] != string(wantProv) {
				t.Fatalf("expected response provider=%s, got %+v", wantProv, sc["provider"])
			}
			if sc["remote_gpu_name"] != "NVIDIA A100-SXM4-80GB" {
				t.Fatalf("expected remote_gpu_name populated, got %+v", sc["remote_gpu_name"])
			}
			if sc["hourly_cost_usd"] != 1.85 {
				t.Fatalf("expected hourly_cost_usd=1.85, got %+v", sc["hourly_cost_usd"])
			}
			if sc["waitlist_attempts"] != 1 {
				t.Fatalf("expected waitlist_attempts=1, got %+v", sc["waitlist_attempts"])
			}
			if indices, ok := sc["gpu_indices"].([]int); !ok || len(indices) != len(wantIndices) {
				t.Fatalf("expected gpu_indices in response, got %#v", sc["gpu_indices"])
			}
		})
	}

	// Negative gpu_indices, negative max_price_usd_hr, and unknown provider are rejected cleanly.
	srv := NewServer(nil, newGrabberMockRuntime(), nil, nil)
	if _, _, err := srv.toolCreateRuntime(ctx, callContext{}, map[string]any{"gpu": "G4", "gpu_indices": []any{float64(-1)}}); err == nil {
		t.Fatal("expected error for negative gpu_indices")
	}
	if _, _, err := srv.toolCreateRuntime(ctx, callContext{}, map[string]any{"gpu": "G4", "max_price_usd_hr": -2.0}); err == nil {
		t.Fatal("expected error for negative max_price_usd_hr")
	}
	if _, _, err := srv.toolCreateRuntime(ctx, callContext{}, map[string]any{"gpu": "G4", "provider": "unknown_cloud"}); err == nil {
		t.Fatal("expected error for unsupported provider")
	}
}

func TestMCPWarmPoolStopForceDestroyAndSessionFieldsV12(t *testing.T) {
	ctx := context.Background()
	until := time.Now().UTC().Add(20 * time.Minute).Truncate(time.Second)

	rt := newGrabberMockRuntime()
	rt.createHandler = func(_ context.Context, _ int, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
		return &models.RuntimeSession{
			ID:                   "sess_wp_g4",
			Name:                 firstStr(req.Name, "wp-g4"),
			AccountID:            "acc_1",
			AccountEmail:         "ultra@example.com",
			Endpoint:             "gpu-g4-warm-1",
			RequestedAccelerator: req.Accelerator,
			Accelerator:          models.AcceleratorG4,
			Status:               models.SessionIdle,
			Provider:             models.ProviderColab,
			WarmPoolHeld:         false,
			WarmPoolReusedCount:  2,
		}, nil
	}
	rt.stopHandler = func(_ context.Context, id string) error {
		rt.mu.Lock()
		if s, ok := rt.sessions[id]; ok {
			s.WarmPoolHeld = true
			s.WarmPoolUntil = &until
		}
		rt.mu.Unlock()
		return nil
	}
	rt.forceStopHandler = func(_ context.Context, id string) error {
		rt.mu.Lock()
		if s, ok := rt.sessions[id]; ok {
			s.WarmPoolHeld = false
			s.WarmPoolUntil = nil
			s.Status = models.SessionStopped
		}
		rt.mu.Unlock()
		return nil
	}

	srv := NewServer(nil, rt, nil, nil)

	// 1. Verify delete_runtime & colab_session_stop expose force_destroy in schema.
	for _, toolName := range []string{"delete_runtime", "colab_session_stop"} {
		var found bool
		for _, td := range srv.Tools() {
			if td.Name == toolName {
				found = true
				props, _ := td.InputSchema["properties"].(map[string]any)
				if _, ok := props["force_destroy"]; !ok {
					t.Fatalf("tool %q missing force_destroy schema property", toolName)
				}
			}
		}
		if !found {
			t.Fatalf("missing tool %q", toolName)
		}
	}

	// 2. create_runtime / colab_session_create exposes warm_pool_* fields & 0ms handoff note!
	createRes, _, err := srv.toolCreateRuntime(ctx, callContext{}, map[string]any{"gpu": "G4", "name": "wp-g4"})
	if err != nil {
		t.Fatalf("create_runtime failed: %v", err)
	}
	scCreate, _ := createRes.StructuredContent.(map[string]any)
	if scCreate["warm_pool_reused_count"] != 2 || scCreate["warm_pool_held"] != false || scCreate["warm_pool_handoff"] != true {
		t.Fatalf("expected warm_pool_reused_count=2 & warm_pool_handoff=true, got %+v", scCreate)
	}
	if !strings.Contains(createRes.Content[0].Text, "0ms Warm Pool handoff") {
		t.Fatalf("expected 0ms Warm Pool handoff banner in create_runtime text, got: %s", createRes.Content[0].Text)
	}

	// 3. colab_session_stop without force_destroy parks in Warm Pool & explains clearly!
	stopWarmRes, _, err := srv.toolDeleteRuntime(ctx, callContext{}, map[string]any{"session": "sess_wp_g4"})
	if err != nil {
		t.Fatalf("colab_session_stop failed: %v", err)
	}
	if len(rt.stopCalls) != 1 || len(rt.forceStopCalls) != 0 {
		t.Fatalf("expected StopSession=1 ForceDestroySession=0, got stop=%d force=%d", len(rt.stopCalls), len(rt.forceStopCalls))
	}
	scStopWarm, _ := stopWarmRes.StructuredContent.(map[string]any)
	if scStopWarm["warm_pool_held"] != true || scStopWarm["unassigned"] != false || scStopWarm["warm_pool_until"] == nil {
		t.Fatalf("expected warm_pool_held=true & unassigned=false, got %+v", scStopWarm)
	}
	if !strings.Contains(stopWarmRes.Content[0].Text, "WARM POOL HELD") || !strings.Contains(stopWarmRes.Content[0].Text, "force_destroy=true") {
		t.Fatalf("expected clear Warm Pool explanation in stop text, got: %s", stopWarmRes.Content[0].Text)
	}

	// 4. colab_session_status & colab_session_list explicitly surface warm_pool_held, warm_pool_until, warm_pool_reused_count!
	statusRes, _, err := srv.toolSessionStatus(ctx, callContext{}, map[string]any{"session": "sess_wp_g4"})
	if err != nil {
		t.Fatalf("colab_session_status failed: %v", err)
	}
	for _, field := range []string{`"warm_pool_held": true`, `"warm_pool_until":`, `"warm_pool_reused_count": 2`} {
		if !strings.Contains(statusRes.Content[0].Text, field) {
			t.Fatalf("colab_session_status missing %s: %s", field, statusRes.Content[0].Text)
		}
	}

	listRes, _, err := srv.toolListRuntimes(ctx, callContext{}, map[string]any{})
	if err != nil {
		t.Fatalf("colab_session_list failed: %v", err)
	}
	for _, field := range []string{`"warm_pool_held": true`, `"warm_pool_until":`, `"warm_pool_reused_count": 2`} {
		if !strings.Contains(listRes.Content[0].Text, field) {
			t.Fatalf("colab_session_list missing %s: %s", field, listRes.Content[0].Text)
		}
	}

	// 5. delete_runtime with force_destroy=true calls ForceDestroySession & unassigns immediately!
	forceRes, _, err := srv.toolDeleteRuntime(ctx, callContext{}, map[string]any{"session": "sess_wp_g4", "force_destroy": true})
	if err != nil {
		t.Fatalf("delete_runtime(force_destroy=true) failed: %v", err)
	}
	if len(rt.forceStopCalls) != 1 {
		t.Fatalf("expected ForceDestroySession called once, got %d", len(rt.forceStopCalls))
	}
	scForce, _ := forceRes.StructuredContent.(map[string]any)
	if scForce["warm_pool_held"] != false || scForce["unassigned"] != true || scForce["force_destroyed"] != true {
		t.Fatalf("expected warm_pool_held=false & unassigned=true on force_destroy, got %+v", scForce)
	}
}
