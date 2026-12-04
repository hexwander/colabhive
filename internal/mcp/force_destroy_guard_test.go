package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

type guardedForceDestroyRuntime struct {
	*grabberMockRuntime
	hasWaiter bool
}

func (g *guardedForceDestroyRuntime) HasWaitingConsumerForSession(_ context.Context, _ *models.RuntimeSession) bool {
	return g.hasWaiter
}

func TestMCPForceDestroyInterceptedWhenAnotherAgentQueuedForScarceGPU(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	baseRT := newGrabberMockRuntime()
	baseRT.stopHandler = func(_ context.Context, idOrName string) error {
		baseRT.mu.Lock()
		defer baseRT.mu.Unlock()
		if s := baseRT.sessions[idOrName]; s != nil {
			if s.Accelerator == models.AcceleratorG4 && !s.WarmPoolHeld {
				until := time.Now().UTC().Add(20 * time.Minute)
				s.WarmPoolHeld = true
				s.WarmPoolUntil = &until
				return nil
			}
			s.Status = models.SessionStopped
			s.WarmPoolHeld = false
			s.WarmPoolUntil = nil
		}
		return nil
	}
	baseRT.forceStopHandler = func(_ context.Context, idOrName string) error {
		baseRT.mu.Lock()
		defer baseRT.mu.Unlock()
		if s := baseRT.sessions[idOrName]; s != nil {
			s.Status = models.SessionStopped
			s.WarmPoolHeld = false
			s.WarmPoolUntil = nil
		}
		return nil
	}
	baseRT.sessions["sess_mcp_guard_a100"] = &models.RuntimeSession{
		ID:          "sess_mcp_guard_a100",
		Name:        "a100-guard",
		AccountID:   "acc_1",
		Endpoint:    "gpu-a100-guard",
		Accelerator: models.AcceleratorA100,
		Status:      models.SessionIdle,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	rt := &guardedForceDestroyRuntime{
		grabberMockRuntime: baseRT,
		hasWaiter:          true,
	}
	srv := NewServer(nil, rt, nil, nil)

	// 1. When another Agent is waiting in the grab queue, MCP force_destroy=true MUST be intercepted
	//    and routed through StopSession (park + 0ms handoff) instead of ForceDestroySession!
	res, _, err := srv.toolStopRuntime(ctx, callContext{}, map[string]any{
		"session":       "sess_mcp_guard_a100",
		"force_destroy": true,
	})
	if err != nil || res == nil || res.IsError {
		t.Fatalf("toolStopRuntime intercepted failed: res=%+v err=%v", res, err)
	}
	if len(rt.forceStopCalls) != 0 || len(rt.stopCalls) != 1 {
		t.Fatalf("expected force_destroy to be intercepted into StopSession (stop=1, force=0), got stop=%d force=%d", len(rt.stopCalls), len(rt.forceStopCalls))
	}
	sc, _ := res.StructuredContent.(map[string]any)
	if intercepted, _ := sc["force_destroy_intercepted"].(bool); !intercepted {
		t.Fatalf("expected force_destroy_intercepted=true in payload, got %+v", sc)
	}

	// 2. When NO other Agent is waiting, force_destroy=true MUST still call ForceDestroySession!
	rt.hasWaiter = false
	res2, _, err := srv.toolStopRuntime(ctx, callContext{}, map[string]any{
		"session":       "sess_mcp_guard_a100",
		"force_destroy": true,
	})
	if err != nil || res2 == nil || res2.IsError {
		t.Fatalf("toolStopRuntime unguarded force_destroy failed: res=%+v err=%v", res2, err)
	}
	if len(rt.forceStopCalls) != 1 {
		t.Fatalf("expected ForceDestroySession called once when no waiter exists, got %d", len(rt.forceStopCalls))
	}
}

type shieldedForceDestroyRuntime struct {
	*grabberMockRuntime
	shielded bool
}

func (s *shieldedForceDestroyRuntime) IsScarceColabGPUProtectedFromMCPDestroy(_ context.Context, sess *models.RuntimeSession) bool {
	return s.shielded && sess != nil && (sess.Accelerator == models.AcceleratorG4 || sess.Accelerator == models.AcceleratorA100 || sess.Accelerator == models.AcceleratorH100)
}

func TestMCPScarceGPUShieldBlocksForceDestroyEvenWithEmptyQueueAndDuplicateStop(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	baseRT := newGrabberMockRuntime()
	baseRT.stopHandler = func(_ context.Context, idOrName string) error {
		baseRT.mu.Lock()
		defer baseRT.mu.Unlock()
		if s := baseRT.sessions[idOrName]; s != nil {
			if s.Accelerator == models.AcceleratorG4 && !s.WarmPoolHeld {
				until := time.Now().UTC().Add(20 * time.Minute)
				s.WarmPoolHeld = true
				s.WarmPoolUntil = &until
				return nil
			}
			s.Status = models.SessionStopped
			s.WarmPoolHeld = false
			s.WarmPoolUntil = nil
		}
		return nil
	}
	baseRT.forceStopHandler = func(_ context.Context, idOrName string) error {
		baseRT.mu.Lock()
		defer baseRT.mu.Unlock()
		if s := baseRT.sessions[idOrName]; s != nil {
			s.Status = models.SessionStopped
			s.WarmPoolHeld = false
			s.WarmPoolUntil = nil
		}
		return nil
	}
	baseRT.sessions["sess_g4_shield"] = &models.RuntimeSession{
		ID:          "sess_g4_shield",
		Name:        "packedcarry-g4",
		AccountID:   "acc_1",
		Endpoint:    "gpu-g4-shield",
		Accelerator: models.AcceleratorG4,
		Status:      models.SessionIdle,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	baseRT.sessions["sess_t4_unshielded"] = &models.RuntimeSession{
		ID:          "sess_t4_unshielded",
		Name:        "quick-t4",
		AccountID:   "acc_1",
		Endpoint:    "gpu-t4-1",
		Accelerator: models.AcceleratorT4,
		Status:      models.SessionIdle,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	rt := &shieldedForceDestroyRuntime{
		grabberMockRuntime: baseRT,
		shielded:           true,
	}
	srv := NewServer(nil, rt, nil, nil)

	// 1. Agent script crashes in `finally:` and sends force_destroy=true on a 96GB G4 while
	//    the queue is empty -> MUST intercept and park in Warm Pool instead of destroying!
	res, _, err := srv.toolStopRuntime(ctx, callContext{}, map[string]any{
		"session":       "sess_g4_shield",
		"force_destroy": true,
	})
	if err != nil || res == nil || res.IsError {
		t.Fatalf("expected shielded G4 force_destroy to succeed via Warm Pool park, got res=%+v err=%v", res, err)
	}
	if len(rt.forceStopCalls) != 0 || len(rt.stopCalls) != 1 {
		t.Fatalf("expected ForceDestroySession=0 StopSession=1 for shielded G4, got force=%d stop=%d", len(rt.forceStopCalls), len(rt.stopCalls))
	}
	sc, _ := res.StructuredContent.(map[string]any)
	if sc["force_destroy_intercepted"] != true || sc["scarce_gpu_shielded"] != true || sc["warm_pool_held"] != true || sc["unassigned"] != false {
		t.Fatalf("unexpected shielded G4 payload: %+v", sc)
	}

	// 2. Duplicate MCP stop / force_destroy when G4 is ALREADY parked in Warm Pool -> MUST NOT
	//    call StopSession (which tears down WarmPoolHeld==true) or ForceDestroySession!
	resDup, _, err := srv.toolStopRuntime(ctx, callContext{}, map[string]any{
		"session":       "sess_g4_shield",
		"force_destroy": true,
	})
	if err != nil || resDup == nil || resDup.IsError {
		t.Fatalf("duplicate stop on warm-pooled G4 failed: res=%+v err=%v", resDup, err)
	}
	if len(rt.forceStopCalls) != 0 || len(rt.stopCalls) != 1 {
		t.Fatalf("duplicate MCP stop on already warm-pooled G4 must be a safe no-op, got force=%d stop=%d", len(rt.forceStopCalls), len(rt.stopCalls))
	}
	scDup, _ := resDup.StructuredContent.(map[string]any)
	if scDup["warm_pool_held"] != true || scDup["unassigned"] != false {
		t.Fatalf("expected already warm-pooled G4 to remain preserved, got %+v", scDup)
	}

	// 3. Non-scarce T4 with force_destroy=true -> still immediately calls ForceDestroySession!
	resT4, _, err := srv.toolStopRuntime(ctx, callContext{}, map[string]any{
		"session":       "sess_t4_unshielded",
		"force_destroy": true,
	})
	if err != nil || resT4 == nil || resT4.IsError {
		t.Fatalf("T4 force_destroy failed: res=%+v err=%v", resT4, err)
	}
	if len(rt.forceStopCalls) != 1 {
		t.Fatalf("expected non-scarce T4 force_destroy to call ForceDestroySession, got %d", len(rt.forceStopCalls))
	}
}
