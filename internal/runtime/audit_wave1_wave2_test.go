package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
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

func TestWarmPoolAndGrabQueueEnforceMinVRAMGBWithoutBlocking40GBCallers(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	backend := newMockColabBackend(t)

	acc := &models.Account{
		ID:               "acc_vram_1",
		Email:            "vram1@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    2000,
		SchedulableCU:    2000,
	}
	_ = st.SaveAccount(ctx, acc)
	pol := models.DefaultRouterPolicy()
	pol.WarmPoolScarceGPUs = true
	eng := NewConcreteEngine(st, newMockColabPool(acc), newMockWarmPoolRouter(pol, acc), &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          backend.server.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })

	// Create two real mock A100s: one 40GB STANDARD (`-s-`) and one 80GB HIGH_RAM (`-hm-`), park both in Warm Pool.
	s40, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "a100-40-std",
		Accelerator: models.AcceleratorA100,
		HighMem:     false,
	})
	if err != nil {
		t.Fatalf("CreateSession(A100 40GB) failed: %v", err)
	}
	if _, err := eng.ReleaseToWarmPool(ctx, s40.ID, 15*time.Minute); err != nil {
		t.Fatalf("ReleaseToWarmPool(40GB) failed: %v", err)
	}
	// Ensure Shape=STANDARD + 40GB telemetry on s40.
	_, _ = eng.mutateSessionState(ctx, s40, false, func(cur *models.RuntimeSession) bool {
		cur.Shape = models.ShapeStandard
		cur.Resources = &models.VMResourceTelemetry{
			SampledAt: warmPoolNow(),
			GPUs:      []models.VMGPUTelemetry{{Name: "NVIDIA A100-SXM4-40GB", MemoryTotalBytes: 40 * 1024 * 1024 * 1024}},
		}
		return true
	})

	// 1. A caller requiring min_vram_gb=80 MUST NOT claim the 40GB STANDARD warm A100!
	claimed80, ok80, err80 := eng.tryClaimWarmPoolSession(ctx, models.SessionAllocRequest{
		Name:        "need-80gb",
		Accelerator: models.AcceleratorA100,
		HighMem:     true,
		MinVRAMGB:   80,
		LeaseHolder: "need-80gb",
	}, models.AcceleratorA100, "need-80gb")
	if err80 != nil || ok80 || claimed80 != nil {
		t.Fatalf("min_vram_gb=80 caller must NOT claim 40GB STANDARD warm A100, got ok=%v sess=%v err=%v", ok80, claimed80, err80)
	}

	// 2. When a queued grab ticket requires min_vram_gb=80, handoffWarmSessionToGrabQueue MUST skip it
	//    for the 40GB card, AND a synchronous create_runtime (min_vram_gb=0) MUST NOT be deadlocked!
	now := warmPoolNow()
	q := eng.ensureGrabQueue()
	q.mu.Lock()
	q.tickets["grab_need_80"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID: "grab_need_80", Name: "worker-80g", Accelerator: models.AcceleratorA100,
			HighMem: true, MinVRAMGB: 80, Status: models.GrabTicketQueued,
			ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now,
		},
		req:      models.GPUGrabRequest{Name: "worker-80g", Accelerator: models.AcceleratorA100, HighMem: true, MinVRAMGB: 80, LeaseHolder: "worker-80g"},
		notifyCh: make(chan struct{}),
	}
	q.order = append(q.order, "grab_need_80")
	q.mu.Unlock()

	s40Fresh, _ := st.GetSession(ctx, s40.ID)
	if eng.hasCompatibleActiveGrabTicketForSession(s40Fresh, acc) {
		t.Fatal("40GB STANDARD warm A100 must NOT match a queued ticket requiring min_vram_gb=80")
	}
	if _, _, handed := eng.handoffWarmSessionToGrabQueue(ctx, s40Fresh); handed {
		t.Fatal("handoffWarmSessionToGrabQueue must NOT hand a 40GB warm A100 to a min_vram_gb=80 ticket")
	}

	// Sync caller without >=80GB floor claims the 40GB card cleanly in 0ms!
	claimed40, ok40, err40 := eng.tryClaimWarmPoolSession(ctx, models.SessionAllocRequest{
		Name:          "sync-40-ok",
		Accelerator:   models.AcceleratorA100,
		HighMem:       true,
		MinVRAMGB:     0,
		LeaseHolder:   "sync-40-ok",
		FromGrabQueue: false,
	}, models.AcceleratorA100, "sync-40-ok")
	if err40 != nil || !ok40 || claimed40 == nil || claimed40.ID != s40.ID {
		t.Fatalf("expected sync caller (min_vram_gb=0) to claim open 40GB warm A100 despite queued 80GB ticket, got ok=%v claimed=%v err=%v", ok40, claimed40, err40)
	}

	// 3. Provision an 80GB HIGH_RAM A100 and release to Warm Pool while grab_need_80 is waiting:
	//    it MUST immediately 0ms-handoff to grab_need_80 (unlike the 40GB card above)!
	s80, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "a100-80-hm",
		Accelerator: models.AcceleratorA100,
		HighMem:     true,
		MinVRAMGB:   80,
	})
	if err != nil {
		t.Fatalf("CreateSession(A100 80GB) failed: %v", err)
	}
	if _, err := eng.ReleaseToWarmPool(ctx, s80.ID, 10*time.Minute); err != nil {
		t.Fatalf("ReleaseToWarmPool(80GB) failed: %v", err)
	}
	q.mu.Lock()
	handed80Status := q.tickets["grab_need_80"].ticket.Status
	handed80Sess := q.tickets["grab_need_80"].ticket.SessionID
	delete(q.tickets, "grab_need_80")
	q.order = nil
	q.mu.Unlock()
	if handed80Status != models.GrabTicketReady || handed80Sess != s80.ID {
		t.Fatalf("expected 80GB HIGH_RAM A100 to 0ms-handoff to grab_need_80, got status=%s sess=%q", handed80Status, handed80Sess)
	}

	// 4. Park BOTH open s40 (40GB, TTL 20m) and open s80 (80GB HIGH_RAM, TTL 10m):
	//    high_mem=true with min_vram_gb=0 MUST prefer 80GB HIGH_RAM first despite shorter TTL!
	if _, err := eng.ReleaseToWarmPool(ctx, s40.ID, 20*time.Minute); err != nil {
		t.Fatalf("re-park s40 failed: %v", err)
	}
	if _, err := eng.ReleaseToWarmPool(ctx, s80.ID, 10*time.Minute); err != nil {
		t.Fatalf("re-park s80 failed: %v", err)
	}
	_, _ = eng.mutateSessionState(ctx, s80, false, func(cur *models.RuntimeSession) bool {
		cur.Shape = models.ShapeHighRAM
		cur.LeaseID = ""
		cur.LeaseHolder = ""
		cur.Resources = &models.VMResourceTelemetry{
			SampledAt: warmPoolNow(),
			GPUs:      []models.VMGPUTelemetry{{Name: "NVIDIA A100-SXM4-80GB", MemoryTotalBytes: 80 * 1024 * 1024 * 1024}},
		}
		return true
	})

	pref80, okPref80, errPref80 := eng.tryClaimWarmPoolSession(ctx, models.SessionAllocRequest{
		Name:        "prefer-hm",
		Accelerator: models.AcceleratorA100,
		HighMem:     true,
		MinVRAMGB:   0,
		LeaseHolder: "prefer-hm",
	}, models.AcceleratorA100, "prefer-hm")
	if errPref80 != nil || !okPref80 || pref80 == nil || pref80.ID != s80.ID {
		t.Fatalf("expected high_mem=true to prefer 80GB HIGH_RAM warm A100 (%s) over 40GB (%s), got ok=%v claimed=%v err=%v", s80.ID, s40.ID, okPref80, pref80, errPref80)
	}
}

