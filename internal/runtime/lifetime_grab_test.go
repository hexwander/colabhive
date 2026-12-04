package runtime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/router"
)

func TestLifetimeEstimationReclaimClassificationAndWarmPoolGuard(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	proAcc := &models.Account{ID: "acc_pro", Provider: models.ProviderColab, SubscriptionTier: models.TierPro}
	ultraAcc := &models.Account{ID: "acc_ultra", Provider: models.ProviderColab, SubscriptionTier: models.TierAIUltra}
	sshNoExpiryAcc := &models.Account{ID: "acc_ssh_forever", Provider: models.ProviderSSH}
	expAt := now.Add(30 * time.Minute)
	sshAcc := &models.Account{
		ID:       "acc_ssh",
		Provider: models.ProviderSSH,
		Guardrails: models.ContributorGuardrails{
			ExpiresAt: &expAt,
		},
	}

	// 1. Colab Pro -> 12h ceiling; at 10.5h uptime (1.5h left) -> EXPIRING_SOON and ineligible for Warm Pool (< 2h).
	proSess := &models.RuntimeSession{
		ID:          "sess_pro_old",
		AccountID:   proAcc.ID,
		Provider:    models.ProviderColab,
		Accelerator: models.AcceleratorA100,
		Status:      models.SessionIdle,
		CreatedAt:   now.Add(-10*time.Hour - 30*time.Minute),
	}
	PopulateSessionLifetime(proSess, proAcc, now)
	if proSess.MaxLifetimeSec != int64(12*time.Hour/time.Second) {
		t.Fatalf("expected 12h max lifetime for Pro, got %d", proSess.MaxLifetimeSec)
	}
	if proSess.LifetimeStage != models.LifetimeStageExpiringSoon {
		t.Fatalf("expected EXPIRING_SOON at 10.5h/12h, got %s", proSess.LifetimeStage)
	}
	if hasSufficientWarmPoolLifetime(proSess, proAcc, now) {
		t.Fatalf("expected Pro A100 with 1.5h remaining to be rejected from warm pool (<2h)")
	}

	// 2. Colab AI Ultra -> 24h ceiling; at 10.5h uptime (13.5h left) -> HEALTHY and warm-pool eligible!
	ultraSess := &models.RuntimeSession{
		ID:          "sess_ultra_fresh",
		AccountID:   ultraAcc.ID,
		Provider:    models.ProviderColab,
		Accelerator: models.AcceleratorA100,
		Status:      models.SessionIdle,
		CreatedAt:   now.Add(-10*time.Hour - 30*time.Minute),
	}
	PopulateSessionLifetime(ultraSess, ultraAcc, now)
	if ultraSess.MaxLifetimeSec != int64(24*time.Hour/time.Second) {
		t.Fatalf("expected 24h max lifetime for AI Ultra, got %d", ultraSess.MaxLifetimeSec)
	}
	if ultraSess.LifetimeStage != models.LifetimeStageHealthy {
		t.Fatalf("expected HEALTHY at 10.5h/24h, got %s", ultraSess.LifetimeStage)
	}
	if !hasSufficientWarmPoolLifetime(ultraSess, ultraAcc, now) {
		t.Fatalf("expected AI Ultra A100 with 13.5h remaining to be warm-pool eligible")
	}

	// 3. Persistent SSH without ExpiresAt -> no fixed 12h/24h ceiling (MaxLifetimeSec == 0); SSH with ExpiresAt 30m away -> CRITICAL.
	sshNoExpSess := &models.RuntimeSession{
		ID:        "sess_ssh_noexp",
		AccountID: sshNoExpiryAcc.ID,
		Provider:  models.ProviderSSH,
		Status:    models.SessionIdle,
		CreatedAt: now.Add(-15 * time.Hour),
	}
	PopulateSessionLifetime(sshNoExpSess, sshNoExpiryAcc, now)
	if sshNoExpSess.MaxLifetimeSec != 0 || sshNoExpSess.LifetimeStage != models.LifetimeStageHealthy {
		t.Fatalf("expected persistent SSH without expiry MaxLifetimeSec=0 HEALTHY, got max=%d stage=%s", sshNoExpSess.MaxLifetimeSec, sshNoExpSess.LifetimeStage)
	}

	sshSess := &models.RuntimeSession{
		ID:        "sess_ssh",
		AccountID: sshAcc.ID,
		Provider:  models.ProviderSSH,
		Status:    models.SessionIdle,
		CreatedAt: now.Add(-5 * time.Hour),
	}
	PopulateSessionLifetime(sshSess, sshAcc, now)
	if sshSess.LifetimeStage != models.LifetimeStageCritical {
		t.Fatalf("expected SSH rental expiring in 30m to be CRITICAL, got %s", sshSess.LifetimeStage)
	}

	// 4. Upstream reclaim attribution: MAX_LIFETIME_REACHED vs IDLE_TIMEOUT_RECLAIMED vs UPSTREAM_PREEMPTED.
	nearCap := &models.RuntimeSession{
		ID:        "sess_near_cap",
		AccountID: proAcc.ID,
		Provider:  models.ProviderColab,
		CreatedAt: now.Add(-11*time.Hour - 30*time.Minute),
	}
	rCap, _ := ClassifyUpstreamReclaim(nearCap, proAcc, now)
	if rCap != models.TerminationMaxLifetimeReached {
		t.Fatalf("expected MAX_LIFETIME_REACHED at 11.5h/12h, got %s", rCap)
	}

	lastExecOld := now.Add(-55 * time.Minute)
	idleSess := &models.RuntimeSession{
		ID:              "sess_idle",
		AccountID:       ultraAcc.ID,
		Provider:        models.ProviderColab,
		CreatedAt:       now.Add(-3 * time.Hour),
		LastExecutionAt: &lastExecOld,
		Resources: &models.VMResourceTelemetry{
			GPUs: []models.VMGPUTelemetry{{Name: "A100", GPUUtilization: 0.0}},
		},
	}
	rIdle, _ := ClassifyUpstreamReclaim(idleSess, ultraAcc, now)
	if rIdle != models.TerminationIdleTimeoutReclaimed {
		t.Fatalf("expected IDLE_TIMEOUT_RECLAIMED after 55m idle, got %s", rIdle)
	}

	lastExecRecent := now.Add(-2 * time.Minute)
	busySess := &models.RuntimeSession{
		ID:              "sess_preempt",
		AccountID:       ultraAcc.ID,
		Provider:        models.ProviderColab,
		CreatedAt:       now.Add(-3 * time.Hour),
		LastExecutionAt: &lastExecRecent,
		Resources: &models.VMResourceTelemetry{
			GPUs: []models.VMGPUTelemetry{{Name: "A100", GPUUtilization: 0.92}},
		},
	}
	rPreempt, _ := ClassifyUpstreamReclaim(busySess, ultraAcc, now)
	if rPreempt != models.TerminationUpstreamPreempted {
		t.Fatalf("expected UPSTREAM_PREEMPTED on active GPU, got %s", rPreempt)
	}

	// 5. ReleaseToWarmPool MUST reject a Colab A100 with < 2h remaining lifetime with ErrWarmPoolIneligible.
	origNow := warmPoolNow
	warmPoolNow = func() time.Time { return now }
	defer func() { warmPoolNow = origNow }()

	st := newWarmPoolTestStore()
	proAcc.Enabled = true
	proAcc.Health = models.HealthHealthy
	_ = st.SaveAccount(context.Background(), proAcc)
	_ = st.SaveSession(context.Background(), proSess)
	rtr := newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, proAcc)
	eng := NewConcreteEngine(st, nil, rtr, nil, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	if _, err := eng.ReleaseToWarmPool(context.Background(), proSess.ID, 20*time.Minute); !errors.Is(err, ErrWarmPoolIneligible) {
		t.Fatalf("expected ErrWarmPoolIneligible for near-expiry Pro A100, got %v", err)
	}
}

