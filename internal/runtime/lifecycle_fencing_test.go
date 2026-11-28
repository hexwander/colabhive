package runtime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/gorilla/websocket"
)

func newLifecycleFixture(t *testing.T) (*Engine, *warmPoolTestStore) {
	t.Helper()
	st := newWarmPoolTestStore()
	acc := &models.Account{ID: "lifecycle", Provider: models.ProviderColab, SubscriptionTier: models.TierAIUltra, Enabled: true, Health: models.HealthHealthy, MaxConcurrentVMs: 8}
	if err := st.SaveAccount(context.Background(), acc); err != nil {
		t.Fatal(err)
	}
	eng := NewConcreteEngine(st, nil, newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, acc), nil, Options{DemoMode: true, DisableBackgroundLoops: true})
	t.Cleanup(func() { _ = eng.Close() })
	return eng, st
}

func TestDrainOwnerFencesWatchdogAndStaleStops(t *testing.T) {
	ctx := context.Background()
	eng, _ := newLifecycleFixture(t)
	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{Accelerator: models.AcceleratorA100, CallerName: "workbench-ui"})
	if err != nil {
		t.Fatal(err)
	}
	attachment, err := eng.AttachExistingSession(ctx, sess.ID, "llmgw", "test", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.StopSessionIfLease(ctx, sess.ID, sess.LeaseID); !errors.Is(err, models.ErrSessionLeaseMismatch) {
		t.Fatalf("stale stop: %v", err)
	}
	opID, err := eng.beginSessionDrain(ctx, attachment.Session, attachment.LeaseID, false, "", nil)
	if err != nil || opID == "" {
		t.Fatalf("begin drain: %q, %v", opID, err)
	}
	if err := eng.DetachExistingSession(ctx, sess.ID, *attachment); !errors.Is(err, models.ErrSessionCleanupPending) {
		t.Fatalf("detach interrupted drainage: %v", err)
	}
	eng.SweepKeepaliveAndZombiesOnce(ctx, true)
	if current, _ := eng.GetSession(ctx, sess.ID); current.Status != models.SessionDraining {
		t.Fatalf("watchdog raced active lease release: %s", current.Status)
	}
	if err := eng.ForceDestroySession(ctx, sess.ID); !errors.Is(err, models.ErrSessionCleanupPending) {
		t.Fatalf("concurrent force destroy: %v", err)
	}
	if _, err := eng.releaseToWarmPoolInternal(ctx, sess.ID, 20*time.Minute, false, opID); err != nil {
		t.Fatal(err)
	}
	eng.endSessionDrain(sess.ID, opID)
	if err := eng.ForceDestroyIfDraining(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	if current, _ := eng.GetSession(ctx, sess.ID); current.Status != models.SessionIdle || !current.WarmPoolHeld {
		t.Fatalf("stale watchdog tore down parked runtime: %+v", current)
	}
}

func TestLeaseReusabilityMatchesAttachAndRestoresOnlyUnexpiredState(t *testing.T) {
	ctx := context.Background()
	eng, st := newLifecycleFixture(t)
	now := time.Now().UTC()
	past := now.Add(-time.Minute)
	for _, tc := range []struct {
		name string
		set  func(*models.RuntimeSession)
		want error
	}{
		{"busy", func(sess *models.RuntimeSession) { sess.Status = models.SessionBusy }, models.ErrSessionBusy},
		{"starting", func(sess *models.RuntimeSession) { sess.Status = models.SessionProvisioning }, models.ErrSessionNotReusable},
		{"reconnecting", func(sess *models.RuntimeSession) { sess.Status = models.SessionReconnecting }, models.ErrSessionNotReusable},
		{"draining", func(sess *models.RuntimeSession) { sess.Status = models.SessionDraining }, models.ErrSessionCleanupPending},
		{"stopped", func(sess *models.RuntimeSession) { sess.Status = models.SessionStopped }, models.ErrSessionNotReusable},
		{"lost", func(sess *models.RuntimeSession) { sess.Status = models.SessionLost }, models.ErrSessionNotReusable},
		{"zombie", func(sess *models.RuntimeSession) { sess.Status = models.SessionZombieAlert }, models.ErrSessionNotReusable},
		{"error", func(sess *models.RuntimeSession) { sess.Status = models.SessionError }, models.ErrSessionNotReusable},
		{"worker", func(sess *models.RuntimeSession) { sess.Worker = &models.WorkerLiveness{Alive: true} }, models.ErrSessionBusy},
		{"compute", func(sess *models.RuntimeSession) {
			sess.Resources = &models.VMResourceTelemetry{SampledAt: now, GPUs: []models.VMGPUTelemetry{{GPUUtilization: 0.08}}}
		}, models.ErrSessionBusy},
		{"external", func(sess *models.RuntimeSession) { sess.AdoptedExternal = true }, models.ErrSessionNotReusable},
		{"experiment", func(sess *models.RuntimeSession) { sess.ExperimentID = "exp" }, models.ErrSessionNotReusable},
		{"api-key", func(sess *models.RuntimeSession) { sess.APIKeyID = "key" }, models.ErrSessionNotReusable},
		{"expired-service", func(sess *models.RuntimeSession) { sess.LeaseHolder, sess.LeaseExpiresAt = "llmgw", &past }, models.ErrSessionNotReusable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := &models.RuntimeSession{ID: "sess_" + tc.name, Status: models.SessionIdle, CreatedAt: now}
			tc.set(sess)
			if err := st.SaveSession(ctx, sess); err != nil {
				t.Fatal(err)
			}
			if _, err := eng.AttachExistingSession(ctx, sess.ID, "llmgw", "", 0); !errors.Is(err, tc.want) {
				t.Fatalf("Attach error = %v, want %v", err, tc.want)
			}
			read, err := eng.GetSession(ctx, sess.ID)
			if err != nil || read.ReuseEligible == nil || *read.ReuseEligible || read.ReuseBlockReason == "" || read.Status != sess.Status {
				t.Fatalf("incorrect reusable state: %+v, %v", read, err)
			}
		})
	}
	sess := &models.RuntimeSession{ID: "sess_expired_restore", Status: models.SessionIdle, LeaseID: "expired", LeaseHolder: "workbench-ui", LeaseExpiresAt: &past, WarmPoolHeld: true, WarmPoolUntil: &past}
	if err := st.SaveSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if read, _ := eng.GetSession(ctx, sess.ID); read.LeaseState != models.LeaseStateFree {
		t.Fatalf("expired warm hold advertised as available: %s", read.LeaseState)
	}
	attachment, err := eng.AttachExistingSession(ctx, sess.ID, "llmgw", "", 0)
	if err != nil || attachment.PriorLeaseID != "expired" || attachment.PriorWarmPoolUntil == nil {
		t.Fatalf("missing prior lease/warm state: %+v %v", attachment, err)
	}
	if err := eng.DetachExistingSession(ctx, sess.ID, *attachment); err != nil {
		t.Fatal(err)
	}
	if read, _ := eng.GetSession(ctx, sess.ID); read.LeaseID != "" || read.WarmPoolHeld || read.LeaseState != models.LeaseStateFree {
		t.Fatalf("restored expired provenance: %+v", read)
	}
}