func TestGrabQueueA100DualPoolFallsBackTo40GBStandardOn80GB503UnlessMinVRAM80(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()

	// 1. Verify pure helper behavior across all combinations.
	reqFlex := models.GPUGrabRequest{Accelerator: models.AcceleratorA100, HighMem: true, MinVRAMGB: 0}
	reqStrict80 := models.GPUGrabRequest{Accelerator: models.AcceleratorA100, HighMem: true, MinVRAMGB: 80}
	reqStd := models.GPUGrabRequest{Accelerator: models.AcceleratorA100, HighMem: false, MinVRAMGB: 0}
	if shouldProbeA100StandardFallback(reqFlex, 1, "colab backend HTTP 503") {
		t.Fatal("attempt #1 must always probe 80GB shape=hm first")
	}
	if !shouldProbeA100StandardFallback(reqFlex, 2, "colab backend HTTP 503: Service Unavailable") {
		t.Fatal("attempt #2 after 503 should probe A100 40GB STANDARD fallback pool when min_vram_gb<=40")
	}
	if shouldProbeA100StandardFallback(reqFlex, 3, "colab backend HTTP 503") {
		t.Fatal("odd attempt #3 should alternate back to 80GB shape=hm")
	}
	if shouldProbeA100StandardFallback(reqStrict80, 2, "colab backend HTTP 503") {
		t.Fatal("min_vram_gb=80 must NEVER drop to 40GB STANDARD pool")
	}
	if shouldProbeA100StandardFallback(reqStd, 2, "colab backend HTTP 503") {
		t.Fatal("high_mem=false is already targeting 40GB STANDARD")
	}

	// 2. End-to-end grab test: mock Colab returns 503 for shape=hm (80GB) and 200 OK for shape="" (40GB STANDARD)!
	var mu sync.Mutex
	var shapesSeen []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tun/m/assign":
			shape := r.URL.Query().Get("shape")
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf_dual"}`))
				return
			}
			mu.Lock()
			shapesSeen = append(shapesSeen, shape)
			mu.Unlock()
			if shape == "hm" {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("Error 503 (Service Unavailable)"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(")]}'\n" + fmt.Sprintf(
				`{"accelerator":"A100","endpoint":"gpu-a100-s-dualpool-1","machineShape":0,"runtimeProxyInfo":{"token":"tok_40","tokenExpiresInSeconds":3600,"url":%q}}`,
				srv.URL,
			)))
		case r.URL.Path == "/api/sessions" && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"jsess_40","kernel":{"id":"kern_40"}}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	acc := &models.Account{
		ID:               "acc_dual_1",
		Email:            "dual1@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    2000,
		SchedulableCU:    2000,
		MaxConcurrentVMs: 5,
	}
	_ = st.SaveAccount(ctx, acc)
	eng := NewConcreteEngine(st, newMockColabPool(acc), newMockWarmPoolRouter(models.DefaultRouterPolicy(), acc), &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })
	q := eng.ensureGrabQueue()
	now := grabQueueNow()

	// Seed flexible ticket (high_mem=true, min_vram_gb=0):
	q.mu.Lock()
	q.tickets["grab_dual_flex"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID: "grab_dual_flex", Name: "dual-flex", Accelerator: models.AcceleratorA100,
			HighMem: true, MinVRAMGB: 0, Status: models.GrabTicketProbing,
			ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now,
		},
		req:        models.GPUGrabRequest{Name: "dual-flex", Accelerator: models.AcceleratorA100, HighMem: true, MinVRAMGB: 0, HoldWarmMin: 15, MaxWaitMin: 30, LeaseHolder: "dual-flex"},
		attemptGen: 1,
		notifyCh:   make(chan struct{}),
	}
	q.order = append(q.order, "grab_dual_flex")
	q.mu.Unlock()

	// Attempt #1: probes shape=hm -> gets 503 -> ticket returns to QUEUED with LastError containing 503.
	eng.processGrabTicketOnce(ctx, q, "grab_dual_flex")
	q.mu.Lock()
	ent := q.tickets["grab_dual_flex"]
	if ent.ticket.Status != models.GrabTicketQueued || !strings.Contains(ent.ticket.LastError, "503") {
		q.mu.Unlock()
		t.Fatalf("expected attempt #1 to hit 503 on shape=hm and requeue, got status=%s err=%q", ent.ticket.Status, ent.ticket.LastError)
	}
	// Clear 45s account cooldown to simulate next eligible probe window and trigger attempt #2.
	ent.ticket.Status = models.GrabTicketProbing
	ent.attemptGen++
	q.mu.Unlock()

	accReload, _ := st.GetAccount(ctx, acc.ID)
	accReload.GPUEntitlements = nil
	_ = st.SaveAccount(ctx, accReload)

	// Attempt #2: automatically probes 40GB STANDARD pool (shape="") and WINS!
	eng.processGrabTicketOnce(ctx, q, "grab_dual_flex")
	q.mu.Lock()
	finalStatus := q.tickets["grab_dual_flex"].ticket.Status
	finalSessID := q.tickets["grab_dual_flex"].ticket.SessionID
	q.mu.Unlock()
	if finalStatus != models.GrabTicketReady || finalSessID == "" {
		t.Fatalf("expected attempt #2 to succeed via A100 40GB STANDARD fallback pool, got status=%s sess=%q", finalStatus, finalSessID)
	}
	gotSess, _ := st.GetSession(ctx, finalSessID)
	if gotSess == nil || gotSess.Shape != models.ShapeStandard {
		t.Fatalf("expected fallback session shape=STANDARD, got %+v", gotSess)
	}
	mu.Lock()
	gotShapes := append([]string(nil), shapesSeen...)
	mu.Unlock()
	if len(gotShapes) < 2 || gotShapes[0] != "hm" || gotShapes[1] != "" {
		t.Fatalf("expected probe sequence ['hm', ''], got %v", gotShapes)
	}
}

