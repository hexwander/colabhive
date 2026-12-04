package pool

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/store"
)

type captureHub struct {
	mu     sync.Mutex
	events []models.WSEvent
}

func (h *captureHub) Publish(ev models.WSEvent) {
	h.mu.Lock()
	h.events = append(h.events, ev)
	h.mu.Unlock()
}

func (h *captureHub) Subscribe(_ context.Context) (<-chan models.WSEvent, func()) {
	ch := make(chan models.WSEvent)
	return ch, func() { close(ch) }
}

func (h *captureHub) ClientCount() int { return 0 }

func TestProxyAutoFailoverMarksDeadAndSwitchesToIdleHealthySpare(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "proxy_failover.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub := &captureHub{}
	svc := NewConcreteService(st, hub, Config{})

	// Seed 3 healthy proxies: prx_dead (bound to acc_1), prx_busy (bound to acc_2), prx_idle (free spare).
	for _, p := range []*models.ProxyConfig{
		{ID: "prx_dead", Name: "Webshare · US #1", Protocol: models.ProxySOCKS5, URL: "socks5://u:p@198.51.100.1:5001", Region: "US · San Jose", LatencyMs: 120, Healthy: true},
		{ID: "prx_busy", Name: "Webshare · DE #2", Protocol: models.ProxySOCKS5, URL: "socks5://u:p@198.51.100.2:5002", Region: "DE · Frankfurt", LatencyMs: 80, Healthy: true},
		{ID: "prx_idle", Name: "Webshare · FR #3", Protocol: models.ProxySOCKS5, URL: "socks5://u:p@198.51.100.3:5003", Region: "FR · Paris", LatencyMs: 140, Healthy: true},
	} {
		if err := st.SaveProxy(ctx, p); err != nil {
			t.Fatalf("SaveProxy %s: %v", p.ID, err)
		}
	}

	acc1 := &models.Account{
		ID:       "acc_1",
		Email:    "a1@example.com",
		Provider: models.ProviderColab,
		Enabled:  true,
		Health:   models.HealthProxyError,
		ProxyID:  "prx_dead",
	}
	acc2 := &models.Account{
		ID:       "acc_2",
		Email:    "a2@example.com",
		Provider: models.ProviderColab,
		Enabled:  true,
		Health:   models.HealthHealthy,
		ProxyID:  "prx_busy",
	}
	_ = st.SaveAccount(ctx, acc1)
	_ = st.SaveAccount(ctx, acc2)

	// 1. First failure does NOT trip auto-failover; a subsequent success resets the streak.
	if ev := svc.ReportProxyFailure(ctx, acc1.ID, "prx_dead", "socks5 EOF #1"); ev != nil {
		t.Fatalf("single transient failure must not trip failover yet, got %+v", ev)
	}
	svc.ReportProxySuccess("prx_dead")
	if ev := svc.ReportProxyFailure(ctx, acc1.ID, "prx_dead", "socks5 EOF after reset"); ev != nil {
		t.Fatalf("first failure after success reset must not trip failover, got %+v", ev)
	}

	// 2. Second consecutive failure trips failover: marks prx_dead unhealthy & switches acc_1 to idle prx_idle (not busy prx_busy!).
	ev := svc.ReportProxyFailure(ctx, acc1.ID, "prx_dead", "socks5 dial timeout #2")
	if ev == nil || !ev.Switched || ev.NewProxyID != "prx_idle" || ev.ConsecutiveFails != 2 {
		t.Fatalf("expected auto-switch to idle prx_idle on 2nd failure, got %+v", ev)
	}

	gotDead, _ := st.GetProxy(ctx, "prx_dead")
	if gotDead.Healthy || gotDead.LastError == "" {
		t.Fatalf("expected prx_dead marked Healthy=false with LastError, got %+v", gotDead)
	}
	gotAcc1, _ := st.GetAccount(ctx, acc1.ID)
	if gotAcc1.ProxyID != "prx_idle" || gotAcc1.Health != models.HealthHealthy {
		t.Fatalf("expected acc_1 rebound to prx_idle and restored HEALTHY, got proxy=%q health=%s", gotAcc1.ProxyID, gotAcc1.Health)
	}

	hub.mu.Lock()
	var sawFailoverEv bool
	for _, e := range hub.events {
		if e.Type == models.WSEventProxyFailover {
			sawFailoverEv = true
		}
	}
	hub.mu.Unlock()
	if !sawFailoverEv {
		t.Fatal("expected WSEventProxyFailover broadcast to EventHub")
	}

	// 3. When NO healthy spare proxy remains, 2 consecutive failures still mark dead and broadcast Switched=false!
	_ = st.SaveProxy(ctx, &models.ProxyConfig{ID: "prx_busy", Name: "Webshare · DE #2", Protocol: models.ProxySOCKS5, URL: "socks5://u:p@198.51.100.2:5002", Healthy: false})
	if ev1 := svc.ReportProxyFailure(ctx, acc1.ID, "prx_idle", "err1"); ev1 != nil {
		t.Fatalf("expected nil on 1st failure of prx_idle, got %+v", ev1)
	}
	evExhausted := svc.ReportProxyFailure(ctx, acc1.ID, "prx_idle", "err2")
	if evExhausted == nil || evExhausted.Switched {
		t.Fatalf("expected Switched=false alert when no healthy backup proxies remain, got %+v", evExhausted)
	}
	gotAcc1End, _ := st.GetAccount(ctx, acc1.ID)
	if gotAcc1End.Health != models.HealthProxyError {
		t.Fatalf("expected acc_1 marked HealthProxyError when all proxies exhausted, got %s", gotAcc1End.Health)
	}
}
