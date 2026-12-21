package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/store"
)

func TestGrabQueuePersistsAcrossSQLiteRestartAndPreservesFingerprint(t *testing.T) {
	origBase := grabBaseIntervals
	origJitter := grabJitterFactor
	grabBaseIntervals = []time.Duration{20 * time.Millisecond}
	grabJitterFactor = 0
	t.Cleanup(func() {
		grabBaseIntervals = origBase
		grabJitterFactor = origJitter
	})

	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "colabhive.db")
	st1, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite failed: %v", err)
	}

	// Start with NO enabled accounts so the ticket stays QUEUED across restart.
	rtrEmpty := newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20})
	eng1 := NewConcreteEngine(st1, nil, rtrEmpty, nil, Options{
		DemoMode:               true,
		DataDir:                dataDir,
		DisableBackgroundLoops: true,
	})

	queuedTk, dedup, err := eng1.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:           "neon-resume-test",
		Accelerator:    models.AcceleratorA100,
		StrictGPU:      true,
		MaxWaitMin:     30,
		HoldWarmMin:    20,
		CallerName:     "stalemtp-launcher",
		LeaseHolder:    "stalemtp_a100_neon_restart",
		StickyKey:      "neon-sticky-1",
		IdempotencyKey: "idem-neon-restart",
	})
	if err != nil || dedup || queuedTk == nil {
		t.Fatalf("SubmitGPUGrab failed: tk=%+v dedup=%v err=%v", queuedTk, dedup, err)
	}

	// Close eng1 cleanly (simulating ColabHive desktop/daemon restart) and delete grab_queue.json
	// to prove SQLite WAL alone durably restores the ticket even if Windows file rename had failed.
	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close failed: %v", err)
	}
	_ = st1.Close()
	_ = os.Remove(filepath.Join(dataDir, "grab_queue.json"))

	// Re-open the exact same SQLite DB with a healthy account now available -> restored ticket MUST
	// survive restart, preserve idempotency fingerprint, and automatically acquire the A100!
	st2, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("re-open SQLite failed: %v", err)
	}
	defer func() { _ = st2.Close() }()

	acc := &models.Account{
		ID:               "acc_restart_1",
		Email:            "restart-ultra@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		MaxConcurrentVMs: 4,
	}
	if err := st2.SaveAccount(ctx, acc); err != nil {
		t.Fatalf("SaveAccount failed: %v", err)
	}
	rtrReady := newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, acc)
	eng2 := NewConcreteEngine(st2, nil, rtrReady, nil, Options{
		DemoMode:               true,
		DataDir:                dataDir,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng2.Close() }()

	// Idempotency check after restart: mismatched GPU with same key must be rejected using restored fingerprint.
	if _, _, mErr := eng2.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Accelerator:    models.AcceleratorL4,
		IdempotencyKey: "idem-neon-restart",
	}); mErr == nil {
		t.Fatalf("expected idempotency fingerprint mismatch error after restart")
	}

	ready, err := eng2.GetGPUGrabTicket(ctx, queuedTk.ID, "", 5)
	if err != nil {
		t.Fatalf("GetGPUGrabTicket after restart failed: %v", err)
	}
	if ready.Status != models.GrabTicketReady || ready.SessionID == "" {
		t.Fatalf("expected restored ticket %s to finish READY after restart, got %+v", queuedTk.ID, ready)
	}
	if ready.LastError != "" && ready.Status != models.GrabTicketReady {
		t.Fatalf("unexpected error after clean shutdown/restart: %s", ready.LastError)
	}
}

