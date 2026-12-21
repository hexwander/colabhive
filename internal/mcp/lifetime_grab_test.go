package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/runtime"
)

type grabberAndQueueMockRuntime struct {
	*grabberMockRuntime
	submitFn func(ctx context.Context, req models.GPUGrabRequest) (*models.GPUGrabTicket, bool, error)
	getFn    func(ctx context.Context, ticketID, apiKeyID string, waitSec int) (*models.GPUGrabTicket, error)
	listFn   func(ctx context.Context, apiKeyID string, activeOnly bool) []*models.GPUGrabTicket
	cancelFn func(ctx context.Context, ticketID, apiKeyID string) (*models.GPUGrabTicket, error)
}

func (m *grabberAndQueueMockRuntime) SubmitGPUGrab(ctx context.Context, req models.GPUGrabRequest) (*models.GPUGrabTicket, bool, error) {
	if m.submitFn != nil {
		return m.submitFn(ctx, req)
	}
	now := time.Now().UTC()
	return &models.GPUGrabTicket{
		ID:                      "grab_mock_1",
		Accelerator:             req.Accelerator,
		Status:                  models.GrabTicketQueued,
		Attempts:                1,
		QueuePosition:           1,
		NextProbeInSec:          15,
		RecommendedPollAfterSec: 20,
		MaxWaitMin:              req.MaxWaitMin,
		HoldWarmMin:             req.HoldWarmMin,
		CreatedAt:               now,
		UpdatedAt:               now,
		ExpiresAt:               now.Add(30 * time.Minute),
	}, false, nil
}

func (m *grabberAndQueueMockRuntime) GetGPUGrabTicket(ctx context.Context, ticketID, apiKeyID string, waitSec int) (*models.GPUGrabTicket, error) {
	if m.getFn != nil {
		return m.getFn(ctx, ticketID, apiKeyID, waitSec)
	}
	now := time.Now().UTC()
	until := now.Add(20 * time.Minute)
	return &models.GPUGrabTicket{
		ID:               ticketID,
		Accelerator:      models.AcceleratorA100,
		AssignedGPU:      models.AcceleratorA100,
		AssignedProvider: models.ProviderColab,
		Status:           models.GrabTicketReady,
		SessionID:        "sess_grabbed_a100",
		WarmPoolHeld:     true,
		WarmPoolUntil:    &until,
		Attempts:         2,
		CreatedAt:        now,
		UpdatedAt:        now,
		ExpiresAt:        now.Add(30 * time.Minute),
	}, nil
}

func (m *grabberAndQueueMockRuntime) ListGPUGrabTickets(ctx context.Context, apiKeyID string, activeOnly bool) []*models.GPUGrabTicket {
	if m.listFn != nil {
		return m.listFn(ctx, apiKeyID, activeOnly)
	}
	return []*models.GPUGrabTicket{}
}

func (m *grabberAndQueueMockRuntime) CancelGPUGrabTicket(ctx context.Context, ticketID, apiKeyID string) (*models.GPUGrabTicket, error) {
	if m.cancelFn != nil {
		return m.cancelFn(ctx, ticketID, apiKeyID)
	}
	now := time.Now().UTC()
	return &models.GPUGrabTicket{
		ID:          ticketID,
		Accelerator: models.AcceleratorA100,
		Status:      models.GrabTicketCancelled,
		CreatedAt:   now,
		UpdatedAt:   now,
		ExpiresAt:   now,
	}, nil
}