func TestBackgroundGrabQueueDedupWarmHoldLongPollAndCancel(t *testing.T) {
	origIntervals := grabBaseIntervals
	origJitter := grabJitterFactor
	grabBaseIntervals = []time.Duration{15 * time.Millisecond, 25 * time.Millisecond}
	grabJitterFactor = 0
	defer func() {
		grabBaseIntervals = origIntervals
		grabJitterFactor = origJitter
	}()

	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := &models.Account{
		ID:               "acc_grab_1",
		Email:            "ultra-demo@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		MaxConcurrentVMs: 4,
	}
	_ = st.SaveAccount(ctx, acc)
	rtr := newMockWarmPoolRouter(models.RouterPolicy{
		WarmPoolScarceGPUs: true,
		WarmPoolTTLMin:     20,
	}, acc)

	// Start in DemoMode so CreateSession succeeds deterministically without network calls.
	eng := NewConcreteEngine(st, nil, rtr, nil, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	tk, dedup, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Accelerator: models.AcceleratorA100,
		MaxWaitMin:  15,
		HoldWarmMin: 20,
		StickyKey:   "mcp-agent-1",
		APIKeyID:    "key-tenant-a",
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab failed: %v", err)
	}
	if dedup {
		t.Fatalf("expected first submission deduplicated=false")
	}

	// Tenant isolation: another API key must get ErrGrabTicketForbidden.
	if _, fErr := eng.GetGPUGrabTicket(ctx, tk.ID, "key-tenant-b", 0); !errors.Is(fErr, ErrGrabTicketForbidden) {
		t.Fatalf("expected ErrGrabTicketForbidden for cross-tenant ticket access, got %v", fErr)
	}

	// Bounded long-poll should wake immediately once background poller acquires the A100!
	readyTk, err := eng.GetGPUGrabTicket(ctx, tk.ID, "key-tenant-a", 5)
	if err != nil {
		t.Fatalf("GetGPUGrabTicket long-poll failed: %v", err)
	}
	if readyTk.Status != models.GrabTicketReady || readyTk.SessionID == "" {
		t.Fatalf("expected ticket READY with session_id, got status=%s session=%q msg=%s", readyTk.Status, readyTk.SessionID, readyTk.StatusMessage)
	}
	if !readyTk.WarmPoolHeld || readyTk.WarmPoolUntil == nil {
		t.Fatalf("expected acquired scarce Colab A100 to be auto-held in warm pool until claimed")
	}

	// Test dedup + cancel using a paused router/account that cannot immediately allocate.
	st2 := newWarmPoolTestStore()
	rtr2 := newMockWarmPoolRouter(models.RouterPolicy{})
	eng2 := NewConcreteEngine(st2, nil, rtr2, nil, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer func() { _ = eng2.Close() }()
	grabBaseIntervals = []time.Duration{5 * time.Second}

	t1, d1, err := eng2.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Accelerator:    models.AcceleratorG4,
		MaxWaitMin:     10,
		StickyKey:      "sticky-dedup",
		IdempotencyKey: "idem-g4",
	})
	if err != nil || d1 {
		t.Fatalf("unexpected t1 err=%v dedup=%v", err, d1)
	}
	t2, d2, err := eng2.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Accelerator:    models.AcceleratorG4,
		MaxWaitMin:     10,
		StickyKey:      "sticky-dedup",
		IdempotencyKey: "idem-g4",
	})
	if err != nil || !d2 || t2.ID != t1.ID {
		t.Fatalf("expected deduplicated ticket %s, got id=%v dedup=%v err=%v", t1.ID, t2, d2, err)
	}

	cancelled, err := eng2.CancelGPUGrabTicket(ctx, t1.ID, "")
	if err != nil || cancelled.Status != models.GrabTicketCancelled {
		t.Fatalf("expected CANCELLED ticket, got %+v err=%v", cancelled, err)
	}
}

type simpleTestHub struct {
	ch chan models.WSEvent
}

func (h *simpleTestHub) Publish(ev models.WSEvent) {
	select {
	case h.ch <- ev:
	default:
	}
}

func (h *simpleTestHub) Subscribe(_ context.Context) (<-chan models.WSEvent, func()) {
	return h.ch, func() {}
}

func (h *simpleTestHub) ClientCount() int { return 1 }

