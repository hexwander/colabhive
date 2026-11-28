package appstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/appstore"
	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/runtime"
	"github.com/colabhive/colabhive/internal/store"
)

type appFenceRuntime struct {
	*runtime.Engine
	mu            sync.Mutex
	revokes       []string
	bootStarted   chan struct{}
	allocateOwned func(context.Context, models.SessionAllocRequest) (*models.RuntimeSession, error)
}

func (rt *appFenceRuntime) CreateSession(ctx context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
	if rt.allocateOwned != nil {
		return rt.allocateOwned(ctx, req)
	}
	return rt.Engine.CreateSession(ctx, req)
}

func (rt *appFenceRuntime) ExecuteCode(ctx context.Context, req models.KernelExecRequest) (*models.KernelExecResult, error) {
	if strings.Contains(req.Code, "__ch_revoke_boot") {
		rt.mu.Lock()
		rt.revokes = append(rt.revokes, req.Code)
		rt.mu.Unlock()
	} else if req.CallerName == "appstore-bootstrap" && rt.bootStarted != nil {
		close(rt.bootStarted)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &models.KernelExecResult{Status: "ok"}, nil
}

func newAppFenceFixture(t *testing.T) (*appFenceRuntime, models.Store, *models.RuntimeSession) {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	eng := runtime.NewConcreteEngine(st, nil, nil, nil, runtime.Options{DemoMode: true, DisableBackgroundLoops: true})
	t.Cleanup(func() { _ = eng.Close(); _ = st.Close() })
	now := time.Now().UTC()
	exp := now.Add(time.Hour)
	sess := &models.RuntimeSession{ID: "sess_workbench", Name: "workbench-alias", Endpoint: "workbench-endpoint", Accelerator: models.AcceleratorT4,
		Status: models.SessionIdle, LeaseID: "lease_original", LeaseHolder: "workbench-ui", LeaseExpiresAt: &exp, CreatedAt: now}
	if err := st.SaveSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	return &appFenceRuntime{Engine: eng}, st, sess
}

func TestBorrowedAppRehydrateRestartAndLeaseFencedStop(t *testing.T) {
	ctx := context.Background()
	rt, _, workbench := newAppFenceFixture(t)
	cfg := appstore.Config{DataDir: t.TempDir(), DisableUserHomePlugins: true, CloudMode: true, DemoMode: true, WatchdogInterval: time.Hour}
	manager := appstore.NewManager(nil, rt, nil, nil, cfg)
	defer manager.Close()
	if _, err := manager.Launch(ctx, models.AppLaunchRequest{TemplateID: "jupyterlab", SessionID: workbench.Name, QueueRetryEnabled: true}); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("contradictory reuse/waitlist accepted: %v", err)
	}
	inst, err := manager.Launch(ctx, models.AppLaunchRequest{TemplateID: "jupyterlab", SessionID: workbench.Name, LaunchOpID: "launch-op"})
	if err != nil || !inst.ReusedSession || inst.SessionID != workbench.ID || inst.LeaseID == "" {
		t.Fatalf("borrowed launch: %+v, %v", inst, err)
	}
	if _, err := manager.Launch(ctx, models.AppLaunchRequest{TemplateID: "comfyui", SessionID: workbench.Endpoint}); !errors.Is(err, appstore.ErrSessionAlreadyInUse) {
		t.Fatalf("equivalent session endpoint escaped de-duplication: %v", err)
	}
	if _, err := manager.StopInstance(ctx, inst.ID, models.AppStopOptions{ExpectedLaunchOpID: "launch-op"}); !errors.Is(err, appstore.ErrSessionAlreadyInUse) {
		t.Fatalf("completed launch was canceled by a late callback: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(cfg.DataDir, "appstore_state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var records []struct {
		BootID       string `json:"boot_id"`
		LaunchOpID   string `json:"launch_op_id"`
		LeaseID      string `json:"attach_lease_id"`
		PriorLeaseID string `json:"prior_lease_id"`
	}
	if err := json.Unmarshal(raw, &records); err != nil || len(records) != 1 || records[0].BootID == "" || records[0].LaunchOpID != "launch-op" || records[0].LeaseID != inst.LeaseID || records[0].PriorLeaseID != workbench.LeaseID {
		t.Fatalf("persisted provenance: %s (%v)", raw, err)
	}
	resumed := appstore.NewManager(nil, rt, nil, nil, cfg)
	defer resumed.Close()
	if revived, err := resumed.GetInstance(inst.ID); err != nil || !revived.ReusedSession || revived.LeaseID != inst.LeaseID {
		t.Fatalf("rehydrated borrowed binding lost provenance: %+v, %v", revived, err)
	}
	restarted, err := resumed.Restart(ctx, inst.ID)
	if err != nil || restarted.SessionID != workbench.ID || restarted.LeaseID != inst.LeaseID || !restarted.ReusedSession {
		t.Fatalf("restart replaced borrowed VM: %+v, %v", restarted, err)
	}
	if _, err := resumed.StopWithOptions(ctx, inst.ID, true); err != nil {
		t.Fatal(err)
	}
	if current, _ := rt.GetSession(ctx, workbench.ID); current.Status != models.SessionIdle || current.LeaseID != workbench.LeaseID {
		t.Fatalf("borrowed stop did not preserve original runtime and lease: %+v", current)
	}
	rt.mu.Lock()
	revokes := append([]string(nil), rt.revokes...)
	rt.mu.Unlock()
	if len(revokes) != 2 || !strings.Contains(revokes[0], "COLABHIVE_APP_BOOT_ID="+records[0].BootID) || revokes[0] == revokes[1] {
		t.Fatalf("restart and stop did not target their own boot generations: %d revocations", len(revokes))
	}
	newApp, err := resumed.Launch(ctx, models.AppLaunchRequest{TemplateID: "jupyterlab", SessionID: workbench.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.StopInstance(ctx, newApp.ID, models.AppStopOptions{ReleaseGPU: true}); err != nil {
		t.Fatal(err)
	}
	if current, _ := rt.GetSession(ctx, workbench.ID); current.Status != models.SessionStopped {
		t.Fatalf("explicit release did not stop GPU: %s", current.Status)
	}
}

func TestAppLaunchCancelFencedByOperationAndCanonicalID(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rt, _, workbench := newAppFenceFixture(t)
	rt.bootStarted = make(chan struct{})
	mgr := appstore.NewManager(nil, rt, nil, nil, appstore.Config{CloudMode: true, DemoMode: true, DataDir: t.TempDir(), DisableUserHomePlugins: true})
	defer mgr.Close()
	launchErr := make(chan error, 1)
	go func() {
		_, err := mgr.Launch(ctx, models.AppLaunchRequest{TemplateID: "jupyterlab", SessionID: workbench.Name, LaunchOpID: "current-op"})
		launchErr <- err
	}()
	select {
	case <-rt.bootStarted:
	case <-ctx.Done():
		t.Fatal("launch did not reach bootstrap")
	}
	id := mgr.ListInstances()[0].ID
	if _, err := mgr.StopInstance(ctx, id, models.AppStopOptions{ExpectedLaunchOpID: "stale-op"}); !errors.Is(err, appstore.ErrSessionAlreadyInUse) {
		t.Fatalf("wrong launch token did not conflict: %v", err)
	}
	if _, err := mgr.Launch(ctx, models.AppLaunchRequest{TemplateID: "comfyui", SessionID: workbench.Endpoint}); !errors.Is(err, appstore.ErrSessionAlreadyInUse) {
		t.Fatalf("alias escaped starting instance fence: %v", err)
	}
	if _, err := mgr.StopInstance(ctx, id, models.AppStopOptions{ExpectedLaunchOpID: "current-op"}); err != nil {
		t.Fatal(err)
	}
	if err := <-launchErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("correct launch token did not cancel operation: %v", err)
	}
	if current, _ := rt.GetSession(ctx, workbench.ID); current.Status != models.SessionIdle || current.LeaseID != workbench.LeaseID {
		t.Fatalf("canceled launch damaged borrowed session: %+v", current)
	}
}

func TestAppFailoverClearsBorrowedProvenance(t *testing.T) {
	ctx := context.Background()
	rt, st, workbench := newAppFenceFixture(t)
	rt.allocateOwned = func(ctx context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
		sess := &models.RuntimeSession{ID: "sess_owned_app", Name: req.Name, LeaseID: "lease_owned_app", LeaseHolder: req.CallerName,
			Status: models.SessionIdle, Accelerator: models.AcceleratorT4}
		return sess, st.SaveSession(ctx, sess)
	}
	mgr := appstore.NewManager(nil, rt, nil, nil, appstore.Config{CloudMode: true, DemoMode: true, DataDir: t.TempDir(), DisableUserHomePlugins: true})
	defer mgr.Close()
	app, err := mgr.Launch(ctx, models.AppLaunchRequest{TemplateID: "jupyterlab", SessionID: workbench.ID})
	if err != nil {
		t.Fatal(err)
	}
	lost, err := rt.GetSession(ctx, workbench.ID)
	if err != nil {
		t.Fatal(err)
	}
	lost.Status = models.SessionLost
	if err := st.SaveSession(ctx, lost); err != nil {
		t.Fatal(err)
	}
	replacement, err := mgr.TriggerFailover(ctx, app.ID)
	if err != nil || replacement.ReusedSession || replacement.SessionID != "sess_owned_app" || replacement.LeaseID != "lease_owned_app" {
		t.Fatalf("owned failover retained prior provenance: %+v, %v", replacement, err)
	}
	if _, err := mgr.Stop(ctx, app.ID); err != nil {
		t.Fatal(err)
	}
	if current, _ := rt.GetSession(ctx, replacement.SessionID); current.Status != models.SessionStopped {
		t.Fatalf("owned failover VM was detached instead of stopped: %+v", current)
	}
}
