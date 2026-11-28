package llmgw_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/llmgw"
	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/runtime"
	"github.com/colabhive/colabhive/internal/store"
)

type gatewayFenceRuntime struct {
	*runtime.Engine
	mu       sync.Mutex
	failBoot bool
	revokes  []string
}

func (rt *gatewayFenceRuntime) ExecuteCode(_ context.Context, req models.KernelExecRequest) (*models.KernelExecResult, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if strings.Contains(req.Code, "__ch_revoke_boot") {
		rt.revokes = append(rt.revokes, req.Code)
		return &models.KernelExecResult{Status: "ok"}, nil
	}
	if req.CallerName == "llmgw-bootstrap" {
		if rt.failBoot {
			return &models.KernelExecResult{Status: "error", Stderr: "injected bootstrap failure"}, nil
		}
		return &models.KernelExecResult{Status: "ok", Stdout: "COLABHIVE_LLM_LIVE: ready"}, nil
	}
	return &models.KernelExecResult{Status: "ok"}, nil
}

func newGatewayFenceFixture(t *testing.T) (*gatewayFenceRuntime, models.Store) {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	eng := runtime.NewConcreteEngine(st, nil, nil, nil, runtime.Options{DemoMode: true, DisableBackgroundLoops: true})
	t.Cleanup(func() { _ = eng.Close(); _ = st.Close() })
	return &gatewayFenceRuntime{Engine: eng}, st
}

func addBorrowableGatewaySession(t *testing.T, st models.Store, name string) *models.RuntimeSession {
	t.Helper()
	now := time.Now().UTC()
	exp := now.Add(time.Hour)
	sess := &models.RuntimeSession{ID: "sess_" + name, Name: name, Endpoint: name + "-endpoint", LeaseID: "lease_" + name,
		LeaseHolder: "workbench-ui", LeaseExpiresAt: &exp, Status: models.SessionIdle, Accelerator: models.AcceleratorT4, CreatedAt: now}
	if err := st.SaveSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	return sess
}

func TestGatewayRejectsInvalidTargetBeforeTouchingCurrentAndHotSwitchKeepsProvenance(t *testing.T) {
	ctx := context.Background()
	rt, st := newGatewayFenceFixture(t)
	first := addBorrowableGatewaySession(t, st, "first")
	busy := addBorrowableGatewaySession(t, st, "busy")
	busy.Status = models.SessionBusy
	if err := st.SaveSession(ctx, busy); err != nil {
		t.Fatal(err)
	}
	locked := addBorrowableGatewaySession(t, st, "locked")
	locked.LeaseHolder = "appstore:jupyterlab:instance"
	if err := st.SaveSession(ctx, locked); err != nil {
		t.Fatal(err)
	}
	svc := llmgw.NewService(nil, rt, nil, nil, llmgw.Config{IdleCheckInterval: time.Hour})
	defer svc.Close()
	modelA, modelB := svc.Catalog()[0].ID, svc.Catalog()[1].ID
	started, err := svc.Start(ctx, models.LLMStartRequest{SessionID: first.Name, ModelID: modelA})
	if err != nil || !started.Running || !started.ReusedSession || started.LeaseID == "" {
		t.Fatalf("start borrowed model: %+v, %v", started, err)
	}
	mux := http.NewServeMux()
	llmgw.RegisterRoutes(mux, svc)
	for _, tc := range []struct {
		target string
		code   int
	}{
		{"does-not-exist", http.StatusNotFound},
		{busy.Name, http.StatusConflict},
		{locked.Endpoint, http.StatusConflict},
	} {
		resp := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/llm/start", strings.NewReader(`{"model_id":"`+modelB+`","session_id":"`+tc.target+`"}`))
		mux.ServeHTTP(resp, req)
		if resp.Code != tc.code {
			t.Fatalf("target %q: got HTTP %d, want %d: %s", tc.target, resp.Code, tc.code, resp.Body.String())
		}
		if current := svc.Status(); !current.Running || current.State != models.LLMStateReady || current.SessionID != started.SessionID || current.LeaseID != started.LeaseID {
			t.Fatalf("invalid B disrupted A: %+v", current)
		}
	}
	switched, err := svc.Start(ctx, models.LLMStartRequest{SessionID: first.Endpoint, ModelID: modelB})
	if err != nil || switched.LeaseID != started.LeaseID || !switched.ReusedSession || switched.ActiveModelID != modelB {
		t.Fatalf("same canonical session did not hot-switch in-place: %+v, %v", switched, err)
	}
	rt.mu.Lock()
	rt.failBoot = true
	rt.mu.Unlock()
	if _, err := svc.Start(ctx, models.LLMStartRequest{SessionID: first.ID, ModelID: modelA}); err == nil {
		t.Fatal("expected hot-switch bootstrap failure")
	}
	if current, _ := rt.GetSession(ctx, first.ID); current.Status != models.SessionIdle || current.LeaseID != first.LeaseID || current.LeaseHolder != first.LeaseHolder || !current.LeaseExpiresAt.Equal(*first.LeaseExpiresAt) {
		t.Fatalf("hot-switch failure lost original lease: %+v", current)
	}
	if current := svc.Status(); current.SessionID != "" || current.LeaseID != "" || current.ReusedSession {
		t.Fatalf("failed switch retained a released binding: %+v", current)
	}
}