func TestHeartbeatUnparksAndProtectsServiceLease(t *testing.T) {
	ctx := context.Background()
	eng, st := newLifecycleFixture(t)
	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{Accelerator: models.AcceleratorG4, CallerName: "appstore:jupyterlab:app_example"})
	if err != nil || sess.LeaseID == "" || sess.LeaseExpiresAt == nil || sess.LeaseExpiresAt.Sub(*sess.LeaseAcquiredAt) != 180*time.Minute {
		t.Fatalf("missing initial service lease: %+v %v", sess, err)
	}
	hold := time.Now().Add(time.Minute)
	sess.WarmPoolHeld, sess.WarmPoolUntil = true, &hold
	if err := st.SaveSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ExecuteCode(ctx, models.KernelExecRequest{SessionID: sess.ID, CallerName: "foreign", Code: "print('not mine')"}); err == nil {
		t.Fatal("foreign caller executed on an exclusively reserved warm session")
	}
	if held, _ := eng.GetSession(ctx, sess.ID); !held.WarmPoolHeld || held.LeaseState != models.LeaseStateLocked {
		t.Fatalf("warm reservation lost while rejecting foreign caller: %+v", held)
	}
	if err := eng.RenewSessionLeaseIfMatch(ctx, sess.ID, "stale", sess.LeaseHolder, MaxLeaseTTL); !errors.Is(err, models.ErrSessionLeaseMismatch) {
		t.Fatalf("stale heartbeat was accepted: %v", err)
	}
	renewed, err := eng.AcquireOrRenewSessionLease(ctx, sess.ID, sess.LeaseHolder, "", 0, false)
	if err != nil || renewed.WarmPoolHeld || renewed.WarmPoolUntil != nil {
		t.Fatalf("renewal did not clear warm hold: %+v, %v", renewed, err)
	}
	if err := eng.RenewSessionLeaseIfMatch(ctx, sess.ID, sess.LeaseID, sess.LeaseHolder, MaxLeaseTTL); err != nil {
		t.Fatal(err)
	}
	if eng.reapExpiredWarmPoolSession(ctx, sess.ID, hold.Add(time.Minute)) {
		t.Fatal("warm reaper destroyed a renewed service lease")
	}
	read, _ := eng.GetSession(ctx, sess.ID)
	if read.LastExecutionAt == nil || read.LeaseExpiresAt.Sub(*read.LastExecutionAt) != MaxLeaseTTL {
		t.Fatalf("heartbeat did not update execution time and expiry: %+v", read)
	}
}

