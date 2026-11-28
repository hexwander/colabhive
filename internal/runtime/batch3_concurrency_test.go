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
	"github.com/colabhive/colabhive/internal/router"
)

func TestConcurrentAcquireSessionLease_OnlyOneSucceeds(t *testing.T) {
	st := newTestStore()
	eng := NewConcreteEngine(st, nil, nil, &testHub{}, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer eng.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	sess := &models.RuntimeSession{
		ID:          "sess_race_lease",
		Name:        "race-lease",
		AccountID:   "acc_1",
		Accelerator: models.AcceleratorA100,
		Status:      models.SessionIdle,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := st.SaveSession(ctx, sess); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	holders := []string{"agent-alpha", "agent-beta"}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errs[idx] = eng.AcquireOrRenewSessionLease(ctx, sess.ID, holders[idx], "train", 30*time.Minute, false)
		}(i)
	}
	close(start)
	wg.Wait()

	successes := 0
	lockedErrs := 0
	for _, err := range errs {
		if err == nil {
			successes++
		} else {
			var le *SessionLockedError
			if errors.As(err, &le) {
				lockedErrs++
			} else {
				t.Fatalf("unexpected error: %v", err)
			}
		}
	}
	if successes != 1 || lockedErrs != 1 {
		t.Fatalf("expected exactly 1 success and 1 SessionLockedError, got successes=%d lockedErrs=%d (errs=%v)", successes, lockedErrs, errs)
	}
}