func TestGrabQueueWakesImmediatelyOnNewAccountEvent(t *testing.T) {
	origIntervals := grabBaseIntervals
	origJitter := grabJitterFactor
	// Deliberately long 60s backoff: without EventHub wakeup, this test would time out!
	grabBaseIntervals = []time.Duration{60 * time.Second}
	grabJitterFactor = 0
	defer func() {
		grabBaseIntervals = origIntervals
		grabJitterFactor = origJitter
	}()

	ctx := context.Background()
	st := newWarmPoolTestStore()
	rtr := newMockWarmPoolRouter(models.RouterPolicy{})
	hub := &simpleTestHub{ch: make(chan models.WSEvent, 8)}

	eng := NewConcreteEngine(st, nil, rtr, hub, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	tk, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Accelerator: models.AcceleratorA100,
		MaxWaitMin:  15,
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab failed: %v", err)
	}
	// Let attempt #1 fail (empty pool -> enters 60s backoff).
	time.Sleep(40 * time.Millisecond)

	// Now user adds a brand-new healthy AI Ultra account and EventHub publishes WSEventAccountUpdated!
	newAcc := &models.Account{
		ID:               "acc_brand_new_ultra",
		Email:            "new-ultra@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    2500,
		SchedulableCU:    2500,
		MaxConcurrentVMs: 4,
	}
	_ = st.SaveAccount(ctx, newAcc)
	rtr.mu.Lock()
	rtr.accounts = append(rtr.accounts, newAcc)
	rtr.mu.Unlock()
	hub.Publish(models.WSEvent{Type: models.WSEventAccountUpdated, Payload: newAcc})

	// Bounded long-poll MUST wake within ~1s (NOT 60s!) and return READY!
	ready, err := eng.GetGPUGrabTicket(ctx, tk.ID, "", 3)
	if err != nil {
		t.Fatalf("GetGPUGrabTicket failed: %v", err)
	}
	if ready.Status != models.GrabTicketReady || ready.SessionID == "" {
		t.Fatalf("expected immediate READY after new account event, got status=%s msg=%s", ready.Status, ready.StatusMessage)
	}
}

func TestSanitizeHTTPStatusBodyCollapsesGoogleHTML503(t *testing.T) {
	googleHTML := `<!DOCTYPE html><html lang=en><meta charset=utf-8><title>Error 503 (Server Error)!!1</title><style>*{margin:0;padding:0}#logo{background:url(//www.google.com/images/errors/robot.png)}</style><a href=//www.google.com/></a><p><b>503.</b> <ins>That's an error.</ins><p><ins>That's all we know.</ins>`
	err := &httpStatusError{StatusCode: 503, Body: googleHTML}
	got := err.Error()
	if strings.Contains(got, "<style>") || strings.Contains(got, "robot.png") {
		t.Fatalf("expected raw HTML CSS to be stripped, got: %s", got)
	}
	if !strings.Contains(got, "503") || !strings.Contains(got, "HTML error page omitted") {
		t.Fatalf("expected concise 503 summary, got: %s", got)
	}
}

func TestGrabQueueIgnoresRoutineUpdatesAndPreventsHeadOfLineStarvation(t *testing.T) {
	origIntervals := grabBaseIntervals
	origJitter := grabJitterFactor
	grabBaseIntervals = []time.Duration{60 * time.Second}
	grabJitterFactor = 0
	defer func() {
		grabBaseIntervals = origIntervals
		grabJitterFactor = origJitter
	}()

	ctx := context.Background()
	st := newWarmPoolTestStore()
	hub := &simpleTestHub{ch: make(chan models.WSEvent, 32)}

	fullAcc := &models.Account{
		ID:                "acc_full",
		Email:             "full@example.com",
		Provider:          models.ProviderColab,
		SubscriptionTier:  models.TierAIUltra,
		Enabled:           true,
		Health:            models.HealthActiveWorking,
		PaidCUBalance:     500,
		SchedulableCU:     500,
		ActiveAssignments: 2,
		MaxConcurrentVMs:  2, // FULL (2/2)
	}
	freeAcc := &models.Account{
		ID:                "acc_free",
		Email:             "free@example.com",
		Provider:          models.ProviderColab,
		SubscriptionTier:  models.TierAIUltra,
		Enabled:           true,
		Health:            models.HealthHealthy,
		PaidCUBalance:     500,
		SchedulableCU:     500,
		ActiveAssignments: 0,
		MaxConcurrentVMs:  2, // FREE (0/2)
	}
	_ = st.SaveAccount(ctx, fullAcc)
	_ = st.SaveAccount(ctx, freeAcc)
	rtr := newMockWarmPoolRouter(models.RouterPolicy{}, fullAcc, freeAcc)

	eng := NewConcreteEngine(st, nil, rtr, hub, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	// Ticket 1 pins the FULL 2/2 account; Ticket 2 requests H100 on the FREE account!
	tFull, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:            "pinned-full",
		Accelerator:     models.AcceleratorA100,
		AccountSelector: fullAcc.Email,
		MaxWaitMin:      30,
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab tFull failed: %v", err)
	}
	tFree, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:            "free-h100",
		Accelerator:     models.AcceleratorH100,
		AccountSelector: freeAcc.Email,
		MaxWaitMin:      30,
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab tFree failed: %v", err)
	}

	// Simulate 15 routine 10s CU-burn WSEventAccountUpdated ticks on BOTH accounts (no new free slots!).
	for i := 0; i < 15; i++ {
		cpFull := *fullAcc
		cpFull.PaidCUBalance -= 0.1
		hub.Publish(models.WSEvent{Type: models.WSEventAccountUpdated, Payload: &cpFull})
	}

	// Ticket 2 (H100 on free account) MUST NOT be starved by Ticket 1 and MUST succeed immediately!
	readyFree, err := eng.GetGPUGrabTicket(ctx, tFree.ID, "", 3)
	if err != nil || readyFree.Status != models.GrabTicketReady {
		t.Fatalf("expected tFree H100 to acquire immediately without starvation, got %+v err=%v", readyFree, err)
	}

	// Ticket 1 (pinned to full 2/2 account) MUST have 0 wasted Google attempts (skipped cleanly)!
	// With parallel multi-account probing, wait briefly for tFull's async worker to record the 2/2 skip message.
	var waitFull *models.GPUGrabTicket
	deadline := time.Now().Add(2 * time.Second)
	for {
		waitFull, err = eng.GetGPUGrabTicket(ctx, tFull.ID, "", 0)
		if err != nil {
			t.Fatalf("GetGPUGrabTicket tFull failed: %v", err)
		}
		if waitFull.Attempts != 0 {
			t.Fatalf("expected 0 wasted probes on full 2/2 account despite 15 routine update events, got attempts=%d msg=%s", waitFull.Attempts, waitFull.StatusMessage)
		}
		if strings.Contains(waitFull.StatusMessage, "2/2") || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(waitFull.StatusMessage, "2/2") {
		t.Fatalf("expected clear full-slot waiting message, got: %s", waitFull.StatusMessage)
	}

	// Now free 1 slot on fullAcc (2/2 -> 1/2) and publish WSEventAccountUpdated -> MUST wake tFull in 0ms!
	freed := *fullAcc
	freed.ActiveAssignments = 1
	_ = st.SaveAccount(ctx, &freed)
	hub.Publish(models.WSEvent{Type: models.WSEventAccountUpdated, Payload: &freed})

	readyFull, err := eng.GetGPUGrabTicket(ctx, tFull.ID, "", 3)
	if err != nil || readyFull.Status != models.GrabTicketReady {
		t.Fatalf("expected tFull to wake immediately when slot freed (2/2->1/2), got %+v err=%v", readyFull, err)
	}
}

