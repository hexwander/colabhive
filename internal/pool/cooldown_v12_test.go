package pool_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/pool"
)

func TestPoolCooldownCapsAndManualRefreshRecoveryV12(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	var assignmentsResp atomic.Int32
	assignmentsResp.Store(1)
	var failUpstream503 atomic.Bool

	tunSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failUpstream503.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"backend temporarily overloaded"}`))
			return
		}
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(")]}'\n" + `{
				"currentBalance": 950.0,
				"consumptionRateHourly": 9.66,
				"assignmentsCount": ` + string(rune('0'+assignmentsResp.Load())) + `,
				"eligibleGpus": ["G4", "A100", "L4", "T4"]
			}`))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer tunSrv.Close()

	_, svc, _ := setupTestPool(t, func(c *pool.Config) {
		c.ColabTunnelDomain = tunSrv.URL
		c.ColabGAPIDomain = tunSrv.URL
		c.ColabPublicDomain = tunSrv.URL
		c.NowFunc = func() time.Time { return now }
	})

	acc, err := svc.SeedAccountCredentials(ctx, &models.Account{
		ID:               "acc_ultra_cooldown_v12",
		Email:            "ultra-v12@colabhive.dev",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		MaxConcurrentVMs: 5,
		PaidCUBalance:    950,
		Health:           models.HealthHealthy,
		Enabled:          true,
		CreatedAt:        now,
	}, "1//0refresh_v12", "ya29.access_v12", 2*time.Hour)
	if err != nil {
		t.Fatalf("SeedAccountCredentials: %v", err)
	}

	// 1. Transient 503 GPU entitlement cooldown MUST be capped at <= 90s (even when caller passes 20m)!
	if err := svc.MarkGPUEntitlement(ctx, acc.ID, models.AcceleratorG4, models.EntitlementCooldown, "HTTP 503 capacity", 20*time.Minute); err != nil {
		t.Fatalf("MarkGPUEntitlement(503): %v", err)
	}
	loaded, err := svc.GetAccount(ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	g4Ent := loaded.GPUEntitlements[models.AcceleratorG4]
	if g4Ent.Status != models.EntitlementCooldown || g4Ent.CooldownUntil == nil {
		t.Fatalf("expected G4 EntitlementCooldown with CooldownUntil, got %+v", g4Ent)
	}
	g4Dur := g4Ent.CooldownUntil.Sub(now)
	if g4Dur <= 0 || g4Dur > pool.MaxTransientGPUCooldown {
		t.Fatalf("expected transient 503 GPU cooldown <= %s, got %s", pool.MaxTransientGPUCooldown, g4Dur)
	}
	if ok, _ := svc.CanScheduleAccount(loaded, models.AcceleratorG4); ok {
		t.Fatal("expected G4 blocked during active 90s cooldown")
	}
	if ok, reason := svc.CanScheduleAccount(loaded, models.AcceleratorA100); !ok {
		t.Fatalf("expected A100 still schedulable while only G4 is in 503 cooldown, got false (%s)", reason)
	}

	// Advance 91 seconds -> G4 automatically recovers without waiting 15-30m!
	now = now.Add(91 * time.Second)
	if ok, reason := svc.CanScheduleAccount(loaded, models.AcceleratorG4); !ok {
		t.Fatalf("expected G4 recovered after 91s, got false (%s)", reason)
	}

	// Shorter explicit duration (30s) is respected without extending to 90s.
	if err := svc.MarkGPUEntitlement(ctx, acc.ID, models.AcceleratorG4, models.EntitlementCooldown, "HTTP 503 blip", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	shortLoaded, _ := svc.GetAccount(ctx, acc.ID)
	if got := shortLoaded.GPUEntitlements[models.AcceleratorG4].CooldownUntil.Sub(now); got != 30*time.Second {
		t.Fatalf("expected shorter 30s cooldown preserved, got %s", got)
	}

	// 2. HTTP 412 MAX_CONCURRENCY account cooldown MUST be capped at <= 2m (even when caller passes 10m)!
	if err := svc.MarkAccountHealth(ctx, acc.ID, models.HealthMaxConcurrency, "HTTP 412 TooManyAssignments", 10*time.Minute); err != nil {
		t.Fatalf("MarkAccountHealth(412): %v", err)
	}
	after412, _ := svc.GetAccount(ctx, acc.ID)
	if after412.Health != models.HealthMaxConcurrency || after412.CooldownUntil == nil {
		t.Fatalf("expected HealthMaxConcurrency with CooldownUntil, got health=%s until=%v", after412.Health, after412.CooldownUntil)
	}
	concDur := after412.CooldownUntil.Sub(now)
	if concDur <= 0 || concDur > pool.MaxConcurrencyCooldown {
		t.Fatalf("expected MAX_CONCURRENCY cooldown <= %s, got %s", pool.MaxConcurrencyCooldown, concDur)
	}
	if ok, _ := svc.CanScheduleAccount(after412, models.AcceleratorA100); ok {
		t.Fatal("expected account blocked during active 2m MAX_CONCURRENCY cooldown")
	}

	// Advance 2m01s -> MAX_CONCURRENCY cooldown expires automatically!
	now = now.Add(2*time.Minute + time.Second)
	after2m, _ := svc.GetAccount(ctx, acc.ID)
	if after2m.Health == models.HealthMaxConcurrency || after2m.CooldownUntil != nil {
		t.Fatalf("expected 2m MAX_CONCURRENCY cooldown expired, got health=%s until=%v", after2m.Health, after2m.CooldownUntil)
	}
	if ok, reason := svc.CanScheduleAccount(after2m, models.AcceleratorG4); !ok {
		t.Fatalf("expected G4 schedulable after 2m cooldown expiry, got false (%s)", reason)
	}

	// MarkAccountHealth(HealthMaxConcurrency, 0) MUST also bound CooldownUntil to MaxConcurrencyCooldown (2m), never nil/unbounded!
	if err := svc.MarkAccountHealth(ctx, acc.ID, models.HealthMaxConcurrency, "HTTP 412 zero dur", 0); err != nil {
		t.Fatalf("MarkAccountHealth(412, 0): %v", err)
	}
	after412Zero, _ := svc.GetAccount(ctx, acc.ID)
	if after412Zero.CooldownUntil == nil || after412Zero.CooldownUntil.Sub(now) != pool.MaxConcurrencyCooldown {
		t.Fatalf("expected HealthMaxConcurrency with cooldown=0 bounded to %s, got until=%v", pool.MaxConcurrencyCooldown, after412Zero.CooldownUntil)
	}

	// 3. RefreshAccountQuota / RefreshAllQuotas lifts stale HTTP 412 MAX_CONCURRENCY when
	//    ActiveAssignments < MaxConcurrentVMs, while PRESERVING active unexpired 503 stockout
	//    cooldowns and HTTP 400 TIER_RESTRICTED so routine balance polling never defeats /assign backoff!
	if err := svc.MarkGPUEntitlement(ctx, acc.ID, models.AcceleratorG4, models.EntitlementCooldown, "HTTP 503 active", 90*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := svc.MarkGPUEntitlement(ctx, acc.ID, models.AcceleratorH100, models.EntitlementTierRestricted, "HTTP 400 tier", 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := svc.MarkAccountHealth(ctx, acc.ID, models.HealthMaxConcurrency, "HTTP 412", 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	assignmentsResp.Store(1) // 1 < MaxConcurrentVMs (5)

	refreshed, err := svc.RefreshAccountQuota(ctx, acc.ID)
	if err != nil {
		t.Fatalf("RefreshAccountQuota: %v", err)
	}
	if refreshed.Health != models.HealthActiveWorking || refreshed.CooldownUntil != nil {
		t.Fatalf("expected RefreshAccountQuota to lift MAX_CONCURRENCY (1/5) -> ACTIVE_WORKING, got health=%s until=%v", refreshed.Health, refreshed.CooldownUntil)
	}
	if ent := refreshed.GPUEntitlements[models.AcceleratorG4]; ent.Status != models.EntitlementCooldown || ent.CooldownUntil == nil {
		t.Fatalf("expected RefreshAccountQuota to preserve active unexpired 503 G4 cooldown, got %+v", ent)
	}
	if ent := refreshed.GPUEntitlements[models.AcceleratorH100]; ent.Status != models.EntitlementTierRestricted {
		t.Fatalf("expected HTTP 400 TIER_RESTRICTED preserved across refresh, got %+v", ent)
	}
	if ok, reason := svc.CanScheduleAccount(refreshed, models.AcceleratorA100); !ok {
		t.Fatalf("expected non-cooling A100 immediately schedulable after MAX_CONCURRENCY lifted, got false (%s)", reason)
	}

	// 4. RefreshAllQuotas lifts 412 when slots are free while preserving active unexpired 503 cooldowns!
	_ = svc.MarkGPUEntitlement(ctx, acc.ID, models.AcceleratorA100, models.EntitlementCooldown, "HTTP 503", 90*time.Second)
	_ = svc.MarkAccountHealth(ctx, acc.ID, models.HealthMaxConcurrency, "HTTP 412", 2*time.Minute)
	if _, err := svc.RefreshAllQuotas(ctx); err != nil {
		t.Fatalf("RefreshAllQuotas: %v", err)
	}
	afterAll, _ := svc.GetAccount(ctx, acc.ID)
	if afterAll.Health == models.HealthMaxConcurrency || afterAll.GPUEntitlements[models.AcceleratorA100].Status != models.EntitlementCooldown {
		t.Fatalf("expected RefreshAllQuotas to lift 412 while preserving active 503 cooldown, got health=%s a100=%+v", afterAll.Health, afterAll.GPUEntitlements[models.AcceleratorA100])
	}

	// 5. Failed manual Refresh Balances (upstream 503) MUST NEVER poison a healthy account!
	failUpstream503.Store(true)
	if _, err := svc.RefreshAccountQuota(ctx, acc.ID); err == nil {
		t.Fatal("expected error when upstream ccu-info returns 503")
	}
	afterFailedRefresh, _ := svc.GetAccount(ctx, acc.ID)
	if afterFailedRefresh.Health != models.HealthActiveWorking {
		t.Fatalf("failed RefreshAccountQuota poisoned account health to %s (%s)", afterFailedRefresh.Health, afterFailedRefresh.HealthReason)
	}
	failUpstream503.Store(false)

	// 6. ResetTransientCooldowns clears transient 503/412/429 markers while preserving HTTP 400 TIER_RESTRICTED.
	_ = svc.MarkGPUEntitlement(ctx, acc.ID, models.AcceleratorG4, models.EntitlementCooldown, "HTTP 503", 90*time.Second)
	_ = svc.MarkAccountHealth(ctx, acc.ID, models.HealthMaxConcurrency, "HTTP 412", 2*time.Minute)
	resetAcc, err := svc.ResetTransientCooldowns(ctx, acc.ID)
	if err != nil {
		t.Fatalf("ResetTransientCooldowns: %v", err)
	}
	if resetAcc.Health == models.HealthMaxConcurrency || resetAcc.CooldownUntil != nil {
		t.Fatalf("expected ResetTransientCooldowns to clear MAX_CONCURRENCY, got health=%s until=%v", resetAcc.Health, resetAcc.CooldownUntil)
	}
	if ent := resetAcc.GPUEntitlements[models.AcceleratorG4]; ent.Status != models.EntitlementAvailable || ent.CooldownUntil != nil {
		t.Fatalf("expected ResetTransientCooldowns to clear G4 COOLDOWN, got %+v", ent)
	}
	if ent := resetAcc.GPUEntitlements[models.AcceleratorH100]; ent.Status != models.EntitlementTierRestricted {
		t.Fatalf("expected ResetTransientCooldowns to preserve H100 TIER_RESTRICTED, got %+v", ent)
	}

	// 7. Unified tier MaxConcurrentVMs defaults + persistent manual override + reset to default (0).
	legacyUltra, err := svc.SeedAccountCredentials(ctx, &models.Account{
		ID:               "acc_ultra_legacy_2",
		Email:            "ultra-legacy2@colabhive.dev",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		MaxConcurrentVMs: 2, // Legacy OAuth hardcoded 2 (not manually customized)
		PaidCUBalance:    2200,
		Health:           models.HealthHealthy,
		Enabled:          true,
		CreatedAt:        now,
	}, "1//0refresh_leg2", "ya29.access_leg2", 2*time.Hour)
	if err != nil {
		t.Fatalf("SeedAccountCredentials legacyUltra: %v", err)
	}
	if legacyUltra.MaxConcurrentVMs != 5 || legacyUltra.CustomMaxConcurrentVMs {
		t.Fatalf("expected non-custom AI_ULTRA account unified to default 5, got max=%d custom=%v", legacyUltra.MaxConcurrentVMs, legacyUltra.CustomMaxConcurrentVMs)
	}

	manualTwo := 2
	patched2, err := svc.UpdateAccount(ctx, legacyUltra.ID, models.AccountPatch{MaxConcurrentVMs: &manualTwo})
	if err != nil || patched2.MaxConcurrentVMs != 2 || !patched2.CustomMaxConcurrentVMs {
		t.Fatalf("expected manual override to 2 (custom=true), got %+v err=%v", patched2, err)
	}
	afterRefresh, err := svc.RefreshAccountQuota(ctx, legacyUltra.ID)
	if err != nil || afterRefresh.MaxConcurrentVMs != 2 || !afterRefresh.CustomMaxConcurrentVMs {
		t.Fatalf("expected manual MaxConcurrentVMs=2 preserved across refresh, got max=%d custom=%v err=%v", afterRefresh.MaxConcurrentVMs, afterRefresh.CustomMaxConcurrentVMs, err)
	}

	resetZero := 0
	resetAcc2, err := svc.UpdateAccount(ctx, legacyUltra.ID, models.AccountPatch{MaxConcurrentVMs: &resetZero})
	if err != nil || resetAcc2.MaxConcurrentVMs != 5 || resetAcc2.CustomMaxConcurrentVMs {
		t.Fatalf("expected reset to unified tier default 5 (custom=false), got %+v err=%v", resetAcc2, err)
	}
}