func TestReclaimConditionalDoesNotKillRenewedOrBusySession(t *testing.T) {
	st := newTestStore()
	eng := NewConcreteEngine(st, nil, nil, &testHub{}, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer eng.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	expiredAt := now.Add(-2 * time.Minute)
	sess := &models.RuntimeSession{
		ID:             "sess_cond_reclaim",
		Name:           "cond-reclaim",
		AccountID:      "acc_1",
		Accelerator:    models.AcceleratorT4,
		Status:         models.SessionIdle,
		LeaseID:        "lease_old",
		LeaseHolder:    "agent-a",
		LeaseExpiresAt: &expiredAt,
		CreatedAt:      now.Add(-10 * time.Minute),
		UpdatedAt:      now,
	}
	if err := st.SaveSession(ctx, sess); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	// Owner renews the lease BEFORE watchdog runs ReclaimIdleOrExpiredLeaseConditional with stale lease_old!
	renewed, err := eng.AcquireOrRenewSessionLease(ctx, sess.ID, "agent-a", "still-working", 30*time.Minute, false)
	if err != nil {
		t.Fatalf("renew failed: %v", err)
	}

	_, reclaimed, err := eng.ReclaimIdleOrExpiredLeaseConditional(ctx, sess.ID, "lease_old", true, 0)
	if err != nil {
		t.Fatalf("unexpected reclaim err: %v", err)
	}
	if reclaimed {
		t.Fatal("conditional reclaim must NOT kill a concurrently renewed session")
	}

	after, err := eng.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if after.Status != models.SessionIdle || after.LeaseHolder != renewed.LeaseHolder {
		t.Fatalf("session state corrupted after rejected reclaim: %+v", after)
	}
}

func TestExecuteCodeRejectsDrainingSession(t *testing.T) {
	st := newTestStore()
	eng := NewConcreteEngine(st, nil, nil, &testHub{}, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer eng.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	sess := &models.RuntimeSession{
		ID:          "sess_draining",
		Name:        "draining",
		AccountID:   "acc_1",
		Accelerator: models.AcceleratorT4,
		Status:      models.SessionDraining,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := st.SaveSession(ctx, sess); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	_, err := eng.ExecuteCode(ctx, models.KernelExecRequest{
		SessionID: sess.ID,
		Code:      "print(1)",
	})
	if err == nil {
		t.Fatal("expected ExecuteCode to reject a DRAINING session")
	}
}

func TestDeleteExperimentBlockedWhileProvisioning(t *testing.T) {
	st := newTestStore()
	eng := NewConcreteEngine(st, nil, nil, &testHub{}, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer eng.Close()

	ctx := context.Background()
	exp := &models.Experiment{
		ID:            "exp_prov_guard",
		Status:        models.ExperimentProvisioning,
		NumShards:     2,
		RunningShards: 0,
		Shards:        []models.ExperimentShard{{ShardID: 0, Status: "PROVISIONING"}},
	}
	if err := st.SaveExperiment(ctx, exp); err != nil {
		t.Fatalf("SaveExperiment: %v", err)
	}
	if err := eng.DeleteExperiment(ctx, exp.ID); err == nil {
		t.Fatal("expected DeleteExperiment to refuse deleting a PROVISIONING experiment")
	}
}

func TestGrabQueuePermanentErrorSelectorAndIdempotencyConflict(t *testing.T) {
	// Concurrency full must be retriable (NOT permanent).
	if isPermanentGrabError(router.ErrAPIKeyConcurrencyFull) {
		t.Fatal("ErrAPIKeyConcurrencyFull must NOT be treated as a permanent grab error")
	}
	if !isPermanentGrabError(router.ErrAPIKeyBudgetExceeded) {
		t.Fatal("ErrAPIKeyBudgetExceeded should remain permanent")
	}

	// Selector must recognize provider:colab and all.
	colabAcc := &models.Account{ID: "a1", Provider: models.ProviderColab}
	sshAcc := &models.Account{ID: "a2", Provider: models.ProviderSSH}
	if !accountMatchesGrabSelector(colabAcc, "provider:colab") || accountMatchesGrabSelector(sshAcc, "provider:colab") {
		t.Fatal("provider:colab selector mismatch")
	}
	if !accountMatchesGrabSelector(colabAcc, "all") || !accountMatchesGrabSelector(sshAcc, "all") {
		t.Fatal("all selector must match all accounts")
	}

	st := newTestStore()
	eng := NewConcreteEngine(st, nil, nil, &testHub{}, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer eng.Close()

	// Submit ticket with explicit idempotency_key -> identical retry deduplicates, mismatched GPU conflicts!
	t1, dedup1, err := eng.SubmitGPUGrab(context.Background(), models.GPUGrabRequest{
		Accelerator:    models.AcceleratorA100,
		IdempotencyKey: "idem-key-1",
		MaxWaitMin:     10,
	})
	if err != nil || dedup1 || t1 == nil {
		t.Fatalf("first SubmitGPUGrab failed: t=%v dedup=%v err=%v", t1, dedup1, err)
	}
	t2, dedup2, err := eng.SubmitGPUGrab(context.Background(), models.GPUGrabRequest{
		Accelerator:    models.AcceleratorA100,
		IdempotencyKey: "idem-key-1",
		MaxWaitMin:     10,
	})
	if err != nil || !dedup2 || t2.ID != t1.ID {
		t.Fatalf("identical retry should deduplicate: t2=%v dedup=%v err=%v", t2, dedup2, err)
	}
	if _, _, err := eng.SubmitGPUGrab(context.Background(), models.GPUGrabRequest{
		Accelerator:    models.AcceleratorH100,
		IdempotencyKey: "idem-key-1",
		MaxWaitMin:     10,
	}); err == nil {
		t.Fatal("expected idempotency_key conflict when parameters differ")
	}
}

func TestLegacyProviderForceDestroyDoesNotHitColab(t *testing.T) {
	st := newTestStore()
	eng := NewConcreteEngine(st, nil, nil, &testHub{}, Options{DisableBackgroundLoops: true})
	defer eng.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	sess := &models.RuntimeSession{
		ID:          "sess_legacy_rp",
		Name:        "legacy-runpod",
		AccountID:   "acc_legacy_rp",
		Provider:    models.ProviderType("runpod"),
		Endpoint:    "pod_legacy_123",
		Accelerator: models.AcceleratorA100,
		Status:      models.SessionIdle,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := st.SaveSession(ctx, sess); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	if err := eng.ForceDestroySession(ctx, sess.ID); err != nil {
		t.Fatalf("ForceDestroySession on legacy runpod session failed: %v", err)
	}
	after, err := eng.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if after.Status != models.SessionStopped || !strings.Contains(strings.ToLower(after.StatusMessage), "legacy") {
		t.Fatalf("expected legacy stopped status, got status=%s msg=%q", after.Status, after.StatusMessage)
	}
}

func TestFetchAccountAssignmentsRejectsEmptyOrMissingKey(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	eng := NewConcreteEngine(newTestStore(), nil, nil, &testHub{}, Options{
		TunnelBaseURL:          srv.URL,
		DisableBackgroundLoops: true,
	})
	defer eng.Close()

	body = ""
	if _, err := eng.fetchAccountAssignments(context.Background(), srv.Client(), "tok"); err == nil {
		t.Fatal("empty HTTP 200 body must return an error instead of empty assignment list")
	}
	body = `{"error":"temporary upstream glitch"}`
	if _, err := eng.fetchAccountAssignments(context.Background(), srv.Client(), "tok"); err == nil {
		t.Fatal("JSON object missing 'assignments' field must return an error")
	}
	body = `)]}'` + "\n" + `{"assignments":[]}`
	list, err := eng.fetchAccountAssignments(context.Background(), srv.Client(), "tok")
	if err != nil || len(list) != 0 {
		t.Fatalf("explicit empty assignments array must succeed: list=%v err=%v", list, err)
	}
}
