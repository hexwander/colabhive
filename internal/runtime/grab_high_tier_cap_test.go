package runtime

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

func newHighTierCapTestAccount(id string, active int) *models.Account {
	return &models.Account{
		ID:                id,
		Email:             id + "@example.com",
		Provider:          models.ProviderColab,
		SubscriptionTier:  models.TierAIUltra,
		Enabled:           true,
		Health:            models.HealthHealthy,
		PaidCUBalance:     1000,
		SchedulableCU:     1000,
		MaxConcurrentVMs:  5,
		ActiveAssignments: active,
		GPUEntitlements: map[models.AcceleratorType]models.GPUEntitlement{
			models.AcceleratorA100: {Accelerator: models.AcceleratorA100, Status: models.EntitlementAvailable},
			models.AcceleratorG4:   {Accelerator: models.AcceleratorG4, Status: models.EntitlementAvailable},
			models.AcceleratorH100: {Accelerator: models.AcceleratorH100, Status: models.EntitlementAvailable},
			models.AcceleratorL4:   {Accelerator: models.AcceleratorL4, Status: models.EntitlementAvailable},
			models.AcceleratorT4:   {Accelerator: models.AcceleratorT4, Status: models.EntitlementAvailable},
		},
	}
}

func TestGrabQueueSkipsAccountsWithActiveHighTierGPUSession(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := grabQueueNow()

	accBusyA100 := newHighTierCapTestAccount("acc_busy_a100", 1)
	accBusyG4 := newHighTierCapTestAccount("acc_busy_g4", 1)
	accIdle := newHighTierCapTestAccount("acc_idle", 0)
	accL4Active := newHighTierCapTestAccount("acc_l4_active", 1)
	accStopped := newHighTierCapTestAccount("acc_stopped", 0)
	accs := []*models.Account{accBusyA100, accBusyG4, accIdle, accL4Active, accStopped}
	for _, a := range accs {
		if err := st.SaveAccount(ctx, a); err != nil {
			t.Fatalf("SaveAccount(%s): %v", a.ID, err)
		}
	}
	sessions := []*models.RuntimeSession{
		{ID: "sess_busy_a100", AccountID: accBusyA100.ID, Accelerator: models.AcceleratorA100, Status: models.SessionBusy, CreatedAt: now, UpdatedAt: now},
		{ID: "sess_busy_g4", AccountID: accBusyG4.ID, Accelerator: models.AcceleratorG4, Status: models.SessionIdle, CreatedAt: now, UpdatedAt: now},
		{ID: "sess_l4_active", AccountID: accL4Active.ID, Accelerator: models.AcceleratorL4, Status: models.SessionBusy, CreatedAt: now, UpdatedAt: now},
		{ID: "sess_stopped", AccountID: accStopped.ID, Accelerator: models.AcceleratorA100, Status: models.SessionStopped, CreatedAt: now, UpdatedAt: now},
	}
	for _, s := range sessions {
		if err := st.SaveSession(ctx, s); err != nil {
			t.Fatalf("SaveSession(%s): %v", s.ID, err)
		}
	}

	eng := NewConcreteEngine(st, nil, newMockWarmPoolRouter(models.DefaultRouterPolicy(), accs...), nil, Options{DisableBackgroundLoops: true})
	t.Cleanup(func() { _ = eng.Close() })
	q := eng.ensureGrabQueue()

	// High-tier sweep must skip accounts already holding a live G4/A100/H100 session, while
	// accounts with only L4 or stopped sessions remain eligible.
	req := models.GPUGrabRequest{Accelerator: models.AcceleratorA100, StrictGPU: true}
	cands, _, _ := eng.planSlidingGrabSweep(ctx, q, req, now, 1)
	got := make(map[string]bool, len(cands))
	for _, id := range cands {
		got[id] = true
	}
	if got[accBusyA100.ID] || got[accBusyG4.ID] {
		t.Fatalf("busy high-tier accounts must be skipped from high-tier sweep, got %v", cands)
	}
	for _, want := range []string{accIdle.ID, accL4Active.ID, accStopped.ID} {
		if !got[want] {
			t.Fatalf("expected %s in high-tier sweep, got %v", want, cands)
		}
	}

	avail := eng.inspectGrabPoolAvailabilityDetail(ctx, q, req, now)
	if !avail.hasReady || !avail.hasIdleReady {
		t.Fatalf("expected idle accounts to report ready, got %+v", avail)
	}
	if avail.highTierOccupied != 2 {
		t.Fatalf("expected 2 accounts marked as high-tier occupied, got %+v", avail)
	}

	// L4/T4 requests AND unlocked G4->L4 fallback are NOT blocked by high-tier occupancy!
	l4Req := models.GPUGrabRequest{Accelerator: models.AcceleratorL4, StrictGPU: true}
	l4Cands, _, _ := eng.planSlidingGrabSweep(ctx, q, l4Req, now, 1)
	l4Got := make(map[string]bool, len(l4Cands))
	for _, id := range l4Cands {
		l4Got[id] = true
	}
	if !l4Got[accBusyA100.ID] || !l4Got[accBusyG4.ID] {
		t.Fatalf("L4 sweep should still include accounts holding high-tier sessions, got %v", l4Cands)
	}
	// Unlocked G4 fallback allowing L4 (MinVRAMGB=0) must keep L4 eligible on accBusyA100.
	readyL4Fallback, _, _ := evaluateGrabAccountEligibilityAcrossTiersWithOccupancy(
		accBusyA100,
		[]models.AcceleratorType{models.AcceleratorG4, models.AcceleratorA100, models.AcceleratorL4},
		nil,
		now,
		true,
	)
	if !readyL4Fallback {
		t.Fatal("expected high-tier occupied account to remain eligible for L4 fallback tier")
	}

	// P1-3: A pinned high-tier ticket targeting an uncooled occupied account (MaxConcurrentVMs=5)
	// MUST NOT be permanently trapped in a hardcoded 1-per-account cap — off-peak Google allows
	// 2-5 A100s on AI Ultra, and if peak-hour returns HTTP 412 the real CooldownUntil handles waiting.
	_, _, _, shouldWaitUncooled := eng.checkTargetedAccountWait(ctx, models.GPUGrabRequest{
		Accelerator:     models.AcceleratorA100,
		AccountSelector: "id:" + accBusyA100.ID,
		StrictGPU:       true,
	}, now)
	if shouldWaitUncooled {
		t.Fatal("expected uncooled occupied account (MaxConcurrentVMs=5) not to be permanently hard-blocked")
	}
	// Once that account hits real HTTP 412 (HealthMaxConcurrency + CooldownUntil), pinned wait engages.
	coolUntil := now.Add(10 * time.Minute)
	accBusyA100.Health = models.HealthMaxConcurrency
	accBusyA100.CooldownUntil = &coolUntil
	_ = st.SaveAccount(ctx, accBusyA100)
	sel, waitDur, _, shouldWait412 := eng.checkTargetedAccountWait(ctx, models.GPUGrabRequest{
		Accelerator:     models.AcceleratorA100,
		AccountSelector: "id:" + accBusyA100.ID,
		StrictGPU:       true,
	}, now)
	if !shouldWait412 || sel != "id:"+accBusyA100.ID || waitDur < 9*time.Minute {
		t.Fatalf("expected 412-cooled account to wait for real cooldown, got sel=%q wait=%s shouldWait=%v", sel, waitDur, shouldWait412)
	}

	// P1-3: When EVERY account already holds 1 high-tier session (and none are in 412 cooldown),
	// availability reports hasIdleReady=false but hasReady=true and sweep includes them so off-peak
	// multi-GPU expansion still works (while peak-hour 412 puts them in dynamic cooldown).
	st2 := newWarmPoolTestStore()
	accOnlyBusy1 := newHighTierCapTestAccount("acc_only_busy1", 1)
	accOnlyBusy2 := newHighTierCapTestAccount("acc_only_busy2", 1)
	_ = st2.SaveAccount(ctx, accOnlyBusy1)
	_ = st2.SaveAccount(ctx, accOnlyBusy2)
	_ = st2.SaveSession(ctx, &models.RuntimeSession{ID: "sess_ob1", AccountID: accOnlyBusy1.ID, Accelerator: models.AcceleratorA100, Status: models.SessionBusy, CreatedAt: now, UpdatedAt: now})
	_ = st2.SaveSession(ctx, &models.RuntimeSession{ID: "sess_ob2", AccountID: accOnlyBusy2.ID, Accelerator: models.AcceleratorG4, Status: models.SessionBusy, CreatedAt: now, UpdatedAt: now})
	eng2 := NewConcreteEngine(st2, nil, newMockWarmPoolRouter(models.DefaultRouterPolicy(), accOnlyBusy1, accOnlyBusy2), nil, Options{DisableBackgroundLoops: true})
	t.Cleanup(func() { _ = eng2.Close() })
	q2 := eng2.ensureGrabQueue()
	avail2 := eng2.inspectGrabPoolAvailabilityDetail(ctx, q2, req, now)
	if !avail2.hasReady || avail2.hasIdleReady || avail2.highTierOccupied != 2 {
		t.Fatalf("expected all-busy uncooled pool to allow off-peak fallback probe (hasReady=true, hasIdleReady=false, occupied=2), got %+v", avail2)
	}
	cands2, _, _ := eng2.planSlidingGrabSweep(ctx, q2, req, now, 1)
	if len(cands2) != 2 {
		t.Fatalf("expected all-busy uncooled pool sweep to include both occupied accounts, got %v", cands2)
	}
}