func TestExtendWarmPoolTTLAdditiveStackingCapAndLeasePreservation(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := warmPoolNow()

	acc := &models.Account{
		ID:               "acc_ext_1",
		Email:            "ext1@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	_ = st.SaveAccount(ctx, acc)
	eng := NewConcreteEngine(st, nil, nil, &testHub{}, Options{DisableBackgroundLoops: true})
	t.Cleanup(func() { _ = eng.Close() })

	// 1. Parked warm-pool A100 with 2m left and an active reservation lease:
	until2m := now.Add(2 * time.Minute)
	leaseExp := now.Add(10 * time.Minute)
	sess := &models.RuntimeSession{
		ID:             "sess_ext_a100",
		Name:           "censoradv-a100-w150",
		AccountID:      acc.ID,
		AccountEmail:   acc.Email,
		Provider:       models.ProviderColab,
		Accelerator:    models.AcceleratorA100,
		Status:         models.SessionIdle,
		WarmPoolHeld:   true,
		WarmPoolUntil:  &until2m,
		LeaseID:        "lease_ext_1",
		LeaseHolder:    "censoradv-a100-w150",
		LeaseExpiresAt: &leaseExp,
		CreatedAt:      now.Add(-12 * time.Hour), // 12h left out of 24h ceiling
		UpdatedAt:      now,
	}
	_ = st.SaveSession(ctx, sess)

	// Extend +30m -> ~32m left, preserves LeaseHolder & LeaseID, and stretches LeaseExpiresAt!
	ext1, err := eng.ExtendWarmPoolTTL(ctx, sess.ID, 30*time.Minute)
	if err != nil {
		t.Fatalf("ExtendWarmPoolTTL(+30m) failed: %v", err)
	}
	if !ext1.WarmPoolHeld || ext1.WarmPoolUntil == nil || ext1.WarmPoolUntil.Sub(until2m) < 29*time.Minute {
		t.Fatalf("expected additive +30m extension from %v, got %v", until2m, ext1.WarmPoolUntil)
	}
	if ext1.LeaseHolder != "censoradv-a100-w150" || ext1.LeaseID != "lease_ext_1" {
		t.Fatalf("ExtendWarmPoolTTL must preserve reservation lease, got holder=%q id=%q", ext1.LeaseHolder, ext1.LeaseID)
	}
	if ext1.LeaseExpiresAt == nil || ext1.LeaseExpiresAt.Before(*ext1.WarmPoolUntil) {
		t.Fatalf("expected LeaseExpiresAt >= extended WarmPoolUntil, got lease=%v warm=%v", ext1.LeaseExpiresAt, ext1.WarmPoolUntil)
	}

	// Stack +6h -> capped cleanly at 6h from now (360m), not unbounded!
	ext2, err := eng.ExtendWarmPoolTTL(ctx, sess.ID, 6*time.Hour)
	if err != nil {
		t.Fatalf("ExtendWarmPoolTTL(+6h cap) failed: %v", err)
	}
	if rem := ext2.WarmPoolUntil.Sub(warmPoolNow()); rem < 5*time.Hour+55*time.Minute || rem > 6*time.Hour+5*time.Second {
		t.Fatalf("expected stacked manual hold capped at ~6h, got remaining=%v", rem)
	}

	// Non-warm session MUST be rejected with ErrWarmPoolIneligible.
	nonWarm := &models.RuntimeSession{
		ID:          "sess_not_warm",
		AccountID:   acc.ID,
		Provider:    models.ProviderColab,
		Accelerator: models.AcceleratorA100,
		Status:      models.SessionIdle,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	_ = st.SaveSession(ctx, nonWarm)
	if _, err := eng.ExtendWarmPoolTTL(ctx, nonWarm.ID, 30*time.Minute); !errors.Is(err, ErrWarmPoolIneligible) {
		t.Fatalf("expected ErrWarmPoolIneligible for non-warm session, got %v", err)
	}
}

type authExpiredTeardownPool struct {
	models.AccountPoolService
	st models.Store
}

func (p *authExpiredTeardownPool) GetAccount(ctx context.Context, id string) (*models.Account, error) {
	return p.st.GetAccount(ctx, id)
}
func (p *authExpiredTeardownPool) ListAccounts(ctx context.Context) ([]*models.Account, error) {
	return p.st.ListAccounts(ctx)
}
func (p *authExpiredTeardownPool) AcquireAccessToken(_ context.Context, _ string) (string, string, error) {
	return "", "", errors.New("oauth2: invalid_grant (AUTH_EXPIRED)")
}
func (p *authExpiredTeardownPool) AcquireAccessTokenForTeardown(_ context.Context, _ string) (string, string, error) {
	return "", "", errors.New("oauth2: invalid_grant (AUTH_EXPIRED)")
}

func TestWatchdogReapsExpiredDrainingAndAdoptedExternalSessionsOnAuthExpiredAccount(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := warmPoolNow()

	authExpAcc := &models.Account{
		ID:                "acc_authexp",
		Email:             "expired@example.com",
		Provider:          models.ProviderColab,
		SubscriptionTier:  models.TierAIUltra,
		Enabled:           true,
		Health:            models.HealthAuthExpired,
		ActiveAssignments: 3,
	}
	healthyAcc := &models.Account{
		ID:               "acc_healthy_long",
		Email:            "healthy@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	_ = st.SaveAccount(ctx, authExpAcc)
	_ = st.SaveAccount(ctx, healthyAcc)

	eng := NewConcreteEngine(st, &authExpiredTeardownPool{st: st}, nil, &testHub{}, Options{DisableBackgroundLoops: true})
	t.Cleanup(func() { _ = eng.Close() })
	eng.bootedAt = now.Add(-10 * time.Minute)

	// 1. Managed L4 stuck in DRAINING for 5 days on AUTH_EXPIRED account -> MUST archive to LOST!
	sDrainingManaged := &models.RuntimeSession{
		ID:           "sess_draining_old_l4",
		Name:         "rc-s3-l4-shard-b",
		AccountID:    authExpAcc.ID,
		AccountEmail: authExpAcc.Email,
		Provider:     models.ProviderColab,
		Accelerator:  models.AcceleratorL4,
		Endpoint:     "gpu-l4-s-old-1",
		Status:       models.SessionDraining,
		CreatedAt:    now.Add(-120 * time.Hour),
		UpdatedAt:    now,
	}
	// 2. AdoptedExternal G4 stuck in DRAINING for 5 days on AUTH_EXPIRED account -> MUST archive to LOST!
	sDrainingExt := &models.RuntimeSession{
		ID:              "sess_draining_old_g4",
		Name:            "colab-g4-euw4a12z",
		AccountID:       authExpAcc.ID,
		AccountEmail:    authExpAcc.Email,
		Provider:        models.ProviderColab,
		Accelerator:     models.AcceleratorG4,
		Endpoint:        "gpu-g4-s-old-1",
		Status:          models.SessionDraining,
		AdoptedExternal: true,
		CreatedAt:       now.Add(-120 * time.Hour),
		UpdatedAt:       now,
	}
	// 3. Non-draining AdoptedExternal G4 past 24h+2h on AUTH_EXPIRED account -> MUST auto-archive to LOST!
	sIdleExtOld := &models.RuntimeSession{
		ID:              "sess_idle_old_ext_g4",
		Name:            "colab-g4-stale-ext",
		AccountID:       authExpAcc.ID,
		AccountEmail:    authExpAcc.Email,
		Provider:        models.ProviderColab,
		Accelerator:     models.AcceleratorG4,
		Endpoint:        "gpu-g4-s-old-2",
		Status:          models.SessionIdle,
		AdoptedExternal: true,
		CreatedAt:       now.Add(-30 * time.Hour),
		UpdatedAt:       now,
	}
	// 4. Fresh (< 24h) DRAINING session on AUTH_EXPIRED account -> MUST NOT silently discard yet!
	sDrainingFresh := &models.RuntimeSession{
		ID:           "sess_draining_fresh",
		Name:         "fresh-a100",
		AccountID:    authExpAcc.ID,
		AccountEmail: authExpAcc.Email,
		Provider:     models.ProviderColab,
		Accelerator:  models.AcceleratorA100,
		Endpoint:     "gpu-a100-fresh-1",
		Status:       models.SessionDraining,
		CreatedAt:    now.Add(-3 * time.Hour),
		UpdatedAt:    now,
	}
	// 5. Past-26h AdoptedExternal session on a HEALTHY syncable account -> MUST NOT be reaped locally (sync.go owns ground truth)!
	sHealthyExtOld := &models.RuntimeSession{
		ID:              "sess_healthy_ext_long",
		Name:            "healthy-long-g4",
		AccountID:       healthyAcc.ID,
		AccountEmail:    healthyAcc.Email,
		Provider:        models.ProviderColab,
		Accelerator:     models.AcceleratorG4,
		Endpoint:        "gpu-g4-s-healthy-1",
		Status:          models.SessionIdle,
		AdoptedExternal: true,
		CreatedAt:       now.Add(-28 * time.Hour),
		UpdatedAt:       now,
	}
	for _, s := range []*models.RuntimeSession{sDrainingManaged, sDrainingExt, sIdleExtOld, sDrainingFresh, sHealthyExtOld} {
		_ = st.SaveSession(ctx, s)
	}

	eng.SweepKeepaliveAndZombiesOnce(ctx, false)

	for _, id := range []string{sDrainingManaged.ID, sDrainingExt.ID, sIdleExtOld.ID} {
		got, _ := st.GetSession(ctx, id)
		if got.Status != models.SessionLost || got.TerminationReason != models.TerminationMaxLifetimeReached {
			t.Fatalf("expected expired unreachable session %s to archive as LOST/MAX_LIFETIME_REACHED, got status=%s reason=%s",
				id, got.Status, got.TerminationReason)
		}
	}
	gotFresh, _ := st.GetSession(ctx, sDrainingFresh.ID)
	if gotFresh.Status != models.SessionDraining {
		t.Fatalf("expected fresh (<24h) DRAINING session on AUTH_EXPIRED account to stay DRAINING, got %s", gotFresh.Status)
	}
	gotHealthy, _ := st.GetSession(ctx, sHealthyExtOld.ID)
	if gotHealthy.Status != models.SessionIdle {
		t.Fatalf("expected session on HEALTHY syncable account NOT to be locally reaped by watchdog, got %s", gotHealthy.Status)
	}
}

func TestG4AndH100OmitShapeHMAndHTTP400HighMemAutoRetriesStandard(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()

	var mu sync.Mutex
	var recorded []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tun/m/assign":
			acc := r.URL.Query().Get("accelerator")
			shape := r.URL.Query().Get("shape")
			mu.Lock()
			recorded = append(recorded, r.Method+":"+acc+":"+shape)
			mu.Unlock()
			// Mirror real Google Colab: G4/H100 reject shape=hm with HTTP 400,
			// and Free-tier T4 also rejects shape=hm with HTTP 400.
			if shape == "hm" && (acc == "G4" || acc == "H100" || acc == "T4" || acc == "A100") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("Error 400 (Bad Request)!!1"))
				return
			}
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf_shape"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			ep := fmt.Sprintf("gpu-%s-s-shapeok-1", strings.ToLower(acc))
			_, _ = w.Write([]byte(")]}'\n" + fmt.Sprintf(
				`{"accelerator":%q,"endpoint":%q,"machineShape":0,"runtimeProxyInfo":{"token":"tok_ok","tokenExpiresInSeconds":3600,"url":%q}}`,
				acc, ep, srv.URL,
			)))
		case r.URL.Path == "/api/sessions" && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"jsess_shape","kernel":{"id":"kern_shape"}}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	acc := &models.Account{
		ID:               "acc_shape_1",
		Email:            "shape1@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    2000,
		SchedulableCU:    2000,
		MaxConcurrentVMs: 5,
	}
	_ = st.SaveAccount(ctx, acc)
	eng := NewConcreteEngine(st, newMockColabPool(acc), newMockWarmPoolRouter(models.DefaultRouterPolicy(), acc), &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })

	// 1. G4 & H100 with HighMem=true (MCP default) MUST omit shape=hm upfront and succeed on 1st try!
	for _, tier := range []models.AcceleratorType{models.AcceleratorG4, models.AcceleratorH100} {
		sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
			Name:        "test-" + string(tier),
			Accelerator: tier,
			HighMem:     true,
		})
		if err != nil {
			t.Fatalf("CreateSession(%s, HighMem=true) failed: %v", tier, err)
		}
		if sess.Shape != models.ShapeHighRAM {
			t.Fatalf("expected %s fixed High-RAM shape, got %s", tier, sess.Shape)
		}
	}

	// 2. T4 with HighMem=true hits HTTP 400 on shape=hm -> MUST automatically drop shape=hm and succeed as STANDARD!
	t4Sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "test-t4-free",
		Accelerator: models.AcceleratorT4,
		HighMem:     true,
	})
	if err != nil {
		t.Fatalf("expected T4 HighMem=true to auto-retry without shape=hm on HTTP 400, got %v", err)
	}
	if t4Sess.Shape != models.ShapeStandard {
		t.Fatalf("expected T4 fallback shape=STANDARD, got %s", t4Sess.Shape)
	}

	// 3. A100 with explicit MinVRAMGB=80 MUST NOT silently drop shape=hm to 40GB STANDARD on HTTP 400!
	if _, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "test-a100-strict80",
		Accelerator: models.AcceleratorA100,
		HighMem:     true,
		MinVRAMGB:   80,
	}); err == nil {
		t.Fatal("expected A100 with MinVRAMGB=80 to refuse dropping shape=hm on HTTP 400")
	}

	mu.Lock()
	gotRec := append([]string(nil), recorded...)
	mu.Unlock()
	for _, call := range gotRec {
		if strings.HasPrefix(call, "GET:G4:hm") || strings.HasPrefix(call, "POST:G4:hm") ||
			strings.HasPrefix(call, "GET:H100:hm") || strings.HasPrefix(call, "POST:H100:hm") {
			t.Fatalf("G4/H100 must NEVER send shape=hm to Google Colab, recorded calls: %v", gotRec)
		}
	}
}

