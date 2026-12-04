package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/gorilla/websocket"
)

type mockGrabTokenPool struct {
	models.AccountPoolService
	st     models.Store
	tokens map[string]string
}

func (p *mockGrabTokenPool) ListAccounts(ctx context.Context) ([]*models.Account, error) {
	return p.st.ListAccounts(ctx)
}

func (p *mockGrabTokenPool) GetAccount(ctx context.Context, id string) (*models.Account, error) {
	return p.st.GetAccount(ctx, id)
}

func (p *mockGrabTokenPool) AcquireAccessToken(_ context.Context, accountID string) (string, string, error) {
	return p.tokens[accountID], "", nil
}

func (p *mockGrabTokenPool) GetAccountProxyURL(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (p *mockGrabTokenPool) MarkGPUEntitlement(ctx context.Context, accountID string, acc models.AcceleratorType, status models.GPUEntitlementStatus, reason string, cooldown time.Duration) error {
	a, err := p.st.GetAccount(ctx, accountID)
	if err != nil || a == nil {
		return nil
	}
	if a.GPUEntitlements == nil {
		a.GPUEntitlements = map[models.AcceleratorType]models.GPUEntitlement{}
	}
	now := time.Now().UTC()
	var until *time.Time
	if cooldown > 0 {
		u := now.Add(cooldown)
		until = &u
	}
	a.GPUEntitlements[acc] = models.GPUEntitlement{
		Accelerator:   acc,
		Status:        status,
		Reason:        reason,
		CooldownUntil: until,
		VerifiedAt:    &now,
	}
	return p.st.SaveAccount(ctx, a)
}

func (p *mockGrabTokenPool) MarkAccountHealth(ctx context.Context, accountID string, health models.AccountHealth, reason string, cooldown time.Duration) error {
	a, err := p.st.GetAccount(ctx, accountID)
	if err != nil || a == nil {
		return nil
	}
	a.Health = health
	if cooldown > 0 {
		u := time.Now().UTC().Add(cooldown)
		a.CooldownUntil = &u
	}
	return p.st.SaveAccount(ctx, a)
}

func (p *mockGrabTokenPool) SetAccountActiveAssignments(_ context.Context, _ string, _ int, _ float64, _ string) error {
	return nil
}

// TestGrabQueueStrictUsesShortGrabAssignTimeout verifies that strict flagship A100 grab tickets
// use GrabAssignTimeout (not the 90s AssignTimeout) so stockout accounts fail fast instead of
// freezing the grab queue for 90+ seconds.
func TestGrabQueueStrictUsesShortGrabAssignTimeout(t *testing.T) {
	origIntervals := grabBaseIntervals
	origJitter := grabJitterFactor
	origHedge := grabHedgeWidth
	grabBaseIntervals = []time.Duration{20 * time.Millisecond}
	grabJitterFactor = 0
	grabHedgeWidth = 1
	defer func() {
		grabBaseIntervals = origIntervals
		grabJitterFactor = origJitter
		grabHedgeWidth = origHedge
	}()

	var postCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/tun/m/assign") {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n{\"acc\":\"A100\",\"token\":\"xsrf_tok_1\"}"))
				return
			}
			postCalls.Add(1)
			// Hang longer than GrabAssignTimeout (180ms) but far shorter than AssignTimeout (8s).
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := &models.Account{
		ID:               "acc_slow_a100",
		Email:            "slow@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		MaxConcurrentVMs: 5,
	}
	_ = st.SaveAccount(ctx, acc)
	poolSvc := &mockGrabTokenPool{st: st, tokens: map[string]string{acc.ID: "tok_slow"}}
	rtr := newMockWarmPoolRouter(models.RouterPolicy{}, acc)

	eng := NewConcreteEngine(st, poolSvc, rtr, nil, Options{
		DemoMode:               false,
		TunnelBaseURL:          srv.URL,
		DisableBackgroundLoops: true,
		AssignTimeout:          8 * time.Second,
		FallbackAssignTimeout:  4 * time.Second,
		GrabAssignTimeout:      180 * time.Millisecond,
	})
	defer func() { _ = eng.Close() }()

	start := time.Now()
	tk, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:        "strict-a100-fast-timeout",
		Accelerator: models.AcceleratorA100,
		StrictGPU:   true,
		MaxWaitMin:  10,
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab failed: %v", err)
	}

	// Wait until Attempt #1 finishes (timed out at ~180ms + fast reconcile, NOT 8s!).
	deadline := time.Now().Add(2500 * time.Millisecond)
	var snap *models.GPUGrabTicket
	for time.Now().Before(deadline) {
		snap, _ = eng.GetGPUGrabTicket(ctx, tk.ID, "", 0)
		if snap != nil && snap.Attempts >= 1 && snap.Status == models.GrabTicketQueued && snap.LastError != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	elapsed := time.Since(start)
	if snap == nil || snap.Attempts < 1 || !strings.Contains(strings.ToLower(snap.LastError), "timed out") {
		t.Fatalf("expected strict A100 grab probe to time out cleanly via GrabAssignTimeout, got %+v (postCalls=%d)", snap, postCalls.Load())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected strict A100 grab probe to finish well under 2s (using 180ms GrabAssignTimeout), took %s", elapsed)
	}
}

