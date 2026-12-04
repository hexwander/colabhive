package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/colabhive/colabhive/internal/models"
)

type reportedProxyErrStub struct{ msg string }

func (e *reportedProxyErrStub) Error() string                     { return e.msg }
func (e *reportedProxyErrStub) ProxyFailureAlreadyReported() bool { return true }

type countingProxyFailoverPool struct {
	models.AccountPoolService
	st         models.Store
	failCalls  atomic.Int32
	switchNext bool
}

func (p *countingProxyFailoverPool) GetAccount(ctx context.Context, id string) (*models.Account, error) {
	return p.st.GetAccount(ctx, id)
}
func (p *countingProxyFailoverPool) ListAccounts(ctx context.Context) ([]*models.Account, error) {
	return p.st.ListAccounts(ctx)
}
func (p *countingProxyFailoverPool) MarkAccountHealth(ctx context.Context, id string, h models.AccountHealth, reason string, cd time.Duration) error {
	acc, err := p.st.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	acc.Health = h
	acc.HealthReason = reason
	if cd > 0 {
		u := time.Now().UTC().Add(cd)
		acc.CooldownUntil = &u
	} else {
		acc.CooldownUntil = nil
	}
	return p.st.SaveAccount(ctx, acc)
}
func (p *countingProxyFailoverPool) ReportProxySuccess(string) {}
func (p *countingProxyFailoverPool) ReportProxyFailure(_ context.Context, accID, failedProxyID, reason string) *models.ProxyFailoverEvent {
	p.failCalls.Add(1)
	if p.switchNext {
		return &models.ProxyFailoverEvent{
			AccountID:     accID,
			FailedProxyID: failedProxyID,
			NewProxyID:    "prx_backup",
			Switched:      true,
			Reason:        reason,
		}
	}
	return nil
}