func TestGrabQueueA100BidirectionalDualPoolAndPerEgress503Backoff(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()

	// 1. Pure helper checks for bidirectional 40GB <-> 80GB alternation (including capacity timeouts).
	reqStd := models.GPUGrabRequest{Accelerator: models.AcceleratorA100, HighMem: false, MinVRAMGB: 0}
	reqHM := models.GPUGrabRequest{Accelerator: models.AcceleratorA100, HighMem: true, MinVRAMGB: 0}
	reqStrict80 := models.GPUGrabRequest{Accelerator: models.AcceleratorA100, HighMem: true, MinVRAMGB: 80}

	if hm, sw := effectiveGrabProbeHighMem(reqStd, 1, "HTTP 503"); hm || sw {
		t.Fatalf("attempt #1 on high_mem=false must stay 40GB STANDARD, got hm=%v sw=%v", hm, sw)
	}
	if hm, sw := effectiveGrabProbeHighMem(reqStd, 2, "colab backend HTTP 503: Service Unavailable"); !hm || !sw {
		t.Fatalf("attempt #2 on high_mem=false after 503 must alternate UP to 80GB HIGH_RAM, got hm=%v sw=%v", hm, sw)
	}
	if hm, sw := effectiveGrabProbeHighMem(reqStd, 2, "colab /tun/m/assign A100 probe timed out after 45s: context deadline exceeded"); !hm || !sw {
		t.Fatalf("attempt #2 on high_mem=false after timeout must alternate UP to 80GB HIGH_RAM, got hm=%v sw=%v", hm, sw)
	}
	if hm, sw := effectiveGrabProbeHighMem(reqStd, 3, "HTTP 503"); hm || sw {
		t.Fatalf("odd attempt #3 on high_mem=false must alternate back to 40GB STANDARD, got hm=%v sw=%v", hm, sw)
	}
	if hm, sw := effectiveGrabProbeHighMem(reqHM, 2, "context deadline exceeded"); hm || !sw {
		t.Fatalf("attempt #2 on high_mem=true after deadline timeout must alternate DOWN to 40GB STANDARD, got hm=%v sw=%v", hm, sw)
	}
	if hm, sw := effectiveGrabProbeHighMem(reqStrict80, 2, "HTTP 503"); !hm || sw {
		t.Fatalf("min_vram_gb=80 must NEVER drop to 40GB STANDARD, got hm=%v sw=%v", hm, sw)
	}

	// 2. End-to-end reverse direction: mock Colab 503s on 40GB (shape="") and succeeds on 80GB (shape="hm").
	var mu sync.Mutex
	var shapesSeen []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tun/m/assign":
			shape := r.URL.Query().Get("shape")
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf_bidir"}`))
				return
			}
			mu.Lock()
			shapesSeen = append(shapesSeen, shape)
			mu.Unlock()
			if shape == "" {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("Error 503 (Service Unavailable)"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(")]}'\n" + fmt.Sprintf(
				`{"accelerator":"A100","endpoint":"gpu-a100-s-bidir80-1","machineShape":1,"runtimeProxyInfo":{"token":"tok_80","tokenExpiresInSeconds":3600,"url":%q}}`,
				srv.URL,
			)))
		case r.URL.Path == "/api/sessions" && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"jsess_80","kernel":{"id":"kern_80"}}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	accDirectA := &models.Account{
		ID:               "acc_bidir_1",
		Email:            "bidir1@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    2000,
		SchedulableCU:    2000,
		MaxConcurrentVMs: 5,
	}
	_ = st.SaveAccount(ctx, accDirectA)
	eng := NewConcreteEngine(st, newMockColabPool(accDirectA), newMockWarmPoolRouter(models.DefaultRouterPolicy(), accDirectA), &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })
	q := eng.ensureGrabQueue()
	now := grabQueueNow()

	q.mu.Lock()
	q.tickets["grab_bidir_std"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID: "grab_bidir_std", Name: "bidir-std", Accelerator: models.AcceleratorA100,
			HighMem: false, MinVRAMGB: 0, Status: models.GrabTicketProbing,
			ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now,
		},
		req:        models.GPUGrabRequest{Name: "bidir-std", Accelerator: models.AcceleratorA100, HighMem: false, MinVRAMGB: 0, HoldWarmMin: 15, MaxWaitMin: 30, LeaseHolder: "bidir-std"},
		attemptGen: 1,
		notifyCh:   make(chan struct{}),
	}
	q.order = append(q.order, "grab_bidir_std")
	q.mu.Unlock()

	// Attempt #1 probes shape="" (40GB) -> 503 -> requeued.
	eng.processGrabTicketOnce(ctx, q, "grab_bidir_std")
	q.mu.Lock()
	ent := q.tickets["grab_bidir_std"]
	if ent.ticket.Status != models.GrabTicketQueued || !strings.Contains(ent.ticket.LastError, "503") {
		q.mu.Unlock()
		t.Fatalf("expected attempt #1 to hit 503 on 40GB and requeue, got status=%s err=%q", ent.ticket.Status, ent.ticket.LastError)
	}
	ent.ticket.Status = models.GrabTicketProbing
	ent.attemptGen++
	q.mu.Unlock()

	accReload, _ := st.GetAccount(ctx, accDirectA.ID)
	accReload.GPUEntitlements = nil
	_ = st.SaveAccount(ctx, accReload)

	// Attempt #2 automatically alternates UP to shape="hm" (80GB HIGH_RAM) and WINS!
	eng.processGrabTicketOnce(ctx, q, "grab_bidir_std")
	q.mu.Lock()
	finalStatus := q.tickets["grab_bidir_std"].ticket.Status
	finalSessID := q.tickets["grab_bidir_std"].ticket.SessionID
	q.mu.Unlock()
	if finalStatus != models.GrabTicketReady || finalSessID == "" {
		t.Fatalf("expected attempt #2 to win via A100 80GB HIGH_RAM alternate pool, got status=%s sess=%q", finalStatus, finalSessID)
	}
	gotSess, _ := st.GetSession(ctx, finalSessID)
	if gotSess == nil || gotSess.Shape != models.ShapeHighRAM {
		t.Fatalf("expected alternate session shape=HIGH_RAM, got %+v", gotSess)
	}
	mu.Lock()
	gotShapes := append([]string(nil), shapesSeen...)
	mu.Unlock()
	if len(gotShapes) < 2 || gotShapes[0] != "" || gotShapes[1] != "hm" {
		t.Fatalf("expected probe sequence ['', 'hm'], got %v", gotShapes)
	}

	// 3. Per-egress sliding-window 503 backoff checks (12s -> 20s -> 30s bounded, true 5m timestamp decay, proxy/tier isolation, reset & 429 floor).
	accDirectB := &models.Account{ID: "acc_direct_b", ProxyID: ""}
	accProxyUS := &models.Account{ID: "acc_proxy_us", ProxyID: "px_us_1"}
	baseT := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	// Hits 1..9 in 5m window stay 12s across both direct accounts.
	for i := 1; i <= 9; i++ {
		acc := accDirectA
		if i%2 == 0 {
			acc = accDirectB
		}
		if got := eng.recordAndComputeStockoutCooldown(acc, models.AcceleratorA100, baseT.Add(time.Duration(i)*time.Second)); got != 12*time.Second {
			t.Fatalf("hit #%d expected 12s, got %s", i, got)
		}
	}
	// Hit #10 -> 20s
	if got := eng.recordAndComputeStockoutCooldown(accDirectB, models.AcceleratorA100, baseT.Add(12*time.Second)); got != 20*time.Second {
		t.Fatalf("hit #10 expected 20s, got %s", got)
	}
	// Hits 11..24 -> 20s; #25 -> 30s (bounded ceiling — never ratchets permanently to 75s!)
	for i := 11; i <= 24; i++ {
		if got := eng.recordAndComputeStockoutCooldown(accDirectA, models.AcceleratorA100, baseT.Add(time.Duration(i+5)*time.Second)); got != 20*time.Second {
			t.Fatalf("hit #%d expected 20s, got %s", i, got)
		}
	}
	if got := eng.recordAndComputeStockoutCooldown(accDirectA, models.AcceleratorA100, baseT.Add(35*time.Second)); got != 30*time.Second {
		t.Fatalf("hit #25 expected 30s, got %s", got)
	}
	// Even after 45 hits in <5m, cooldown stays bounded at 30s (never 45s/75s without real HTTP 429!).
	for i := 26; i <= 45; i++ {
		if got := eng.recordAndComputeStockoutCooldown(accDirectB, models.AcceleratorA100, baseT.Add(time.Duration(i+15)*time.Second)); got != 30*time.Second {
			t.Fatalf("hit #%d expected bounded 30s, got %s", i, got)
		}
	}

	// True sliding-window expiry: probing steadily at +4m30s and +5m30s drops old burst hits (>5m old)
	// so the window naturally decays back down to 12s even WITHOUT a 5m total quiet gap!
	_ = eng.recordAndComputeStockoutCooldown(accDirectA, models.AcceleratorA100, baseT.Add(4*time.Minute+30*time.Second))
	if got := eng.recordAndComputeStockoutCooldown(accDirectA, models.AcceleratorA100, baseT.Add(6*time.Minute+15*time.Second)); got != 12*time.Second {
		t.Fatalf("expected sliding 5m window to expire old burst hits back to 12s even under ongoing probing, got %s", got)
	}

	// Proxy isolation & GPU tier isolation: separate proxy and separate GPU tier MUST still get 12s!
	if got := eng.recordAndComputeStockoutCooldown(accProxyUS, models.AcceleratorA100, baseT.Add(66*time.Second)); got != 12*time.Second {
		t.Fatalf("separate proxy must remain isolated at 12s, got %s", got)
	}
	if got := eng.recordAndComputeStockoutCooldown(accDirectA, models.AcceleratorL4, baseT.Add(66*time.Second)); got != 12*time.Second {
		t.Fatalf("separate GPU tier (L4) on same egress must remain isolated at 12s, got %s", got)
	}

	// Explicit reset on success clears elevated window immediately.
	for i := 1; i <= 10; i++ {
		_ = eng.recordAndComputeStockoutCooldown(accDirectA, models.AcceleratorA100, baseT.Add(7*time.Minute+time.Duration(i)*time.Second))
	}
	eng.resetStockoutStreak(accDirectB, models.AcceleratorA100)
	if got := eng.recordAndComputeStockoutCooldown(accDirectA, models.AcceleratorA100, baseT.Add(7*time.Minute+15*time.Second)); got != 12*time.Second {
		t.Fatalf("expected resetStockoutStreak to immediately reset direct|A100 back to 12s, got %s", got)
	}

	// 429 floor still takes precedence when higher than sliding-window cooldown.
	t429 := baseT.Add(8 * time.Minute)
	eng.recordGrabRateLimitHit(t429)
	if got := eng.recordAndComputeStockoutCooldown(accProxyUS, models.AcceleratorG4, t429.Add(time.Second)); got != 30*time.Second {
		t.Fatalf("expected 429 floor (30s) to win over hit #1 (12s), got %s", got)
	}
}