func TestStartupReapGraceProtectsWarmPoolAndExpiredLeasesAfterRestart(t *testing.T) {
	origNow := warmPoolNow
	baseNow := time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC)
	curNow := baseNow
	warmPoolNow = func() time.Time { return curNow }
	t.Cleanup(func() { warmPoolNow = origNow })

	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := &models.Account{
		ID:               "acc_grace_1",
		Email:            "grace@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		MaxConcurrentVMs: 4,
	}
	_ = st.SaveAccount(ctx, acc)
	rtr := newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, acc)

	eng := NewConcreteEngine(st, nil, rtr, nil, Options{
		DemoMode:               true,
		DisableBackgroundLoops: true,
		StartupReapGrace:       2 * time.Minute,
	})
	defer func() { _ = eng.Close() }()

	expiredAt := baseNow.Add(-1 * time.Minute)
	warmSess := &models.RuntimeSession{
		ID:            "sess_warm_grace",
		Name:          "ch-warm-grace",
		AccountID:     acc.ID,
		AccountEmail:  acc.Email,
		Accelerator:   models.AcceleratorA100,
		Status:        models.SessionIdle,
		WarmPoolHeld:  true,
		WarmPoolUntil: &expiredAt,
		LeaseHolder:   "agent-reconnecting",
		LeaseID:       "lease_grace_warm",
		LeaseState:    models.LeaseStateLocked,
		CreatedAt:     baseNow.Add(-25 * time.Minute),
		UpdatedAt:     baseNow.Add(-5 * time.Minute),
	}
	lockedSess := &models.RuntimeSession{
		ID:             "sess_locked_grace",
		Name:           "ch-locked-grace",
		AccountID:      acc.ID,
		AccountEmail:   acc.Email,
		Accelerator:    models.AcceleratorA100,
		Status:         models.SessionIdle,
		WarmPoolHeld:   false,
		LeaseID:        "lease_grace_active",
		LeaseHolder:    "agent-training",
		LeaseExpiresAt: &expiredAt,
		LeaseState:     models.LeaseStateLocked,
		CreatedAt:      baseNow.Add(-35 * time.Minute),
		UpdatedAt:      baseNow.Add(-5 * time.Minute),
	}
	_ = st.SaveSession(ctx, warmSess)
	_ = st.SaveSession(ctx, lockedSess)

	// Immediately after boot (within 2m grace): neither card may be reaped or reclaimed!
	eng.SweepKeepaliveAndZombiesOnce(ctx, false)

	gotWarm, _ := st.GetSession(ctx, warmSess.ID)
	if gotWarm.Status != models.SessionIdle || !gotWarm.WarmPoolHeld {
		t.Fatalf("expected warm-pool card to survive startup grace window, got status=%s warm=%v", gotWarm.Status, gotWarm.WarmPoolHeld)
	}
	gotLocked, _ := st.GetSession(ctx, lockedSess.ID)
	if gotLocked.Status != models.SessionIdle || gotLocked.LeaseHolder != "agent-training" {
		t.Fatalf("expected locked card lease to survive startup grace window, got status=%s holder=%q", gotLocked.Status, gotLocked.LeaseHolder)
	}

	// Once startup grace elapses (t + 3m), normal warm-pool reaping and lease reclamation resume.
	curNow = baseNow.Add(3 * time.Minute)
	eng.SweepKeepaliveAndZombiesOnce(ctx, false)

	gotWarmAfter, _ := st.GetSession(ctx, warmSess.ID)
	if gotWarmAfter.Status != models.SessionStopped {
		t.Fatalf("expected expired warm-pool card to reap after grace window, got status=%s", gotWarmAfter.Status)
	}
	gotLockedAfter, _ := st.GetSession(ctx, lockedSess.ID)
	if gotLockedAfter.LeaseHolder != "" {
		t.Fatalf("expected expired idle lease to reclaim after grace window, still held by %q", gotLockedAfter.LeaseHolder)
	}
}