func TestExclusiveLeaseLockZeroWaitCrossFleetHandoffAndFairShare(t *testing.T) {
	origIntervals := grabBaseIntervals
	origJitter := grabJitterFactor
	grabBaseIntervals = []time.Duration{60 * time.Second}
	grabJitterFactor = 0
	defer func() {
		grabBaseIntervals = origIntervals
		grabJitterFactor = origJitter
	}()

	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := &models.Account{
		ID:               "acc_lease_ultra",
		Email:            "ultra-lease@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    1000,
		SchedulableCU:    1000,
		MaxConcurrentVMs: 1, // Single precious A100 slot!
	}
	_ = st.SaveAccount(ctx, acc)
	rtr := newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, acc)
	eng := NewConcreteEngine(st, nil, rtr, nil, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	// 1. Antigravity agent acquires the A100 -> automatically gets exclusive lease lock!
	sessA, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "ag-train",
		Accelerator: models.AcceleratorA100,
		CallerName:  "antigravity",
		StickyKey:   "ag-worker-1",
		LeaseHolder: "antigravity:w1",
		LeaseTask:   "Qwen-72B eval",
	})
	if err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}
	if sessA.LeaseState != models.LeaseStateLocked || sessA.LeaseHolder != "antigravity:w1" {
		t.Fatalf("expected exclusive lease for antigravity:w1, got state=%s holder=%q", sessA.LeaseState, sessA.LeaseHolder)
	}

	// 2. Orca agent attempting to touch sessA MUST be rejected with *SessionLockedError!
	if lErr := eng.CheckSessionLeaseAccess(sessA, "orca:task-2", false); lErr == nil {
		t.Fatalf("expected SessionLockedError when orca:task-2 tries to touch antigravity:w1's GPU")
	} else {
		var lockedErr *SessionLockedError
		if !errors.As(lErr, &lockedErr) || lockedErr.Holder != "antigravity:w1" {
			t.Fatalf("unexpected lock error: %v", lErr)
		}
	}

	// Mark account full (1/1) so Orca's queued ticket waits for handoff rather than spawning a 2nd VM.
	acc.ActiveAssignments = 1
	_ = st.SaveAccount(ctx, acc)

	// 3. Orca joins the background grab queue for A100 while the single slot (1/1) is occupied.
	orcaTicket, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:            "orca-eval",
		Accelerator:     models.AcceleratorA100,
		AccountSelector: acc.Email,
		CallerName:      "orca",
		CallerGroup:     "orca",
		LeaseHolder:     "orca:task-2",
		LeaseTask:       "Codex benchmark",
		Priority:        "high",
		MaxWaitMin:      30,
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab failed: %v", err)
	}
	time.Sleep(30 * time.Millisecond)

	// 4. Antigravity finishes and calls ReleaseSessionLease -> MUST sanitize VRAM & hand off
	//    in 0ms directly to Orca's waiting ticket with exclusive lease transferred to orca:task-2!
	rel, err := eng.ReleaseSessionLease(ctx, sessA.ID, "antigravity:w1", false, 20*time.Minute)
	if err != nil {
		t.Fatalf("ReleaseSessionLease failed: %v", err)
	}
	if rel.Action != "handed_off" || rel.HandedOffTicketID != orcaTicket.ID || rel.HandedOffHolder != "orca:task-2" {
		t.Fatalf("expected 0ms direct handoff to orca:task-2 (%s), got %+v", orcaTicket.ID, rel)
	}

	// Verify Orca's ticket is immediately READY pointing to the exact reused A100 session!
	readyOrca, err := eng.GetGPUGrabTicket(ctx, orcaTicket.ID, "", 1)
	if err != nil || readyOrca.Status != models.GrabTicketReady || readyOrca.SessionID != sessA.ID {
		t.Fatalf("expected Orca ticket READY with reused session %s, got %+v err=%v", sessA.ID, readyOrca, err)
	}

	// Verify the session is now locked to orca:task-2 and rejects antigravity:w1!
	reloaded, err := eng.GetSession(ctx, sessA.ID)
	if err != nil {
		t.Fatalf("GetSession failed: %v", err)
	}
	if reloaded.LeaseHolder != "orca:task-2" {
		t.Fatalf("expected reloaded LeaseHolder=orca:task-2, got %q", reloaded.LeaseHolder)
	}
	if err := eng.CheckSessionLeaseAccess(reloaded, "antigravity:w1", false); err == nil {
		t.Fatalf("expected antigravity:w1 to be locked out after handing off to orca:task-2")
	}

	// 5. Verify Fair-Share priority ordering: Orca vs Antigravity when Antigravity was just served.
	now := time.Now().UTC()
	lastServed := map[string]time.Time{"antigravity": now}
	agCand := &grabTicketEntry{
		ticket: &models.GPUGrabTicket{CreatedAt: now.Add(-1 * time.Minute)},
		req:    models.GPUGrabRequest{Priority: "normal", CallerGroup: "antigravity"},
	}
	orcaCand := &grabTicketEntry{
		ticket: &models.GPUGrabTicket{CreatedAt: now},
		req:    models.GPUGrabRequest{Priority: "normal", CallerGroup: "orca"},
	}
	if !grabTicketBeats(orcaCand, agCand, lastServed) {
		t.Fatalf("expected Fair-Share to favor unserved 'orca' over recently served 'antigravity'")
	}
}

