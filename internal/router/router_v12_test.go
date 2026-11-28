package router

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

func TestHybridRoutingColabFirstAndExternalFallback(t *testing.T) {
	ctx := context.Background()
	st := newMemStore()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	svc := NewServiceWithDirs(st, nil, &memHub{}, t.TempDir(), "", "", "linux")
	svc.NowFunc = func() time.Time { return now }

	expSoon := now.Add(3 * 24 * time.Hour)
	sshValidUntil := now.Add(5 * 24 * time.Hour)
	sshExpiredAt := now.Add(-1 * time.Hour)

	accounts := []*models.Account{
		// 1. Colab Free T4
		{
			ID:               "acc_colab_free",
			Email:            "free@colab.test",
			Provider:         models.ProviderColab,
			SubscriptionTier: models.TierFree,
			Health:           models.HealthQuotaLowFreeOnly,
			Enabled:          true,
			MaxConcurrentVMs: 1,
			FreeQuota:        &models.FreeQuotaInfo{RemainingMilliCCU: 8000, RemainingFreeCU: 8.0},
			GPUEntitlements: map[models.AcceleratorType]models.GPUEntitlement{
				models.AcceleratorA100: {Accelerator: models.AcceleratorA100, Status: models.EntitlementTierRestricted},
				models.AcceleratorT4:   {Accelerator: models.AcceleratorT4, Status: models.EntitlementAvailable},
			},
		},
		// 2. Colab Pro+ (A100 / G4)
		{
			ID:                     "acc_colab_pro",
			Email:                  "pro@colab.test",
			Provider:               models.ProviderColab,
			SubscriptionTier:       models.TierProPlus,
			Health:                 models.HealthHealthy,
			Enabled:                true,
			MaxConcurrentVMs:       2,
			PaidCUBalance:          150.0,
			SchedulableCU:          150.0,
			ExpiringSoonCU:         50.0,
			EarliestBatchExpiresAt: &expSoon,
		},
		// 3. SSH 8x A100 80GB node ($0.80/hr equivalent)
		{
			ID:               "acc_ssh_a100",
			Email:            "ssh://root@autodl.local:34567",
			Alias:            "AutoDL 8x A100",
			Provider:         models.ProviderSSH,
			Health:           models.HealthHealthy,
			Enabled:          true,
			MaxConcurrentVMs: 8,
			ProviderMeta: &models.ProviderAccountMeta{
				SSHHost:         "autodl.local",
				SSHPort:         34567,
				SSHUser:         "root",
				CostUSDPerHr:    0.80,
				Currency:        "USD",
				GPUCount:        8,
				FreeGPUCount:    6,
				RentalExpiresAt: &sshValidUntil,
				GPUSlots: []models.RemoteGPUSlot{
					{Index: 0, Name: "NVIDIA A100-SXM4-80GB", Tier: models.AcceleratorA100, VRAMTotalMB: 81920, Idle: true},
					{Index: 1, Name: "NVIDIA A100-SXM4-80GB", Tier: models.AcceleratorA100, VRAMTotalMB: 81920, Idle: true},
				},
			},
		},
		// 4. Expensive SSH RTX PRO 6000 96GB ($2.50/hr)
		{
			ID:               "acc_ssh_g4_expensive",
			Email:            "ssh://root@pro6000.local:22",
			Alias:            "Expensive PRO 6000",
			Provider:         models.ProviderSSH,
			Health:           models.HealthHealthy,
			Enabled:          true,
			MaxConcurrentVMs: 1,
			ProviderMeta: &models.ProviderAccountMeta{
				SSHHost:      "pro6000.local",
				SSHPort:      22,
				SSHUser:      "root",
				CostUSDPerHr: 2.50,
				Currency:     "USD",
				GPUCount:     1,
				FreeGPUCount: 1,
				GPUSlots: []models.RemoteGPUSlot{
					{Index: 0, Name: "NVIDIA RTX PRO 6000 Blackwell", Tier: models.AcceleratorG4, VRAMTotalMB: 98304, Idle: true},
				},
			},
		},
		// 5. Expired SSH node (must NEVER be scheduled)
		{
			ID:               "acc_ssh_expired",
			Email:            "ssh://root@expired.local:22",
			Provider:         models.ProviderSSH,
			Health:           models.HealthHealthy,
			Enabled:          true,
			MaxConcurrentVMs: 1,
			ProviderMeta: &models.ProviderAccountMeta{
				SSHHost:         "expired.local",
				SSHPort:         22,
				SSHUser:         "root",
				RentalExpiresAt: &sshExpiredAt,
				GPUSlots: []models.RemoteGPUSlot{
					{Index: 0, Name: "NVIDIA A100-SXM4-80GB", Tier: models.AcceleratorA100, VRAMTotalMB: 81920, Idle: true},
				},
			},
		},
		// 6. Legacy non-interactive provider row preserved in an older DB (must NEVER be scheduled)
		{
			ID:               "acc_legacy_cloud",
			Email:            "runpod://legacy",
			Provider:         models.ProviderType("runpod"),
			Health:           models.HealthHealthy,
			Enabled:          true,
			MaxConcurrentVMs: 4,
		},
	}

	for _, a := range accounts {
		if err := st.SaveAccount(ctx, a); err != nil {
			t.Fatalf("SaveAccount(%s): %v", a.ID, err)
		}
	}

	// 1. Default priority: Colab ALWAYS wins first (even when AllowExternalFallback=true)!
	acc, tier, err := svc.SelectAccountAndTier(ctx, models.SessionAllocRequest{
		Accelerator:           models.AcceleratorT4,
		Strategy:              models.StrategyFreeFirst,
		AllowExternalFallback: true,
	})
	if err != nil || acc.ID != "acc_colab_free" || tier != models.AcceleratorT4 {
		t.Fatalf("expected Colab Free T4 first, got (%v, %s, %v)", acc, tier, err)
	}

	accA100, _, err := svc.SelectAccountAndTier(ctx, models.SessionAllocRequest{
		Accelerator:           models.AcceleratorA100,
		Strategy:              models.StrategyWasteZero,
		AllowExternalFallback: true,
	})
	if err != nil || accA100.ID != "acc_colab_pro" {
		t.Fatalf("expected Colab Pro+ first on A100, got (%v, %v)", accA100, err)
	}

	// 2. When Colab accounts are excluded and AllowExternalFallback=false -> MUST fail closed!
	if _, _, err := svc.SelectAccountAndTier(ctx, models.SessionAllocRequest{
		Accelerator:           models.AcceleratorA100,
		ExcludedAccountIDs:    []string{"acc_colab_free", "acc_colab_pro"},
		AllowExternalFallback: false,
	}); !errors.Is(err, ErrNoEligibleAccount) {
		t.Fatalf("expected fail-closed ErrNoEligibleAccount without AllowExternalFallback, got %v", err)
	}

	// 3. When Colab is unavailable AND AllowExternalFallback=true -> bursts to idle SSH node within MaxPriceUSDHr!
	fb1, _, err := svc.SelectAccountAndTier(ctx, models.SessionAllocRequest{
		Accelerator:           models.AcceleratorA100,
		ExcludedAccountIDs:    []string{"acc_colab_free", "acc_colab_pro"},
		AllowExternalFallback: true,
		MaxPriceUSDHr:         1.50,
	})
	if err != nil || fb1.ID != "acc_ssh_a100" {
		t.Fatalf("expected fallback to pick idle SSH A100 ($0.80/hr <= $1.50), got (%v, %v)", fb1, err)
	}

	// With MaxPriceUSDHr=$0.50, $0.80/hr SSH node is skipped and legacy non-interactive row is ignored -> fails closed!
	if _, _, err := svc.SelectAccountAndTier(ctx, models.SessionAllocRequest{
		Accelerator:           models.AcceleratorA100,
		ExcludedAccountIDs:    []string{"acc_colab_free", "acc_colab_pro"},
		AllowExternalFallback: true,
		MaxPriceUSDHr:         0.50,
	}); !errors.Is(err, ErrNoEligibleAccount) {
		t.Fatalf("expected fail-closed ErrNoEligibleAccount when all SSH nodes exceed $0.50 cap, got %v", err)
	}

	// 4. Explicit req.Provider=ssh selects SSH even when Colab is healthy!
	expSSHProv, _, err := svc.SelectAccountAndTier(ctx, models.SessionAllocRequest{
		Accelerator: models.AcceleratorA100,
		Provider:    models.ProviderSSH,
	})
	if err != nil || expSSHProv.ID != "acc_ssh_a100" {
		t.Fatalf("expected explicit Provider=ssh to pick acc_ssh_a100, got (%v, %v)", expSSHProv, err)
	}

	// 5. Explicit AccountSelector targeting SSH node directly (with multi-GPU count & indices)
	expSSH, _, err := svc.SelectAccountAndTier(ctx, models.SessionAllocRequest{
		Accelerator:     models.AcceleratorA100,
		AccountSelector: "acc_ssh_a100",
		GPUCount:        2,
		GPUIndices:      []int{0, 1},
	})
	if err != nil || expSSH.ID != "acc_ssh_a100" {
		t.Fatalf("expected explicit AccountSelector=acc_ssh_a100 to succeed, got (%v, %v)", expSSH, err)
	}

	// 6. Expired SSH node & legacy non-interactive provider MUST be rejected even when explicitly targeted!
	if _, _, err := svc.SelectAccountAndTier(ctx, models.SessionAllocRequest{
		Accelerator:     models.AcceleratorA100,
		AccountSelector: "acc_ssh_expired",
	}); !errors.Is(err, ErrNoEligibleAccount) {
		t.Fatalf("expected expired SSH node rejected, got %v", err)
	}
	if _, _, err := svc.SelectAccountAndTier(ctx, models.SessionAllocRequest{
		Accelerator:     models.AcceleratorA100,
		AccountSelector: "acc_legacy_cloud",
	}); !errors.Is(err, ErrProviderNotInteractive) {
		t.Fatalf("expected legacy runpod account rejected with ErrProviderNotInteractive, got %v", err)
	}

	// 7. Fixed-rate $2.50/hr SSH node is rejected under $1.00/hr cap.
	if _, _, err := svc.SelectAccountAndTier(ctx, models.SessionAllocRequest{
		Accelerator:     models.AcceleratorG4,
		AccountSelector: "acc_ssh_g4_expensive",
		MaxPriceUSDHr:   1.00,
	}); !errors.Is(err, ErrNoEligibleAccount) {
		t.Fatalf("expected $2.50/hr SSH node rejected under $1.00/hr cap, got %v", err)
	}
}
