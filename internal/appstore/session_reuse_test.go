package appstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/appstore"
	"github.com/colabhive/colabhive/internal/events"
	"github.com/colabhive/colabhive/internal/models"
)

func TestAppStoreLaunchReusesExistingSessionWithoutAllocatingNewGPU(t *testing.T) {
	ctx := context.Background()
	acc := &models.Account{
		ID:               "acc_reuse_1",
		Email:            "reuse@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthHealthy,
		PaidCUBalance:    500,
		SchedulableCU:    500,
		MaxConcurrentVMs: 5,
	}
	rt := newMockRuntime([]*models.Account{acc})
	// Pre-seed a manually grabbed A100 session directly in the runtime
	preGrabbed := &models.RuntimeSession{
		ID:           "sess_pregrab_a100",
		Name:         "manual-a100-grab",
		AccountID:    acc.ID,
		AccountEmail: acc.Email,
		Provider:     models.ProviderColab,
		Accelerator:  models.AcceleratorA100,
		Status:       models.SessionIdle,
		WarmPoolHeld: true,
		LeaseHolder:  "workbench-ui",
		LeaseState:   models.LeaseStateLocked,
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	rt.sessions[preGrabbed.ID] = preGrabbed

	mgr := appstore.NewManager(nil, rt, nil, events.NewHub(), appstore.Config{
		DataDir:                t.TempDir(),
		DisableUserHomePlugins: true,
		DemoMode:               true,
	})
	defer mgr.Close()

	// Launch JupyterLab explicitly reusing `sess_pregrab_a100`
	inst, err := mgr.Launch(ctx, models.AppLaunchRequest{
		TemplateID:         "jupyterlab",
		SessionID:          preGrabbed.ID,
		PreferredLocalPort: 0,
	})
	if err != nil {
		t.Fatalf("Launch with existing SessionID failed: %v", err)
	}
	if inst.SessionID != preGrabbed.ID {
		t.Fatalf("expected app to bind %s, got %s", preGrabbed.ID, inst.SessionID)
	}
	if inst.AssignedGPU != models.AcceleratorA100 {
		t.Fatalf("expected app to adopt session GPU A100, got %s", inst.AssignedGPU)
	}
	if len(rt.createCalls) != 0 {
		t.Fatalf("expected 0 CreateSession calls when reusing existing session, got %d", len(rt.createCalls))
	}

	// Launching a SECOND app on the exact same already-bound SessionID MUST fail with ErrSessionAlreadyInUse!
	_, err2 := mgr.Launch(ctx, models.AppLaunchRequest{
		TemplateID:         "comfyui",
		SessionID:          preGrabbed.ID,
		PreferredLocalPort: 0,
	})
	if !errors.Is(err2, appstore.ErrSessionAlreadyInUse) {
		t.Fatalf("expected ErrSessionAlreadyInUse on duplicate attach, got %v", err2)
	}
}