func TestExecuteCodeAndInstallPackagesHonorExplicitLeaseHolder(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := &models.Account{
		ID:               "acc_exec_lease",
		Email:            "exec-lease@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		MaxConcurrentVMs: 4,
	}
	_ = st.SaveAccount(ctx, acc)
	rtr := newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, acc)
	eng := NewConcreteEngine(st, nil, rtr, nil, Options{
		DemoMode:               true,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng.Close() }()

	now := warmPoolNow()
	warmUntil := now.Add(20 * time.Minute)
	leaseExp := now.Add(30 * time.Minute)

	seedReserved := func(id string) {
		_ = st.SaveSession(ctx, &models.RuntimeSession{
			ID:             id,
			Name:           id,
			AccountID:      acc.ID,
			AccountEmail:   acc.Email,
			Accelerator:    models.AcceleratorA100,
			Status:         models.SessionIdle,
			WarmPoolHeld:   true,
			WarmPoolUntil:  &warmUntil,
			LeaseID:        "lease_" + id,
			LeaseHolder:    "censoradv-smoke-s42",
			LeaseExpiresAt: &leaseExp,
			LeaseState:     models.LeaseStateLocked,
			CreatedAt:      now,
			UpdatedAt:      now,
		})
	}

	// 1. Foreign caller must be blocked on reserved warm-pool card.
	seedReserved("sess_exec_owner")
	_, err := eng.ExecuteCode(ctx, models.KernelExecRequest{
		SessionID:   "sess_exec_owner",
		Code:        "print('hi')",
		CallerName:  "Python-urllib/3.14",
		LeaseHolder: "other-agent",
	})
	var lockedErr *SessionLockedError
	if !errors.As(err, &lockedErr) {
		t.Fatalf("expected SessionLockedError for foreign caller, got %v", err)
	}

	// 2. Owner passing explicit LeaseHolder (even when CallerName is Python-urllib) MUST succeed!
	res, err := eng.ExecuteCode(ctx, models.KernelExecRequest{
		SessionID:   "sess_exec_owner",
		Code:        "print('owner ok')",
		CallerName:  "Python-urllib/3.14",
		LeaseHolder: "censoradv-smoke-s42",
	})
	if err != nil || res == nil || res.Status != "ok" {
		t.Fatalf("expected owner ExecuteCode with LeaseHolder to succeed, got res=%+v err=%v", res, err)
	}
	afterExec, _ := st.GetSession(ctx, "sess_exec_owner")
	if afterExec.WarmPoolHeld || afterExec.LeaseHolder != "censoradv-smoke-s42" {
		t.Fatalf("expected session claimed out of warm pool with owner lease preserved, got warm=%v holder=%q", afterExec.WarmPoolHeld, afterExec.LeaseHolder)
	}

	// 3. InstallPackages with WithLeaseHolder context must also pass warm-pool owner lease check.
	seedReserved("sess_install_owner")
	installRes, err := eng.InstallPackages(WithLeaseHolder(ctx, "censoradv-smoke-s42"), "sess_install_owner", []string{"torch"}, "")
	if err != nil || installRes == nil || installRes.Status != "ok" {
		t.Fatalf("expected InstallPackages with WithLeaseHolder to succeed, got res=%+v err=%v", installRes, err)
	}
}