func TestGrabQueuePersistsAndRestoresAcrossRestart(t *testing.T) {
	origIntervals := grabBaseIntervals
	origJitter := grabJitterFactor
	grabBaseIntervals = []time.Duration{25 * time.Millisecond}
	grabJitterFactor = 0
	defer func() {
		grabBaseIntervals = origIntervals
		grabJitterFactor = origJitter
	}()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st := newWarmPoolTestStore()

	accWait := &models.Account{
		ID:                "acc_persist_wait",
		Email:             "wait@example.com",
		Provider:          models.ProviderColab,
		SubscriptionTier:  models.TierAIUltra,
		Enabled:           true,
		Health:            models.HealthActiveWorking,
		PaidCUBalance:     500,
		SchedulableCU:     500,
		ActiveAssignments: 1,
		MaxConcurrentVMs:  1, // FULL during engine #1 lifetime
	}
	accReady := &models.Account{
		ID:                "acc_persist_ready",
		Email:             "ready@example.com",
		Provider:          models.ProviderColab,
		SubscriptionTier:  models.TierAIUltra,
		Enabled:           true,
		Health:            models.HealthHealthy,
		PaidCUBalance:     500,
		SchedulableCU:     500,
		ActiveAssignments: 0,
		MaxConcurrentVMs:  2,
	}
	_ = st.SaveAccount(ctx, accWait)
	_ = st.SaveAccount(ctx, accReady)
	rtr := newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, accWait, accReady)

	eng1 := NewConcreteEngine(st, nil, rtr, nil, Options{
		DemoMode:               true,
		DisableBackgroundLoops: true,
		DataDir:                tmpDir,
	})

	// Ticket 1 waits because accWait is 1/1; Ticket 2 acquires immediately on accReady.
	tWait, _, err := eng1.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:            "survive-restart-queued",
		Accelerator:     models.AcceleratorA100,
		AccountSelector: accWait.Email,
		CallerGroup:     "orca",
		LeaseHolder:     "orca:survive",
		MaxWaitMin:      30,
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab tWait failed: %v", err)
	}
	tReady, _, err := eng1.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:            "survive-restart-ready",
		Accelerator:     models.AcceleratorH100,
		AccountSelector: accReady.Email,
		CallerGroup:     "antigravity",
		LeaseHolder:     "antigravity:done",
		MaxWaitMin:      30,
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab tReady failed: %v", err)
	}

	gotReady1, err := eng1.GetGPUGrabTicket(ctx, tReady.ID, "", 3)
	if err != nil || gotReady1.Status != models.GrabTicketReady || gotReady1.SessionID == "" {
		t.Fatalf("expected tReady to become READY before restart, got %+v err=%v", gotReady1, err)
	}
	time.Sleep(40 * time.Millisecond)

	// Simulate ColabHive daemon restart!
	_ = eng1.Close()

	// Free slot on accWait before engine #2 boots so restored ticket can immediately acquire!
	accWait.ActiveAssignments = 0
	_ = st.SaveAccount(ctx, accWait)

	eng2 := NewConcreteEngine(st, nil, rtr, nil, Options{
		DemoMode:               true,
		DisableBackgroundLoops: true,
		DataDir:                tmpDir,
	})
	defer func() { _ = eng2.Close() }()

	// 1. Completed READY ticket MUST still be queryable after restart (no ErrGrabTicketNotFound!).
	gotReady2, err := eng2.GetGPUGrabTicket(ctx, tReady.ID, "", 0)
	if err != nil || gotReady2.Status != models.GrabTicketReady || gotReady2.SessionID != gotReady1.SessionID {
		t.Fatalf("expected READY ticket %s to persist across restart with session %s, got %+v err=%v",
			tReady.ID, gotReady1.SessionID, gotReady2, err)
	}

	// 2. Queued ticket MUST auto-resume on boot and acquire now that accWait has a free slot!
	gotWait2, err := eng2.GetGPUGrabTicket(ctx, tWait.ID, "", 3)
	if err != nil || gotWait2.Status != models.GrabTicketReady || gotWait2.SessionID == "" {
		t.Fatalf("expected QUEUED ticket %s to restore & resume across restart, got %+v err=%v", tWait.ID, gotWait2, err)
	}
}

