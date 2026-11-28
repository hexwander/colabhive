package router

import (
	"context"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/store"
)

func TestFreeFirstHybridPaidAccountStillSelectedForStrictH100(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	acc := &models.Account{
		ID:               "acc_hybrid_ultra",
		Email:            "hybrid@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierProPlus,
		Health:           models.HealthHealthy,
		Enabled:          true,
		PaidCUBalance:    500,
		MaxConcurrentVMs: 5,
		FreeQuota: &models.FreeQuotaInfo{
			RemainingMilliCCU: 1000,
		},
		GPUEntitlements: map[models.AcceleratorType]models.GPUEntitlement{
			models.AcceleratorH100: {Status: models.EntitlementAvailable},
			models.AcceleratorT4:   {Status: models.EntitlementAvailable},
		},
	}
	if err := st.SaveAccount(ctx, acc); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}

	rtr := NewService(st, nil, nil)
	chosen, tier, err := rtr.SelectAccountAndTier(ctx, models.SessionAllocRequest{
		Accelerator:  models.AcceleratorH100,
		Strategy:     models.StrategyFreeFirst,
		AutoFallback: false,
	})
	if err != nil {
		t.Fatalf("hybrid paid+free account must still be selected for strict H100 under free-first: %v", err)
	}
	if chosen == nil || chosen.ID != acc.ID || tier != models.AcceleratorH100 {
		t.Fatalf("unexpected selection: acc=%v tier=%s", chosen, tier)
	}
}

func TestStickyReuseNotEvictedByMaxConcurrency(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	acc := &models.Account{
		ID:                "acc_free_full",
		Email:             "freefull@example.com",
		Provider:          models.ProviderColab,
		SubscriptionTier:  models.TierFree,
		Health:            models.HealthMaxConcurrency,
		Enabled:           true,
		MaxConcurrentVMs:  1,
		ActiveAssignments: 1,
	}
	if err := st.SaveAccount(ctx, acc); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}

	sess := &models.RuntimeSession{
		ID:           "sess_sticky_1",
		Name:         "sticky-t4",
		AccountID:    acc.ID,
		AccountEmail: acc.Email,
		Accelerator:  models.AcceleratorT4,
		Status:       models.SessionIdle,
		StickyKey:    "my-sticky",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := st.SaveSession(ctx, sess); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	rtr := NewService(st, nil, nil)
	if err := rtr.BindStickySession(ctx, models.RouteBinding{
		StickyKey:    "my-sticky",
		SessionID:    sess.ID,
		SessionName:  sess.Name,
		AccountID:    acc.ID,
		AccountEmail: acc.Email,
		Accelerator:  models.AcceleratorT4,
	}); err != nil {
		t.Fatalf("BindStickySession: %v", err)
	}

	reused, ok := rtr.ResolveStickySession(ctx, "my-sticky")
	if !ok || reused == nil || reused.ID != sess.ID {
		t.Fatalf("expected healthy sticky session on MAX_CONCURRENCY account to be reused, got ok=%v sess=%v", ok, reused)
	}
}
