package pool_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/pool"
)

// P1-1: Routine RefreshAccountQuota must preserve active unexpired 503 EntitlementCooldown and
// HTTP 429 HealthCooldownRateLimit instead of wiping them on every /ccu-info 200 poll!
func TestQuotaRefreshPreservesActive503And429Cooldowns(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0,"eligibleGpus":["A100","L4","T4"]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	_, svc, _ := setupTestPool(t, func(c *pool.Config) {
		c.ColabTunnelDomain = srv.URL
		c.ColabGAPIDomain = srv.URL
		c.ColabPublicDomain = srv.URL
		c.NowFunc = func() time.Time { return now }
	})

	acc, err := svc.SeedAccountCredentials(ctx, &models.Account{
		ID:               "acc_quota_cd",
		Email:            "quotacd@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		MaxConcurrentVMs: 5,
		PaidCUBalance:    500,
		Health:           models.HealthHealthy,
		Enabled:          true,
		CreatedAt:        now,
	}, "1//0refresh_qcd", "ya29.access_qcd", 2*time.Hour)
	if err != nil {
		t.Fatalf("SeedAccountCredentials: %v", err)
	}

	if err := svc.MarkAccountHealth(ctx, acc.ID, models.HealthCooldownRateLimit, "HTTP 429 rate limited", 4*time.Minute); err != nil {
		t.Fatalf("MarkAccountHealth(429): %v", err)
	}
	if err := svc.MarkGPUEntitlement(ctx, acc.ID, models.AcceleratorA100, models.EntitlementCooldown, "HTTP 503 transient capacity/backend error", 45*time.Second); err != nil {
		t.Fatalf("MarkGPUEntitlement(503): %v", err)
	}

	refreshed, err := svc.RefreshAccountQuota(ctx, acc.ID)
	if err != nil {
		t.Fatalf("RefreshAccountQuota: %v", err)
	}
	if refreshed.Health != models.HealthCooldownRateLimit || refreshed.CooldownUntil == nil || !refreshed.CooldownUntil.After(now) {
		t.Fatalf("P1-1 regression: quota refresh wiped active HTTP 429 rate-limit cooldown: health=%s cd=%v", refreshed.Health, refreshed.CooldownUntil)
	}
	entA100 := refreshed.GPUEntitlements[models.AcceleratorA100]
	if entA100.Status != models.EntitlementCooldown || entA100.CooldownUntil == nil || !entA100.CooldownUntil.After(now) {
		t.Fatalf("P1-1 regression: quota refresh wiped active 503 A100 cooldown: %+v", entA100)
	}
	entL4 := refreshed.GPUEntitlements[models.AcceleratorL4]
	if entL4.Status != models.EntitlementAvailable {
		t.Fatalf("expected non-cooling eligible L4 to be AVAILABLE, got %+v", entL4)
	}
}