func TestMCPLifetimeWarningAndNoSilentResetOnReclaimedSession(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	rt := newGrabberMockRuntime()

	// 1. Explicit lost session: colab_exec MUST return IsError=true SESSION_RECLAIMED_UPSTREAM
	// and NEVER silently provision a brand new empty VM!
	lostSess := &models.RuntimeSession{
		ID:                "sess_lost_a100",
		Name:              "train-a100",
		Accelerator:       models.AcceleratorA100,
		Provider:          models.ProviderColab,
		Status:            models.SessionLost,
		TerminationReason: models.TerminationMaxLifetimeReached,
		StatusMessage:     "VM reached Google Colab ~12h max runtime lifetime",
		UptimeSec:         42500,
		MaxLifetimeSec:    43200,
		StickyKey:         "sticky-train-1",
		StoppedAt:         &now,
		UpdatedAt:         now,
	}
	rt.sessions[lostSess.ID] = lostSess

	// 2. Expiring active session: colab_session_status MUST emit LIFETIME WARNING banner!
	expiringSess := &models.RuntimeSession{
		ID:                   "sess_expiring_a100",
		Name:                 "expiring-a100",
		Accelerator:          models.AcceleratorA100,
		Provider:             models.ProviderColab,
		Status:               models.SessionIdle,
		UptimeSec:            39600,
		MaxLifetimeSec:       43200,
		RemainingLifetimeSec: 3600,
		LifetimeStage:        models.LifetimeStageExpiringSoon,
		UpdatedAt:            now,
	}
	rt.sessions[expiringSess.ID] = expiringSess

	srv := NewServer(nil, rt, nil, nil)
	cctx := callContext{stickyKey: "sticky-train-1", clientName: "agent-test"}

	// Explicit session -> MUST refuse silent reset and return SESSION_RECLAIMED_UPSTREAM!
	execRes, _, err := srv.toolExecuteCode(ctx, cctx, map[string]any{
		"session": lostSess.ID,
		"code":    "print('hello')",
	})
	if err != nil {
		t.Fatalf("expected structured error CallToolResult, got Go error: %v", err)
	}
	if !execRes.IsError {
		t.Fatalf("expected IsError=true for reclaimed explicit session, got IsError=false text=%s", execRes.Content[0].Text)
	}
	if !strings.Contains(execRes.Content[0].Text, "SESSION_RECLAIMED_UPSTREAM") ||
		!strings.Contains(execRes.Content[0].Text, "MAX_LIFETIME_REACHED") {
		t.Fatalf("expected SESSION_RECLAIMED_UPSTREAM & MAX_LIFETIME_REACHED in output, got: %s", execRes.Content[0].Text)
	}
	if len(rt.createReqs) != 0 {
		t.Fatalf("expected 0 CreateSession calls when explicit session was reclaimed, got %d", len(rt.createReqs))
	}

	// Expiring session status -> MUST emit LIFETIME WARNING banner and lifetime fields!
	stRes, _, err := srv.toolSessionStatus(ctx, cctx, map[string]any{"session": expiringSess.ID})
	if err != nil {
		t.Fatalf("toolSessionStatus failed: %v", err)
	}
	if !strings.Contains(stRes.Content[0].Text, "⏳ LIFETIME WARNING (EXPIRING_SOON)") ||
		!strings.Contains(stRes.Content[0].Text, `"remaining_lifetime_sec": 3600`) {
		t.Fatalf("expected lifetime warning & remaining_lifetime_sec in status output, got: %s", stRes.Content[0].Text)
	}
}