func TestAssignProtocolNonEmptyBodyUserAgentAndSameNBH503Recovery(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()

	origThreshold := slow503ReconcileThreshold
	slow503ReconcileThreshold = 15 * time.Millisecond
	t.Cleanup(func() { slow503ReconcileThreshold = origThreshold })

	var (
		mu              sync.Mutex
		mode            = "boundary_503"
		postBodies      []string
		postContentType []string
		postUAs         []string
		nbhsSeen        []string
		getCallsByNBH   = make(map[string]int)
		postCallsByNBH  = make(map[string]int)
		unassignBodies  []string
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tun/m/assign":
			nbh := r.URL.Query().Get("nbh")
			mu.Lock()
			curMode := mode
			if r.Method == http.MethodGet {
				getCallsByNBH[nbh]++
				gCnt := getCallsByNBH[nbh]
				pCnt := postCallsByNBH[nbh]
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				// boundary_503: reconcile GET right after 503 returns the committed VM!
				// next_attempt_reuse: 1st attempt GET+POST(503)+reconcile-GET(empty), then 2nd attempt
				// reuses the SAME nbh and its Step 1 GET (gCnt==3) immediately receives the committed VM!
				if (curMode == "boundary_503" && pCnt >= 1) || (curMode == "next_attempt_reuse" && gCnt >= 3) {
					_, _ = w.Write([]byte(")]}'\n" + fmt.Sprintf(
						`{"accelerator":"A100","endpoint":"gpu-a100-s-nbh-%s","machineShape":1,"runtimeProxyInfo":{"token":"tok_nbh","tokenExpiresInSeconds":3600,"url":%q}}`,
						curMode, srv.URL,
					)))
					return
				}
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf_nbh"}`))
				return
			}
			rawBody, _ := io.ReadAll(r.Body)
			postBodies = append(postBodies, string(rawBody))
			postContentType = append(postContentType, r.Header.Get("Content-Type"))
			postUAs = append(postUAs, r.Header.Get("User-Agent"))
			nbhsSeen = append(nbhsSeen, nbh)
			postCallsByNBH[nbh]++
			mu.Unlock()
			// Simulate Google's slow ~30s GFE 503 cutoff (scaled to 25ms in unit test)!
			time.Sleep(25 * time.Millisecond)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("Error 503 (Service Unavailable)!!1"))
		case strings.HasPrefix(r.URL.Path, "/tun/m/unassign/"):
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf_unassign"}`))
				return
			}
			rawBody, _ := io.ReadAll(r.Body)
			mu.Lock()
			unassignBodies = append(unassignBodies, string(rawBody))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(")]}'\n{}"))
		case r.URL.Path == "/api/sessions" && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"jsess_nbh","kernel":{"id":"kern_nbh"}}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	acc := &models.Account{
		ID:               "acc_nbh_1",
		Email:            "nbh1@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    2000,
		SchedulableCU:    2000,
		MaxConcurrentVMs: 5,
	}
	_ = st.SaveAccount(ctx, acc)
	eng := NewConcreteEngine(st, newMockColabPool(acc), newMockWarmPoolRouter(models.DefaultRouterPolicy(), acc), &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })

	// 1. Immediate 503 boundary reconciliation wins the VM on the exact same nbh + sends {} body & real colab-cli UA!
	sess1, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "nbh-boundary-win",
		Accelerator: models.AcceleratorA100,
		HighMem:     true,
	})
	if err != nil || sess1 == nil {
		t.Fatalf("expected 503 boundary GET reconciliation to recover committed A100, got sess=%v err=%v", sess1, err)
	}
	mu.Lock()
	if len(postBodies) == 0 || postBodies[0] != "{}" {
		mu.Unlock()
		t.Fatalf("expected POST /tun/m/assign to send minimal body '{}', got %v", postBodies)
	}
	if len(postContentType) == 0 || postContentType[0] != "" {
		mu.Unlock()
		t.Fatalf("expected POST /tun/m/assign to omit unofficial Content-Type header, got %v", postContentType)
	}
	if len(postUAs) == 0 || strings.HasPrefix(postUAs[0], "Go-http-client") || !strings.Contains(postUAs[0], "colab-cli") {
		mu.Unlock()
		t.Fatalf("expected clean colab-cli User-Agent (not bare Go-http-client), got %v", postUAs)
	}
	firstNBH := nbhsSeen[0]
	mode = "unrecovered_503"
	mu.Unlock()

	// Stopping sess1 verifies POST /tun/m/unassign also sends non-empty '{}' body.
	if err := eng.ForceDestroySession(ctx, sess1.ID); err != nil {
		t.Fatalf("ForceDestroySession failed: %v", err)
	}
	mu.Lock()
	if len(unassignBodies) == 0 || unassignBodies[0] != "{}" {
		mu.Unlock()
		t.Fatalf("expected POST /tun/m/unassign to send '{}', got %v", unassignBodies)
	}
	mu.Unlock()

	// 2. Unrecovered 503 MUST clear nbh so the next POST attempt mints a fresh nbh instead of
	//    repeatedly hammering a potentially failed/sticky backend cell hash!
	if _, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:            "nbh-fresh-a",
		Accelerator:     models.AcceleratorA100,
		HighMem:         true,
		MaxSlowAttempts: 1,
	}); err == nil {
		t.Fatal("expected attempt A to fail with 503")
	}
	accReload, _ := st.GetAccount(ctx, acc.ID)
	accReload.GPUEntitlements = nil
	_ = st.SaveAccount(ctx, accReload)

	if _, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:            "nbh-fresh-b",
		Accelerator:     models.AcceleratorA100,
		HighMem:         true,
		MaxSlowAttempts: 1,
	}); err == nil {
		t.Fatal("expected attempt B to fail with 503")
	}
	mu.Lock()
	nbh2 := nbhsSeen[1]
	nbh3 := nbhsSeen[2]
	mu.Unlock()
	if nbh2 == firstNBH || nbh3 == nbh2 || nbh3 == firstNBH {
		t.Fatalf("expected fresh nbh after unrecovered 503 (never reusing poisoned nbh), got nbh1=%q nbh2=%q nbh3=%q", firstNBH, nbh2, nbh3)
	}
}