// TestGrabQueueHedgedMultiAccountRaceWinsFastOnHealthyAccount verifies that a single unpinned
// grab ticket probes multiple uncooled accounts in parallel (staggered), winning immediately from
// the fast account even while Account #1 hangs on an out-of-stock timeout.
func TestGrabQueueHedgedMultiAccountRaceWinsFastOnHealthyAccount(t *testing.T) {
	origIntervals := grabBaseIntervals
	origJitter := grabJitterFactor
	origHedge := grabHedgeWidth
	origStagger := grabHedgeStagger
	origGlobal := grabGlobalProbeLimit
	grabBaseIntervals = []time.Duration{20 * time.Millisecond}
	grabJitterFactor = 0
	grabHedgeWidth = 3
	grabHedgeStagger = 15 * time.Millisecond
	grabGlobalProbeLimit = 4
	defer func() {
		grabBaseIntervals = origIntervals
		grabJitterFactor = origJitter
		grabHedgeWidth = origHedge
		grabHedgeStagger = origStagger
		grabGlobalProbeLimit = origGlobal
	}()

	var mu sync.Mutex
	seenTokens := map[string]int{}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(r.URL.Path, "/tun/m/assign") {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n{\"acc\":\"A100\",\"token\":\"xsrf_hedge\"}"))
				return
			}
			mu.Lock()
			seenTokens[auth]++
			mu.Unlock()
			// Account 1 hangs (out-of-stock black hole); Account 2 succeeds immediately!
			if strings.Contains(auth, "tok_hang") {
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
				return
			}
			resp := map[string]any{
				"endpoint": "m-s-hedged-win",
				"acc":      "A100",
				"runtimeProxyInfo": map[string]any{
					"token": "proxy_tok_win",
					"url":   srv.URL,
				},
			}
			raw, _ := json.Marshal(resp)
			_, _ = w.Write(append([]byte(")]}'\n"), raw...))
			return
		}
		if r.URL.Path == "/api/kernels" && r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"kern_hedged_1"}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/channels") {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				var msg jupyterWireMsg
				if conn.ReadJSON(&msg) != nil {
					return
				}
				switch asString(msg.Header["msg_type"]) {
				case "kernel_info_request":
					_ = conn.WriteJSON(jupyterWireMsg{Channel: "shell", Header: map[string]any{"msg_type": "kernel_info_reply"}, ParentHeader: msg.Header, Content: map[string]any{"status": "ok"}})
				case "execute_request":
					_ = conn.WriteJSON(jupyterWireMsg{Channel: "iopub", Header: map[string]any{"msg_type": "status"}, ParentHeader: msg.Header, Content: map[string]any{"execution_state": "idle"}})
					_ = conn.WriteJSON(jupyterWireMsg{Channel: "shell", Header: map[string]any{"msg_type": "execute_reply"}, ParentHeader: msg.Header, Content: map[string]any{"status": "ok", "execution_count": 1}})
				}
			}
		}
		if strings.HasPrefix(r.URL.Path, "/api/sessions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ctx := context.Background()
	st := newWarmPoolTestStore()
	accHang := &models.Account{
		ID:               "acc_1_hang",
		Email:            "hang@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    2500, // Higher CU -> sorted #1!
		SchedulableCU:    2500,
		MaxConcurrentVMs: 5,
	}
	accFast := &models.Account{
		ID:               "acc_2_fast",
		Email:            "fast@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    1500, // Lower CU -> sorted #2, would wait forever without hedging!
		SchedulableCU:    1500,
		MaxConcurrentVMs: 5,
	}
	_ = st.SaveAccount(ctx, accHang)
	_ = st.SaveAccount(ctx, accFast)
	poolSvc := &mockGrabTokenPool{st: st, tokens: map[string]string{
		accHang.ID: "tok_hang",
		accFast.ID: "tok_fast",
	}}
	rtr := newMockWarmPoolRouter(models.RouterPolicy{}, accHang, accFast)

	eng := NewConcreteEngine(st, poolSvc, rtr, nil, Options{
		DemoMode:               false,
		TunnelBaseURL:          srv.URL,
		DisableBackgroundLoops: true,
		AssignTimeout:          10 * time.Second,
		GrabAssignTimeout:      4 * time.Second,
	})
	defer func() { _ = eng.Close() }()

	start := time.Now()
	tk, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:        "hedged-a100",
		Accelerator: models.AcceleratorA100,
		StrictGPU:   true,
		MaxWaitMin:  10,
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab failed: %v", err)
	}

	ready, err := eng.GetGPUGrabTicket(ctx, tk.ID, "", 3)
	elapsed := time.Since(start)
	if err != nil || ready.Status != models.GrabTicketReady {
		t.Fatalf("expected hedged grab to win immediately on acc_2_fast, got %+v err=%v", ready, err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("hedged race should beat the 4s hanging account #1 in <2s, took %s", elapsed)
	}
	mu.Lock()
	fastHits := seenTokens["Bearer tok_fast"]
	mu.Unlock()
	if fastHits < 1 {
		t.Fatalf("expected fast account #2 to be probed in parallel, seenTokens=%v", seenTokens)
	}
}