// P0-1: SyncRemoteAssignments must NEVER replay a stale DRAINING status from probeCopy onto an
// IDLE warm-pool session (the exact race that caused Watchdog ForceDestroyIfDraining to kill parked A100s!).
func TestSyncDoesNotOverwriteIdleWarmPoolSessionBackToDraining(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := time.Now().UTC()

	acc := &models.Account{
		ID:               "acc_sync_p01",
		Email:            "syncp01@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthActiveWorking,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		MaxConcurrentVMs: 5,
	}
	_ = st.SaveAccount(ctx, acc)

	// Simulate the session starting in DRAINING when Sync snapshots it, then transitioning to IDLE+WarmPoolHeld
	// before Sync's mutateSessionState runs!
	until := now.Add(20 * time.Minute)
	sess := &models.RuntimeSession{
		ID:           "sess_p01_warm",
		Name:         "w34-gspo-a100",
		AccountID:    acc.ID,
		AccountEmail: acc.Email,
		Endpoint:     "gpu-a100-hm-ass1c0-p01test",
		Accelerator:  models.AcceleratorA100,
		Status:       models.SessionDraining,
		CreatedAt:    now.Add(-10 * time.Minute),
		UpdatedAt:    now,
	}
	_ = st.SaveSession(ctx, sess)

	// Custom proxy server that blocks briefly while we transition DB row from DRAINING -> IDLE+WarmPoolHeld.
	var transitioned atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if transitioned.CompareAndSwap(false, true) {
			cur, _ := st.GetSession(ctx, sess.ID)
			cur.Status = models.SessionIdle
			cur.WarmPoolHeld = true
			cur.WarmPoolUntil = &until
			cur.UpdatedAt = time.Now().UTC()
			_ = st.SaveSession(ctx, cur)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	eng := NewConcreteEngine(st, nil, nil, nil, Options{DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	eng.reconcileAccountAssignments(ctx, acc, srv.Client(), []parsedRemoteAssignment{
		{
			Endpoint:    sess.Endpoint,
			Accelerator: models.AcceleratorA100,
			Variant:     models.VariantGPU,
			Shape:       models.ShapeHighRAM,
			ProxyURL:    srv.URL,
			ProxyToken:  "tok_p01",
		},
	}, now)

	after, err := st.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if after.Status != models.SessionIdle || !after.WarmPoolHeld {
		t.Fatalf("P0-1 regression: Sync overwrote freshly parked warm-pool session status=%s warm=%v", after.Status, after.WarmPoolHeld)
	}
}

// P0-2: Explicit ReleaseToWarmPool failing transiently during kernel restart must roll back DRAINING
// back to IDLE so the watchdog does NOT silently destroy the scarce GPU 10s later!
func TestReleaseToWarmPoolRollsBackDrainingOnTransientCleanError(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := time.Now().UTC()

	acc := &models.Account{
		ID:               "acc_p02",
		Email:            "p02@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthActiveWorking,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		MaxConcurrentVMs: 5,
	}
	_ = st.SaveAccount(ctx, acc)

	// Proxy returns HTTP 503 on kernel restart.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	sess := &models.RuntimeSession{
		ID:           "sess_p02_clean_fail",
		Name:         "a100-p02",
		AccountID:    acc.ID,
		AccountEmail: acc.Email,
		Endpoint:     "gpu-a100-p02",
		ProxyURL:     srv.URL,
		ProxyToken:   "tok_p02",
		KernelID:     "kern_p02",
		Accelerator:  models.AcceleratorA100,
		Status:       models.SessionIdle,
		CreatedAt:    now.Add(-5 * time.Minute),
		UpdatedAt:    now,
	}
	_ = st.SaveSession(ctx, sess)

	eng := NewConcreteEngine(st, nil, nil, nil, Options{DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	if _, err := eng.ReleaseToWarmPool(ctx, sess.ID, 20*time.Minute); err == nil {
		t.Fatalf("expected ReleaseToWarmPool to return error on HTTP 503 kernel restart")
	}
	after, err := st.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if after.Status == models.SessionDraining {
		t.Fatalf("P0-2 regression: failed explicit ReleaseToWarmPool left session stuck in DRAINING for watchdog destruction!")
	}
	if after.Status != models.SessionIdle {
		t.Fatalf("expected rolled-back IDLE status, got %s", after.Status)
	}
}

// P0-3: Idle auto-kill must NEVER destroy a session that transitioned to BUSY after the list snapshot.
func TestIdleAutoKillDoesNotDestroySessionThatEnteredBusy(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := time.Now().UTC()

	key := &models.AgentAPIKey{
		ID:              "key_idle_test",
		Name:            "agent",
		Enabled:         true,
		IdleAutoKillMin: 5,
	}
	_ = st.SaveAPIKey(ctx, key)

	acc := &models.Account{
		ID:               "acc_p03",
		Email:            "p03@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthActiveWorking,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		Tags:             []string{"demo"},
	}
	_ = st.SaveAccount(ctx, acc)

	sess := &models.RuntimeSession{
		ID:           "sess_p03_busy",
		Name:         "busy-now",
		AccountID:    acc.ID,
		AccountEmail: acc.Email,
		APIKeyID:     key.ID,
		Endpoint:     "gpu-a100-p03",
		Accelerator:  models.AcceleratorA100,
		Status:       models.SessionBusy,
		LeaseID:      "lease_p03",
		LeaseHolder:  "agent-a",
		CreatedAt:    now.Add(-30 * time.Minute),
		UpdatedAt:    now,
	}
	_ = st.SaveSession(ctx, sess)

	eng := NewConcreteEngine(st, nil, nil, nil, Options{
		DemoMode:               true,
		DisableBackgroundLoops: true,
		StartupReapGrace:       -1 * time.Second,
	})
	defer func() { _ = eng.Close() }()

	// Even if a stale IDLE snapshot passes into beginSessionDrain with our idle-reap predicate,
	// the live BUSY row MUST reject draining.
	staleSnap := *sess
	staleSnap.Status = models.SessionIdle
	opID, err := eng.beginSessionDrain(ctx, &staleSnap, staleSnap.LeaseID, false, models.TerminationIdleAutoKill, func(cur *models.RuntimeSession) (bool, error) {
		if cur.WarmPoolHeld || cur.Status != models.SessionIdle || eng.sessionHasActiveExecutions(cur.ID) {
			return false, nil
		}
		return true, nil
	})
	if err != nil || opID != "" {
		t.Fatalf("P0-3 regression: stale IDLE snapshot drained a live BUSY session (opID=%q err=%v)", opID, err)
	}
	after, _ := st.GetSession(ctx, sess.ID)
	if after.Status != models.SessionBusy {
		t.Fatalf("expected session to stay BUSY, got %s", after.Status)
	}
}

// P0-8: Failed rollback endpoints recorded in pendingUnassign are automatically retried by watchdog sweep.
func TestPendingUnassignQueueRetriesFailedRollbackEndpoint(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := &models.Account{
		ID:               "acc_p08",
		Email:            "p08@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    500,
	}
	_ = st.SaveAccount(ctx, acc)

	var postUnassignCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`)]}'` + "\n" + `{"token":"xsrf_ok"}`))
			return
		}
		if r.Method == http.MethodPost {
			n := postUnassignCalls.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	eng := NewConcreteEngine(st, nil, nil, nil, Options{
		TunnelBaseURL:          srv.URL,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng.Close() }()

	eng.recordPendingUnassign(acc.ID, "gpu-a100-orphan-p08")
	if !eng.isEndpointInFlight(acc.ID, "gpu-a100-orphan-p08") {
		t.Fatalf("expected pending unassign endpoint to remain fenced in inFlightEps")
	}

	// 1st sweep hits HTTP 503 -> stays queued for retry!
	eng.sweepPendingUnassignEndpoints(ctx)
	if !eng.isEndpointInFlight(acc.ID, "gpu-a100-orphan-p08") {
		t.Fatalf("expected endpoint to remain queued after 503 retry failure")
	}

	// 2nd sweep succeeds (HTTP 200) -> cleared from both pendingUnassign and inFlightEps!
	eng.sweepPendingUnassignEndpoints(ctx)
	if eng.isEndpointInFlight(acc.ID, "gpu-a100-orphan-p08") {
		t.Fatalf("expected endpoint to be cleared after successful unassign retry")
	}
	if postUnassignCalls.Load() != 2 {
		t.Fatalf("expected 2 unassign attempts, got %d", postUnassignCalls.Load())
	}
}

// P1-2 & P1-8:
// 1. account_selector="all" normalizes to unpinned (empty selector, not pinned to first account).
// 2. Pinned grab ticket on a full (1/1) account immediately claims its idle compatible warm-pool GPU.
// 3. Reservation owner can claim its OWN reserved warm-pool GPU even when another same-key ticket is queued.
func TestPinnedGrabClaimsWarmOnFullAccountAndOwnerClaimsOwnReservation(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := time.Now().UTC()

	accFull := &models.Account{
		ID:                "acc_full_warm",
		Email:             "fullwarm@example.com",
		Provider:          models.ProviderColab,
		SubscriptionTier:  models.TierAIUltra,
		Enabled:           true,
		Health:            models.HealthMaxConcurrency,
		ActiveAssignments: 1,
		MaxConcurrentVMs:  1,
		PaidCUBalance:     500,
		SchedulableCU:     500,
		Tags:              []string{"demo"},
	}
	_ = st.SaveAccount(ctx, accFull)

	eng := NewConcreteEngine(st, nil, nil, nil, Options{
		DemoMode:               true,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng.Close() }()

	// 1. "all" must NOT pin to accFull!
	sel, _, _, shouldWait := eng.checkTargetedAccountWait(ctx, models.GPUGrabRequest{
		Accelerator:     models.AcceleratorA100,
		AccountSelector: "all",
	}, now)
	if shouldWait || sel != "" {
		t.Fatalf("P1-2 regression: account_selector=all must normalize to unpinned, got sel=%q shouldWait=%v", sel, shouldWait)
	}

	// 2. Place an unreserved warm A100 on the full (1/1) account; pinned ticket must claim it in 0ms!
	until := now.Add(20 * time.Minute)
	warmSess := &models.RuntimeSession{
		ID:            "sess_full_warm_a100",
		Name:          "warm-on-full",
		AccountID:     accFull.ID,
		AccountEmail:  accFull.Email,
		Endpoint:      "gpu-a100-fullwarm",
		Accelerator:   models.AcceleratorA100,
		Status:        models.SessionIdle,
		WarmPoolHeld:  true,
		WarmPoolUntil: &until,
		CreatedAt:     now.Add(-5 * time.Minute),
		UpdatedAt:     now,
	}
	_ = st.SaveSession(ctx, warmSess)

	q := eng.ensureGrabQueue()
	q.mu.Lock()
	q.tickets["grab_pin_warm"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID:          "grab_pin_warm",
			Name:        "pin-warm-job",
			Accelerator: models.AcceleratorA100,
			Status:      models.GrabTicketProbing,
			ExpiresAt:   now.Add(10 * time.Minute),
			HoldWarmMin: 20,
		},
		req: models.GPUGrabRequest{
			Name:            "pin-warm-job",
			Accelerator:     models.AcceleratorA100,
			AccountSelector: "fullwarm@example.com",
			LeaseHolder:     "agent-pin",
			HoldWarmMin:     20,
		},
		notifyCh: make(chan struct{}),
	}
	q.order = append(q.order, "grab_pin_warm")
	q.mu.Unlock()

	eng.processGrabTicketOnce(ctx, q, "grab_pin_warm")
	q.mu.Lock()
	tk := *q.tickets["grab_pin_warm"].ticket
	q.mu.Unlock()
	if tk.Status != models.GrabTicketReady || tk.SessionID != warmSess.ID {
		t.Fatalf("P1-2 regression: pinned ticket on full account missed idle warm GPU, got status=%s sess=%s msg=%q", tk.Status, tk.SessionID, tk.StatusMessage)
	}

	// 3. P1-8: Now add ANOTHER same-key queued ticket; agent-pin must STILL be able to claim its OWN
	// reserved warm GPU via synchronous CreateSession/tryClaimWarmPoolSession!
	q.mu.Lock()
	q.tickets["grab_other_waiter"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID:          "grab_other_waiter",
			Accelerator: models.AcceleratorA100,
			Status:      models.GrabTicketQueued,
			ExpiresAt:   now.Add(10 * time.Minute),
		},
		req: models.GPUGrabRequest{
			Accelerator: models.AcceleratorA100,
			LeaseHolder: "agent-other",
		},
		notifyCh: make(chan struct{}),
	}
	q.order = append(q.order, "grab_other_waiter")
	q.mu.Unlock()

	claimed, ok, err := eng.tryClaimWarmPoolSession(ctx, models.SessionAllocRequest{
		Accelerator: models.AcceleratorA100,
		LeaseHolder: "agent-pin",
	}, models.AcceleratorA100, "pin-warm-job")
	if err != nil || !ok || claimed == nil || claimed.ID != warmSess.ID {
		t.Fatalf("P1-8 regression: reservation owner blocked by another queued ticket from claiming own card: ok=%v sess=%+v err=%v", ok, claimed, err)
	}
}

// P1-5: Bonus hedged GPU must NOT be destroyed when a compatible consumer ticket is actively PROBING.
func TestBonusGrabSessionRetainedWhenCompatibleTicketIsProbing(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := time.Now().UTC()

	acc := &models.Account{
		ID:               "acc_p15",
		Email:            "p15@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthActiveWorking,
		PaidCUBalance:    500,
		Tags:             []string{"demo"},
	}
	_ = st.SaveAccount(ctx, acc)

	bonus := &models.RuntimeSession{
		ID:           "sess_bonus_p15",
		Name:         "bonus-a100",
		AccountID:    acc.ID,
		AccountEmail: acc.Email,
		Endpoint:     "gpu-a100-bonus-p15",
		Accelerator:  models.AcceleratorA100,
		Status:       models.SessionIdle,
		LeaseID:      "lease_bonus_orig",
		LeaseHolder:  "agent-winner",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	_ = st.SaveSession(ctx, bonus)

	eng := NewConcreteEngine(st, nil, nil, nil, Options{
		DemoMode:               true,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng.Close() }()

	q := eng.ensureGrabQueue()
	q.mu.Lock()
	q.tickets["grab_probing_peer"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID:          "grab_probing_peer",
			Accelerator: models.AcceleratorA100,
			Status:      models.GrabTicketProbing,
			ExpiresAt:   now.Add(10 * time.Minute),
		},
		req: models.GPUGrabRequest{
			Accelerator: models.AcceleratorA100,
			LeaseHolder: "agent-peer",
			SharedPool:  false,
		},
		notifyCh: make(chan struct{}),
	}
	q.order = append(q.order, "grab_probing_peer")
	q.mu.Unlock()

	eng.adoptOrDestroyBonusGrabSession(bonus)
	after, _ := st.GetSession(ctx, bonus.ID)
	if after.Status == models.SessionStopped || !after.WarmPoolHeld {
		t.Fatalf("P1-5 regression: bonus GPU was destroyed despite compatible PROBING consumer ticket, got status=%s warm=%v", after.Status, after.WarmPoolHeld)
	}
}

// P1-3: OAuth transport error already reported by AcquireAccessToken must NOT be double-counted in
// classifyAndRecordProvisionFailure, and a real proxy switch returns proxySwitched=true for same-account retry.
func TestProxyAlreadyReportedErrorIsNotDoubleCounted(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := &models.Account{
		ID:       "acc_p13",
		Email:    "p13@example.com",
		Provider: models.ProviderColab,
		ProxyID:  "prx_1",
		Enabled:  true,
		Health:   models.HealthHealthy,
	}
	_ = st.SaveAccount(ctx, acc)

	fakePool := &countingProxyFailoverPool{st: st, switchNext: true}
	eng := NewConcreteEngine(st, fakePool, nil, nil, Options{DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	req := models.SessionAllocRequest{Accelerator: models.AcceleratorA100}
	// Already reported by AcquireAccessToken -> must NOT call ReportProxyFailure again!
	switched := eng.classifyAndRecordProvisionFailure(ctx, acc, models.AcceleratorA100, acc.ID+":A100", &reportedProxyErrStub{msg: "socks5: connection reset"}, &req)
	if switched || fakePool.failCalls.Load() != 0 {
		t.Fatalf("P1-3 regression: already-reported OAuth proxy error was double-counted (failCalls=%d switched=%v)", fakePool.failCalls.Load(), switched)
	}

	// Unreported transport error -> calls ReportProxyFailure once and signals proxySwitched=true!
	req2 := models.SessionAllocRequest{Accelerator: models.AcceleratorA100}
	switched2 := eng.classifyAndRecordProvisionFailure(ctx, acc, models.AcceleratorA100, acc.ID+":A100", errors.New("socks5: i/o timeout"), &req2)
	if !switched2 || fakePool.failCalls.Load() != 1 {
		t.Fatalf("expected unreported transport failure to report once and signal proxySwitched=true, got failCalls=%d switched=%v", fakePool.failCalls.Load(), switched2)
	}
}

func TestLeaseHolderSelfLockoutFixedAndParallelIsolationPreserved(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	eng := NewConcreteEngine(st, nil, nil, nil, Options{DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	exp := time.Now().UTC().Add(45 * time.Minute)
	sess := &models.RuntimeSession{
		ID:             "sess_w40_reason",
		Name:           "w40-reason-a100",
		AccountID:      "acc_1",
		Provider:       models.ProviderColab,
		Accelerator:    models.AcceleratorA100,
		Status:         models.SessionIdle,
		WarmPoolHeld:   true,
		StickyKey:      "mcp-http-48c082f7683a43",
		LeaseID:        "lease_w40_1",
		LeaseHolder:    "explorer-w40-reason",
		LeaseTask:      "w40-reason-stage2a-probe",
		LeaseExpiresAt: &exp,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	_ = st.SaveSession(ctx, sess)

	// 1. Exact production bug: grab used explicit bare "explorer-w40-reason", follow-up exec/upload
	//    auto-derived "explorer-w40-reason:d1aef649" -> MUST be allowed (no self-lockout)!
	if err := eng.CheckSessionLeaseAccess(sess, "explorer-w40-reason:d1aef649", false); err != nil {
		t.Fatalf("expected bare lease_holder to match auto-suffixed same client, got %v", err)
	}
	// 2. Same MCP StickyKey (last 8 hex "f7683a43") matches even when holder is a custom label.
	customSess := *sess
	customSess.LeaseHolder = "custom-job-alpha"
	if err := eng.CheckSessionLeaseAccess(&customSess, "antigravity-client:f7683a43", false); err != nil {
		t.Fatalf("expected same MCP stickyKey suffix to match owning session, got %v", err)
	}
	// 3. Dedicated named worker across short-lived HTTP scripts ("explorer-w40-reason:15b7e64c"
	//    vs "explorer-w40-reason:d1aef649" and explicit "explorer-w40-reason") -> allowed.
	suffixedSess := *sess
	suffixedSess.LeaseHolder = "explorer-w40-reason:15b7e64c"
	suffixedSess.StickyKey = "mcp-http-99999915b7e64c"
	if err := eng.CheckSessionLeaseAccess(&suffixedSess, "explorer-w40-reason", false); err != nil {
		t.Fatalf("expected dedicated worker explicit bare holder to match auto-suffixed holder, got %v", err)
	}
	if err := eng.CheckSessionLeaseAccess(&suffixedSess, "explorer-w40-reason:d1aef649", false); err != nil {
		t.Fatalf("expected dedicated worker sibling HTTP script to match, got %v", err)
	}
	// 4. Renewing with auto-suffixed holder preserves clean canonical bare LeaseHolder ("explorer-w40-reason").
	renewed, err := eng.AcquireOrRenewSessionLease(ctx, sess.ID, "explorer-w40-reason:15b7e64c", "stage2", 60*time.Minute, false)
	if err != nil {
		t.Fatalf("AcquireOrRenewSessionLease failed: %v", err)
	}
	if renewed.LeaseHolder != "explorer-w40-reason" || renewed.LeaseID != "lease_w40_1" || renewed.WarmPoolHeld {
		t.Fatalf("expected renewal to preserve canonical holder/leaseID and clear WarmPoolHeld, got holder=%q lease=%q warm=%v",
			renewed.LeaseHolder, renewed.LeaseID, renewed.WarmPoolHeld)
	}
	// 5. Foreign agent force_steal clears prior StickyKey so old MCP session can no longer bypass the new lock.
	stolen, err := eng.AcquireOrRenewSessionLease(ctx, sess.ID, "explorer-w40-gen", "other-job", 30*time.Minute, true)
	if err != nil {
		t.Fatalf("force_steal AcquireOrRenewSessionLease failed: %v", err)
	}
	if stolen.StickyKey != "" {
		t.Fatalf("expected force_steal by new holder to clear prior StickyKey, got %q", stolen.StickyKey)
	}
	if err := eng.CheckSessionLeaseAccess(stolen, "explorer-w40-reason:f7683a43", false); err == nil {
		t.Fatal("expected old owner to be blocked after another agent took over the lease")
	}

	// 6. Negative isolation boundaries MUST stay strictly locked!
	cases := []struct {
		sessHolder   string
		callerHolder string
	}{
		{"antigravity-client:4190a344", "explorer-w40-reason:29d4f241"},
		{"antigravity-client:4190a344", "antigravity-client:bbbb2222"},
		{"antigravity-client:4190a344", "antigravity-client"},
		{"mcp-client:12ff3742", "mcp-client:deadbeef"},
		{"antigravity:w1", "antigravity:w2"},
		{"antigravity:w1", "antigravity"},
		{"orca:task-2", "orca:a1b2c3d4"},
		{"explorer-w40-reason", "explorer-w40-gen:d1aef649"},
	}
	for _, tc := range cases {
		probe := &models.RuntimeSession{
			ID:             "sess_iso",
			Status:         models.SessionIdle,
			LeaseHolder:    tc.sessHolder,
			LeaseExpiresAt: &exp,
		}
		if err := eng.CheckSessionLeaseAccess(probe, tc.callerHolder, false); err == nil {
			t.Fatalf("isolation broken: sessHolder=%q wrongly allowed callerHolder=%q", tc.sessHolder, tc.callerHolder)
		}
	}
}

func TestWatchdogKeepaliveAndIdleReapProtectActiveLeasedUnboundStickySession(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()

	var keepalivePings atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/keep-alive") {
			keepalivePings.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	acc := &models.Account{
		ID:               "acc_ka_1",
		Email:            "ka@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	_ = st.SaveAccount(ctx, acc)

	// Router has NO sticky binding for this session (simulating expired 20m StickyIdleTTL).
	rtr := newMockWarmPoolRouter(models.RouterPolicy{StickyIdleTTLSec: 1200}, acc)

	eng := NewConcreteEngine(st, nil, rtr, nil, Options{
		TunnelBaseURL:          srv.URL,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng.Close() }()

	now := time.Now().UTC()
	staleExec := now.Add(-30 * time.Minute)
	leaseExp := now.Add(60 * time.Minute)
	sess := &models.RuntimeSession{
		ID:              "sess_leased_unbound_sticky",
		Name:            "w40-gen-a100",
		AccountID:       acc.ID,
		AccountEmail:    acc.Email,
		Provider:        models.ProviderColab,
		Accelerator:     models.AcceleratorA100,
		Endpoint:        "gpu-a100-s-usc1f0-keepalive1",
		ProxyURL:        srv.URL,
		ProxyToken:      "tok_ka",
		Status:          models.SessionIdle,
		StickyKey:       "mcp-http-9face14b35dc4a",
		LeaseID:         "lease_ka_1",
		LeaseHolder:     "explorer-w40-gen",
		LeaseExpiresAt:  &leaseExp,
		LastExecutionAt: &staleExec,
		CreatedAt:       now.Add(-45 * time.Minute),
		UpdatedAt:       now,
	}
	_ = st.SaveSession(ctx, sess)

	eng.SweepKeepaliveAndZombiesOnce(ctx, true)

	after, _ := st.GetSession(ctx, sess.ID)
	if after.Status != models.SessionIdle {
		t.Fatalf("expected active leased session with expired sticky binding NOT to be idle-auto-killed, got status=%s", after.Status)
	}
	if keepalivePings.Load() == 0 {
		t.Fatal("expected watchdog to keep pinging Google Colab /keep-alive/ for active leased session even after sticky binding expired")
	}
}

func TestUploadFileClaimsWarmPoolReservationAndRefreshesActivity(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"name":"probe.py"}`))
	}))
	defer srv.Close()

	acc := &models.Account{
		ID:               "acc_up_1",
		Email:            "up@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	_ = st.SaveAccount(ctx, acc)

	eng := NewConcreteEngine(st, nil, nil, nil, Options{
		TunnelBaseURL:          srv.URL,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng.Close() }()

	now := time.Now().UTC()
	warmUntil := now.Add(20 * time.Minute)
	leaseExp := now.Add(60 * time.Minute)
	sess := &models.RuntimeSession{
		ID:             "sess_warm_upload",
		Name:           "w40-upload-a100",
		AccountID:      acc.ID,
		Provider:       models.ProviderColab,
		Accelerator:    models.AcceleratorA100,
		ProxyURL:       srv.URL,
		ProxyToken:     "tok_up",
		Status:         models.SessionIdle,
		WarmPoolHeld:   true,
		WarmPoolUntil:  &warmUntil,
		LeaseID:        "lease_up_1",
		LeaseHolder:    "explorer-w40-reason",
		LeaseExpiresAt: &leaseExp,
		CreatedAt:      now.Add(-2 * time.Minute),
		UpdatedAt:      now.Add(-2 * time.Minute),
	}
	_ = st.SaveSession(ctx, sess)

	uploadCtx := WithLeaseHolder(ctx, "explorer-w40-reason:d1aef649")
	if err := eng.UploadFile(uploadCtx, sess.ID, "/content/probe.py", []byte("print('ok')")); err != nil {
		t.Fatalf("UploadFile failed: %v", err)
	}
	after, _ := st.GetSession(ctx, sess.ID)
	if after.WarmPoolHeld || after.WarmPoolUntil != nil {
		t.Fatalf("expected UploadFile by reservation owner to claim session out of warm pool, got warm=%v until=%v", after.WarmPoolHeld, after.WarmPoolUntil)
	}
	if after.LastExecutionAt == nil || after.LastExecutionAt.IsZero() {
		t.Fatal("expected UploadFile to refresh LastExecutionAt activity timestamp")
	}
}

func TestIsScarceColabGPUProtectedFromMCPDestroy(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := &models.Account{
		ID:               "acc_shield_1",
		Email:            "shield@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	_ = st.SaveAccount(ctx, acc)
	rtr := newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, acc)
	eng := NewConcreteEngine(st, nil, rtr, nil, Options{DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	now := time.Now().UTC()
	for _, gpu := range []models.AcceleratorType{models.AcceleratorG4, models.AcceleratorA100, models.AcceleratorH100} {
		s := &models.RuntimeSession{
			ID:          "sess_" + string(gpu),
			AccountID:   acc.ID,
			Provider:    models.ProviderColab,
			Accelerator: gpu,
			Status:      models.SessionIdle,
			CreatedAt:   now.Add(-1 * time.Hour),
		}
		if !eng.IsScarceColabGPUProtectedFromMCPDestroy(ctx, s) {
			t.Fatalf("expected healthy scarce %s to be protected from MCP destroy", gpu)
		}
	}
	// Non-scarce T4/L4, AdoptedExternal, near-24h expiry, and WarmPoolScarceGPUs=false -> NOT shielded.
	t4 := &models.RuntimeSession{ID: "sess_t4", AccountID: acc.ID, Provider: models.ProviderColab, Accelerator: models.AcceleratorT4, Status: models.SessionIdle, CreatedAt: now}
	if eng.IsScarceColabGPUProtectedFromMCPDestroy(ctx, t4) {
		t.Fatal("expected non-scarce T4 not to be shielded")
	}
	nearExp := &models.RuntimeSession{ID: "sess_old", AccountID: acc.ID, Provider: models.ProviderColab, Accelerator: models.AcceleratorG4, Status: models.SessionIdle, CreatedAt: now.Add(-23 * time.Hour)}
	if eng.IsScarceColabGPUProtectedFromMCPDestroy(ctx, nearExp) {
		t.Fatal("expected near-expiry (<2h left) G4 not to be shielded")
	}
	rtr.policy.WarmPoolScarceGPUs = false
	g4 := &models.RuntimeSession{ID: "sess_g4_off", AccountID: acc.ID, Provider: models.ProviderColab, Accelerator: models.AcceleratorG4, Status: models.SessionIdle, CreatedAt: now}
	if eng.IsScarceColabGPUProtectedFromMCPDestroy(ctx, g4) {
		t.Fatal("expected G4 not to be shielded when WarmPoolScarceGPUs=false")
	}
}

func TestTunnelKeepalivePathNoAuthuserAndPostWriteReadTimeoutAccepted(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()

	origTimeout := tunnelKeepaliveTimeout
	tunnelKeepaliveTimeout = 120 * time.Millisecond
	defer func() { tunnelKeepaliveTimeout = origTimeout }()

	var mode atomic.Int32 // 0 = 200 OK, 1 = hang after write (TFE-style no response), 2 = 404
	var mu sync.Mutex
	var lastPath, lastQuery, lastTunnelHdr string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery
		lastTunnelHdr = r.Header.Get("X-Colab-Tunnel")
		mu.Unlock()

		switch mode.Load() {
		case 1:
			select {
			case <-time.After(400 * time.Millisecond):
			case <-r.Context().Done():
			}
			return
		case 2:
			w.WriteHeader(http.StatusNotFound)
			return
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	acc := &models.Account{
		ID:               "acc_tfe_ka",
		Email:            "tfeka@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	_ = st.SaveAccount(ctx, acc)

	eng := NewConcreteEngine(st, nil, nil, nil, Options{
		TunnelBaseURL:          srv.URL,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng.Close() }()

	// 1. 200 OK succeeds and hits `/tun/m/<endpoint>/keep-alive/` with NO `?authuser=0`.
	mode.Store(0)
	if err := eng.pingTunnelKeepalive(ctx, srv.Client(), "tok_oauth", "gpu-a100-ka-test"); err != nil {
		t.Fatalf("expected 200 keep-alive to succeed, got %v", err)
	}
	mu.Lock()
	gotPath, gotQuery, gotHdr := lastPath, lastQuery, lastTunnelHdr
	mu.Unlock()
	if gotPath != "/tun/m/gpu-a100-ka-test/keep-alive/" {
		t.Fatalf("unexpected keep-alive path: got %q", gotPath)
	}
	if gotQuery != "" {
		t.Fatalf("expected NO query string (no ?authuser=0) on keep-alive route, got %q", gotQuery)
	}
	if gotHdr != "Google" {
		t.Fatalf("expected X-Colab-Tunnel=Google, got %q", gotHdr)
	}

	// 2. Post-write ReadTimeout (TFE records LastActiveTime and VM does not respond) succeeds.
	mode.Store(1)
	if err := eng.pingTunnelKeepalive(ctx, srv.Client(), "tok_oauth", "gpu-a100-ka-test"); err != nil {
		t.Fatalf("expected post-write ReadTimeout on TFE keep-alive to be accepted, got %v", err)
	}

	// 3. HTTP 404 returns error AND SweepKeepaliveAndZombiesOnce surfaces KeepaliveHealthy=false.
	mode.Store(2)
	if err := eng.pingTunnelKeepalive(ctx, srv.Client(), "tok_oauth", "gpu-a100-ka-test"); err == nil {
		t.Fatal("expected HTTP 404 keep-alive to return an error")
	}

	now := time.Now().UTC()
	recentExec := now.Add(-1 * time.Minute)
	leaseExp := now.Add(60 * time.Minute)
	sess := &models.RuntimeSession{
		ID:               "sess_tfe_404",
		Name:             "tfe-404-a100",
		AccountID:        acc.ID,
		AccountEmail:     acc.Email,
		Provider:         models.ProviderColab,
		Accelerator:      models.AcceleratorA100,
		Endpoint:         "gpu-a100-ka-test",
		ProxyURL:         srv.URL,
		ProxyToken:       "tok_p",
		KernelID:         "kern-404",
		Status:           models.SessionIdle,
		LeaseID:          "lease_404",
		LeaseHolder:      "explorer-404",
		LeaseExpiresAt:   &leaseExp,
		LastExecutionAt:  &recentExec,
		KeepaliveHealthy: true,
		CreatedAt:        now.Add(-5 * time.Minute),
		UpdatedAt:        now,
	}
	_ = st.SaveSession(ctx, sess)

	eng.SweepKeepaliveAndZombiesOnce(ctx, true)
	after, _ := st.GetSession(ctx, sess.ID)
	if after.KeepaliveHealthy {
		t.Fatal("expected failed TFE keep-alive (HTTP 404) to surface KeepaliveHealthy=false instead of being masked as true")
	}

	// 4. Pre-write dial failure (closed server) must still return an error.
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	deadURL := deadSrv.URL
	deadSrv.Close()
	engDead := NewConcreteEngine(st, nil, nil, nil, Options{
		TunnelBaseURL:          deadURL,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = engDead.Close() }()
	if err := engDead.pingTunnelKeepalive(ctx, &http.Client{}, "tok_oauth", "gpu-a100-ka-test"); err == nil {
		t.Fatal("expected pre-write dial error to fail keep-alive")
	}
}

func TestSilentKernelKeepaliveRefreshesIdleLeasedAndWarmPoolVMsWithoutTouchingLastExecutionAt(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()

	type capturedExec struct {
		kernelID     string
		code         string
		silent       bool
		storeHistory bool
	}
	var execMu sync.Mutex
	var captured []capturedExec

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/channels"):
			// Extract kernelID from /api/kernels/<id>/channels
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			kernID := ""
			if len(parts) >= 3 {
				kernID = parts[2]
			}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				var msg jupyterWireMsg
				if err := conn.ReadJSON(&msg); err != nil {
					return
				}
				switch msg.Header["msg_type"] {
				case "kernel_info_request":
					_ = conn.WriteJSON(jupyterWireMsg{
						Channel:      "shell",
						Header:       map[string]any{"msg_type": "kernel_info_reply"},
						ParentHeader: msg.Header,
						Content:      map[string]any{"status": "ok"},
					})
				case "execute_request":
					code, _ := msg.Content["code"].(string)
					silent, _ := msg.Content["silent"].(bool)
					storeHist, _ := msg.Content["store_history"].(bool)
					execMu.Lock()
					captured = append(captured, capturedExec{
						kernelID:     kernID,
						code:         code,
						silent:       silent,
						storeHistory: storeHist,
					})
					execMu.Unlock()
					_ = conn.WriteJSON(jupyterWireMsg{
						Channel:      "iopub",
						Header:       map[string]any{"msg_type": "status"},
						ParentHeader: msg.Header,
						Content:      map[string]any{"execution_state": "idle"},
					})
					_ = conn.WriteJSON(jupyterWireMsg{
						Channel:      "shell",
						Header:       map[string]any{"msg_type": "execute_reply"},
						ParentHeader: msg.Header,
						Content:      map[string]any{"status": "ok", "execution_count": 1},
					})
				}
			}
		case strings.Contains(r.URL.Path, "/keep-alive"):
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	acc := &models.Account{
		ID:               "acc_kern_ka",
		Email:            "kernka@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	_ = st.SaveAccount(ctx, acc)
	rtr := newMockWarmPoolRouter(models.RouterPolicy{StickyIdleTTLSec: 1200, WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, acc)

	eng := NewConcreteEngine(st, nil, rtr, nil, Options{
		TunnelBaseURL:           srv.URL,
		KernelKeepaliveInterval: 5 * time.Minute,
		DisableBackgroundLoops:  true,
	})
	defer func() { _ = eng.Close() }()

	now := time.Now().UTC()
	staleExec := now.Add(-10 * time.Minute)
	leaseExp := now.Add(60 * time.Minute)
	warmUntil := now.Add(15 * time.Minute)

	// 1. Active leased A100 running a background `nohup` job (no foreground Jupyter cell for 10m).
	leasedSess := &models.RuntimeSession{
		ID:              "sess_ka_leased",
		Name:            "censoradv-a100-w1",
		AccountID:       acc.ID,
		AccountEmail:    acc.Email,
		Provider:        models.ProviderColab,
		Accelerator:     models.AcceleratorA100,
		Endpoint:        "gpu-a100-ka-leased",
		ProxyURL:        srv.URL,
		ProxyToken:      "tok_leased",
		KernelID:        "kern-leased",
		Status:          models.SessionIdle,
		LeaseID:         "lease_ka_leased",
		LeaseHolder:     "censoradv-a100-w1",
		LeaseExpiresAt:  &leaseExp,
		LastExecutionAt: &staleExec,
		CreatedAt:       now.Add(-30 * time.Minute),
		UpdatedAt:       now,
	}
	_ = st.SaveSession(ctx, leasedSess)

	// 2. Warm-pool standby A100 (no active lease, parked in warm pool for 10m).
	warmSess := &models.RuntimeSession{
		ID:              "sess_ka_warm",
		Name:            "warm-standby-a100",
		AccountID:       acc.ID,
		AccountEmail:    acc.Email,
		Provider:        models.ProviderColab,
		Accelerator:     models.AcceleratorA100,
		Endpoint:        "gpu-a100-ka-warm",
		ProxyURL:        srv.URL,
		ProxyToken:      "tok_warm",
		KernelID:        "kern-warm",
		Status:          models.SessionIdle,
		WarmPoolHeld:    true,
		WarmPoolUntil:   &warmUntil,
		LastExecutionAt: &staleExec,
		CreatedAt:       now.Add(-30 * time.Minute),
		UpdatedAt:       now,
	}
	_ = st.SaveSession(ctx, warmSess)

	// First sweep triggers silent kernel keep-alive on BOTH leased and warm-pool sessions.
	eng.SweepKeepaliveAndZombiesOnce(ctx, true)

	execMu.Lock()
	gotFirst := append([]capturedExec(nil), captured...)
	execMu.Unlock()
	if len(gotFirst) != 2 {
		t.Fatalf("expected 2 silent kernel keep-alive executions (leased + warm-pool), got %d: %+v", len(gotFirst), gotFirst)
	}
	seenKernels := map[string]bool{}
	for _, ex := range gotFirst {
		seenKernels[ex.kernelID] = true
		if ex.code != "pass" || !ex.silent || ex.storeHistory {
			t.Fatalf("expected silent no-history 'pass' keep-alive, got %+v", ex)
		}
	}
	if !seenKernels["kern-leased"] || !seenKernels["kern-warm"] {
		t.Fatalf("expected both kern-leased and kern-warm to receive silent keep-alive, got %+v", seenKernels)
	}

	// Verify LastExecutionAt was NOT mutated (preserving ColabHive idle-hog reclaim policy).
	afterLeased, _ := st.GetSession(ctx, leasedSess.ID)
	if afterLeased.LastExecutionAt == nil || !afterLeased.LastExecutionAt.Equal(staleExec) {
		t.Fatalf("silent kernel keep-alive must NOT mutate LastExecutionAt! want %v, got %v", staleExec, afterLeased.LastExecutionAt)
	}
	if !afterLeased.KeepaliveHealthy || afterLeased.LastKeepaliveAt == nil {
		t.Fatalf("expected KeepaliveHealthy=true and LastKeepaliveAt set, got healthy=%v at=%v", afterLeased.KeepaliveHealthy, afterLeased.LastKeepaliveAt)
	}
	afterWarm, _ := st.GetSession(ctx, warmSess.ID)
	if afterWarm.LastExecutionAt == nil || !afterWarm.LastExecutionAt.Equal(staleExec) {
		t.Fatalf("silent kernel keep-alive must NOT mutate warm-pool LastExecutionAt! want %v, got %v", staleExec, afterWarm.LastExecutionAt)
	}

	// Second sweep immediately after MUST NOT send duplicate silent kernel keep-alives before KernelKeepaliveInterval elapses.
	eng.SweepKeepaliveAndZombiesOnce(ctx, true)
	execMu.Lock()
	gotSecondLen := len(captured)
	execMu.Unlock()
	if gotSecondLen != 2 {
		t.Fatalf("expected throttling to prevent duplicate silent kernel keep-alive before interval elapses, got total=%d", gotSecondLen)
	}
}

func TestGrabDedupAllowsDistinctParallelWorkersWithoutPinningAccount(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	eng := NewConcreteEngine(st, nil, nil, nil, Options{DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	// Same MCP session sticky_key, NO account selector: distinct worker name/lease_holder MUST create distinct tickets!
	t1, dedup1, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:        "censoradv-a100-w4",
		Accelerator: models.AcceleratorA100,
		LeaseHolder: "censoradv-a100-w4",
		StickyKey:   "mcp-http-4eac26afeaf149",
		MaxWaitMin:  60,
	})
	if err != nil || dedup1 || t1 == nil {
		t.Fatalf("first worker submit failed: t1=%+v dedup=%v err=%v", t1, dedup1, err)
	}
	t2, dedup2, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:        "censoradv-a100-w5",
		Accelerator: models.AcceleratorA100,
		LeaseHolder: "censoradv-a100-w5",
		StickyKey:   "mcp-http-4eac26afeaf149",
		MaxWaitMin:  60,
	})
	if err != nil || dedup2 || t2 == nil || t2.ID == t1.ID {
		t.Fatalf("expected distinct worker from same session without account pin to get distinct ticket, got t2=%+v dedup=%v err=%v", t2, dedup2, err)
	}
	// Exact repeat of w4 MUST still deduplicate!
	t3, dedup3, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:        "censoradv-a100-w4",
		Accelerator: models.AcceleratorA100,
		LeaseHolder: "censoradv-a100-w4",
		StickyKey:   "mcp-http-4eac26afeaf149",
		MaxWaitMin:  60,
	})
	if err != nil || !dedup3 || t3 == nil || t3.ID != t1.ID {
		t.Fatalf("expected identical retry of w4 to deduplicate to %s, got t3=%+v dedup=%v err=%v", t1.ID, t3, dedup3, err)
	}
}

func TestGrabSoftPreferredAccountPrioritizedSpilloverAndInPlaceUnpin(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := time.Now().UTC()

	acc1 := &models.Account{
		ID: "acc_old1", Email: "old1@example.com", Provider: models.ProviderColab,
		SubscriptionTier: models.TierAIUltra, Enabled: true, Health: models.HealthHealthy,
		PaidCUBalance: 2000, SchedulableCU: 2000, MaxConcurrentVMs: 5, ProxyID: "prx_1",
	}
	acc2 := &models.Account{
		ID: "acc_old2", Email: "old2@example.com", Provider: models.ProviderColab,
		SubscriptionTier: models.TierAIUltra, Enabled: true, Health: models.HealthHealthy,
		PaidCUBalance: 1800, SchedulableCU: 1800, MaxConcurrentVMs: 5, ProxyID: "prx_2",
	}
	acc3 := &models.Account{
		ID: "acc_new3", Email: "new3@example.com", Provider: models.ProviderColab,
		SubscriptionTier: models.TierAIUltra, Enabled: true, Health: models.HealthHealthy,
		PaidCUBalance: 2500, SchedulableCU: 2500, MaxConcurrentVMs: 5, ProxyID: "prx_3",
	}
	_ = st.SaveAccount(ctx, acc1)
	_ = st.SaveAccount(ctx, acc2)
	_ = st.SaveAccount(ctx, acc3)

	eng := NewConcreteEngine(st, nil, nil, nil, Options{DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()
	q := eng.ensureGrabQueue()

	// Seed 10 queued A100 tickets so we also prove perTierCap does NOT crush windowCap to 2!
	q.mu.Lock()
	for i := 0; i < 10; i++ {
		id := "grab_many_" + string(rune('a'+i))
		q.tickets[id] = &grabTicketEntry{
			ticket: &models.GPUGrabTicket{ID: id, Accelerator: models.AcceleratorA100, Status: models.GrabTicketQueued, ExpiresAt: now.Add(30 * time.Minute)},
			req:    models.GPUGrabRequest{Accelerator: models.AcceleratorA100},
		}
		q.order = append(q.order, id)
	}
	q.mu.Unlock()

	// 1. Soft PreferredAccount puts acc_old2 at index 0 ahead of rotation while keeping all 3 accounts in window!
	cands, winCap, _ := eng.planSlidingGrabSweep(ctx, q, models.GPUGrabRequest{
		Accelerator:      models.AcceleratorA100,
		PreferredAccount: "old2@example.com",
	}, now, 3)
	if len(cands) != 3 || cands[0] != "acc_old2" {
		t.Fatalf("expected PreferredAccount acc_old2 at index 0 with all 3 accounts available, got cands=%v", cands)
	}
	if winCap < 3 {
		t.Fatalf("expected full per-GPU-tier windowCap >= 3 despite 10 queued A100 tickets, got %d", winCap)
	}

	// 2. When preferred acc_old2 is cooling down, sweep automatically spills over to acc_old1 & acc_new3!
	coolUntil := now.Add(15 * time.Second)
	acc2.GPUEntitlements = map[models.AcceleratorType]models.GPUEntitlement{
		models.AcceleratorA100: {Status: models.EntitlementCooldown, CooldownUntil: &coolUntil},
	}
	_ = st.SaveAccount(ctx, acc2)
	candsSpill, _, _ := eng.planSlidingGrabSweep(ctx, q, models.GPUGrabRequest{
		Accelerator:      models.AcceleratorA100,
		PreferredAccount: "old2@example.com",
	}, now, 1)
	if len(candsSpill) != 2 {
		t.Fatalf("expected automatic spillover to 2 uncooled accounts when preferred account cools down, got %v", candsSpill)
	}

	// 3. UnpinGPUGrabTicket & UnpinAllColabGrabTickets preserve ticket_id, move AccountSelector -> PreferredAccount, and leave SSH pinned tickets untouched!
	q.mu.Lock()
	q.tickets["grab_pin_colab"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID: "grab_pin_colab", Accelerator: models.AcceleratorA100, AccountSelector: "old1@example.com",
			Status: models.GrabTicketQueued, ExpiresAt: now.Add(30 * time.Minute),
		},
		req:      models.GPUGrabRequest{Accelerator: models.AcceleratorA100, AccountSelector: "old1@example.com", StrictAccount: true},
		notifyCh: make(chan struct{}),
	}
	q.tickets["grab_pin_ssh"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID: "grab_pin_ssh", Accelerator: models.AcceleratorA100, Provider: models.ProviderSSH, AccountSelector: "ssh-host-1",
			Status: models.GrabTicketQueued, ExpiresAt: now.Add(30 * time.Minute),
		},
		req:      models.GPUGrabRequest{Accelerator: models.AcceleratorA100, Provider: models.ProviderSSH, AccountSelector: "ssh-host-1", StrictAccount: true},
		notifyCh: make(chan struct{}),
	}
	q.order = append(q.order, "grab_pin_colab", "grab_pin_ssh")
	q.mu.Unlock()

	unpinnedList, cnt := eng.UnpinAllColabGrabTickets(ctx, "")
	if cnt != 1 || len(unpinnedList) != 1 || unpinnedList[0].ID != "grab_pin_colab" {
		t.Fatalf("expected exactly 1 Colab pinned ticket unpinned (leaving SSH pinned), got cnt=%d list=%+v", cnt, unpinnedList)
	}
	if unpinnedList[0].AccountSelector != "" || unpinnedList[0].PreferredAccount != "old1@example.com" || unpinnedList[0].StrictAccount {
		t.Fatalf("expected AccountSelector cleared and preserved as PreferredAccount, got %+v", unpinnedList[0])
	}
	q.mu.Lock()
	sshSel := q.tickets["grab_pin_ssh"].req.AccountSelector
	q.mu.Unlock()
	if sshSel != "ssh-host-1" {
		t.Fatalf("expected SSH pinned ticket to remain hard-pinned, got selector=%q", sshSel)
	}
}

func TestGrabPreDispatchInFlightGatePreventsFakeAttemptsAndWakesCrossGPU(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := time.Now().UTC()

	for _, id := range []string{"acc_if_1", "acc_if_2"} {
		_ = st.SaveAccount(ctx, &models.Account{
			ID: id, Email: id + "@example.com", Provider: models.ProviderColab,
			SubscriptionTier: models.TierAIUltra, Enabled: true, Health: models.HealthHealthy,
			PaidCUBalance: 2000, SchedulableCU: 2000, MaxConcurrentVMs: 5,
		})
	}
	eng := NewConcreteEngine(st, nil, nil, nil, Options{DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()
	q := eng.ensureGrabQueue()

	// Both accounts are currently in-flight under a sibling A100 sweep.
	q.mu.Lock()
	q.hedgedInFlight["acc_if_1"] = 1
	q.hedgedInFlight["acc_if_2"] = 1
	q.tickets["grab_a100_waiter"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID: "grab_a100_waiter", Accelerator: models.AcceleratorA100, Status: models.GrabTicketProbing,
			Attempts: 3, LastError: "HTTP 503", ExpiresAt: now.Add(30 * time.Minute),
		},
		req:        models.GPUGrabRequest{Accelerator: models.AcceleratorA100},
		attemptGen: 1,
		notifyCh:   make(chan struct{}),
	}
	futureWake := now.Add(3 * time.Second)
	q.tickets["grab_g4_waiter"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID: "grab_g4_waiter", Accelerator: models.AcceleratorG4, Status: models.GrabTicketQueued,
			NextProbeAt: &futureWake, ExpiresAt: now.Add(30 * time.Minute),
		},
		req:             models.GPUGrabRequest{Accelerator: models.AcceleratorG4},
		waitingInFlight: true,
		notifyCh:        make(chan struct{}),
	}
	q.order = append(q.order, "grab_a100_waiter", "grab_g4_waiter")
	q.mu.Unlock()

	// Pre-dispatch gate MUST defer without inflating Attempts or clobbering LastError or backing off 29s!
	eng.processGrabTicketOnce(ctx, q, "grab_a100_waiter")

	q.mu.Lock()
	a100Ent := q.tickets["grab_a100_waiter"]
	gotAttempts := a100Ent.ticket.Attempts
	gotErr := a100Ent.ticket.LastError
	gotStatus := a100Ent.ticket.Status
	gotWaitFlag := a100Ent.waitingInFlight
	gotNext := a100Ent.ticket.NextProbeAt
	q.mu.Unlock()

	if gotAttempts != 3 || gotErr != "HTTP 503" || gotStatus != models.GrabTicketQueued || !gotWaitFlag {
		t.Fatalf("expected zero-penalty in-flight deferral (attempts=3, err='HTTP 503', QUEUED, waitingInFlight=true), got attempts=%d err=%q st=%s waitFlag=%v",
			gotAttempts, gotErr, gotStatus, gotWaitFlag)
	}
	if gotNext == nil || gotNext.Sub(now) > 5*time.Second {
		t.Fatalf("expected short in-flight deferral window <=5s (not 29s), got %v", gotNext)
	}

	// Releasing an A100 leg wakes cross-GPU G4 waiter immediately without spin-waking same-GPU A100 waiter.
	eng.wakeInFlightWaiters(q, models.AcceleratorA100, false)
	q.mu.Lock()
	g4WaitFlag := q.tickets["grab_g4_waiter"].waitingInFlight
	g4Next := q.tickets["grab_g4_waiter"].ticket.NextProbeAt
	a100StillWait := q.tickets["grab_a100_waiter"].waitingInFlight
	q.mu.Unlock()
	if g4WaitFlag || g4Next == nil || g4Next.After(time.Now().UTC().Add(200*time.Millisecond)) {
		t.Fatalf("expected cross-GPU G4 waiter to wake in 0ms, got waitFlag=%v next=%v", g4WaitFlag, g4Next)
	}
	if !a100StillWait {
		t.Fatal("expected same-GPU A100 waiter not to spin-wake when sameGPUReady=false")
	}
}

type failingOAuthEOFPool struct {
	models.AccountPoolService
	st    models.Store
	calls atomic.Int32
}

func (p *failingOAuthEOFPool) GetAccount(ctx context.Context, id string) (*models.Account, error) {
	return p.st.GetAccount(ctx, id)
}
func (p *failingOAuthEOFPool) ListAccounts(ctx context.Context) ([]*models.Account, error) {
	return p.st.ListAccounts(ctx)
}
func (p *failingOAuthEOFPool) AcquireAccessToken(_ context.Context, _ string) (string, string, error) {
	p.calls.Add(1)
	return "", "", fmt.Errorf("pool: refresh token request failed: %w", &url.Error{
		Op:  "Post",
		URL: "https://oauth2.googleapis.com/token",
		Err: io.EOF,
	})
}

func TestSilentKernelKeepaliveFiresOnBusyNohupGPUWhenNoForegroundExec(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()

	var execCount atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/channels"):
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				var msg jupyterWireMsg
				if err := conn.ReadJSON(&msg); err != nil {
					return
				}
				switch msg.Header["msg_type"] {
				case "kernel_info_request":
					_ = conn.WriteJSON(jupyterWireMsg{
						Channel:      "shell",
						Header:       map[string]any{"msg_type": "kernel_info_reply"},
						ParentHeader: msg.Header,
						Content:      map[string]any{"status": "ok"},
					})
				case "execute_request":
					execCount.Add(1)
					_ = conn.WriteJSON(jupyterWireMsg{
						Channel:      "iopub",
						Header:       map[string]any{"msg_type": "status"},
						ParentHeader: msg.Header,
						Content:      map[string]any{"execution_state": "idle"},
					})
					_ = conn.WriteJSON(jupyterWireMsg{
						Channel:      "shell",
						Header:       map[string]any{"msg_type": "execute_reply"},
						ParentHeader: msg.Header,
						Content:      map[string]any{"status": "ok", "execution_count": 1},
					})
				}
			}
		case strings.Contains(r.URL.Path, "/keep-alive"):
			// Simulate real Colab TFE returning HTTP 404 on /keep-alive/.
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	acc := &models.Account{
		ID:               "acc_g4_nohup",
		Email:            "g4nohup@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	_ = st.SaveAccount(ctx, acc)
	rtr := newMockWarmPoolRouter(models.RouterPolicy{StickyIdleTTLSec: 1200, WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, acc)

	eng := NewConcreteEngine(st, nil, rtr, nil, Options{
		TunnelBaseURL:           srv.URL,
		KernelKeepaliveInterval: 3 * time.Minute,
		DisableBackgroundLoops:  true,
	})
	defer func() { _ = eng.Close() }()

	now := time.Now().UTC()
	staleExec := now.Add(-5 * time.Minute)
	leaseExp := now.Add(60 * time.Minute)
	// Exact production scenario that killed the 96GB G4: detached `nohup` training keeps GPU at 95%,
	// so sync.go flipped Status -> SessionBusy even though activeExecs == 0!
	g4Sess := &models.RuntimeSession{
		ID:              "sess_g4_busy_nohup",
		Name:            "censoradv-g4-s42-rec",
		AccountID:       acc.ID,
		AccountEmail:    acc.Email,
		Provider:        models.ProviderColab,
		Accelerator:     models.AcceleratorG4,
		Endpoint:        "gpu-g4-s-nohup1",
		ProxyURL:        srv.URL,
		ProxyToken:      "tok_g4",
		KernelID:        "kern-g4-nohup",
		Status:          models.SessionBusy,
		LeaseID:         "lease_g4_1",
		LeaseHolder:     "censoradv-g4-s42-rec",
		LeaseExpiresAt:  &leaseExp,
		LastExecutionAt: &staleExec,
		Resources: &models.VMResourceTelemetry{
			SampledAt: now,
			GPUs:      []models.VMGPUTelemetry{{Name: "NVIDIA RTX PRO 6000", GPUUtilization: 95.0}},
		},
		CreatedAt: now.Add(-30 * time.Minute),
		UpdatedAt: now,
	}
	_ = st.SaveSession(ctx, g4Sess)

	// 1. First sweep MUST send silent `pass` heartbeat despite SessionBusy (because activeExecs == 0).
	eng.SweepKeepaliveAndZombiesOnce(ctx, true)
	if got := execCount.Load(); got != 1 {
		t.Fatalf("expected 1 silent kernel keep-alive on BUSY nohup G4 with 0 foreground execs, got %d", got)
	}
	after1, _ := st.GetSession(ctx, g4Sess.ID)
	if !after1.KeepaliveHealthy || after1.LastKeepaliveAt == nil {
		t.Fatalf("expected KeepaliveHealthy=true and LastKeepaliveAt set after silent kernel heartbeat, got healthy=%v at=%v", after1.KeepaliveHealthy, after1.LastKeepaliveAt)
	}
	if after1.LastExecutionAt == nil || !after1.LastExecutionAt.Equal(staleExec) {
		t.Fatalf("expected LastExecutionAt unchanged, want %v got %v", staleExec, after1.LastExecutionAt)
	}
	firstKeepaliveAt := *after1.LastKeepaliveAt

	// 2. Subsequent 60s sweep (TFE still 404, silent heartbeat throttled within 3m window):
	//    MUST NOT send duplicate `pass`, MUST keep KeepaliveHealthy=true (no flapping to false),
	//    and MUST preserve exact LastKeepaliveAt timestamp!
	eng.SweepKeepaliveAndZombiesOnce(ctx, true)
	if got := execCount.Load(); got != 1 {
		t.Fatalf("expected throttled second sweep to send 0 extra heartbeats, got total=%d", got)
	}
	after2, _ := st.GetSession(ctx, g4Sess.ID)
	if !after2.KeepaliveHealthy {
		t.Fatal("expected KeepaliveHealthy to remain true while recent silent kernel heartbeat is fresh")
	}
	if after2.LastKeepaliveAt == nil || !after2.LastKeepaliveAt.Equal(firstKeepaliveAt) {
		t.Fatalf("expected LastKeepaliveAt not to drift on cached freshness, want %v got %v", firstKeepaliveAt, after2.LastKeepaliveAt)
	}

	// 3. When a foreground execution IS active (`activeExecs == 1`), maybeSendSilentKernelKeepalive MUST skip!
	mem := eng.getOrCreateMemState(g4Sess.ID, g4Sess.ProxyToken)
	mem.mu.Lock()
	mem.activeExecs = 1
	mem.lastKernelKeepaliveAt = now.Add(-10 * time.Minute)
	mem.mu.Unlock()
	if eng.maybeSendSilentKernelKeepalive(ctx, acc, after2, now) {
		t.Fatal("expected silent kernel keep-alive to skip while a foreground WS execution is active")
	}
	if got := execCount.Load(); got != 1 {
		t.Fatalf("expected no WS heartbeat sent while activeExecs > 0, got total=%d", got)
	}
}

func TestTransientOAuthEOFDoesNotMarkLiveSessionLost(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()

	// 1. Unit checks on isDeadVMOrAuthExecError: transient network/OAuth/proxy EOF MUST return false.
	transientErrs := []error{
		fmt.Errorf("pool: refresh token request failed: %w", &url.Error{Op: "Post", URL: "https://oauth2.googleapis.com/token", Err: io.EOF}),
		errors.New(`pool: refresh token request failed: Post "https://oauth2.googleapis.com/token": EOF`),
		io.EOF,
		errors.New("proxyconnect tcp: read tcp 127.0.0.1:12345: connection reset by peer"),
		errors.New("tls handshake timeout"),
	}
	for _, err := range transientErrs {
		if isDeadVMOrAuthExecError(err) {
			t.Fatalf("transient proxy/network error must NOT be treated as dead VM: %v", err)
		}
	}
	// Genuine dead-VM / permanent OAuth errors MUST still return true.
	fatalErrs := []error{
		errors.New("oauth2: invalid_grant"),
		errors.New("endpoint gpu-a100-1 no longer present in /tun/m/assignments"),
		&httpStatusError{StatusCode: http.StatusNotFound, Body: "not found"},
	}
	for _, err := range fatalErrs {
		if !isDeadVMOrAuthExecError(err) {
			t.Fatalf("genuine dead-VM/auth error must return true: %v", err)
		}
	}

	// 2. End-to-end ExecuteCode: OAuth EOF retries once and returns error WITHOUT marking the healthy GPU LOST!
	acc := &models.Account{
		ID:               "acc_eof_1",
		Email:            "eof@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	_ = st.SaveAccount(ctx, acc)
	pool := &failingOAuthEOFPool{st: st}
	eng := NewConcreteEngine(st, pool, nil, nil, Options{DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	now := time.Now().UTC()
	sess := &models.RuntimeSession{
		ID:               "sess_w54_a100",
		Name:             "w54-traindyn-a100",
		AccountID:        acc.ID,
		AccountEmail:     acc.Email,
		Provider:         models.ProviderColab,
		Accelerator:      models.AcceleratorA100,
		Endpoint:         "gpu-a100-live-1",
		ProxyURL:         "https://example.invalid",
		ProxyToken:       "tok_live",
		KernelID:         "kern-live",
		Status:           models.SessionIdle,
		KeepaliveHealthy: true,
		CreatedAt:        now.Add(-10 * time.Minute),
		UpdatedAt:        now,
	}
	_ = st.SaveSession(ctx, sess)

	_, err := eng.ExecuteCode(ctx, models.KernelExecRequest{
		SessionID: sess.ID,
		Code:      "print('hi')",
	})
	if err == nil {
		t.Fatal("expected ExecuteCode to return OAuth EOF error")
	}
	if pool.calls.Load() < 2 {
		t.Fatalf("expected ExecuteCode to retry prepareSessionProxyClient once on transient EOF, got %d call(s)", pool.calls.Load())
	}
	after, _ := st.GetSession(ctx, sess.ID)
	if after.Status != models.SessionIdle {
		t.Fatalf("transient OAuth EOF must NOT mark live GPU LOST; want IDLE got status=%s msg=%q", after.Status, after.StatusMessage)
	}
}

func TestWatchdogActivelyHandsOffIdleWarmPoolGPUAndDoesNotReapWhileTicketsWait(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	backend := newMockColabBackend(t)

	acc1 := &models.Account{
		ID:               "acc_wp_1",
		Email:            "wp1@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    2000,
		SchedulableCU:    2000,
	}
	acc2 := &models.Account{
		ID:               "acc_wp_2",
		Email:            "wp2@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    2000,
		SchedulableCU:    2000,
	}
	_ = st.SaveAccount(ctx, acc1)
	_ = st.SaveAccount(ctx, acc2)

	pol := models.DefaultRouterPolicy()
	pol.WarmPoolScarceGPUs = true
	eng := NewConcreteEngine(st, newMockColabPool(acc1), newMockWarmPoolRouter(pol, acc1), &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          backend.server.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })
	eng.bootedAt = time.Now().UTC().Add(-10 * time.Minute)

	// Provision a real mock A100 and park it in the Warm Pool.
	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "warm-a100-1",
		Accelerator: models.AcceleratorA100,
	})
	if err != nil {
		t.Fatalf("CreateSession(A100) failed: %v", err)
	}
	if _, err := eng.ReleaseToWarmPool(ctx, sess.ID, 15*time.Minute); err != nil {
		t.Fatalf("ReleaseToWarmPool failed: %v", err)
	}

	now := warmPoolNow()
	q := eng.ensureGrabQueue()

	// Case A: An unlocked Warm Pool A100 with unexpired TTL is actively handed off during an 8s
	// Watchdog sweep to a compatible QUEUED grab ticket (even if initial release handoff was missed).
	q.mu.Lock()
	q.tickets["grab_active_handoff"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID: "grab_active_handoff", Name: "worker-a100-q1", Accelerator: models.AcceleratorA100,
			Status: models.GrabTicketQueued, ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now,
		},
		req:      models.GPUGrabRequest{Name: "worker-a100-q1", Accelerator: models.AcceleratorA100, LeaseHolder: "worker-a100-q1", HoldWarmMin: 15, MaxWaitMin: 30},
		notifyCh: make(chan struct{}),
	}
	q.order = append(q.order, "grab_active_handoff")
	q.mu.Unlock()

	eng.SweepKeepaliveAndZombiesOnce(ctx, false)

	q.mu.Lock()
	handedStatus := q.tickets["grab_active_handoff"].ticket.Status
	handedSessID := q.tickets["grab_active_handoff"].ticket.SessionID
	q.mu.Unlock()
	if handedStatus != models.GrabTicketReady || handedSessID != sess.ID {
		t.Fatalf("expected Watchdog 8s sweep to hand off idle Warm Pool A100 to QUEUED ticket, got status=%s sess=%q", handedStatus, handedSessID)
	}

	// Case B: When WarmPoolUntil expires while a compatible A100 ticket is currently PROBING
	// (so immediate handoff returns false), Watchdog MUST extend WarmPoolUntil (+5m) and MUST NOT reap/destroy!
	expiredUntil := now.Add(-1 * time.Minute)
	_, _ = eng.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		cur.WarmPoolHeld = true
		cur.WarmPoolUntil = &expiredUntil
		cur.Status = models.SessionIdle
		cur.LeaseID = ""
		cur.LeaseHolder = ""
		return true
	})
	q.mu.Lock()
	q.tickets["grab_probing_compat"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID: "grab_probing_compat", Name: "worker-a100-probing", Accelerator: models.AcceleratorA100,
			Status: models.GrabTicketProbing, ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now,
		},
		req:      models.GPUGrabRequest{Name: "worker-a100-probing", Accelerator: models.AcceleratorA100, LeaseHolder: "worker-a100-probing", HoldWarmMin: 15, MaxWaitMin: 30},
		notifyCh: make(chan struct{}),
	}
	q.order = append(q.order, "grab_probing_compat")
	q.mu.Unlock()

	eng.SweepKeepaliveAndZombiesOnce(ctx, false)

	afterTTL, _ := st.GetSession(ctx, sess.ID)
	if afterTTL.Status != models.SessionIdle || !afterTTL.WarmPoolHeld || afterTTL.WarmPoolUntil == nil || !afterTTL.WarmPoolUntil.After(now) {
		t.Fatalf("expected expired Warm Pool A100 to extend (+5m) and stay alive while compatible ticket is PROBING, got status=%s warm=%v until=%v",
			afterTTL.Status, afterTTL.WarmPoolHeld, afterTTL.WarmPoolUntil)
	}

	// Case C: If the ONLY waiting A100 ticket is hard-pinned to ANOTHER account (acc_wp_2),
	// synchronous create_runtime (FromGrabQueue=false) MUST NOT be deadlocked from claiming acc_wp_1's open Warm Pool A100!
	q.mu.Lock()
	delete(q.tickets, "grab_probing_compat")
	q.tickets["grab_pinned_other"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID: "grab_pinned_other", Name: "worker-other-acc", Accelerator: models.AcceleratorA100,
			AccountSelector: "email:wp2@example.com", Status: models.GrabTicketQueued, ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now,
		},
		req:      models.GPUGrabRequest{Name: "worker-other-acc", Accelerator: models.AcceleratorA100, AccountSelector: "email:wp2@example.com", StrictAccount: true},
		notifyCh: make(chan struct{}),
	}
	q.order = []string{"grab_pinned_other"}
	q.mu.Unlock()

	claimed, ok, cErr := eng.tryClaimWarmPoolSession(ctx, models.SessionAllocRequest{
		Name:          "sync-unpinned-caller",
		Accelerator:   models.AcceleratorA100,
		LeaseHolder:   "sync-unpinned-caller",
		FromGrabQueue: false,
	}, models.AcceleratorA100, "sync-unpinned-caller")
	if cErr != nil || !ok || claimed == nil || claimed.ID != sess.ID {
		t.Fatalf("expected sync caller to claim open Warm Pool A100 on acc_wp_1 when queued ticket is pinned to acc_wp_2, got ok=%v claimed=%v err=%v", ok, claimed, cErr)
	}
}