func TestMCPAntiBusyLoopHintAndGrabQueueTools(t *testing.T) {
	ctx := context.Background()
	base := newGrabberMockRuntime()
	base.createHandler = func(_ context.Context, _ int, _ models.SessionAllocRequest) (*models.RuntimeSession, error) {
		return nil, errors.New("HTTP 503 transient capacity unavailable across all accounts")
	}
	rt := &grabberAndQueueMockRuntime{grabberMockRuntime: base}
	srv := NewServer(nil, rt, nil, nil)

	// 1. Verify all 3 grab queue tools are registered in tools/list!
	seen := map[string]bool{}
	for _, td := range srv.Tools() {
		seen[td.Name] = true
	}
	for _, reqTool := range []string{"colab_grab_gpu", "colab_grab_status", "colab_grab_cancel"} {
		if !seen[reqTool] {
			t.Fatalf("missing expected MCP tool %q in tools/list", reqTool)
		}
	}

	// 2. Repeated create_runtime failures within 2m MUST emit anti-loop directive pointing to colab_grab_gpu!
	cctx := callContext{stickyKey: "loopy-agent", clientName: "agent-loop"}
	_, _, err1 := srv.toolCreateRuntime(ctx, cctx, map[string]any{"gpu": "A100", "waitlist_timeout_sec": 0})
	if err1 == nil {
		t.Fatalf("expected first create_runtime to fail with 503")
	}
	_, _, err2 := srv.toolCreateRuntime(ctx, cctx, map[string]any{"gpu": "A100", "waitlist_timeout_sec": 0})
	if err2 == nil || !strings.Contains(err2.Error(), "STOP BUSY-LOOPING create_runtime") || !strings.Contains(err2.Error(), "colab_grab_gpu") {
		t.Fatalf("expected anti-busy-loop hint on 2nd consecutive 503 failure, got: %v", err2)
	}

	// 3. Submit -> Status -> Cancel via MCP grab tools!
	subRes, _, err := srv.toolGrabGPU(ctx, cctx, map[string]any{"gpu": "A100", "max_wait_min": 30})
	if err != nil {
		t.Fatalf("toolGrabGPU failed: %v", err)
	}
	if !strings.Contains(subRes.Content[0].Text, "grab_mock_1") || !strings.Contains(subRes.Content[0].Text, "GPU GRAB QUEUED") {
		t.Fatalf("unexpected toolGrabGPU output: %s", subRes.Content[0].Text)
	}

	statRes, _, err := srv.toolGrabStatus(ctx, cctx, map[string]any{"ticket_id": "grab_mock_1", "wait_sec": 10})
	if err != nil {
		t.Fatalf("toolGrabStatus failed: %v", err)
	}
	if !strings.Contains(statRes.Content[0].Text, "GPU GRAB READY") || !strings.Contains(statRes.Content[0].Text, "sess_grabbed_a100") {
		t.Fatalf("unexpected toolGrabStatus output: %s", statRes.Content[0].Text)
	}

	cancelRes, _, err := srv.toolGrabCancel(ctx, cctx, map[string]any{"ticket_id": "grab_mock_1"})
	if err != nil {
		t.Fatalf("toolGrabCancel failed: %v", err)
	}
	if !strings.Contains(cancelRes.Content[0].Text, "GPU GRAB CANCELLED") {
		t.Fatalf("unexpected toolGrabCancel output: %s", cancelRes.Content[0].Text)
	}

	// Ensure ErrGrabTicketForbidden maps to clean forbidden error.
	rt.getFn = func(_ context.Context, _, _ string, _ int) (*models.GPUGrabTicket, error) {
		return nil, runtime.ErrGrabTicketForbidden
	}
	if _, _, fErr := srv.toolGrabStatus(ctx, cctx, map[string]any{"ticket_id": "grab_other"}); fErr == nil || !strings.Contains(strings.ToLower(fErr.Error()), "forbidden") {
		t.Fatalf("expected forbidden error on cross-tenant grab ticket, got: %v", fErr)
	}
}

type dynamicPoolMock struct {
	models.AccountPoolService
	accounts []*models.Account
}

func (p *dynamicPoolMock) ListAccounts(_ context.Context) ([]*models.Account, error) {
	return append([]*models.Account(nil), p.accounts...), nil
}

func (p *dynamicPoolMock) GetQuotaSummary(_ context.Context) (*models.QuotaSummary, error) {
	return &models.QuotaSummary{
		AccountsTotal:   len(p.accounts),
		AccountsHealthy: len(p.accounts),
		GPUEquivalence:  map[models.AcceleratorType]models.GPUHourEquivalence{},
	}, nil
}