func TestSyncAccountAssignmentsExternalKeepaliveAndManagedTakeover(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()

	var (
		mu             sync.Mutex
		keepalivePaths []string
		wsExecCount    atomic.Int32
	)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tun/m/assignments":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(")]}'\n" + fmt.Sprintf(
				`{"assignments":[{"accelerator":"A100","endpoint":"gpu-a100-hm-browser-1","variant":1,"machineShape":1,"runtimeProxyInfo":{"token":"tok_ext","tokenExpiresInSeconds":3600,"url":%q}}]}`,
				srv.URL,
			)))
		case strings.Contains(r.URL.Path, "/keep-alive"):
			mu.Lock()
			keepalivePaths = append(keepalivePaths, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/api/sessions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":"js_ext","name":"Untitled0.ipynb","kernel":{"id":"kern_ext","execution_state":"idle"}}]`))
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
					wsExecCount.Add(1)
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
						Content:      map[string]any{"status": "ok", "execution_count": 0},
					})
				}
			}
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	ownerAcc := &models.Account{
		ID:               "acc_ext_owner",
		Email:            "owner-browser@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
	}
	contribAcc := &models.Account{
		ID:               "acc_ext_contrib",
		Email:            "contrib-browser@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierProPlus,
		Enabled:          true,
		IsContributor:    true,
		Health:           models.HealthHealthy,
	}
	_ = st.SaveAccount(ctx, ownerAcc)
	_ = st.SaveAccount(ctx, contribAcc)

	eng := NewConcreteEngine(st, newMockColabPool(ownerAcc, contribAcc), newMockWarmPoolRouter(models.DefaultRouterPolicy(), ownerAcc, contribAcc), &testHub{}, Options{
		DisableBackgroundLoops:  true,
		TunnelBaseURL:           srv.URL,
		KernelKeepaliveInterval: 1 * time.Millisecond,
	})
	t.Cleanup(func() { _ = eng.Close() })

	// 1. Targeted SyncAccountAssignments immediately adopts the browser A100 on ownerAcc!
	adoptedCnt, err := eng.SyncAccountAssignments(ctx, ownerAcc.ID)
	if err != nil || adoptedCnt != 1 {
		t.Fatalf("expected SyncAccountAssignments to adopt 1 browser A100 immediately, got cnt=%d err=%v", adoptedCnt, err)
	}
	allSess, _ := st.ListSessions(ctx)
	if len(allSess) != 1 || !allSess[0].AdoptedExternal || allSess[0].Endpoint != "gpu-a100-hm-browser-1" {
		t.Fatalf("unexpected adopted session: %+v", allSess)
	}
	extSess := allSess[0]

	// Seed a contributor external session to prove contributor external VMs are NEVER touched by keepalive or takeover.
	contribSess := &models.RuntimeSession{
		ID:              "sess_contrib_ext",
		Name:            "contrib-browser-a100",
		AccountID:       contribAcc.ID,
		AccountEmail:    contribAcc.Email,
		Provider:        models.ProviderColab,
		Accelerator:     models.AcceleratorA100,
		Endpoint:        "gpu-a100-contrib-ep",
		Status:          models.SessionIdle,
		AdoptedExternal: true,
		CreatedAt:       time.Now().UTC().Add(-10 * time.Minute),
		UpdatedAt:       time.Now().UTC().Add(-10 * time.Minute),
	}
	_ = st.SaveSession(ctx, contribSess)

	// 2. Owner AdoptedExternal gets /keep-alive/ + silent kernel keepalive when leased; contributor does NOT!
	leaseExp := time.Now().UTC().Add(30 * time.Minute)
	oldKA := time.Now().UTC().Add(-10 * time.Minute)
	_, _ = eng.mutateSessionState(ctx, extSess, false, func(cur *models.RuntimeSession) bool {
		cur.LeaseID = "lease_agent_browser"
		cur.LeaseHolder = "agent-worker-1"
		cur.LeaseExpiresAt = &leaseExp
		cur.LastKeepaliveAt = &oldKA
		cur.CreatedAt = oldKA
		return true
	})

	eng.SweepKeepaliveAndZombiesOnce(ctx, true)

	mu.Lock()
	gotKA := append([]string(nil), keepalivePaths...)
	mu.Unlock()
	if len(gotKA) != 1 || !strings.Contains(gotKA[0], "gpu-a100-hm-browser-1") {
		t.Fatalf("expected /keep-alive/ ONLY for owner AdoptedExternal (not contributor), got %v", gotKA)
	}
	if wsExecCount.Load() < 1 {
		t.Fatalf("expected silent kernel keepalive on leased owner AdoptedExternal session, got execs=%d", wsExecCount.Load())
	}
	refreshedExt, _ := st.GetSession(ctx, extSess.ID)
	if refreshedExt.Status != models.SessionIdle || refreshedExt.LastKeepaliveAt == nil || !refreshedExt.LastKeepaliveAt.After(oldKA) {
		t.Fatalf("expected owner external session alive with refreshed LastKeepaliveAt, got %+v", refreshedExt)
	}

	// 3. Managed takeover on leased owner external session preserves lease & flips AdoptedExternal=false.
	takenLeased, err := eng.AdoptExternalSessionToManaged(ctx, extSess.ID, 60)
	if err != nil {
		t.Fatalf("AdoptExternalSessionToManaged (leased) failed: %v", err)
	}
	if takenLeased.AdoptedExternal || takenLeased.LeaseHolder != "agent-worker-1" || takenLeased.WarmPoolHeld {
		t.Fatalf("expected leased takeover to flip AdoptedExternal=false while preserving active lease, got %+v", takenLeased)
	}

	// 4. Managed takeover on idle unleased scarce browser A100 activates Warm Pool & allows +30m extend!
	idleExt := &models.RuntimeSession{
		ID:              "sess_idle_browser_a100",
		Name:            "colab-a100-idle-browser",
		AccountID:       ownerAcc.ID,
		AccountEmail:    ownerAcc.Email,
		Provider:        models.ProviderColab,
		Accelerator:     models.AcceleratorA100,
		Endpoint:        "gpu-a100-hm-browser-2",
		Status:          models.SessionIdle,
		AdoptedExternal: true,
		CreatedAt:       time.Now().UTC().Add(-5 * time.Minute),
		UpdatedAt:       time.Now().UTC().Add(-5 * time.Minute),
	}
	_ = st.SaveSession(ctx, idleExt)
	takenWarm, err := eng.AdoptExternalSessionToManaged(ctx, idleExt.ID, 60)
	if err != nil {
		t.Fatalf("AdoptExternalSessionToManaged (idle warm) failed: %v", err)
	}
	if takenWarm.AdoptedExternal || !takenWarm.WarmPoolHeld || takenWarm.WarmPoolUntil == nil {
		t.Fatalf("expected idle browser A100 takeover to enter Warm Pool, got %+v", takenWarm)
	}
	if extWarm, eErr := eng.ExtendWarmPoolTTL(ctx, takenWarm.ID, 30*time.Minute); eErr != nil || extWarm.WarmPoolUntil == nil || !extWarm.WarmPoolUntil.After(*takenWarm.WarmPoolUntil) {
		t.Fatalf("expected taken-over browser A100 to support +30m Warm Pool extension, got sess=%+v err=%v", extWarm, eErr)
	}

	// 5. Contributor external session MUST be rejected from managed takeover.
	if _, err := eng.AdoptExternalSessionToManaged(ctx, contribSess.ID, 60); !errors.Is(err, ErrWarmPoolIneligible) {
		t.Fatalf("expected ErrWarmPoolIneligible for contributor external session takeover, got %v", err)
	}
}