// TestGrabQueueNeverCannibalizesOwnReservedWarmPoolSession reproduces and verifies the fix for
// the same-holder warm-pool cannibalization bug where multiple `workbench-ui` grab tickets all
// re-claimed the exact same already-reserved warm-pool A100 and reported "grab succeeded" with
// zero new GPU instances.
func TestGrabQueueNeverCannibalizesOwnReservedWarmPoolSession(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := &models.Account{
		ID:               "acc_wb_1",
		Email:            "wb@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    1000,
		SchedulableCU:    1000,
		MaxConcurrentVMs: 5,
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

	// 1. Seed an A100 ALREADY reserved in the warm pool for `workbench-ui` by an earlier grab ticket.
	reserved := &models.RuntimeSession{
		ID:             "sess_wb_reserved_1",
		Name:           "ch-grab",
		AccountID:      acc.ID,
		AccountEmail:   acc.Email,
		Accelerator:    models.AcceleratorA100,
		Status:         models.SessionIdle,
		WarmPoolHeld:   true,
		WarmPoolUntil:  &warmUntil,
		LeaseID:        "lease_wb_1",
		LeaseHolder:    "workbench-ui",
		LeaseExpiresAt: &leaseExp,
		LeaseState:     models.LeaseStateLocked,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := st.SaveSession(ctx, reserved); err != nil {
		t.Fatal(err)
	}

	// 2. A SECOND grab-queue ticket from the SAME `workbench-ui` holder MUST NOT claim `sess_wb_reserved_1`!
	claimedByGrab, ok, err := eng.tryClaimWarmPoolSession(ctx, models.SessionAllocRequest{
		Accelerator:   models.AcceleratorA100,
		CallerName:    "workbench-ui",
		LeaseHolder:   "workbench-ui",
		FromGrabQueue: true,
	}, models.AcceleratorA100, "ch-grab-2")
	if err != nil {
		t.Fatalf("unexpected error from tryClaimWarmPoolSession: %v", err)
	}
	if ok || claimedByGrab != nil {
		t.Fatalf("BUG REPRODUCED: grab-queue ticket cannibalized its own holder's already-reserved session %+v", claimedByGrab)
	}

	// 3. A normal non-grab caller (`FromGrabQueue: false`) from `workbench-ui` CAN still claim and consume its reserved card.
	claimedByUser, ok, err := eng.tryClaimWarmPoolSession(ctx, models.SessionAllocRequest{
		Accelerator:   models.AcceleratorA100,
		CallerName:    "workbench-ui",
		LeaseHolder:   "workbench-ui",
		FromGrabQueue: false,
	}, models.AcceleratorA100, "ch-user-consume")
	if err != nil || !ok || claimedByUser == nil || claimedByUser.ID != reserved.ID {
		t.Fatalf("expected non-grab same-holder caller to claim its reserved warm session, got ok=%v sess=%+v err=%v", ok, claimedByUser, err)
	}
	if claimedByUser.WarmPoolHeld {
		t.Fatal("expected WarmPoolHeld=false after non-grab caller consumed the reserved session")
	}

	// 4. An UNRESERVED warm-pool session (`LeaseHolder == ""` && `LeaseID == ""`) CAN still be claimed by a grab ticket once.
	freeWarm := &models.RuntimeSession{
		ID:            "sess_warm_unreserved",
		Name:          "ch-warm-free",
		AccountID:     acc.ID,
		AccountEmail:  acc.Email,
		Accelerator:   models.AcceleratorA100,
		Status:        models.SessionIdle,
		WarmPoolHeld:  true,
		WarmPoolUntil: &warmUntil,
		LeaseState:    models.LeaseStateWarmAvailable,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := st.SaveSession(ctx, freeWarm); err != nil {
		t.Fatal(err)
	}
	claimedFree, ok, err := eng.tryClaimWarmPoolSession(ctx, models.SessionAllocRequest{
		Accelerator:   models.AcceleratorA100,
		CallerName:    "workbench-ui",
		LeaseHolder:   "workbench-ui",
		FromGrabQueue: true,
	}, models.AcceleratorA100, "ch-grab-free")
	if err != nil || !ok || claimedFree == nil || claimedFree.ID != freeWarm.ID {
		t.Fatalf("expected grab ticket to claim truly unreserved warm-pool session, got ok=%v sess=%+v err=%v", ok, claimedFree, err)
	}
}

// TestSharedPoolGrabAcquiresDistinctUnlockedGPUsForAgents verifies the full SharedPool lifecycle:
//   1. Two manual SharedPool grab tickets acquire two DISTINCT A100 instances (zero cannibalization)
//      and park both UNLOCKED in the public warm pool (LeaseHolder=="", LeaseState==WARM_AVAILABLE).
//   2. A SharedPool grab ticket with SkipWarmPool never re-claims an existing warm-pool card.
//   3. While another SharedPool ticket is still queued, external Agents calling synchronous
//      create_runtime (FromGrabQueue=false) OR colab_grab_gpu (FromGrabQueue=true) immediately
//      claim those unlocked warm-pool A100s in 0ms without being blocked by line-jumping checks.
//   4. ForceUnlockSessionLease on a locked card does NOT hand off to a SharedPool producer ticket
//      (keeps card unlocked in public warm pool), while handing off in 0ms if a real Agent is waiting.
func TestSharedPoolGrabAcquiresDistinctUnlockedGPUsForAgents(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc1 := &models.Account{
		ID:               "acc_sp_1",
		Email:            "sp1@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    1000,
		SchedulableCU:    1000,
		MaxConcurrentVMs: 5,
	}
	acc2 := &models.Account{
		ID:               "acc_sp_2",
		Email:            "sp2@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    1000,
		SchedulableCU:    1000,
		MaxConcurrentVMs: 5,
	}
	_ = st.SaveAccount(ctx, acc1)
	_ = st.SaveAccount(ctx, acc2)

	rtr := newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, acc1, acc2)
	eng := NewConcreteEngine(st, nil, rtr, nil, Options{
		DemoMode:               true,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng.Close() }()

	// 1. Submit TWO manual SharedPool A100 grab tickets from workbench-ui.
	tk1, dedup1, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Accelerator: models.AcceleratorA100,
		Name:        "manual-a100-1",
		CallerGroup: "workbench-ui",
		CallerName:  "workbench-ui",
		SharedPool:  true,
		HoldWarmMin: 20,
		MaxWaitMin:  15,
	})
	if err != nil || dedup1 || tk1 == nil {
		t.Fatalf("submit tk1 failed: tk=%v dedup=%v err=%v", tk1, dedup1, err)
	}
	if !tk1.SharedPool || tk1.LeaseHolder != "" {
		t.Fatalf("expected tk1 SharedPool=true and empty LeaseHolder, got shared=%v holder=%q", tk1.SharedPool, tk1.LeaseHolder)
	}
	done1, err := eng.GetGPUGrabTicket(ctx, tk1.ID, "", 10)
	if err != nil || done1.Status != models.GrabTicketReady || done1.SessionID == "" {
		t.Fatalf("expected tk1 READY with session_id, got %+v err=%v", done1, err)
	}

	tk2, dedup2, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Accelerator: models.AcceleratorA100,
		Name:        "manual-a100-2",
		CallerGroup: "workbench-ui",
		CallerName:  "workbench-ui",
		SharedPool:  true,
		HoldWarmMin: 20,
		MaxWaitMin:  15,
	})
	if err != nil || dedup2 || tk2 == nil {
		t.Fatalf("submit tk2 failed: tk=%v dedup=%v err=%v", tk2, dedup2, err)
	}
	done2, err := eng.GetGPUGrabTicket(ctx, tk2.ID, "", 10)
	if err != nil || done2.Status != models.GrabTicketReady || done2.SessionID == "" {
		t.Fatalf("expected tk2 READY with session_id, got %+v err=%v", done2, err)
	}
	if done1.SessionID == done2.SessionID {
		t.Fatalf("BUG: second SharedPool grab ticket cannibalized first shared warm-pool session %s", done1.SessionID)
	}

	s1, err := eng.GetSession(ctx, done1.SessionID)
	if err != nil {
		t.Fatalf("get s1: %v", err)
	}
	s2, err := eng.GetSession(ctx, done2.SessionID)
	if err != nil {
		t.Fatalf("get s2: %v", err)
	}
	for _, s := range []*models.RuntimeSession{s1, s2} {
		if !s.WarmPoolHeld || s.LeaseHolder != "" || s.LeaseID != "" || s.LeaseState != models.LeaseStateWarmAvailable {
			t.Fatalf("expected unlocked WARM_AVAILABLE session, got id=%s warm=%v holder=%q leaseID=%q state=%s",
				s.ID, s.WarmPoolHeld, s.LeaseHolder, s.LeaseID, s.LeaseState)
		}
		if s.ReuseEligible == nil || !*s.ReuseEligible {
			t.Fatalf("expected shared warm session %s to be ReuseEligible=true", s.ID)
		}
	}

	// 2. Seed an active QUEUED SharedPool producer ticket in the queue and confirm it does NOT
	//    block synchronous external Agent create_runtime calls (hasWaitingGrabTicketForGPU == false)
	//    and does NOT steal unlocked cards on ForceUnlockSessionLease.
	q := eng.ensureGrabQueue()
	now := grabQueueNow()
	futureProbe := now.Add(10 * time.Minute)
	producerID := "grab_shared_waiting_probe"
	q.mu.Lock()
	q.tickets[producerID] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID:          producerID,
			Accelerator: models.AcceleratorA100,
			CallerGroup: "workbench-ui",
			SharedPool:  true,
			Status:      models.GrabTicketQueued,
			NextProbeAt: &futureProbe,
			HoldWarmMin: 20,
			MaxWaitMin:  30,
			CreatedAt:   now,
			UpdatedAt:   now,
			ExpiresAt:   now.Add(30 * time.Minute),
		},
		req: models.GPUGrabRequest{
			Accelerator: models.AcceleratorA100,
			CallerGroup: "workbench-ui",
			SharedPool:  true,
			HoldWarmMin: 20,
			MaxWaitMin:  30,
		},
		notifyCh: make(chan struct{}),
	}
	q.order = append(q.order, producerID)
	q.mu.Unlock()

	if eng.hasWaitingGrabTicketForGPU(models.AcceleratorA100, "") {
		t.Fatal("SharedPool producer ticket must NOT block synchronous create_runtime via hasWaitingGrabTicketForGPU")
	}

	// 3. External Agent #1 (claude-code) calling synchronous create_runtime (FromGrabQueue=false)
	//    immediately claims one of the shared warm-pool A100s in 0ms!
	claimedSync, ok, err := eng.tryClaimWarmPoolSession(ctx, models.SessionAllocRequest{
		Accelerator:   models.AcceleratorA100,
		CallerName:    "claude-code",
		StickyKey:     "claude-run-1",
		FromGrabQueue: false,
	}, models.AcceleratorA100, "claude-a100")
	if err != nil || !ok || claimedSync == nil {
		t.Fatalf("expected claude-code sync create_runtime to claim shared warm-pool A100 in 0ms, got ok=%v sess=%+v err=%v", ok, claimedSync, err)
	}
	if claimedSync.WarmPoolHeld || !strings.Contains(claimedSync.LeaseHolder, "claude-code") {
		t.Fatalf("expected claimed session bound to claude-code, got warm=%v holder=%q", claimedSync.WarmPoolHeld, claimedSync.LeaseHolder)
	}

	// 4. External Agent #2 (antigravity) calling colab_grab_gpu (FromGrabQueue=true, SharedPool=false)
	//    immediately claims the SECOND shared warm-pool A100 in 0ms!
	agentTk, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Accelerator: models.AcceleratorA100,
		CallerName:  "antigravity",
		StickyKey:   "agy-task-2",
		SharedPool:  false,
		HoldWarmMin: 20,
		MaxWaitMin:  15,
	})
	if err != nil {
		t.Fatalf("submit agentTk failed: %v", err)
	}
	agentDone, err := eng.GetGPUGrabTicket(ctx, agentTk.ID, "", 10)
	if err != nil || agentDone.Status != models.GrabTicketReady {
		t.Fatalf("expected agentTk READY, got %+v err=%v", agentDone, err)
	}
	remainingID := done1.SessionID
	if claimedSync.ID == done1.SessionID {
		remainingID = done2.SessionID
	}
	if agentDone.SessionID != remainingID {
		t.Fatalf("expected antigravity grab ticket to claim remaining shared warm session %s in 0ms, got %s", remainingID, agentDone.SessionID)
	}

	// 5. ForceUnlockSessionLease on a locked workbench-ui warm card while ONLY `producerID` (SharedPool=true)
	//    is queued must keep the card unlocked in WARM_AVAILABLE rather than handing it to the SharedPool producer!
	warmUntil := now.Add(20 * time.Minute)
	leaseExp := now.Add(30 * time.Minute)
	lockedWB := &models.RuntimeSession{
		ID:             "sess_wb_locked_unlock_test",
		Name:           "ch-wb-locked",
		AccountID:      acc1.ID,
		AccountEmail:   acc1.Email,
		Accelerator:    models.AcceleratorA100,
		Status:         models.SessionIdle,
		WarmPoolHeld:   true,
		WarmPoolUntil:  &warmUntil,
		LeaseID:        "lease_wb_unlock_1",
		LeaseHolder:    "workbench-ui",
		LeaseExpiresAt: &leaseExp,
		LeaseState:     models.LeaseStateLocked,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := st.SaveSession(ctx, lockedWB); err != nil {
		t.Fatal(err)
	}
	unlocked, err := eng.ForceUnlockSessionLease(ctx, lockedWB.ID)
	if err != nil {
		t.Fatalf("ForceUnlockSessionLease failed: %v", err)
	}
	if unlocked.LeaseHolder != "" || unlocked.LeaseID != "" || !unlocked.WarmPoolHeld || unlocked.LeaseState != models.LeaseStateWarmAvailable {
		t.Fatalf("expected unlocked card to stay in public WARM_AVAILABLE pool, got holder=%q leaseID=%q warm=%v state=%s",
			unlocked.LeaseHolder, unlocked.LeaseID, unlocked.WarmPoolHeld, unlocked.LeaseState)
	}
}