func TestGrabTicketSkipsHighTierOccupiedAccountAndAlternatesG4FallbackToA100Standard(t *testing.T) {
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

	ctx := context.Background()
	st := newWarmPoolTestStore()
	now := grabQueueNow()

	accBusy := newHighTierCapTestAccount("acc_busy_tok", 1)
	accIdle := newHighTierCapTestAccount("acc_idle_tok", 0)
	if err := st.SaveAccount(ctx, accBusy); err != nil {
		t.Fatalf("SaveAccount(accBusy): %v", err)
	}
	if err := st.SaveAccount(ctx, accIdle); err != nil {
		t.Fatalf("SaveAccount(accIdle): %v", err)
	}
	if err := st.SaveSession(ctx, &models.RuntimeSession{
		ID: "sess_busy_tok", AccountID: accBusy.ID, Accelerator: models.AcceleratorA100,
		Status: models.SessionBusy, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("SaveSession(accBusy): %v", err)
	}

	var mu sync.Mutex
	var calls []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tun/m/assign":
			accel := r.URL.Query().Get("accelerator")
			shape := r.URL.Query().Get("shape")
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			mu.Lock()
			calls = append(calls, tok+"|"+accel+"|"+shape+"|"+r.Method)
			mu.Unlock()
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf_cap_test"}`))
				return
			}
			if tok != "tok_idle" {
				w.WriteHeader(http.StatusPreconditionFailed)
				_, _ = w.Write([]byte(`{"error":"TooManyAssignments"}`))
				return
			}
			if accel == "G4" || shape == "hm" {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("Error 503 (Service Unavailable)!!1"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(")]}'\n" + fmt.Sprintf(
				`{"accelerator":"A100","endpoint":"gpu-a100-s-cap-1","machineShape":0,"runtimeProxyInfo":{"token":"tok_cap","tokenExpiresInSeconds":3600,"url":%q}}`,
				srv.URL,
			)))
		case strings.HasPrefix(r.URL.Path, "/api/sessions") && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"jsess_cap","kernel":{"id":"kern_cap"}}`))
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
		FallbackChain:          models.DefaultGPUFallbackChain,
		LargeVRAMFallbackChain: models.LargeVRAMFallbackChain,
	}
	rtr := &fallbackAwareMockRouter{st: st, pol: pol}
	pool := &mockGrabTokenPool{st: st, tokens: map[string]string{accBusy.ID: "tok_busy", accIdle.ID: "tok_idle"}}
	eng := NewConcreteEngine(st, pool, rtr, nil, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
		PostAssignWarmup:       1 * time.Millisecond,
	})
	t.Cleanup(func() { _ = eng.Close() })
	q := eng.ensureGrabQueue()

	const ticketID = "grab_high_tier_cap_e2e"
	req := models.GPUGrabRequest{
		Name: "g4-cap-e2e", Accelerator: models.AcceleratorG4, HighMem: true,
		AutoFallback: true, StrictGPU: false, MinVRAMGB: 40,
		MaxWaitMin: 30, HoldWarmMin: 15, LeaseHolder: "cap-e2e",
	}
	q.mu.Lock()
	q.tickets[ticketID] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID: ticketID, Name: req.Name, Accelerator: req.Accelerator,
			HighMem: true, AutoFallback: true, StrictGPU: false, MinVRAMGB: 40,
			Status: models.GrabTicketProbing, CreatedAt: now, UpdatedAt: now,
			ExpiresAt: now.Add(30 * time.Minute),
		},
		req:        req,
		attemptGen: 1,
		notifyCh:   make(chan struct{}),
	}
	q.order = append(q.order, ticketID)
	q.mu.Unlock()

	// Attempt #1: G4 503 -> A100 80GB HIGH_RAM fallback 503 -> requeue. The occupied account
	// (tok_busy) must never be contacted.
	eng.processGrabTicketOnce(ctx, q, ticketID)
	q.mu.Lock()
	ent := q.tickets[ticketID]
	if ent.ticket.Status != models.GrabTicketQueued || !strings.Contains(ent.ticket.LastError, "503") {
		q.mu.Unlock()
		t.Fatalf("expected attempt #1 to hit 503 and requeue, got status=%s err=%q", ent.ticket.Status, ent.ticket.LastError)
	}
	ent.ticket.Status = models.GrabTicketProbing
	ent.attemptGen++
	q.mu.Unlock()

	// Clear the idle account's per-tier cooldowns so attempt #2 can probe immediately.
	accReload, _ := st.GetAccount(ctx, accIdle.ID)
	accReload.GPUEntitlements = nil
	if err := st.SaveAccount(ctx, accReload); err != nil {
		t.Fatalf("SaveAccount(accIdle reload): %v", err)
	}

	// Attempt #2: probeHighMem flips to false; G4 503 -> A100 40GB STANDARD fallback wins.
	eng.processGrabTicketOnce(ctx, q, ticketID)
	q.mu.Lock()
	finalStatus := q.tickets[ticketID].ticket.Status
	finalSessID := q.tickets[ticketID].ticket.SessionID
	q.mu.Unlock()
	if finalStatus != models.GrabTicketReady || finalSessID == "" {
		t.Fatalf("expected attempt #2 to win via A100 40GB STANDARD fallback, got status=%s sess=%q", finalStatus, finalSessID)
	}
	gotSess, _ := st.GetSession(ctx, finalSessID)
	if gotSess == nil || gotSess.Accelerator != models.AcceleratorA100 || gotSess.Shape != models.ShapeStandard {
		t.Fatalf("expected A100 STANDARD session, got %+v", gotSess)
	}

	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()
	hasA100HM := false
	hasA100Std := false
	for _, c := range gotCalls {
		if strings.HasPrefix(c, "tok_busy|") {
			t.Fatalf("occupied high-tier account must never be probed, calls=%v", gotCalls)
		}
		if strings.HasPrefix(c, "tok_idle|A100|hm|POST") {
			hasA100HM = true
		}
		if strings.HasPrefix(c, "tok_idle|A100||POST") {
			hasA100Std = true
		}
	}
	if !hasA100HM || !hasA100Std {
		t.Fatalf("expected attempt #1 A100 shape=hm and attempt #2 A100 shape=\"\" on idle account, calls=%v", gotCalls)
	}
}
