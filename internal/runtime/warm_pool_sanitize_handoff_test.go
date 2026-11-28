package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/colabhive/colabhive/internal/models"
)

func TestCleanWarmPoolGPUSweepsDetachedProcessesAndWaitsForVRAMReclaim(t *testing.T) {
	origInterval := warmPoolVRAMCheckInterval
	warmPoolVRAMCheckInterval = 1 * time.Millisecond
	defer func() { warmPoolVRAMCheckInterval = origInterval }()

	var (
		restarts      atomic.Int32
		resourcePolls atomic.Int32
		wsSweeps      atomic.Int32
		unassigns     atomic.Int32
		vramMiB       atomic.Int64
	)
	vramMiB.Store(9958) // Simulates a detached `nohup python` holding 9958 MiB even when sess.Worker == nil.

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/channels"):
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				var msg jupyterWireMsg
				if err := conn.ReadJSON(&msg); err != nil {
					return
				}
				if msg.Header["msg_type"] == "execute_request" {
					code, _ := msg.Content["code"].(string)
					if strings.Contains(code, "nvidia-smi") && strings.Contains(code, "SIGKILL") {
						wsSweeps.Add(1)
						// Detached nohup python killed -> VRAM drains to 128 MiB!
						vramMiB.Store(128)
					}
					_ = conn.WriteJSON(jupyterWireMsg{
						Channel:      "iopub",
						Header:       map[string]any{"msg_type": "status"},
						ParentHeader: msg.Header,
						Content:      map[string]any{"execution_state": "idle"},
					})
					_ = conn.WriteJSON(jupyterWireMsg{
						Channel:      "shell",
						Header:       map[string]any{"msg_type": "execute_reply"},
						ParentHeader: msg.Header,
						Content:      map[string]any{"status": "ok", "execution_count": 1},
					})
				}
			}
		case strings.HasPrefix(r.URL.Path, "/api/kernels/") && strings.HasSuffix(r.URL.Path, "/restart"):
			restarts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"kern-sweep-1","execution_state":"idle"}`))
		case r.URL.Path == "/api/colab/resources":
			resourcePolls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			used := vramMiB.Load() * 1024 * 1024
			_, _ = w.Write([]byte(fmt.Sprintf(`)]}'
{"gpus":[{"name":"NVIDIA A100-SXM4-80GB","memoryUsedBytes":%d,"memoryTotalBytes":85899345920}]}`, used)))
		case strings.HasPrefix(r.URL.Path, "/tun/m/unassign/"):
			unassigns.Add(1)
			_, _ = w.Write([]byte(")]}'\n{}"))
		default:
			_, _ = w.Write([]byte(`{"id":"kern-sweep-1","execution_state":"idle"}`))
		}
	}))
	defer srv.Close()

	acc := &models.Account{
		ID:               "acc_sweep_a100",
		Email:            "ultra-sweep@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthActiveWorking,
	}
	st := newWarmPoolTestStore()
	_ = st.SaveAccount(context.Background(), acc)
	pool := newMockColabPool(acc)
	rtr := newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: true, WarmPoolTTLMin: 20}, acc)
	eng := NewConcreteEngine(st, pool, rtr, &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          srv.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })

	now := warmPoolNow()
	exp := now.Add(30 * time.Minute)
	sess := &models.RuntimeSession{
		ID:            "sess_a100_nohup_release",
		Name:          "a100-nohup",
		AccountID:     acc.ID,
		AccountEmail:  acc.Email,
		Provider:      models.ProviderColab,
		Endpoint:      "gpu-a100-s-sweep",
		ProxyURL:      srv.URL,
		ProxyToken:    "tok-sweep",
		Accelerator:   models.AcceleratorA100,
		Status:        models.SessionIdle,
		KernelID:      "kern-sweep-1",
		LeaseID:       "lease_sweep_1",
		LeaseHolder:   "agent-a",
		LeaseExpiresAt: &exp,
		Worker:        nil, // Critical: nohup background job has no tracked sess.Worker!
		CreatedAt:     now.Add(-30 * time.Minute),
		UpdatedAt:     now,
	}
	if err := st.SaveSession(context.Background(), sess); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	res, err := eng.ReleaseSessionLease(context.Background(), sess.ID, "agent-a", false, 20*time.Minute)
	if err != nil {
		t.Fatalf("ReleaseSessionLease failed: %v", err)
	}
	if res.Action != "parked_warm" || !res.VRAMCleaned {
		t.Fatalf("expected scarce A100 to survive sanitization and enter warm pool, got action=%q vramCleaned=%v msg=%q", res.Action, res.VRAMCleaned, res.Message)
	}
	if restarts.Load() != 1 {
		t.Fatalf("expected 1 kernel restart, got %d", restarts.Load())
	}
	if wsSweeps.Load() != 1 {
		t.Fatalf("expected 1 fallback nvidia-smi stray-process sweep over WS kernel, got %d", wsSweeps.Load())
	}
	if unassigns.Load() != 0 {
		t.Fatalf("expected scarce A100 NOT to be destroyed, got %d unassign calls", unassigns.Load())
	}
	if resourcePolls.Load() < 4 {
		t.Fatalf("expected initial grace polls + post-sweep poll, got %d resource polls", resourcePolls.Load())
	}
}

func TestReleaseNonScarceL4HandsOffToQueuedTicketInsteadOfDestroying(t *testing.T) {
	origInterval := warmPoolVRAMCheckInterval
	warmPoolVRAMCheckInterval = 1 * time.Millisecond
	defer func() { warmPoolVRAMCheckInterval = origInterval }()

	backend := newMockColabBackend(t)
	acc := &models.Account{
		ID:               "acc_l4_handoff",
		Email:            "ultra-l4@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthActiveWorking,
	}
	st := newWarmPoolTestStore()
	_ = st.SaveAccount(context.Background(), acc)
	pool := newMockColabPool(acc)
	rtr := newMockWarmPoolRouter(models.RouterPolicy{WarmPoolScarceGPUs: false, WarmPoolTTLMin: 20}, acc)
	eng := NewConcreteEngine(st, pool, rtr, &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          backend.server.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })

	now := warmPoolNow()
	exp := now.Add(30 * time.Minute)
	l4Sess := &models.RuntimeSession{
		ID:             "sess_l4_handoff_1",
		Name:           "l4-worker-a",
		AccountID:      acc.ID,
		AccountEmail:   acc.Email,
		Provider:       models.ProviderColab,
		Endpoint:       "gpu-l4-s-handoff",
		ProxyURL:       backend.server.URL,
		ProxyToken:     "tok-l4",
		Accelerator:    models.AcceleratorL4,
		Status:         models.SessionIdle,
		KernelID:       "kern-warm-1",
		LeaseID:        "lease_l4_a",
		LeaseHolder:    "agent-a",
		LeaseExpiresAt: &exp,
		CreatedAt:      now.Add(-20 * time.Minute),
		UpdatedAt:      now,
	}
	if err := st.SaveSession(context.Background(), l4Sess); err != nil {
		t.Fatalf("SaveSession(l4Sess): %v", err)
	}

	// Enqueue a compatible QUEUED L4 ticket directly into the grab queue (without starting background poller).
	q := eng.ensureGrabQueue()
	ticketID := "grab_l4_waiting_1"
	q.mu.Lock()
	q.tickets[ticketID] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID:          ticketID,
			Name:        "pa_r2_l4_next",
			Accelerator: models.AcceleratorL4,
			Status:      models.GrabTicketQueued,
			Priority:    "high",
			LeaseHolder: "agent-b",
			CreatedAt:   now.Add(-1 * time.Minute),
			UpdatedAt:   now,
			ExpiresAt:   now.Add(20 * time.Minute),
		},
		req: models.GPUGrabRequest{
			Name:        "pa_r2_l4_next",
			Accelerator: models.AcceleratorL4,
			HoldWarmMin: 15,
			LeaseHolder: "agent-b",
			LeaseTask:   "ParallaxAudit R2 L4",
			LeaseTTLMin: 60,
		},
		notifyCh: make(chan struct{}),
	}
	q.order = append(q.order, ticketID)
	q.mu.Unlock()

	// 1. Releasing the L4 while a compatible L4 ticket is QUEUED MUST clean VRAM and hand it off in 0ms!
	res, err := eng.ReleaseSessionLease(context.Background(), l4Sess.ID, "agent-a", false, 20*time.Minute)
	if err != nil {
		t.Fatalf("ReleaseSessionLease(L4 with queued ticket): %v", err)
	}
	if res.Action != "handed_off" || res.HandedOffTicketID != ticketID {
		t.Fatalf("expected L4 to hand off directly to %s, got action=%q ticket=%q msg=%q", ticketID, res.Action, res.HandedOffTicketID, res.Message)
	}
	if backend.unassignCalls.Load() != 0 {
		t.Fatalf("expected 0 unassign calls when L4 was handed off to queued ticket, got %d", backend.unassignCalls.Load())
	}

	// Verify the waiting L4 ticket transitioned cleanly to READY with the live session!
	q.mu.Lock()
	gotTicket := *q.tickets[ticketID].ticket
	q.mu.Unlock()
	if gotTicket.Status != models.GrabTicketReady || gotTicket.SessionID != l4Sess.ID {
		raw, _ := json.Marshal(gotTicket)
		t.Fatalf("expected ticket READY with session %s, got %s", l4Sess.ID, string(raw))
	}

	// 2. Now NO L4 tickets remain queued: releasing the L4 again MUST destroy it cleanly (zero idle burn!).
	res2, err := eng.ReleaseSessionLease(context.Background(), l4Sess.ID, "agent-b", false, 20*time.Minute)
	if err != nil {
		t.Fatalf("ReleaseSessionLease(L4 with empty queue): %v", err)
	}
	if res2.Action != "destroyed" {
		t.Fatalf("expected L4 with no waiting queue to be destroyed, got action=%q msg=%q", res2.Action, res2.Message)
	}
	if backend.unassignCalls.Load() != 1 {
		t.Fatalf("expected 1 unassign call when no L4 ticket was waiting, got %d", backend.unassignCalls.Load())
	}
}

func TestForceUnlockHandsOffDirectlyToQueuedGrabTicketAndFallbackChain(t *testing.T) {
	// 1. Verify A100-first DefaultGPUFallbackChain behavior for H100, A100, L4, and T4.
	h100Chain := models.FallbackCandidatesFrom(models.AcceleratorH100, true, models.DefaultGPUFallbackChain)
	if len(h100Chain) != 5 || h100Chain[0] != models.AcceleratorH100 || h100Chain[1] != models.AcceleratorA100 || h100Chain[2] != models.AcceleratorG4 {
		t.Fatalf("expected H100 fallback to include A100 & G4 before L4/T4, got %v", h100Chain)
	}
	l4Chain := models.FallbackCandidatesFrom(models.AcceleratorL4, true, models.DefaultGPUFallbackChain)
	if len(l4Chain) != 2 || l4Chain[0] != models.AcceleratorL4 || l4Chain[1] != models.AcceleratorT4 {
		t.Fatalf("expected L4 fallback to never upgrade to flagship GPUs, got %v", l4Chain)
	}

	// 2. Verify ForceUnlockSessionLease hands off in 0ms when a compatible A100 grab ticket is queued.
	origInterval := warmPoolVRAMCheckInterval
	warmPoolVRAMCheckInterval = 1 * time.Millisecond
	defer func() { warmPoolVRAMCheckInterval = origInterval }()

	backend := newMockColabBackend(t)
	acc := &models.Account{
		ID:               "acc_unlock_a100",
		Email:            "ultra-unlock@example.com",
		Provider:         models.ProviderColab,
		SubscriptionTier: models.TierAIUltra,
		Enabled:          true,
		Health:           models.HealthActiveWorking,
	}
	st := newWarmPoolTestStore()
	_ = st.SaveAccount(context.Background(), acc)
	pool := newMockColabPool(acc)
	rtr := newMockWarmPoolRouter(models.DefaultRouterPolicy(), acc)
	eng := NewConcreteEngine(st, pool, rtr, &testHub{}, Options{
		DisableBackgroundLoops: true,
		TunnelBaseURL:          backend.server.URL,
	})
	t.Cleanup(func() { _ = eng.Close() })

	now := warmPoolNow()
	exp := now.Add(30 * time.Minute)
	a100Sess := &models.RuntimeSession{
		ID:             "sess_a100_force_unlock",
		Name:           "a100-locked-old",
		AccountID:      acc.ID,
		AccountEmail:   acc.Email,
		Provider:       models.ProviderColab,
		Endpoint:       "gpu-a100-s-unlock",
		ProxyURL:       backend.server.URL,
		ProxyToken:     "tok-unlock",
		Accelerator:    models.AcceleratorA100,
		Status:         models.SessionIdle,
		KernelID:       "kern-warm-1",
		LeaseID:        "lease_old_1",
		LeaseHolder:    "old-agent",
		LeaseExpiresAt: &exp,
		CreatedAt:      now.Add(-20 * time.Minute),
		UpdatedAt:      now,
	}
	if err := st.SaveSession(context.Background(), a100Sess); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	q := eng.ensureGrabQueue()
	ticketID := "grab_a100_waiting_unlock"
	q.mu.Lock()
	q.tickets[ticketID] = &grabTicketEntry{
		ticket: &models.GPUGrabTicket{
			ID:          ticketID,
			Name:        "vd_r2_a100_next",
			Accelerator: models.AcceleratorA100,
			Status:      models.GrabTicketQueued,
			Priority:    "high",
			LeaseHolder: "new-waiting-agent",
			CreatedAt:   now.Add(-2 * time.Minute),
			UpdatedAt:   now,
			ExpiresAt:   now.Add(20 * time.Minute),
		},
		req: models.GPUGrabRequest{
			Name:        "vd_r2_a100_next",
			Accelerator: models.AcceleratorA100,
			HoldWarmMin: 15,
			LeaseHolder: "new-waiting-agent",
			LeaseTask:   "Next queued A100 job",
			LeaseTTLMin: 60,
		},
		notifyCh: make(chan struct{}),
	}
	q.order = append(q.order, ticketID)
	q.mu.Unlock()

	updated, err := eng.ForceUnlockSessionLease(context.Background(), a100Sess.ID)
	if err != nil {
		t.Fatalf("ForceUnlockSessionLease(with waiting ticket): %v", err)
	}
	if updated.LeaseHolder != "new-waiting-agent" {
		t.Fatalf("expected ForceUnlockSessionLease to hand off directly to new-waiting-agent, got holder=%q state=%q", updated.LeaseHolder, updated.LeaseState)
	}
	q.mu.Lock()
	gotTicket := *q.tickets[ticketID].ticket
	q.mu.Unlock()
	if gotTicket.Status != models.GrabTicketReady || gotTicket.SessionID != a100Sess.ID {
		t.Fatalf("expected queued ticket %s to become READY with %s, got status=%s session=%s", ticketID, a100Sess.ID, gotTicket.Status, gotTicket.SessionID)
	}

	// 3. When NO compatible grab ticket is waiting, ForceUnlockSessionLease unlocks cleanly without destroying.
	unlocked, err := eng.ForceUnlockSessionLease(context.Background(), a100Sess.ID)
	if err != nil {
		t.Fatalf("ForceUnlockSessionLease(empty queue): %v", err)
	}
	if unlocked.LeaseHolder != "" || unlocked.Status == models.SessionStopped {
		t.Fatalf("expected clean unlock with empty holder and active session, got holder=%q status=%s", unlocked.LeaseHolder, unlocked.Status)
	}
}