func TestGatewayRehydrateBorrowedProvenanceAndExplicitRelease(t *testing.T) {
	ctx := context.Background()
	rt, st := newGatewayFenceFixture(t)
	first := addBorrowableGatewaySession(t, st, "rehydrate-first")
	second := addBorrowableGatewaySession(t, st, "rehydrate-second")
	cfg := llmgw.Config{DataDir: t.TempDir(), IdleCheckInterval: time.Hour}
	svc := llmgw.NewService(nil, rt, nil, nil, cfg)
	started, err := svc.Start(ctx, models.LLMStartRequest{SessionID: first.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	resumed := llmgw.NewService(nil, rt, nil, nil, cfg)
	defer resumed.Close()
	if current := resumed.Status(); current.LeaseID != started.LeaseID || !current.ReusedSession || !current.Running {
		t.Fatalf("rehydrated gateway lost borrowed binding: %+v", current)
	}
	next, err := resumed.Start(ctx, models.LLMStartRequest{SessionID: second.Name})
	if err != nil || next.SessionID != second.ID || !next.ReusedSession {
		t.Fatalf("switch to B failed: %+v, %v", next, err)
	}
	if old, _ := rt.GetSession(ctx, first.ID); old.Status != models.SessionIdle || old.LeaseID != first.LeaseID {
		t.Fatalf("switch away destroyed the old borrowed VM: %+v", old)
	}
	rt.mu.Lock()
	if len(rt.revokes) != 1 || !strings.Contains(rt.revokes[0], "COLABHIVE_LLM_BOOT_ID=boot_") {
		t.Errorf("expected exact old boot tag revocation, got %d", len(rt.revokes))
	}
	rt.mu.Unlock()
	mux := http.NewServeMux()
	llmgw.RegisterRoutes(mux, resumed)
	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/v1/llm/stop?release_gpu=true", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("explicit stop: HTTP %d %s", resp.Code, resp.Body.String())
	}
	if released, err := rt.GetSession(ctx, second.ID); err != nil || released.Status != models.SessionStopped {
		t.Fatalf("release_gpu did not stop borrowed GPU: %+v, %v", released, err)
	}
}

func TestGatewayRehydrateDoesNotAdoptChangedLease(t *testing.T) {
	ctx := context.Background()
	rt, st := newGatewayFenceFixture(t)
	sess := addBorrowableGatewaySession(t, st, "changed-owner")
	cfg := llmgw.Config{DataDir: t.TempDir(), IdleCheckInterval: time.Hour, DemoMode: true}
	svc := llmgw.NewService(nil, rt, nil, nil, cfg)
	if _, err := svc.Start(ctx, models.LLMStartRequest{SessionID: sess.ID}); err != nil {
		t.Fatal(err)
	}
	_ = svc.Close()
	newOwner, err := rt.AcquireOrRenewSessionLease(ctx, sess.ID, "new-owner", "", 0, true)
	if err != nil {
		t.Fatal(err)
	}
	resumed := llmgw.NewService(nil, rt, nil, nil, cfg)
	defer resumed.Close()
	if current := resumed.Status(); current.SessionID != "" || current.Running {
		t.Fatalf("stale persisted lease was adopted: %+v", current)
	}
	if _, err := resumed.Stop(ctx); err != nil && !errors.Is(err, models.ErrSessionLeaseMismatch) {
		t.Fatal(err)
	}
	if current, _ := rt.GetSession(ctx, sess.ID); current.Status != models.SessionIdle || current.LeaseID != newOwner.LeaseID {
		t.Fatalf("rehydration tore down the new owner's GPU: %+v", current)
	}
}