func TestWatchdogSmartLeaseReclaimAndActiveGPUProtection(t *testing.T) {
	origIntervals := grabBaseIntervals
	origJitter := grabJitterFactor
	origIdleDur := idleLeaseReclaimDur
	origWarmNow := warmPoolNow
	origGrabNow := grabQueueNow
	grabBaseIntervals = []time.Duration{60 * time.Second}
	grabJitterFactor = 0
	idleLeaseReclaimDur = 10 * time.Minute
	now := time.Now().UTC().Truncate(time.Second)
	warmPoolNow = func() time.Time { return now }
	grabQueueNow = func() time.Time { return now }
	defer func() {
		grabBaseIntervals = origIntervals
		grabJitterFactor = origJitter
		idleLeaseReclaimDur = origIdleDur
		warmPoolNow = origWarmNow
		grabQueueNow = origGrabNow
	}()

	ctx := context.Background()
	st := newWarmPoolTestStore()

	mkAcc := func(id, email string) *models.Account {
		a := &models.Account{
			ID:                id,
			Email:             email,
			Provider:          models.ProviderColab,
			SubscriptionTier:  models.TierAIUltra,
			Enabled:           true,
			Health:            models.HealthActiveWorking,
			PaidCUBalance:     800,
			SchedulableCU:     800,
			ActiveAssignments: 1,
			MaxConcurrentVMs:  1,
		}
		_ = st.SaveAccount(ctx, a)
		return a
	}

	accActive := mkAcc("acc_wd_active", "wd-active@example.com")
	accCrashed := mkAcc("acc_wd_crashed", "wd-crashed@example.com")
	accHog := mkAcc("acc_wd_hog", "wd-hog@example.com")
	accAband := mkAcc("acc_wd_aband", "wd-aband@example.com")

	rtr := newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, accActive, accCrashed, accHog, accAband)
	eng := NewConcreteEngine(st, nil, rtr, nil, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	expiredAt := now.Add(-2 * time.Minute)
	futureAt := now.Add(45 * time.Minute)
	staleExec := now.Add(-20 * time.Minute)
	freshSample := now.Add(-10 * time.Second)
	created := now.Add(-1 * time.Hour)

	// Case A: Expired lease, NO tracked worker, BUT GPU is actively computing at 85% -> MUST auto-extend!
	sessActive := &models.RuntimeSession{
		ID:               "sess_wd_active",
		Name:             "active-train",
		AccountID:        accActive.ID,
		AccountEmail:     accActive.Email,
		Accelerator:      models.AcceleratorA100,
		Status:           models.SessionIdle,
		LeaseID:          "lease_active",
		LeaseHolder:      "antigravity:train-1",
		LeaseAcquiredAt:  &created,
		LeaseExpiresAt:   &expiredAt,
		LeaseState:       models.LeaseStateLocked,
		LastExecutionAt:  &staleExec,
		CreatedAt:        created,
		Resources: &models.VMResourceTelemetry{
			SampledAt: freshSample,
			GPUs:      []models.VMGPUTelemetry{{Name: "NVIDIA A100-SXM4-80GB", GPUUtilization: 0.85}},
		},
	}
	_ = st.SaveSession(ctx, sessActive)

	// Case B: Crashed agent (expired lease, 0% GPU load) while another agent is waiting -> MUST clean & hand off 0ms!
	sessCrashed := &models.RuntimeSession{
		ID:              "sess_wd_crashed",
		Name:            "crashed-job",
		AccountID:       accCrashed.ID,
		AccountEmail:    accCrashed.Email,
		Accelerator:     models.AcceleratorA100,
		Status:          models.SessionIdle,
		LeaseID:         "lease_crashed",
		LeaseHolder:     "orca:crashed",
		LeaseAcquiredAt: &created,
		LeaseExpiresAt:  &expiredAt,
		LeaseState:      models.LeaseStateLocked,
		LastExecutionAt: &staleExec,
		CreatedAt:       created,
		Resources: &models.VMResourceTelemetry{
			SampledAt: freshSample,
			GPUs:      []models.VMGPUTelemetry{{Name: "NVIDIA A100-SXM4-80GB", GPUUtilization: 0.0}},
		},
	}
	_ = st.SaveSession(ctx, sessCrashed)

	// Case C: Idle hog (unexpired 45m TTL, confirmed 1% GPU load, idle 20m >= 10m threshold) while another agent waits!
	sessHog := &models.RuntimeSession{
		ID:              "sess_wd_hog",
		Name:            "idle-hog",
		AccountID:       accHog.ID,
		AccountEmail:    accHog.Email,
		Accelerator:     models.AcceleratorA100,
		Status:          models.SessionIdle,
		LeaseID:         "lease_hog",
		LeaseHolder:     "antigravity:sleeper",
		LeaseAcquiredAt: &staleExec,
		LeaseExpiresAt:  &futureAt,
		LeaseState:      models.LeaseStateLocked,
		LastExecutionAt: &staleExec,
		CreatedAt:       created,
		Resources: &models.VMResourceTelemetry{
			SampledAt: freshSample,
			GPUs:      []models.VMGPUTelemetry{{Name: "NVIDIA A100-SXM4-80GB", GPUUtilization: 0.01}},
		},
	}
	_ = st.SaveSession(ctx, sessHog)

	// Case D: Abandoned grab-queue warm reservation (WarmPoolHeld=true, expired) while another agent waits!
	sessAband := &models.RuntimeSession{
		ID:              "sess_wd_aband",
		Name:            "abandoned-grab",
		AccountID:       accAband.ID,
		AccountEmail:    accAband.Email,
		Accelerator:     models.AcceleratorA100,
		Status:          models.SessionIdle,
		WarmPoolHeld:    true,
		WarmPoolUntil:   &expiredAt,
		LeaseID:         "lease_ghost",
		LeaseHolder:     "antigravity:ghost",
		LeaseAcquiredAt: &staleExec,
		LeaseExpiresAt:  &expiredAt,
		LeaseState:      models.LeaseStateLocked,
		CreatedAt:       created,
	}
	_ = st.SaveSession(ctx, sessAband)

	// Enqueue waiting grab tickets targeting each reclaimable account (all accounts are 1/1 full).
	tWaitCrashed, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:            "wait-crashed",
		Accelerator:     models.AcceleratorA100,
		AccountSelector: accCrashed.Email,
		CallerGroup:     "antigravity",
		LeaseHolder:     "antigravity:waiter-crashed",
		MaxWaitMin:      30,
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab tWaitCrashed failed: %v", err)
	}
	tWaitHog, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:            "wait-hog",
		Accelerator:     models.AcceleratorA100,
		AccountSelector: accHog.Email,
		CallerGroup:     "orca",
		LeaseHolder:     "orca:waiter-hog",
		MaxWaitMin:      30,
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab tWaitHog failed: %v", err)
	}
	tWaitAband, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:            "wait-aband",
		Accelerator:     models.AcceleratorA100,
		AccountSelector: accAband.Email,
		CallerGroup:     "orca",
		LeaseHolder:     "orca:rescuer",
		MaxWaitMin:      30,
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab tWaitAband failed: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	// Run a single watchdog sweep!
	eng.SweepKeepaliveAndZombiesOnce(ctx, false)

	// Verify Case A: Active 85% GPU training was protected & auto-extended (+15m)!
	gotActive, _ := eng.GetSession(ctx, sessActive.ID)
	if gotActive == nil || gotActive.LeaseHolder != "antigravity:train-1" || gotActive.LeaseExpiresAt == nil || !gotActive.LeaseExpiresAt.After(now) {
		t.Fatalf("expected active 85%% GPU session to keep lock & auto-extend LeaseExpiresAt, got %+v", gotActive)
	}

	// Verify Case B: Crashed agent's expired lease was cleaned & handed off in 0ms to tWaitCrashed!
	gotTCrashed, err := eng.GetGPUGrabTicket(ctx, tWaitCrashed.ID, "", 1)
	if err != nil || gotTCrashed.Status != models.GrabTicketReady || gotTCrashed.SessionID != sessCrashed.ID {
		t.Fatalf("expected crashed GPU to hand off to tWaitCrashed (%s), got %+v err=%v", sessCrashed.ID, gotTCrashed, err)
	}
	gotCrashedSess, _ := eng.GetSession(ctx, sessCrashed.ID)
	if gotCrashedSess.LeaseHolder != "antigravity:waiter-crashed" {
		t.Fatalf("expected sessCrashed LeaseHolder=antigravity:waiter-crashed, got %q", gotCrashedSess.LeaseHolder)
	}

	// Verify Case C: Zero-work idle hog was reclaimed early & handed off in 0ms to tWaitHog, locking out sleeper!
	gotTHog, err := eng.GetGPUGrabTicket(ctx, tWaitHog.ID, "", 1)
	if err != nil || gotTHog.Status != models.GrabTicketReady || gotTHog.SessionID != sessHog.ID {
		t.Fatalf("expected idle-hogged GPU to reclaim & hand off to tWaitHog (%s), got %+v err=%v", sessHog.ID, gotTHog, err)
	}
	gotHogSess, _ := eng.GetSession(ctx, sessHog.ID)
	if gotHogSess.LeaseHolder != "orca:waiter-hog" {
		t.Fatalf("expected sessHog LeaseHolder=orca:waiter-hog, got %q", gotHogSess.LeaseHolder)
	}
	if lErr := eng.CheckSessionLeaseAccess(gotHogSess, "antigravity:sleeper", false); lErr == nil {
		t.Fatalf("expected reclaimed idle sleeper to be locked out if it wakes up later")
	}

	// Verify Case D: Abandoned warm reservation was rescued & handed off in 0ms instead of destroyed!
	gotTAband, err := eng.GetGPUGrabTicket(ctx, tWaitAband.ID, "", 1)
	if err != nil || gotTAband.Status != models.GrabTicketReady || gotTAband.SessionID != sessAband.ID {
		t.Fatalf("expected abandoned reservation to rescue & hand off to tWaitAband (%s), got %+v err=%v", sessAband.ID, gotTAband, err)
	}
	gotAbandSess, _ := eng.GetSession(ctx, sessAband.ID)
	if gotAbandSess.Status == models.SessionStopped || gotAbandSess.LeaseHolder != "orca:rescuer" {
		t.Fatalf("expected sessAband alive and locked to orca:rescuer, got status=%s holder=%q", gotAbandSess.Status, gotAbandSess.LeaseHolder)
	}
}