// TestSlidingWindowGrabNeverHeadOfLineBlocksBehindHangingAccount proves that when account #1
// hangs on a stockout timeout and account #2 fails fast with HTTP 503, the sliding-window grabber
// immediately reuses slot #2 to probe account #3 and #4 WITHOUT waiting for account #1 to time out!
func TestSlidingWindowGrabNeverHeadOfLineBlocksBehindHangingAccount(t *testing.T) {
	origIntervals := grabBaseIntervals
	origJitter := grabJitterFactor
	origHedge := grabHedgeWidth
	origStagger := grabHedgeStagger
	origGlobal := grabGlobalProbeLimit
	grabBaseIntervals = []time.Duration{20 * time.Millisecond}
	grabJitterFactor = 0
	grabHedgeWidth = 2 // Only 2 concurrent slots! Acc #1 hangs, Acc #2 503s fast -> Acc #3 MUST launch immediately!
	grabHedgeStagger = 5 * time.Millisecond
	grabGlobalProbeLimit = 4
	defer func() {
		grabBaseIntervals = origIntervals
		grabJitterFactor = origJitter
		grabHedgeWidth = origHedge
		grabHedgeStagger = origStagger
		grabGlobalProbeLimit = origGlobal
	}()

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(r.URL.Path, "/tun/m/assign") {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n{\"acc\":\"A100\",\"token\":\"xsrf_sw\"}"))
				return
			}
			switch {
			case strings.Contains(auth, "tok_hang"):
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
				return
			case strings.Contains(auth, "tok_503"):
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"no backend"}`))
				return
			case strings.Contains(auth, "tok_win"):
				resp := map[string]any{
					"endpoint": "m-s-sliding-win",
					"acc":      "A100",
					"runtimeProxyInfo": map[string]any{
						"token": "proxy_tok_sw",
						"url":   srv.URL,
					},
				}
				raw, _ := json.Marshal(resp)
				_, _ = w.Write(append([]byte(")]}'\n"), raw...))
				return
			}
		}
		if r.URL.Path == "/api/kernels" && r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"kern_sw_1"}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/channels") {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				var msg jupyterWireMsg
				if conn.ReadJSON(&msg) != nil {
					return
				}
				switch asString(msg.Header["msg_type"]) {
				case "kernel_info_request":
					_ = conn.WriteJSON(jupyterWireMsg{Channel: "shell", Header: map[string]any{"msg_type": "kernel_info_reply"}, ParentHeader: msg.Header, Content: map[string]any{"status": "ok"}})
				case "execute_request":
					_ = conn.WriteJSON(jupyterWireMsg{Channel: "iopub", Header: map[string]any{"msg_type": "status"}, ParentHeader: msg.Header, Content: map[string]any{"execution_state": "idle"}})
					_ = conn.WriteJSON(jupyterWireMsg{Channel: "shell", Header: map[string]any{"msg_type": "execute_reply"}, ParentHeader: msg.Header, Content: map[string]any{"status": "ok", "execution_count": 1}})
				}
			}
		}
		if strings.HasPrefix(r.URL.Path, "/api/sessions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ctx := context.Background()
	st := newWarmPoolTestStore()
	// Acc #1 (highest CU) hangs 5s; Acc #2 returns 503 fast; Acc #3 (Free 0-CU) is skipped; Acc #4 wins!
	accs := []*models.Account{
		{ID: "acc_sw_1", Email: "sw1@example.com", Provider: models.ProviderColab, SubscriptionTier: models.TierAIUltra, Enabled: true, Health: models.HealthHealthy, PaidCUBalance: 4000, SchedulableCU: 4000, MaxConcurrentVMs: 5},
		{ID: "acc_sw_2", Email: "sw2@example.com", Provider: models.ProviderColab, SubscriptionTier: models.TierAIUltra, Enabled: true, Health: models.HealthHealthy, PaidCUBalance: 3000, SchedulableCU: 3000, MaxConcurrentVMs: 5},
		{ID: "acc_sw_free", Email: "free@example.com", Provider: models.ProviderColab, SubscriptionTier: models.TierFree, Enabled: true, Health: models.HealthHealthy, PaidCUBalance: 0, SchedulableCU: 0, MaxConcurrentVMs: 2},
		{ID: "acc_sw_4", Email: "sw4@example.com", Provider: models.ProviderColab, SubscriptionTier: models.TierAIUltra, Enabled: true, Health: models.HealthHealthy, PaidCUBalance: 1000, SchedulableCU: 1000, MaxConcurrentVMs: 5},
	}
	for _, a := range accs {
		_ = st.SaveAccount(ctx, a)
	}
	poolSvc := &mockGrabTokenPool{st: st, tokens: map[string]string{
		"acc_sw_1":    "tok_hang",
		"acc_sw_2":    "tok_503",
		"acc_sw_free": "tok_hang", // Must be skipped before wasting a slot!
		"acc_sw_4":    "tok_win",
	}}
	rtr := newMockWarmPoolRouter(models.RouterPolicy{}, accs...)
	eng := NewConcreteEngine(st, poolSvc, rtr, nil, Options{
		DemoMode:               false,
		TunnelBaseURL:          srv.URL,
		DisableBackgroundLoops: true,
		AssignTimeout:          10 * time.Second,
		GrabAssignTimeout:      4 * time.Second,
	})
	defer func() { _ = eng.Close() }()

	start := time.Now()
	tk, _, err := eng.SubmitGPUGrab(ctx, models.GPUGrabRequest{
		Name:        "sliding-window-a100",
		Accelerator: models.AcceleratorA100,
		StrictGPU:   true,
		SharedPool:  true,
		MaxWaitMin:  10,
	})
	if err != nil {
		t.Fatalf("SubmitGPUGrab failed: %v", err)
	}
	ready, err := eng.GetGPUGrabTicket(ctx, tk.ID, "", 3)
	elapsed := time.Since(start)
	if err != nil || ready.Status != models.GrabTicketReady {
		t.Fatalf("expected sliding window to win on acc_sw_4 without waiting for 4s hang, got %+v err=%v", ready, err)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("sliding window was head-of-line blocked by hanging acc_sw_1: took %s (want <1.5s)", elapsed)
	}
}

// TestInterleaveGrabCandidatesByProxyAndAdaptive429Backoff verifies regional proxy round-robin
// interleaving and adaptive 503 vs 429 cooldown widening.
func TestInterleaveGrabCandidatesByProxyAndAdaptive429Backoff(t *testing.T) {
	sorted := []scoredGrabCandidate{
		{id: "us_1", proxyKey: "proxy_us"},
		{id: "us_2", proxyKey: "proxy_us"},
		{id: "eu_1", proxyKey: "proxy_eu"},
		{id: "jp_1", proxyKey: "proxy_jp"},
	}
	mixed := interleaveGrabCandidatesByProxy(sorted)
	got := []string{mixed[0].id, mixed[1].id, mixed[2].id, mixed[3].id}
	if got[0] != "us_1" || got[1] != "eu_1" || got[2] != "jp_1" || got[3] != "us_2" {
		t.Fatalf("expected proxy-interleaved order [us_1 eu_1 jp_1 us_2], got %v", got)
	}

	eng := NewConcreteEngine(newWarmPoolTestStore(), nil, nil, nil, Options{
		DemoMode:               true,
		DisableBackgroundLoops: true,
	})
	defer func() { _ = eng.Close() }()

	now := time.Now().UTC()
	if got := eng.effectiveStockoutCooldown(now); got != 12*time.Second {
		t.Fatalf("expected fast 12s normal stockout cooldown, got %s", got)
	}
	eng.recordGrabRateLimitHit(now)
	if !eng.isRateLimitThrottled(now) || eng.effectiveStockoutCooldown(now) != 30*time.Second {
		t.Fatalf("expected 30s adaptive cooldown after 1st 429, got throttled=%v cool=%s", eng.isRateLimitThrottled(now), eng.effectiveStockoutCooldown(now))
	}
	eng.recordGrabRateLimitHit(now.Add(1 * time.Second))
	if eng.effectiveStockoutCooldown(now.Add(2*time.Second)) != 45*time.Second {
		t.Fatalf("expected 45s adaptive cooldown after repeated 429, got %s", eng.effectiveStockoutCooldown(now.Add(2*time.Second)))
	}
	if eng.isRateLimitThrottled(now.Add(11 * time.Minute)) || eng.effectiveStockoutCooldown(now.Add(11*time.Minute)) != 12*time.Second {
		t.Fatalf("expected adaptive throttle to auto-recover to 12s after 10m window")
	}
}