func TestEnableLargeVRAMFallbackTicketsAndCrossTierA100DualPool(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	eng := NewConcreteEngine(st, nil, nil, nil, Options{DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	// Seed 6 tickets:
	//  - G4 strict (unlockable)
	//  - H100 strict (unlockable)
	//  - A100 80GB strict (unlockable, MinVRAMGB 80 -> 40)
	//  - A100 already flexible >=40GB (already unlocked -> skipped)
	//  - L4 strict (non-flagship -> skipped)
	//  - SSH G4 strict (non-Colab -> skipped)
	q := eng.ensureGrabQueue()
	now := time.Now().UTC()
	seed := func(id string, req models.GPUGrabRequest, apiKeyID string) {
		q.mu.Lock()
		defer q.mu.Unlock()
		tk := &models.GPUGrabTicket{
			ID:           id,
			Name:         req.Name,
			Accelerator:  req.Accelerator,
			HighMem:      req.HighMem,
			MinVRAMGB:    req.MinVRAMGB,
			Provider:     req.Provider,
			StrictGPU:    req.StrictGPU,
			AutoFallback: req.AutoFallback,
			Priority:     req.Priority,
			LeaseHolder:  req.LeaseHolder,
			APIKeyID:     apiKeyID,
			Status:       models.GrabTicketQueued,
			CreatedAt:    now,
			UpdatedAt:    now,
			ExpiresAt:    now.Add(60 * time.Minute),
		}
		q.tickets[id] = &grabTicketEntry{
			ticket:      tk,
			req:         req,
			fingerprint: computeGrabRequestFingerprint(req),
			notifyCh:    make(chan struct{}),
		}
		q.order = append(q.order, id)
	}

	seed("grab_g4_strict", models.GPUGrabRequest{
		Name: "r91-g4", Accelerator: models.AcceleratorG4, HighMem: true, StrictGPU: true, AutoFallback: false,
		Priority: "high", LeaseHolder: "agent-g4",
	}, "key_a")
	seed("grab_h100_strict", models.GPUGrabRequest{
		Name: "r91-h100", Accelerator: models.AcceleratorH100, HighMem: true, StrictGPU: true, AutoFallback: false,
		Priority: "high", LeaseHolder: "agent-h100",
	}, "key_a")
	seed("grab_a100_80g", models.GPUGrabRequest{
		Name: "r91-a100-80g", Accelerator: models.AcceleratorA100, HighMem: true, MinVRAMGB: 80, StrictGPU: false, AutoFallback: true,
		Priority: "high", LeaseHolder: "agent-a100",
	}, "key_b")
	seed("grab_a100_flex", models.GPUGrabRequest{
		Name: "flex-a100", Accelerator: models.AcceleratorA100, HighMem: true, MinVRAMGB: 40, StrictGPU: false, AutoFallback: true,
	}, "key_a")
	seed("grab_l4_strict", models.GPUGrabRequest{
		Name: "strict-l4", Accelerator: models.AcceleratorL4, StrictGPU: true, AutoFallback: false,
	}, "key_a")
	seed("grab_ssh_g4", models.GPUGrabRequest{
		Name: "ssh-g4", Accelerator: models.AcceleratorG4, Provider: models.ProviderSSH, StrictGPU: true, AutoFallback: false,
	}, "key_a")

	// 1. Tenant isolation check on single-ticket unlock.
	if _, err := eng.EnableLargeVRAMFallbackTicket(ctx, "grab_a100_80g", "key_a"); !errors.Is(err, ErrGrabTicketForbidden) {
		t.Fatalf("expected ErrGrabTicketForbidden for cross-tenant unlock, got %v", err)
	}
	if _, err := eng.EnableLargeVRAMFallbackTicket(ctx, "grab_missing", ""); !errors.Is(err, ErrGrabTicketNotFound) {
		t.Fatalf("expected ErrGrabTicketNotFound for missing ticket, got %v", err)
	}

	// 2. Single-ticket unlock on G4 converts in-place while preserving ID, Priority, LeaseHolder and anchoring MinVRAMGB=40.
	g4Unlocked, err := eng.EnableLargeVRAMFallbackTicket(ctx, "grab_g4_strict", "key_a")
	if err != nil {
		t.Fatalf("EnableLargeVRAMFallbackTicket(grab_g4_strict) failed: %v", err)
	}
	if g4Unlocked.ID != "grab_g4_strict" || g4Unlocked.StrictGPU || !g4Unlocked.AutoFallback ||
		g4Unlocked.MinVRAMGB != 40 || g4Unlocked.Priority != "high" || g4Unlocked.LeaseHolder != "agent-g4" {
		t.Fatalf("unexpected unlocked G4 ticket state: %+v", g4Unlocked)
	}

	// 3. Admin bulk unlock converts remaining locked flagship Colab tickets (H100 + A100-80GB) while leaving L4, SSH, and already-flex A100 untouched.
	unlockedList, cnt := eng.EnableLargeVRAMFallbackAllTickets(ctx, "")
	if cnt != 2 || len(unlockedList) != 2 {
		t.Fatalf("expected exactly 2 remaining locked flagship tickets unlocked (H100 + A100-80GB), got cnt=%d list=%+v", cnt, unlockedList)
	}
	unlockedIDs := map[string]*models.GPUGrabTicket{}
	for _, tk := range unlockedList {
		unlockedIDs[tk.ID] = tk
		if tk.StrictGPU || !tk.AutoFallback || tk.MinVRAMGB != 40 {
			t.Fatalf("expected unlocked ticket %s to have StrictGPU=false AutoFallback=true MinVRAMGB=40, got %+v", tk.ID, tk)
		}
	}
	if unlockedIDs["grab_h100_strict"] == nil || unlockedIDs["grab_a100_80g"] == nil {
		t.Fatalf("expected grab_h100_strict and grab_a100_80g unlocked, got %v", unlockedIDs)
	}

	q.mu.Lock()
	l4StillStrict := q.tickets["grab_l4_strict"].req.StrictGPU
	sshStillStrict := q.tickets["grab_ssh_g4"].req.StrictGPU
	q.mu.Unlock()
	if !l4StillStrict || !sshStillStrict {
		t.Fatalf("expected L4 and SSH tickets to stay strictly locked, got l4=%v ssh=%v", l4StillStrict, sshStillStrict)
	}

	// 4. Cross-tier A100 dual-pool probing: G4/H100 auto-fallback starts on the browser-like
	//    A100 High-RAM 80GB pool (HighMem=true), then alternates to A100 40GB STANDARD after
	//    503/timeout when MinVRAMGB<=40, while MinVRAMGB>40 and strict tickets stay pinned to 80GB.
	g4FlexReq := models.GPUGrabRequest{Accelerator: models.AcceleratorG4, HighMem: true, AutoFallback: true, StrictGPU: false, MinVRAMGB: 40}
	if hm, sw := effectiveGrabProbeHighMem(g4FlexReq, 1, "HTTP 503"); !hm || sw {
		t.Fatalf("expected attempt #1 of flexible G4 to start with HighMem=true switched=false, got hm=%v sw=%v", hm, sw)
	}
	if hm, sw := effectiveGrabProbeHighMem(g4FlexReq, 2, "A100 probe timed out after 35s"); hm || !sw {
		t.Fatalf("expected attempt #2 of flexible G4 after timeout to alternate to A100 40GB STANDARD (hm=false sw=true), got hm=%v sw=%v", hm, sw)
	}
	if hm, sw := effectiveGrabProbeHighMem(g4FlexReq, 3, "colab backend HTTP 503"); !hm || sw {
		t.Fatalf("expected odd attempt #3 of flexible G4 to alternate back to A100 80GB HIGH_RAM (hm=true sw=false), got hm=%v sw=%v", hm, sw)
	}
	g4FlexStdReq := models.GPUGrabRequest{Accelerator: models.AcceleratorG4, HighMem: false, AutoFallback: true, StrictGPU: false, MinVRAMGB: 40}
	if hm, sw := effectiveGrabProbeHighMem(g4FlexStdReq, 2, "colab backend HTTP 503"); !hm || !sw {
		t.Fatalf("expected attempt #2 of HighMem=false flexible G4 after 503 to alternate UP to A100 80GB HIGH_RAM, got hm=%v sw=%v", hm, sw)
	}
	h100FlexReq := models.GPUGrabRequest{Accelerator: models.AcceleratorH100, HighMem: true, AutoFallback: true, StrictGPU: false, MinVRAMGB: 40}
	if hm, sw := effectiveGrabProbeHighMem(h100FlexReq, 2, "colab backend HTTP 503"); hm || !sw {
		t.Fatalf("expected attempt #2 of flexible H100 after 503 to alternate to A100 40GB STANDARD (hm=false sw=true), got hm=%v sw=%v", hm, sw)
	}
	g4StrictReq := models.GPUGrabRequest{Accelerator: models.AcceleratorG4, HighMem: true, StrictGPU: true}
	if hm, sw := effectiveGrabProbeHighMem(g4StrictReq, 2, "colab backend HTTP 503"); !hm || sw {
		t.Fatalf("expected strict G4 NOT to alternate HighMem, got hm=%v sw=%v", hm, sw)
	}
	h100Strict80Req := models.GPUGrabRequest{Accelerator: models.AcceleratorH100, HighMem: true, AutoFallback: true, StrictGPU: false, MinVRAMGB: 80}
	if hm, sw := effectiveGrabProbeHighMem(h100Strict80Req, 2, "colab backend HTTP 503"); !hm || sw {
		t.Fatalf("expected H100 MinVRAMGB=80 NOT to drop HighMem, got hm=%v sw=%v", hm, sw)
	}
	a10080Req := models.GPUGrabRequest{Accelerator: models.AcceleratorA100, HighMem: true, AutoFallback: true, MinVRAMGB: 80}
	if hm, sw := effectiveGrabProbeHighMem(a10080Req, 2, "colab backend HTTP 503"); !hm || sw {
		t.Fatalf("expected A100 MinVRAMGB=80 NOT to drop HighMem, got hm=%v sw=%v", hm, sw)
	}
}

func TestUnlockedG4H100FallbackActuallyProbesA100PastPrimaryCooldownAnd503(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := time.Now().UTC()
	coolUntil := now.Add(45 * time.Second)

	// Account 1: H100 INELIGIBLE, G4 COOLDOWN, A100 AVAILABLE (exact jansonzoharneja production state!)
	acc1 := &models.Account{
		ID: "acc_fb_1", Email: "fb1@example.com", Provider: models.ProviderColab,
		SubscriptionTier: models.TierAIUltra, Enabled: true, Health: models.HealthHealthy,
		PaidCUBalance: 1000, SchedulableCU: 1000, MaxConcurrentVMs: 5,
		GPUEntitlements: map[models.AcceleratorType]models.GPUEntitlement{
			models.AcceleratorH100: {Accelerator: models.AcceleratorH100, Status: models.EntitlementIneligible},
			models.AcceleratorG4:   {Accelerator: models.AcceleratorG4, Status: models.EntitlementCooldown, CooldownUntil: &coolUntil},
			models.AcceleratorA100: {Accelerator: models.AcceleratorA100, Status: models.EntitlementAvailable},
		},
	}
	// Account 2: G4 & H100 AVAILABLE (but backend returns 503 for G4, 200 for A100!).
	acc2 := &models.Account{
		ID: "acc_fb_2", Email: "fb2@example.com", Provider: models.ProviderColab,
		SubscriptionTier: models.TierAIUltra, Enabled: true, Health: models.HealthHealthy,
		PaidCUBalance: 1500, SchedulableCU: 1500, MaxConcurrentVMs: 5,
		GPUEntitlements: map[models.AcceleratorType]models.GPUEntitlement{
			models.AcceleratorH100: {Accelerator: models.AcceleratorH100, Status: models.EntitlementCooldown, CooldownUntil: &coolUntil},
			models.AcceleratorG4:   {Accelerator: models.AcceleratorG4, Status: models.EntitlementAvailable},
			models.AcceleratorA100: {Accelerator: models.AcceleratorA100, Status: models.EntitlementAvailable},
		},
	}
	_ = st.SaveAccount(ctx, acc1)
	_ = st.SaveAccount(ctx, acc2)

	var g4PostHits, a100PostHits atomic.Int32
	var capMu sync.Mutex
	var assignNBHs []string
	var a100Shape string
	var a100Agent, a100UA, a100ContentType, a100Origin, a100Referer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
			capMu.Lock()
			assignNBHs = append(assignNBHs, r.URL.Query().Get("nbh"))
			capMu.Unlock()
			_, _ = w.Write([]byte(models.ColabXSSIPrefix + `{"token":"xsrf_fb"}`))
		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
			accParam := r.URL.Query().Get("accelerator")
			capMu.Lock()
			assignNBHs = append(assignNBHs, r.URL.Query().Get("nbh"))
			if accParam == "A100" {
				a100Shape = r.URL.Query().Get("shape")
				a100Agent = r.Header.Get("X-Colab-Client-Agent")
				a100UA = r.Header.Get("User-Agent")
				a100ContentType = r.Header.Get("Content-Type")
				a100Origin = r.Header.Get("Origin")
				a100Referer = r.Header.Get("Referer")
			}
			capMu.Unlock()
			if accParam == "G4" || accParam == "H100" {
				g4PostHits.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("Error 503 (Service Unavailable)!!1"))
				return
			}
			a100PostHits.Add(1)
			_, _ = w.Write([]byte(models.ColabXSSIPrefix + fmt.Sprintf(
				`{"endpoint":"gpu-a100-fb-win","accelerator":"A100","machineShape":1,"runtimeProxyInfo":{"url":"http://%s","token":"tok_fb","tokenExpiresInSeconds":3600}}`,
				r.Host,
			)))
		case strings.HasPrefix(r.URL.Path, "/api/kernels") && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"id":"kern-fb-1","name":"python3","execution_state":"idle"}`))
		case strings.HasPrefix(r.URL.Path, "/api/sessions") && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"id":"jsess-fb-1","kernel":{"id":"kern-fb-1"}}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	pol := models.RouterPolicy{
		AutoFallbackEnabled:    true,
		FallbackChain:          []models.AcceleratorType{models.AcceleratorA100, models.AcceleratorG4, models.AcceleratorH100},
		LargeVRAMFallbackChain: []models.AcceleratorType{models.AcceleratorA100, models.AcceleratorG4, models.AcceleratorH100},
	}
	// Use real router logic (simplified mock that respects policy & cooldowns via FallbackCandidatesFrom)
	rtr := &fallbackAwareMockRouter{st: st, pol: pol}

	eng := NewConcreteEngine(st, nil, rtr, nil, Options{
		TunnelBaseURL:          srv.URL,
		PostAssignWarmup:       1 * time.Millisecond,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng.Close() }()
	q := eng.ensureGrabQueue()

	// 1. Unlocked H100 fallback ticket MUST see BOTH acc1 (H100 INELIGIBLE!) and acc2 (H100 COOLDOWN) as ready via A100!
	h100FlexReq := models.GPUGrabRequest{
		Accelerator: models.AcceleratorH100, AutoFallback: true, StrictGPU: false, MinVRAMGB: 40,
	}
	availH100 := eng.inspectGrabPoolAvailabilityDetail(ctx, q, h100FlexReq, now)
	if !availH100.hasReady {
		t.Fatalf("expected unlocked H100->A100 ticket to see ready A100 accounts despite H100 ineligible/cooldown, got %+v", availH100)
	}
	candsH100, _, _ := eng.planSlidingGrabSweep(ctx, q, h100FlexReq, now, 1)
	if len(candsH100) != 2 {
		t.Fatalf("expected sliding sweep for unlocked H100->A100 to include both acc1 & acc2, got %v", candsH100)
	}
	// Strict H100 ticket MUST remain blocked (hasReady=false, waiting on H100 cooldown).
	h100StrictReq := models.GPUGrabRequest{
		Accelerator: models.AcceleratorH100, AutoFallback: false, StrictGPU: true,
	}
	availStrict := eng.inspectGrabPoolAvailabilityDetail(ctx, q, h100StrictReq, now)
	if availStrict.hasReady || availStrict.earliestCooldown <= 0 {
		t.Fatalf("expected strict H100 ticket to stay blocked on H100 cooldown, got %+v", availStrict)
	}

	// 2. Idle 0-VM accounts MUST sort strictly ahead of already-busy / recently-412 MAX_CONCURRENCY
	//    accounts in planSlidingGrabSweep (even when the 412 account has higher CU and neverCool=true!).
	expired412 := now.Add(-5 * time.Second)
	accBusy412 := &models.Account{
		ID: "acc_fb_busy412", Email: "busy412@example.com", Provider: models.ProviderColab,
		SubscriptionTier: models.TierAIUltra, Enabled: true, Health: models.HealthMaxConcurrency,
		HealthReason: "HTTP 412 TooManyAssignments", CooldownUntil: &expired412,
		ActiveAssignments: 1, PaidCUBalance: 9999, SchedulableCU: 9999, MaxConcurrentVMs: 5,
		GPUEntitlements: map[models.AcceleratorType]models.GPUEntitlement{
			models.AcceleratorA100: {Accelerator: models.AcceleratorA100, Status: models.EntitlementAvailable},
			models.AcceleratorG4:   {Accelerator: models.AcceleratorG4, Status: models.EntitlementAvailable},
		},
	}
	_ = st.SaveAccount(ctx, accBusy412)
	for att := 1; att <= 3; att++ {
		candsOrdered, _, _ := eng.planSlidingGrabSweep(ctx, q, h100FlexReq, now, att)
		if len(candsOrdered) != 3 || candsOrdered[2] != "acc_fb_busy412" {
			t.Fatalf("attempt #%d: expected busy/412 account strictly at tail behind 0-VM idle accounts, got %v", att, candsOrdered)
		}
	}

	// 3. End-to-end: browser-like G4 -> A100 80GB fallback probes G4 (503), then IMMEDIATELY
	//    probes A100 High-RAM (shape=hm) in the same account turn and wins A100!
	q.mu.Lock()
	q.tickets["grab_g4_fb_win"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID: "grab_g4_fb_win", Name: "g4-fb-e2e", Accelerator: models.AcceleratorG4,
			HighMem: true, AutoFallback: true, StrictGPU: false, MinVRAMGB: 40,
			Status: models.GrabTicketProbing, MaxWaitMin: 30, CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(30 * time.Minute),
		},
		req: models.GPUGrabRequest{
			Name: "g4-fb-e2e", Accelerator: models.AcceleratorG4, AccountSelector: "id:acc_fb_2",
			HighMem: true, AutoFallback: true, StrictGPU: false, MinVRAMGB: 40, MaxWaitMin: 30,
		},
		attemptGen: 1,
		notifyCh:   make(chan struct{}),
	}
	q.order = append(q.order, "grab_g4_fb_win")
	q.mu.Unlock()

	eng.processGrabTicketOnce(ctx, q, "grab_g4_fb_win")

	q.mu.Lock()
	gotTk := *q.tickets["grab_g4_fb_win"].ticket
	q.mu.Unlock()
	if g4PostHits.Load() != 1 || a100PostHits.Load() != 1 {
		t.Fatalf("expected same-turn browser fallback to probe G4 then A100 exactly once each, got g4=%d a100=%d", g4PostHits.Load(), a100PostHits.Load())
	}
	if gotTk.Status != models.GrabTicketReady || gotTk.AssignedGPU != models.AcceleratorA100 {
		t.Fatalf("expected unlocked G4 ticket to fall back and win A100 in one turn, got status=%s assigned=%s err=%q",
			gotTk.Status, gotTk.AssignedGPU, gotTk.LastError)
	}
	capMu.Lock()
	nbhsCopy := append([]string(nil), assignNBHs...)
	shapeCopy, agentCopy, uaCopy, ctCopy, originCopy, refererCopy := a100Shape, a100Agent, a100UA, a100ContentType, a100Origin, a100Referer
	capMu.Unlock()
	if len(nbhsCopy) < 4 {
		t.Fatalf("expected G4 GET/POST + A100 GET/POST to all be captured, got nbhs=%v", nbhsCopy)
	}
	for _, nbh := range nbhsCopy {
		if nbh == "" || nbh != nbhsCopy[0] {
			t.Fatalf("expected G4->A100 fallback to reuse the exact same stable nbh, got %v", nbhsCopy)
		}
	}
	if shapeCopy != "hm" {
		t.Fatalf("expected A100 fallback to request shape=hm (A100 80GB High-RAM), got %q", shapeCopy)
	}
	if agentCopy != "colab-cli" || !strings.Contains(uaCopy, "colab-cli") || ctCopy != "" {
		t.Fatalf("expected clean official colab-cli OAuth headers (colab-cli agent, colab-cli UA, no spoofed Content-Type), got agent=%q ua=%q ct=%q", agentCopy, uaCopy, ctCopy)
	}
	if originCopy != "" || refererCopy != "" {
		t.Fatalf("expected OAuth colab-cli requests to omit spoofed browser Origin/Referer headers, got origin=%q referer=%q", originCopy, refererCopy)
	}
}

type fallbackAwareMockRouter struct {
	models.RouterService
	st  models.Store
	pol models.RouterPolicy
}

func (m *fallbackAwareMockRouter) GetPolicy(context.Context) (*models.RouterPolicy, error) {
	cp := m.pol
	return &cp, nil
}

func (m *fallbackAwareMockRouter) SelectAccountAndTier(ctx context.Context, req models.SessionAllocRequest) (*models.Account, models.AcceleratorType, error) {
	accs, _ := m.st.ListAccounts(ctx)
	sort.Slice(accs, func(i, j int) bool {
		if accs[i] == nil || accs[j] == nil {
			return accs[i] != nil
		}
		if accs[i].Priority != accs[j].Priority {
			return accs[i].Priority > accs[j].Priority
		}
		if accs[i].PaidCUBalance != accs[j].PaidCUBalance {
			return accs[i].PaidCUBalance > accs[j].PaidCUBalance
		}
		return accs[i].ID < accs[j].ID
	})
	tiers := []models.AcceleratorType{req.Accelerator}
	if req.AutoFallback {
		chain := m.pol.FallbackChain
		if req.RequireLargeVRAM {
			chain = m.pol.LargeVRAMFallbackChain
		}
		tiers = models.FallbackCandidatesFrom(req.Accelerator, true, chain)
	}
	excl := map[string]bool{}
	for _, p := range req.ExcludedAccountTiers {
		excl[p] = true
	}
	now := time.Now().UTC()
	for _, tier := range tiers {
		for _, a := range accs {
			if a == nil || !a.Enabled {
				continue
			}
			if req.AccountSelector != "" && !accountMatchesGrabSelector(a, req.AccountSelector) {
				continue
			}
			if excl[a.ID+":"+string(tier)] {
				continue
			}
			if ent, ok := a.GPUEntitlements[tier]; ok {
				if ent.Status == models.EntitlementIneligible {
					continue
				}
				if ent.Status == models.EntitlementCooldown && ent.CooldownUntil != nil && ent.CooldownUntil.After(now) {
					continue
				}
			}
			return a, tier, nil
		}
	}
	return nil, "", errors.New("no eligible pooled account")
}