func TestConcurrentExecCompletionPreservesBusyAndDraining(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	eng, _ := newLifecycleFixture(t)
	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{Accelerator: models.AcceleratorT4})
	if err != nil {
		t.Fatal(err)
	}
	startExec := func() (<-chan struct{}, chan<- struct{}, <-chan error) {
		started, resume := make(chan struct{}), make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := eng.ExecuteCode(ctx, models.KernelExecRequest{SessionID: sess.ID, Code: "print('test')", OnStdout: func(string) {
				close(started)
				select {
				case <-resume:
				case <-ctx.Done():
				}
			}})
			done <- err
		}()
		return started, resume, done
	}
	firstStarted, resumeFirst, firstDone := startExec()
	secondStarted, resumeSecond, secondDone := startExec()
	for _, started := range []<-chan struct{}{firstStarted, secondStarted} {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("concurrent execution never started")
		}
	}
	close(resumeFirst)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	busy, _ := eng.GetSession(ctx, sess.ID)
	if busy.Status != models.SessionBusy {
		t.Fatalf("first completion made second execution appear idle: %s", busy.Status)
	}
	opID, err := eng.beginSessionDrain(ctx, busy, "", false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.endSessionDrain(sess.ID, opID)
	close(resumeSecond)
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	if complete, _ := eng.GetSession(ctx, sess.ID); complete.Status != models.SessionDraining {
		t.Fatalf("last completion overwrote DRAINING: %s", complete.Status)
	}
}

func TestAccountMaintenanceFenceIsNestedAndIdempotent(t *testing.T) {
	eng, _ := newLifecycleFixture(t)
	releaseOuter := eng.BeginAccountMaintenance(" lifecycle ")
	releaseInner := eng.BeginAccountMaintenance("lifecycle")
	releaseInner()
	releaseInner()
	if err := eng.beginAccountProvision("lifecycle"); err == nil {
		t.Fatal("inner release unblocked account maintenance")
	}
	releaseOuter()
	if err := eng.beginAccountProvision("lifecycle"); err != nil {
		t.Fatal(err)
	}
	eng.endAccountProvision("lifecycle")
}

func TestWarmPoolClaimCASFencesForeignLeaseDuringProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	startProbe, finishProbe := make(chan struct{}), make(chan struct{})
	var probeOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		probeOnce.Do(func() { close(startProbe) })
		select {
		case <-finishProbe:
			w.WriteHeader(http.StatusOK)
		case <-req.Context().Done():
		}
	}))
	defer server.Close()
	st := newWarmPoolTestStore()
	acc := &models.Account{ID: "acc_probe_cas", Email: "probe@example.com", Provider: models.ProviderColab, SubscriptionTier: models.TierAIUltra, Enabled: true, Health: models.HealthHealthy}
	if err := st.SaveAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	pol := models.DefaultRouterPolicy()
	pol.WarmPoolScarceGPUs = true
	eng := NewConcreteEngine(st, newMockColabPool(acc), newMockWarmPoolRouter(pol, acc), nil, Options{DisableBackgroundLoops: true})
	defer eng.Close()
	now := time.Now().UTC()
	until := now.Add(20 * time.Minute)
	sess := &models.RuntimeSession{ID: "sess_probe", Name: "warm", AccountID: acc.ID, Accelerator: models.AcceleratorA100, ProxyURL: server.URL, ProxyToken: "token", KernelID: "kernel",
		Status: models.SessionIdle, WarmPoolHeld: true, WarmPoolUntil: &until, CreatedAt: now}
	if err := st.SaveSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	type claimResult struct {
		claimed bool
		err     error
	}
	done := make(chan claimResult, 1)
	go func() {
		_, claimed, err := eng.tryClaimWarmPoolSessionInternal(ctx, models.SessionAllocRequest{Accelerator: models.AcceleratorA100, LeaseHolder: "old-caller"}, models.AcceleratorA100, "claim", sess.ID)
		done <- claimResult{claimed: claimed, err: err}
	}()
	select {
	case <-startProbe:
	case <-ctx.Done():
		t.Fatal("warm claim did not reach probe")
	}
	if _, err := eng.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		setNewSessionLease(cur, "foreign-caller", "", time.Hour, time.Now())
		return true
	}); err != nil {
		t.Fatal(err)
	}
	close(finishProbe)
	result := <-done
	if result.claimed || result.err != nil {
		t.Fatalf("stale probe claimed a foreign warm session: %+v", result)
	}
	if current, _ := eng.GetSession(ctx, sess.ID); current.LeaseHolder != "foreign-caller" || !current.WarmPoolHeld {
		t.Fatalf("foreign reservation was overwritten: %+v", current)
	}
}