func TestGrabQueueParallelMultiAccountProbingAndFast503Recovery(t *testing.T) {
	origIntervals := grabBaseIntervals
	origJitter := grabJitterFactor
	origLimit := grabWorkerLimit
	origHedge := grabHedgeWidth
	grabBaseIntervals = []time.Duration{50 * time.Millisecond}
	grabJitterFactor = 0
	grabWorkerLimit = 3
	grabHedgeWidth = 1
	defer func() {
		grabBaseIntervals = origIntervals
		grabJitterFactor = origJitter
		grabWorkerLimit = origLimit
		grabHedgeWidth = origHedge
	}()

	ctx := context.Background()
	var (
		mu              sync.Mutex
		inFlightPerTok  = map[string]int{}
		maxInFlightTok  = map[string]int{}
		getAssignCount  atomic.Int32
		postAssignCount atomic.Int32
		maxTotalInFlight atomic.Int32
		curTotalInFlight atomic.Int32
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
			getAssignCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-tok","acc":"A100"}`))
			return
		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
			postAssignCount.Add(1)
			cur := curTotalInFlight.Add(1)
			for {
				prev := maxTotalInFlight.Load()
				if cur <= prev || maxTotalInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			mu.Lock()
			inFlightPerTok[tok]++
			if inFlightPerTok[tok] > maxInFlightTok[tok] {
				maxInFlightTok[tok] = inFlightPerTok[tok]
			}
			mu.Unlock()
			defer func() {
				curTotalInFlight.Add(-1)
				mu.Lock()
				inFlightPerTok[tok]--
				mu.Unlock()
			}()

			// Accounts 1 & 2 simulate Google's slow 503 hold (250ms); Account 3 succeeds quickly (30ms)!
			if tok == "tok_acc1" || tok == "tok_acc2" {
				time.Sleep(250 * time.Millisecond)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("<html><title>Error 503</title></html>"))
				return
			}
			time.Sleep(30 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(")]}'\n" + `{"endpoint":"gpu-a100-hm-euw4a0-fastwin","runtimeProxyInfo":{"token":"ptok","tokenExpiresInSeconds":3600,"url":"` + srv.URL + `"}}`))
			return
		case r.URL.Path == "/api/sessions" && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"jsess-1","kernel":{"id":"kern-1"}}`))
			return
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	st := newWarmPoolTestStore()
	mkAcc := func(id, email, tok string) *models.Account {
		a := &models.Account{
			ID:               id,
			Email:            email,
			Provider:         models.ProviderColab,
			SubscriptionTier: models.TierAIUltra,
			Enabled:          true,
			Health:           models.HealthHealthy,
			PaidCUBalance:    1000,
			SchedulableCU:    1000,
			MaxConcurrentVMs: 2,
		}
		_ = st.SaveAccount(ctx, a)
		return a
	}
	acc1 := mkAcc("acc_par_1", "par1@example.com", "tok_acc1")
	acc2 := mkAcc("acc_par_2", "par2@example.com", "tok_acc2")
	acc3 := mkAcc("acc_par_3", "par3@example.com", "tok_acc3")

	poolStub := &parallelGrabPoolStub{
		st: st,
		tokens: map[string]string{
			acc1.ID: "tok_acc1",
			acc2.ID: "tok_acc2",
			acc3.ID: "tok_acc3",
		},
	}
	rtr := router.NewService(st, poolStub, nil)
	eng := NewConcreteEngine(st, poolStub, rtr, nil, Options{
		DemoMode:               false,
		TunnelBaseURL:          srv.URL,
		PublicAPIBaseURL:       srv.URL,
		PostAssignWarmup:       time.Nanosecond,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng.Close() }()

	start := time.Now()
	// Submit 3 concurrent tickets across 3 accounts: A1 & A2 stall 250ms then 503, A3 wins in 30ms!
	t1, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{Name: "par-1", Accelerator: models.AcceleratorA100, CallerGroup: "g1", LeaseHolder: "h1", MaxWaitMin: 10})
	if err != nil {
		t.Fatal(err)
	}
	t2, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{Name: "par-2", Accelerator: models.AcceleratorA100, CallerGroup: "g2", LeaseHolder: "h2", MaxWaitMin: 10})
	if err != nil {
		t.Fatal(err)
	}
	t3, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{Name: "par-3", Accelerator: models.AcceleratorA100, CallerGroup: "g3", LeaseHolder: "h3", MaxWaitMin: 10})
	if err != nil {
		t.Fatal(err)
	}

	// Wait until at least one ticket wins A3 -> MUST finish in parallel (well under 400ms, vs 550ms+ serial)!
	var winner *models.GPUGrabTicket
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, id := range []string{t1.ID, t2.ID, t3.ID} {
			tk, _ := eng.GetGPUGrabTicket(ctx, id, "", 0)
			if tk != nil && tk.Status == models.GrabTicketReady {
				winner = tk
				break
			}
		}
		if winner != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if winner == nil {
		tk1, _ := eng.GetGPUGrabTicket(ctx, t1.ID, "", 0)
		tk2, _ := eng.GetGPUGrabTicket(ctx, t2.ID, "", 0)
		tk3, _ := eng.GetGPUGrabTicket(ctx, t3.ID, "", 0)
		t.Fatalf("expected one ticket to acquire A3 rapidly via parallel probing: t1=%+v t2=%+v t3=%+v", tk1, tk2, tk3)
	}
	elapsed := time.Since(start)
	// Wait briefly for the two 250ms 503 POSTs to finish so we can inspect final cooldowns & GET counts.
	time.Sleep(320 * time.Millisecond)

	if maxTotalInFlight.Load() < 2 {
		t.Fatalf("expected parallel multi-account probing (>=2 concurrent POSTs), got maxTotalInFlight=%d", maxTotalInFlight.Load())
	}
	mu.Lock()
	for tok, m := range maxInFlightTok {
		if m > 1 {
			mu.Unlock()
			t.Fatalf("account %s received %d concurrent grab probes (must be <= 1 per account!)", tok, m)
		}
	}
	mu.Unlock()

	// Verify explicit HTTP 503 skipped the extra wasted reconciliation GET!
	if g, p := getAssignCount.Load(), postAssignCount.Load(); g != p {
		t.Fatalf("expected explicit HTTP 503 to skip extra reconciliation GET (GET=%d == POST=%d)", g, p)
	}

	// Verify A1's 503 cooldown is ~45s (NOT 2m / 90s!).
	reloadedA1, _ := st.GetAccount(ctx, acc1.ID)
	if ent, ok := reloadedA1.GPUEntitlements[models.AcceleratorA100]; !ok || ent.CooldownUntil == nil {
		t.Fatalf("expected A100 503 cooldown recorded on %s, got %+v", acc1.ID, reloadedA1.GPUEntitlements)
	} else if rem := time.Until(*ent.CooldownUntil); rem <= 0 || rem > 50*time.Second {
		t.Fatalf("expected fast ~45s 503 cooldown (not 90s/2m), got remaining=%s (elapsed=%s)", rem, elapsed)
	}
}

type parallelGrabPoolStub struct {
	models.AccountPoolService
	st     *warmPoolTestStore
	tokens map[string]string
}

func (p *parallelGrabPoolStub) ListAccounts(ctx context.Context) ([]*models.Account, error) {
	return p.st.ListAccounts(ctx)
}

func (p *parallelGrabPoolStub) GetAccount(ctx context.Context, id string) (*models.Account, error) {
	return p.st.GetAccount(ctx, id)
}

func (p *parallelGrabPoolStub) CanScheduleAccount(acc *models.Account, requested models.AcceleratorType) (bool, string) {
	return true, ""
}

func (p *parallelGrabPoolStub) AcquireAccessToken(_ context.Context, accountID string) (string, string, error) {
	return p.tokens[accountID], "", nil
}

func (p *parallelGrabPoolStub) MarkGPUEntitlement(ctx context.Context, accountID string, gpu models.AcceleratorType, status models.GPUEntitlementStatus, reason string, cooldown time.Duration) error {
	acc, err := p.st.GetAccount(ctx, accountID)
	if err != nil {
		return err
	}
	if acc.GPUEntitlements == nil {
		acc.GPUEntitlements = make(map[models.AcceleratorType]models.GPUEntitlement)
	}
	now := time.Now().UTC()
	until := now.Add(cooldown)
	acc.GPUEntitlements[gpu] = models.GPUEntitlement{
		Accelerator:   gpu,
		Status:        status,
		Reason:        reason,
		CooldownUntil: &until,
		VerifiedAt:    &now,
	}
	return p.st.SaveAccount(ctx, acc)
}

func (p *parallelGrabPoolStub) MarkAccountHealth(ctx context.Context, accountID string, health models.AccountHealth, reason string, cooldown time.Duration) error {
	acc, err := p.st.GetAccount(ctx, accountID)
	if err != nil {
		return err
	}
	acc.Health = health
	acc.HealthReason = reason
	if cooldown > 0 {
		u := time.Now().UTC().Add(cooldown)
		acc.CooldownUntil = &u
	}
	return p.st.SaveAccount(ctx, acc)
}