func TestPinnedConsumerNotStarvedBySharedPoolTickets(t *testing.T) {
	now := time.Now().UTC()
	ctx := context.Background()

	// 1. Consumer ticket must outrank SharedPool producer ticket at equal priority.
	sharedEntry := &grabTicketEntry{
		ticket: &models.GPUGrabTicket{ID: "grab_shared", Priority: "normal", CreatedAt: now.Add(-10 * time.Minute)},
		req:    models.GPUGrabRequest{Priority: "normal", SharedPool: true, CallerGroup: "workbench-ui"},
	}
	consumerEntry := &grabTicketEntry{
		ticket: &models.GPUGrabTicket{ID: "grab_agent", Priority: "normal", CreatedAt: now},
		req:    models.GPUGrabRequest{Priority: "normal", SharedPool: false, CallerGroup: "stalemtp"},
	}
	if !grabTicketBeatsAt(consumerEntry, sharedEntry, map[string]time.Time{}, now) {
		t.Fatalf("expected real consumer ticket to outrank speculative SharedPool ticket at same priority")
	}
	if grabTicketBeatsAt(sharedEntry, consumerEntry, map[string]time.Time{}, now) {
		t.Fatalf("SharedPool producer ticket must not beat consumer ticket at same priority")
	}

	// 2. checkTargetedAccountWait wakes promptly (~250ms, never +2s) after cooldown expiry.
	st := newWarmPoolTestStore()
	coolUntil := now.Add(5 * time.Second)
	accPinned := &models.Account{
		ID:               "acc_pinned",
		Email:            "pinned@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    2500,
		SchedulableCU:    2500,
		MaxConcurrentVMs: 4,
		GPUEntitlements: map[models.AcceleratorType]models.GPUEntitlement{
			models.AcceleratorA100: {Status: models.EntitlementCooldown, CooldownUntil: &coolUntil},
		},
	}
	accOther := &models.Account{
		ID:               "acc_other",
		Email:            "other@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierProPlus,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		MaxConcurrentVMs: 4,
	}
	_ = st.SaveAccount(ctx, accPinned)
	_ = st.SaveAccount(ctx, accOther)

	eng := NewConcreteEngine(st, nil, nil, nil, Options{DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	_, waitDur, _, shouldWait := eng.checkTargetedAccountWait(ctx, models.GPUGrabRequest{
		Accelerator:     models.AcceleratorA100,
		AccountSelector: "pinned@example.com",
	}, now)
	if !shouldWait || waitDur > 5*time.Second+500*time.Millisecond {
		t.Fatalf("expected pinned cooldown wait <= 5.5s, got shouldWait=%v waitDur=%s", shouldWait, waitDur)
	}

	// 3. SharedPool sweep yields accounts pinned by active consumer tickets when other enabled accounts exist
	//    (and NEVER rotates them back to front across attempts), then resumes using them once the pinned ticket completes.
	accOther2 := &models.Account{
		ID:               "acc_other_2",
		Email:            "other2@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    400,
		SchedulableCU:    400,
		MaxConcurrentVMs: 5,
		ProxyID:          "prx_2",
	}
	accPinned.GPUEntitlements = nil
	accPinned.ProxyID = "prx_p"
	_ = st.SaveAccount(ctx, accPinned)
	_ = st.SaveAccount(ctx, accOther2)
	q := eng.ensureGrabQueue()
	q.mu.Lock()
	q.tickets["grab_pin"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID:          "grab_pin",
			Accelerator: models.AcceleratorA100,
			Status:      models.GrabTicketQueued,
			ExpiresAt:   now.Add(20 * time.Minute),
		},
		req: models.GPUGrabRequest{
			Accelerator:     models.AcceleratorA100,
			AccountSelector: "pinned@example.com",
			SharedPool:      false,
		},
	}
	q.order = append(q.order, "grab_pin")
	q.mu.Unlock()

	for att := 1; att <= 4; att++ {
		cands, _, _ := eng.planSlidingGrabSweep(ctx, q, models.GPUGrabRequest{
			Accelerator: models.AcceleratorA100,
			SharedPool:  true,
		}, now, att)
		if len(cands) != 2 {
			t.Fatalf("attempt %d: expected SharedPool sweep to yield acc_pinned and return 2 unpinned accounts, got %v", att, cands)
		}
		for _, id := range cands {
			if id == "acc_pinned" {
				t.Fatalf("attempt %d: SharedPool sweep must not steal consumer-pinned acc_pinned: %v", att, cands)
			}
		}
	}
	// Once pinned ticket completes, SharedPool immediately resumes sweeping acc_pinned too.
	q.mu.Lock()
	q.tickets["grab_pin"].ticket.Status = models.GrabTicketReady
	q.mu.Unlock()
	candsAfter, _, _ := eng.planSlidingGrabSweep(ctx, q, models.GPUGrabRequest{
		Accelerator: models.AcceleratorA100,
		SharedPool:  true,
	}, now, 1)
	if len(candsAfter) != 3 {
		t.Fatalf("expected SharedPool sweep to include acc_pinned after consumer ticket finishes, got %v", candsAfter)
	}
}

func TestProxyAwareGrabTimeoutsAndProxyErrorCooldownRecovery(t *testing.T) {
	// 1. Direct grab uses 8s Step 1 + 45s Step 2 (covering 25-40s peak-hour G4/A100 allocations);
	//    proxied grab gets 15s Step 1 + 50s Step 2 headroom.
	s1Direct, s2Direct := effectiveGrabStepTimeouts(true, false, 90*time.Second, 0)
	if s1Direct != 8*time.Second || s2Direct != 45*time.Second {
		t.Fatalf("unexpected direct grab timeouts: step1=%s step2=%s", s1Direct, s2Direct)
	}
	s1Proxy, s2Proxy := effectiveGrabStepTimeouts(true, true, 90*time.Second, 45*time.Second)
	if s1Proxy != 15*time.Second || s2Proxy != 50*time.Second {
		t.Fatalf("unexpected proxied grab timeouts: step1=%s step2=%s", s1Proxy, s2Proxy)
	}
	// Tiny unit-test timeouts (<5s) must remain untouched even when hasProxy=true.
	_, s2Short := effectiveGrabStepTimeouts(true, true, 90*time.Second, 200*time.Millisecond)
	if s2Short != 200*time.Millisecond {
		t.Fatalf("expected short test GrabAssignTimeout to remain 200ms, got %s", s2Short)
	}

	// 2. Transient HealthProxyError (with CooldownUntil) cools down while active and auto-recovers once expired.
	now := time.Date(2026, 12, 3, 2, 0, 0, 0, time.UTC)
	future := now.Add(20 * time.Second)
	past := now.Add(-1 * time.Second)
	acc := &models.Account{
		ID:               "acc_prx_rec",
		Email:            "prxrec@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthProxyError,
		CooldownUntil:    &future,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		MaxConcurrentVMs: 5,
	}
	ready, _, rem := evaluateGrabAccountEligibility(acc, models.AcceleratorA100, nil, now)
	if ready || rem < 19*time.Second {
		t.Fatalf("expected cooling HealthProxyError account to report ~20s cooldown, got ready=%v rem=%s", ready, rem)
	}
	acc.CooldownUntil = &past
	ready, _, rem = evaluateGrabAccountEligibility(acc, models.AcceleratorA100, nil, now)
	if !ready || rem != 0 {
		t.Fatalf("expected expired HealthProxyError cooldown to auto-recover for confirmation probe, got ready=%v rem=%s", ready, rem)
	}
	acc.CooldownUntil = nil
	ready, _, _ = evaluateGrabAccountEligibility(acc, models.AcceleratorA100, nil, now)
	if ready {
		t.Fatalf("expected permanent HealthProxyError (nil CooldownUntil) to remain ineligible")
	}
}

func TestReconcileAccountAssignmentsPreventsAndDedupesGhostAdoptedSessions(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := &models.Account{
		ID:               "acc_sync_ghost",
		Email:            "sync-ghost@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		MaxConcurrentVMs: 4,
	}
	_ = st.SaveAccount(ctx, acc)
	eng := NewConcreteEngine(st, nil, nil, nil, Options{DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	// 1. While provisionOnAccount is still in-flight (POST /tun/m/assign hasn't returned endpoint yet),
	// reconcileAccountAssignments MUST NOT create a ghost AdoptedExternal session!
	_ = eng.beginAccountProvision(acc.ID)
	adopted, _ := eng.reconcileAccountAssignments(ctx, acc, nil, []parsedRemoteAssignment{
		{
			Endpoint:    "gpu-a100-inflight-1",
			Accelerator: models.AcceleratorA100,
			Variant:     models.VariantGPU,
			Shape:       models.ShapeHighRAM,
		},
	}, time.Now().UTC())
	eng.endAccountProvision(acc.ID)
	if adopted != 0 {
		t.Fatalf("expected 0 adopted sessions while provision is in-flight, got %d", adopted)
	}

	// 2. If a ghost AdoptedExternal duplicate already exists alongside a managed session sharing the
	// exact same Endpoint, reconcileAccountAssignments MUST retire the ghost and preserve the managed session!
	now := time.Now().UTC()
	managed := &models.RuntimeSession{
		ID:              "sess_managed_real",
		Name:            "w31-revealcoupling",
		AccountID:       acc.ID,
		AccountEmail:    acc.Email,
		Endpoint:        "gpu-a100-shared-ep",
		Accelerator:     models.AcceleratorA100,
		Status:          models.SessionBusy,
		AdoptedExternal: false,
		LeaseHolder:     "hunter-w31-reveal:16bb3c43",
		LeaseState:      models.LeaseStateLocked,
		CreatedAt:       now.Add(-10 * time.Minute),
		UpdatedAt:       now.Add(-1 * time.Minute),
	}
	ghost := &models.RuntimeSession{
		ID:              "sess_ghost_adopted",
		Name:            "colab-a100-gpua100h",
		AccountID:       acc.ID,
		AccountEmail:    acc.Email,
		Endpoint:        "gpu-a100-shared-ep",
		Accelerator:     models.AcceleratorA100,
		Status:          models.SessionIdle,
		AdoptedExternal: true,
		CreatedAt:       now.Add(-9 * time.Minute),
		UpdatedAt:       now.Add(-1 * time.Minute),
	}
	_ = st.SaveSession(ctx, managed)
	_ = st.SaveSession(ctx, ghost)

	_, changed := eng.reconcileAccountAssignments(ctx, acc, nil, []parsedRemoteAssignment{
		{
			Endpoint:    "gpu-a100-shared-ep",
			Accelerator: models.AcceleratorA100,
			Variant:     models.VariantGPU,
			Shape:       models.ShapeHighRAM,
		},
	}, now)
	if !changed {
		t.Fatalf("expected reconcileAccountAssignments to report stateChanged when retiring ghost duplicate")
	}

	gotManaged, _ := st.GetSession(ctx, managed.ID)
	if gotManaged.Status == models.SessionStopped || gotManaged.Status == models.SessionLost || gotManaged.LeaseHolder != "hunter-w31-reveal:16bb3c43" {
		t.Fatalf("managed session must remain intact with lease preserved, got %+v", gotManaged)
	}
	gotGhost, _ := st.GetSession(ctx, ghost.ID)
	if gotGhost.Status != models.SessionStopped {
		t.Fatalf("ghost AdoptedExternal duplicate must be retired to STOPPED, got %s", gotGhost.Status)
	}
}

func TestReleaseToWarmPoolDirectHandoffToQueuedTicketDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := time.Now().UTC()

	acc := &models.Account{
		ID:               "acc_warm_dl",
		Email:            "warmdl@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthActiveWorking,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		MaxConcurrentVMs: 5,
		Tags:             []string{"demo"},
	}
	_ = st.SaveAccount(ctx, acc)

	sess := &models.RuntimeSession{
		ID:           "sess_warm_dl",
		Name:         "warm-dl-a100",
		AccountID:    acc.ID,
		AccountEmail: acc.Email,
		Endpoint:     "gpu-a100-hm-demo-dl",
		Accelerator:  models.AcceleratorA100,
		Status:       models.SessionIdle,
		LeaseHolder:  "agent-a",
		CreatedAt:    now.Add(-5 * time.Minute),
		UpdatedAt:    now,
	}
	_ = st.SaveSession(ctx, sess)

	eng := NewConcreteEngine(st, nil, nil, nil, Options{
		DemoMode:               true,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng.Close() }()

	// Seed a QUEUED consumer grab ticket matching the A100 session so ReleaseToWarmPool
	// triggers synchronous handoffWarmSessionToGrabQueue -> tryClaimSpecificWarmPoolSession.
	q := eng.ensureGrabQueue()
	q.mu.Lock()
	q.tickets["grab_dl_waiter"] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID:          "grab_dl_waiter",
			Name:        "agent-b-a100",
			Accelerator: models.AcceleratorA100,
			Status:      models.GrabTicketQueued,
			CreatedAt:   now.Add(-1 * time.Minute),
			UpdatedAt:   now,
			ExpiresAt:   now.Add(20 * time.Minute),
			HoldWarmMin: 20,
		},
		req: models.GPUGrabRequest{
			Name:        "agent-b-a100",
			Accelerator: models.AcceleratorA100,
			LeaseHolder: "agent-b",
			CallerGroup: "agent-b",
			HoldWarmMin: 20,
			SharedPool:  false,
		},
		notifyCh: make(chan struct{}),
	}
	q.order = append(q.order, "grab_dl_waiter")
	q.mu.Unlock()

	doneCh := make(chan error, 1)
	go func() {
		_, err := eng.ReleaseToWarmPool(ctx, sess.ID, 20*time.Minute)
		doneCh <- err
	}()

	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("ReleaseToWarmPool returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("DEADLOCK: ReleaseToWarmPool hung while handing off to a QUEUED grab ticket (warmPoolMu re-entrant lock!)")
	}

	q.mu.Lock()
	tk := *q.tickets["grab_dl_waiter"].ticket
	q.mu.Unlock()
	if tk.Status != models.GrabTicketReady || tk.SessionID != sess.ID {
		t.Fatalf("expected direct 0ms warm handoff to mark ticket READY with %s, got status=%s sess=%s", sess.ID, tk.Status, tk.SessionID)
	}
}