func TestWarmReleaseRunsInternalWorkerCleanupWhileDraining(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	eng, st := newLifecycleFixture(t)
	eng.opts.DemoMode = false
	acc, err := st.GetAccount(ctx, "lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	eng.pool = newMockColabPool(acc)
	workerCleanup := make(chan string, 1)
	resume := make(chan struct{})
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasSuffix(req.URL.Path, "/channels") {
			_, _ = w.Write([]byte(`{"id":"kern","execution_state":"idle"}`))
			return
		}
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var msg jupyterWireMsg
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			switch asString(msg.Header["msg_type"]) {
			case "kernel_info_request":
				_ = conn.WriteJSON(jupyterWireMsg{Channel: "shell", Header: map[string]any{"msg_type": "kernel_info_reply"}, ParentHeader: msg.Header, Content: map[string]any{"status": "ok"}})
			case "execute_request":
				code := asString(msg.Content["code"])
				if strings.Contains(code, "query-compute-apps") {
					workerCleanup <- code
					select {
					case <-resume:
					case <-ctx.Done():
						return
					}
				}
				_ = conn.WriteJSON(jupyterWireMsg{Channel: "iopub", Header: map[string]any{"msg_type": "status"}, ParentHeader: msg.Header, Content: map[string]any{"execution_state": "idle"}})
				_ = conn.WriteJSON(jupyterWireMsg{Channel: "shell", Header: map[string]any{"msg_type": "execute_reply"}, ParentHeader: msg.Header, Content: map[string]any{"status": "ok"}})
			}
		}
	}))
	defer srv.Close()
	sess := &models.RuntimeSession{ID: "sess_drain_exec", AccountID: acc.ID, Provider: models.ProviderColab, Endpoint: "test-colab", Accelerator: models.AcceleratorA100,
		Status: models.SessionIdle, Worker: &models.WorkerLiveness{PID: 4242, Alive: true}, KernelID: "kern", ProxyURL: srv.URL, ProxyToken: "token", CreatedAt: time.Now()}
	if err := st.SaveSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := eng.ReleaseSessionLease(ctx, sess.ID, "", true, 0)
		done <- err
	}()
	select {
	case code := <-workerCleanup:
		if !strings.Contains(code, "{4242}") {
			t.Errorf("cleanup targeted unexpected worker: %s", code)
		}
	case err := <-done:
		t.Fatalf("release ended before draining cleanup ran: %v", err)
	case <-ctx.Done():
		t.Fatal("internal worker cleanup never ran")
	}
	eng.SweepKeepaliveAndZombiesOnce(ctx, true)
	if current, _ := eng.GetSession(ctx, sess.ID); current.Status != models.SessionDraining {
		t.Errorf("watchdog interrupted blocked internal cleanup: %s", current.Status)
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if current, _ := eng.GetSession(ctx, sess.ID); current.Status != models.SessionIdle || !current.WarmPoolHeld {
		t.Fatalf("sanitized session was not parked: %+v", current)
	}
}

func TestWarmReleaseReportsDestructionFailureAfterSanitizationFails(t *testing.T) {
	ctx := context.Background()
	eng, st := newLifecycleFixture(t)
	backend := newMockColabBackend(t)
	eng.opts.DemoMode = false
	eng.opts.TunnelBaseURL = backend.server.URL
	acc, err := st.GetAccount(ctx, "lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	eng.pool = newMockColabPool(acc)
	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{Accelerator: models.AcceleratorA100})
	if err != nil {
		t.Fatal(err)
	}
	backend.kernelAlive.Store(false)
	backend.failUnassign.Store(true)
	if released, err := eng.ReleaseSessionLease(ctx, sess.ID, "", true, 0); err == nil || released != nil || !strings.Contains(err.Error(), "unassign") {
		t.Fatalf("failed sanitize + destroy reported a successful release: %+v %v", released, err)
	}
	if current, _ := eng.GetSession(ctx, sess.ID); current.Status != models.SessionDraining || current.WarmPoolHeld {
		t.Fatalf("failed remote destruction lost retry state: %+v", current)
	}
}