func TestMCPNewAccountInstantBannerAndHybridProvidersSummary(t *testing.T) {
	ctx := context.Background()
	poolMock := &dynamicPoolMock{
		accounts: []*models.Account{
			{
				ID:               "acc_1",
				Email:            "owner1@example.com",
				Provider:         models.ProviderColab,
				SubscriptionTier: models.TierPro,
				Enabled:          true,
				Health:           models.HealthHealthy,
				PaidCUBalance:    100,
				SchedulableCU:    100,
				Groups:           []string{"prod"},
			},
		},
	}
	rt := newGrabberMockRuntime()
	srv := NewServer(poolMock, rt, nil, nil)

	cctx := callContext{stickyKey: "existing-session-1", clientName: "agent-a"}
	callList := func() string {
		raw := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_runtimes","arguments":{}}}`)
		respBytes, _, _ := srv.processRawJSONRPC(ctx, &cctx, raw)
		return string(respBytes)
	}

	// 1. First call seeds baseline -> NO banner!
	firstOut := callList()
	if strings.Contains(firstOut, "POOL UPDATED") {
		t.Fatalf("did not expect POOL UPDATED banner on initial baseline call: %s", firstOut)
	}

	// 2. User adds a new Colab AI Ultra account AND an 8x A100 SSH node mid-session!
	poolMock.accounts = append(poolMock.accounts,
		&models.Account{
			ID:               "acc_ultra_new",
			Email:            "secret-new@example.com",
			Provider:         models.ProviderColab,
			SubscriptionTier: models.TierAIUltra,
			Enabled:          true,
			Health:           models.HealthHealthy,
			PaidCUBalance:    2500,
			SchedulableCU:    2500,
			Groups:           []string{"prod"},
		},
		&models.Account{
			ID:       "acc_ssh_8xa100",
			Alias:    "xianyu-8xa100",
			Provider: models.ProviderSSH,
			Enabled:  true,
			Health:   models.HealthHealthy,
			Groups:   []string{"prod"},
			ProviderMeta: &models.ProviderAccountMeta{
				GPUSlots: []models.RemoteGPUSlot{
					{Index: 0, Name: "NVIDIA A100-SXM4-80GB", Tier: models.AcceleratorA100, VRAMTotalMB: 81920, Idle: true},
					{Index: 1, Name: "NVIDIA A100-SXM4-80GB", Tier: models.AcceleratorA100, VRAMTotalMB: 81920, Idle: true},
				},
			},
		},
	)

	// 3. Next call by the existing session MUST get the one-shot POOL UPDATED banner (without leaking email)!
	secondOut := callList()
	if !strings.Contains(secondOut, "POOL UPDATED") || !strings.Contains(secondOut, "AI_ULTRA") || !strings.Contains(secondOut, "A100") {
		t.Fatalf("expected POOL UPDATED banner mentioning AI_ULTRA & SSH A100, got: %s", secondOut)
	}
	if strings.Contains(secondOut, "secret-new@example.com") {
		t.Fatalf("banner must not leak personal email: %s", secondOut)
	}

	// 4. Subsequent call MUST NOT repeat the banner!
	thirdOut := callList()
	if strings.Contains(thirdOut, "POOL UPDATED") {
		t.Fatalf("expected POOL UPDATED banner to be strictly one-shot, got repeated: %s", thirdOut)
	}

	// 5. pool_quota_summary includes hybrid providers_summary!
	sumRes, _, err := srv.toolPoolQuotaSummary(ctx, cctx, map[string]any{})
	if err != nil {
		t.Fatalf("toolPoolQuotaSummary failed: %v", err)
	}
	txt := sumRes.Content[0].Text
	if !strings.Contains(txt, `"providers_summary"`) || !strings.Contains(txt, `"free_gpus": 2`) || !strings.Contains(txt, "NVIDIA A100-SXM4-80GB") {
		t.Fatalf("expected hybrid providers_summary with SSH free GPUs, got: %s", txt)
	}
}

type leaseAwareMockRuntime struct {
	*grabberAndQueueMockRuntime
	releaseCalled bool
}

func (m *leaseAwareMockRuntime) CheckSessionLeaseAccess(sess *models.RuntimeSession, callerHolder string, forceSteal bool) error {
	if forceSteal || sess == nil || sess.LeaseHolder == "" {
		return nil
	}
	if runtime.LeaseHolderMatches(sess.LeaseHolder, callerHolder) {
		return nil
	}
	return &runtime.SessionLockedError{
		SessionID: sess.ID,
		Holder:    sess.LeaseHolder,
		Task:      sess.LeaseTask,
		ExpiresAt: sess.LeaseExpiresAt,
	}
}

func (m *leaseAwareMockRuntime) AcquireOrRenewSessionLease(_ context.Context, idOrName, holder, task string, ttl time.Duration, _ bool) (*models.RuntimeSession, error) {
	sess := m.sessions[idOrName]
	exp := time.Now().UTC().Add(30 * time.Minute)
	sess.LeaseHolder = holder
	sess.LeaseTask = task
	sess.LeaseExpiresAt = &exp
	sess.LeaseState = models.LeaseStateLocked
	return sess, nil
}

func (m *leaseAwareMockRuntime) ReleaseSessionLease(_ context.Context, idOrName, _ string, _ bool, _ time.Duration) (*runtime.LeaseReleaseResult, error) {
	m.releaseCalled = true
	sess := m.sessions[idOrName]
	return &runtime.LeaseReleaseResult{
		Session:           sess,
		Action:            "handed_off",
		HandedOffTicketID: "grab_orca_1",
		HandedOffHolder:   "orca:w2",
		VRAMCleaned:       true,
		Message:           "Cleaned VRAM and handed off in 0ms",
	}, nil
}

