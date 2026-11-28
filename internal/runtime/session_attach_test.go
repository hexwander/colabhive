package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

func TestAttachAndDetachExistingSession(t *testing.T) {
	ctx := context.Background()
	st := newWarmPoolTestStore()
	acc := &models.Account{
		ID:               "acc_attach_1",
		Email:            "attach@example.com",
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
	eng := NewConcreteEngine(st, nil, rtr, nil, Options{DemoMode: true, DisableBackgroundLoops: true})
	defer func() { _ = eng.Close() }()

	// 1. Manually grabbed scarce A100 held for workbench-ui in warm pool MUST be attachable by App Store!
	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "manual-grab-a100",
		Accelerator: models.AcceleratorA100,
		CallerName:  "workbench-ui",
	})
	if err != nil {
		t.Fatalf("CreateSession(A100): %v", err)
	}
	holdUntil := time.Now().UTC().Add(20 * time.Minute)
	_, err = eng.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		cur.WarmPoolHeld = true
		cur.WarmPoolUntil = &holdUntil
		cur.LeaseHolder = "workbench-ui"
		cur.LeaseState = models.LeaseStateLocked
		cur.Status = models.SessionIdle
		return true
	})
	if err != nil {
		t.Fatalf("seed warm workbench-ui lease: %v", err)
	}

	attachment, err := eng.AttachExistingSession(
		ctx,
		sess.ID,
		"appstore:comfyui",
		"ComfyUI",
		180*time.Minute,
	)
	if err != nil {
		t.Fatalf("AttachExistingSession(workbench-ui -> appstore:comfyui) failed: %v", err)
	}
	if attachment.PriorLeaseHolder != "workbench-ui" || !attachment.PriorWarmPoolHeld {
		t.Fatalf("expected priorHolder=workbench-ui priorWarm=true, got %q %v", attachment.PriorLeaseHolder, attachment.PriorWarmPoolHeld)
	}
	attached := attachment.Session
	if attached.WarmPoolHeld {
		t.Fatal("expected WarmPoolHeld to be cleared after app attach so warm reaper never kills active app")
	}
	if attached.LeaseHolder != "appstore:comfyui" {
		t.Fatalf("expected LeaseHolder=appstore:comfyui, got %q", attached.LeaseHolder)
	}

	// 2. While locked by appstore:comfyui, a DIFFERENT app (or LLM gateway) MUST be rejected with SessionLockedError!
	_, err = eng.AttachExistingSession(ctx, sess.ID, "llmgw", "Qwen", 180*time.Minute)
	var lockErr *SessionLockedError
	if !errors.As(err, &lockErr) {
		t.Fatalf("expected SessionLockedError when second caller tries to steal attached session, got %v", err)
	}

	// 3. DetachExistingSession on bootstrap failure MUST preserve the live GPU and restore workbench-ui + warm protection!
	if err := eng.DetachExistingSession(ctx, sess.ID, *attachment); err != nil {
		t.Fatalf("DetachExistingSession failed: %v", err)
	}
	afterDetach, err := eng.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession after detach: %v", err)
	}
	if afterDetach.Status == models.SessionStopped || afterDetach.Status == models.SessionLost {
		t.Fatalf("expected reused GPU session to stay alive after detach, got status=%s", afterDetach.Status)
	}
	if afterDetach.LeaseHolder != "workbench-ui" {
		t.Fatalf("expected LeaseHolder restored to workbench-ui, got %q", afterDetach.LeaseHolder)
	}

	// 4. An active external AI agent session (e.g. swarm-hunter-w15) MUST NEVER be hijackable!
	agentSess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "agent-a100",
		Accelerator: models.AcceleratorA100,
		LeaseHolder: "swarm-hunter-w15",
		LeaseTask:   "training",
	})
	if err != nil {
		t.Fatalf("CreateSession(agent): %v", err)
	}
	_, err = eng.AttachExistingSession(ctx, agentSess.ID, "appstore:comfyui", "ComfyUI", 180*time.Minute)
	if !errors.As(err, &lockErr) {
		t.Fatalf("expected SessionLockedError protecting external agent session, got %v", err)
	}
}