func TestMCPLeaseConflictGuardAndReleaseGPU(t *testing.T) {
	ctx := context.Background()
	exp := time.Now().UTC().Add(25 * time.Minute)
	base := newGrabberMockRuntime()
	base.sessions["sess_locked_a100"] = &models.RuntimeSession{
		ID:             "sess_locked_a100",
		Name:           "a100-shared",
		Accelerator:    models.AcceleratorA100,
		Provider:       models.ProviderColab,
		Status:         models.SessionIdle,
		LeaseHolder:    "antigravity:w1",
		LeaseTask:      "training",
		LeaseExpiresAt: &exp,
		LeaseState:     models.LeaseStateLocked,
	}
	rt := &leaseAwareMockRuntime{
		grabberAndQueueMockRuntime: &grabberAndQueueMockRuntime{grabberMockRuntime: base},
	}
	srv := NewServer(nil, rt, nil, nil)

	// 1. Verify colab_release_gpu & colab_lease_renew are registered in tools/list!
	seen := map[string]bool{}
	for _, td := range srv.Tools() {
		seen[td.Name] = true
	}
	if !seen["colab_release_gpu"] || !seen["colab_lease_renew"] {
		t.Fatalf("expected colab_release_gpu and colab_lease_renew in tools/list")
	}

	// 2. Orca agent attempting to execute on Antigravity's locked GPU MUST be blocked!
	orcaCtx := callContext{stickyKey: "orca-sess-2", clientName: "orca"}
	res, _, err := srv.toolExecuteCode(ctx, orcaCtx, map[string]any{
		"session": "sess_locked_a100",
		"code":    "print(1)",
	})
	if err != nil {
		t.Fatalf("expected structured locked error CallToolResult, got Go error: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content[0].Text, "GPU_LOCKED_BY_OTHER_AGENT") || !strings.Contains(res.Content[0].Text, "antigravity:w1") {
		t.Fatalf("expected GPU_LOCKED_BY_OTHER_AGENT referencing antigravity:w1, got: %s", res.Content[0].Text)
	}

	// 3. Antigravity agent calling colab_release_gpu hands off cleanly in 0ms!
	agCtx := callContext{stickyKey: "ag-1", clientName: "antigravity"}
	relRes, _, err := srv.toolReleaseGPU(ctx, agCtx, map[string]any{
		"session":      "sess_locked_a100",
		"lease_holder": "antigravity:w1",
	})
	if err != nil {
		t.Fatalf("toolReleaseGPU failed: %v", err)
	}
	if !rt.releaseCalled || !strings.Contains(relRes.Content[0].Text, "GPU HANDOFF COMPLETE") || !strings.Contains(relRes.Content[0].Text, "orca:w2") {
		t.Fatalf("expected GPU handoff banner to orca:w2, got: %s", relRes.Content[0].Text)
	}
}

func TestMCPGrabGPUSoftPreferredColabAccountAndStrictAccountOption(t *testing.T) {
	ctx := context.Background()
	var captured []models.GPUGrabRequest
	rt := &grabberAndQueueMockRuntime{
		grabberMockRuntime: newGrabberMockRuntime(),
		submitFn: func(_ context.Context, req models.GPUGrabRequest) (*models.GPUGrabTicket, bool, error) {
			captured = append(captured, req)
			now := time.Now().UTC()
			return &models.GPUGrabTicket{
				ID:               "grab_soft_test",
				Accelerator:      req.Accelerator,
				AccountSelector:  req.AccountSelector,
				PreferredAccount: req.PreferredAccount,
				StrictAccount:    req.StrictAccount,
				Status:           models.GrabTicketQueued,
				QueuePosition:    1,
				CreatedAt:        now,
				UpdatedAt:        now,
				ExpiresAt:        now.Add(30 * time.Minute),
			}, false, nil
		},
	}
	srv := NewServer(nil, rt, nil, nil)
	cctx := callContext{stickyKey: "agent-soft-pin", clientName: "censoradv"}

	// 1. Passing single Colab email WITHOUT strict_account -> auto-converted to soft PreferredAccount!
	res1, _, err := srv.toolGrabGPU(ctx, cctx, map[string]any{
		"gpu":     "A100",
		"account": "preferred@example.com",
	})
	if err != nil {
		t.Fatalf("toolGrabGPU soft-pref failed: %v", err)
	}
	if len(captured) != 1 || captured[0].AccountSelector != "" || captured[0].PreferredAccount != "preferred@example.com" || captured[0].StrictAccount {
		t.Fatalf("expected Colab single email without strict_account to become soft PreferredAccount, got %+v", captured[0])
	}
	if !strings.Contains(res1.Content[0].Text, "soft_preference") || !strings.Contains(res1.Content[0].Text, "auto-spilling across full pool") {
		t.Fatalf("expected soft preference hint in MCP output, got: %s", res1.Content[0].Text)
	}

	// 2. Passing strict_account=true -> hard-pins AccountSelector!
	_, _, err = srv.toolGrabGPU(ctx, cctx, map[string]any{
		"gpu":            "A100",
		"account":        "preferred@example.com",
		"strict_account": true,
	})
	if err != nil {
		t.Fatalf("toolGrabGPU strict failed: %v", err)
	}
	if captured[1].AccountSelector != "preferred@example.com" || !captured[1].StrictAccount {
		t.Fatalf("expected strict_account=true to hard-pin AccountSelector, got %+v", captured[1])
	}

	// 3. SSH provider ALWAYS hard-pins AccountSelector (files live on specific host)!
	_, _, err = srv.toolGrabGPU(ctx, cctx, map[string]any{
		"gpu":      "A100",
		"provider": "ssh",
		"account":  "ssh-box-1",
	})
	if err != nil {
		t.Fatalf("toolGrabGPU ssh failed: %v", err)
	}
	if captured[2].AccountSelector != "ssh-box-1" || !captured[2].StrictAccount {
		t.Fatalf("expected SSH provider to keep hard AccountSelector, got %+v", captured[2])
	}

	// 4. Group selector ("group:research-core") stays enforced as AccountSelector!
	_, _, err = srv.toolGrabGPU(ctx, cctx, map[string]any{
		"gpu":     "A100",
		"account": "group:research-core",
	})
	if err != nil {
		t.Fatalf("toolGrabGPU group selector failed: %v", err)
	}
	if captured[3].AccountSelector != "group:research-core" || captured[3].PreferredAccount != "" {
		t.Fatalf("expected group: selector to stay AccountSelector, got %+v", captured[3])
	}
}

func TestMCPMinVRAMGBWiredToGrabAndAutoForcesHighMemOnA100(t *testing.T) {
	ctx := context.Background()
	var captured []models.GPUGrabRequest
	rt := &grabberAndQueueMockRuntime{
		grabberMockRuntime: newGrabberMockRuntime(),
		submitFn: func(_ context.Context, req models.GPUGrabRequest) (*models.GPUGrabTicket, bool, error) {
			captured = append(captured, req)
			now := time.Now().UTC()
			return &models.GPUGrabTicket{
				ID:          "grab_vram_1",
				Accelerator: req.Accelerator,
				HighMem:     req.HighMem,
				MinVRAMGB:   req.MinVRAMGB,
				Status:      models.GrabTicketQueued,
				CreatedAt:   now,
				UpdatedAt:   now,
				ExpiresAt:   now.Add(30 * time.Minute),
			}, false, nil
		},
	}
	srv := NewServer(nil, rt, nil, nil)
	cctx := callContext{stickyKey: "agent-vram", clientName: "tester"}

	// 1. Passing min_vram_gb=80 on A100 with high_mem=false auto-promotes HighMem=true & forwards MinVRAMGB=80!
	_, _, err := srv.toolGrabGPU(ctx, cctx, map[string]any{
		"gpu":         "A100",
		"high_mem":    false,
		"min_vram_gb": float64(80),
	})
	if err != nil {
		t.Fatalf("toolGrabGPU min_vram_gb=80 failed: %v", err)
	}
	if len(captured) != 1 || captured[0].MinVRAMGB != 80 || !captured[0].HighMem {
		t.Fatalf("expected MinVRAMGB=80 and auto-promoted HighMem=true, got %+v", captured[0])
	}

	// 2. Out-of-range min_vram_gb returns clean validation error.
	if _, _, err := srv.toolGrabGPU(ctx, cctx, map[string]any{
		"gpu":         "A100",
		"min_vram_gb": float64(-1),
	}); err == nil {
		t.Fatal("expected error for negative min_vram_gb")
	}
}
