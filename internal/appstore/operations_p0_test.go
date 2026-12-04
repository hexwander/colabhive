package appstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/appstore"
	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/runtime"
	"github.com/colabhive/colabhive/internal/store"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type p0FakeRuntime struct {
	*runtime.Engine
	mu              sync.Mutex
	createCalls     int
	installedModels []string
	diskFreeBytes   int64
}

func (rt *p0FakeRuntime) CreateSession(ctx context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
	rt.mu.Lock()
	rt.createCalls++
	rt.mu.Unlock()
	return rt.Engine.CreateSession(ctx, req)
}

func (rt *p0FakeRuntime) ExecuteCode(ctx context.Context, req models.KernelExecRequest) (*models.KernelExecResult, error) {
	if req.CallerName == "comfy-model-preflight" {
		rt.mu.Lock()
		free := rt.diskFreeBytes
		rt.mu.Unlock()
		return &models.KernelExecResult{
			Status: "ok",
			Stdout: `COLABHIVE_MODEL_PREFLIGHT:{"disk_free":` + int64ToStr(free) + `,"present":{}}` + "\n",
		}, nil
	}
	if req.CallerName == "comfy-model-install" {
		rt.mu.Lock()
		rt.installedModels = append(rt.installedModels, req.Code)
		rt.mu.Unlock()
		return &models.KernelExecResult{
			Status: "ok",
			Stdout: "COLABHIVE_MODEL_OK:123456\n",
		}, nil
	}
	return &models.KernelExecResult{Status: "ok"}, nil
}

func int64ToStr(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [32]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func newP0Fixture(t *testing.T, acc models.AcceleratorType) (*p0FakeRuntime, *appstore.Manager, models.Store, *models.RuntimeSession) {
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
	sess := &models.RuntimeSession{
		ID:             "sess_p0_reuse",
		Name:           "p0-a100",
		Endpoint:       "p0-endpoint",
		Accelerator:    acc,
		Status:         models.SessionIdle,
		LeaseID:        "lease_orig_p0",
		LeaseHolder:    "workbench-ui",
		LeaseExpiresAt: &exp,
		CreatedAt:      now,
	}
	if err := st.SaveSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	rt := &p0FakeRuntime{Engine: eng, diskFreeBytes: 60 * 1024 * 1024 * 1024}
	mgr := appstore.NewManager(nil, rt, nil, nil, appstore.Config{
		DataDir:                t.TempDir(),
		DisableUserHomePlugins: true,
		DemoMode:               true,
		CloudMode:              true, // avoids binding local TCP listeners in sandboxed unit tests
		WatchdogInterval:       50 * time.Millisecond,
	})
	t.Cleanup(func() { _ = mgr.Close() })
	return rt, mgr, st, sess
}

func TestComfyFLUX2RecipeAssetAlignment(t *testing.T) {
	rec, ok := appstore.FindComfyRecipe("flux2-dev-fp8")
	if !ok {
		t.Fatal("expected verified flux2-dev-fp8 recipe to exist")
	}
	if !rec.Verified || rec.RecipeID == "" || rec.Revision == "" {
		t.Fatalf("expected verified recipe metadata, got %+v", rec)
	}
	if len(rec.Assets) != 3 {
		t.Fatalf("expected 3 assets for FLUX.2 Dev FP8, got %d", len(rec.Assets))
	}
	if err := appstore.ValidateRecipeAssetAlignment(rec); err != nil {
		t.Fatalf("FLUX.2 recipe failed asset alignment verification: %v", err)
	}
}

func TestCreateAppLaunchOperationAsyncIdempotencyAndReadyCancelFence(t *testing.T) {
	rt, mgr, _, sess := newP0Fixture(t, models.AcceleratorA100)

	// Cancel the caller HTTP context immediately after CreateOperation returns;
	// the detached background launch MUST still succeed!
	reqCtx, cancelCaller := context.WithCancel(context.Background())
	req := models.CreateOperationRequest{
		Kind: models.OperationKindAppLaunch,
		Launch: &models.AppLaunchRequest{
			TemplateID:      "comfyui",
			SessionID:       sess.ID,
			SelectedModelID: "flux2-dev-fp8",
		},
	}

	op1, dedup1, err := mgr.CreateOperation(reqCtx, req, "idem-flux2-001")
	cancelCaller() // simulate user refreshing / closing drawer immediately
	if err != nil {
		t.Fatalf("CreateOperation failed: %v", err)
	}
	if dedup1 || op1.ID == "" {
		t.Fatalf("expected fresh operation, got dedup=%v id=%q", dedup1, op1.ID)
	}

	// Idempotent replay with same key & payload returns the exact same operation ID.
	opReplay, dedup2, err := mgr.CreateOperation(context.Background(), req, "idem-flux2-001")
	if err != nil || !dedup2 || opReplay.ID != op1.ID {
		t.Fatalf("expected idempotent replay of %s, got dedup=%v id=%q err=%v", op1.ID, dedup2, opReplay.ID, err)
	}

	// Same Idempotency-Key with DIFFERENT payload must fail with ErrOperationConflict (409).
	diffReq := req
	diffLaunch := *req.Launch
	diffLaunch.SelectedModelID = "blank"
	diffReq.Launch = &diffLaunch
	if _, _, err := mgr.CreateOperation(context.Background(), diffReq, "idem-flux2-001"); !errors.Is(err, appstore.ErrOperationConflict) {
		t.Fatalf("expected ErrOperationConflict on idempotency mismatch, got %v", err)
	}

	// Wait until detached operation finishes and reaches ready.
	deadline := time.Now().Add(5 * time.Second)
	var finalOp *models.Operation
	for time.Now().Before(deadline) {
		cur, gErr := mgr.GetOperation(op1.ID, 0)
		if gErr == nil && cur.Phase == models.OpPhaseReady {
			finalOp = cur
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalOp == nil {
		cur, _ := mgr.GetOperation(op1.ID, 0)
		t.Fatalf("expected async operation to reach ready despite caller cancel, got %+v", cur)
	}
	if finalOp.Instance == nil || finalOp.Instance.ReadinessLevel != models.AppReadinessRecipeReady {
		t.Fatalf("expected recipe_ready on FLUX.2 launch, got %+v", finalOp.Instance)
	}
	if finalOp.Instance.OnSessionLost != models.OnSessionLostAsk {
		t.Fatalf("expected reused GPU default on_session_lost=ask, got %q", finalOp.Instance.OnSessionLost)
	}
	if rt.createCalls != 0 {
		t.Fatalf("expected 0 fresh CreateSession calls in reuse mode, got %d", rt.createCalls)
	}

	// Late cancel on already-ready op MUST return ErrOperationConflict and NEVER stop the running app!
	if _, err := mgr.PatchOperation(context.Background(), op1.ID, models.PatchOperationRequest{
		Action:                    "cancel",
		ExpectedControlGeneration: finalOp.ControlGeneration,
	}); !errors.Is(err, appstore.ErrOperationConflict) {
		t.Fatalf("expected ErrOperationConflict canceling already-ready op, got %v", err)
	}
	inst, err := mgr.GetInstance(finalOp.InstanceID)
	if err != nil || inst.State != models.AppStateRunning {
		t.Fatalf("expected running instance to stay untouched after late cancel, got state=%v err=%v", inst, err)
	}
}

func TestReuseSessionContentionAndZeroSilentReallocationOnDisconnect(t *testing.T) {
	rt, mgr, st, sess := newP0Fixture(t, models.AcceleratorA100)

	// 1. Concurrent contention on the exact same idle session: only 1 winner, 0 new GPUs allocated!
	var wg sync.WaitGroup
	var wins atomic.Int32
	var winnerID string
	var winMu sync.Mutex
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inst, err := mgr.Launch(context.Background(), models.AppLaunchRequest{
				TemplateID:      "comfyui",
				SessionID:       sess.ID,
				SelectedModelID: "blank",
			})
			if err == nil && inst != nil {
				wins.Add(1)
				winMu.Lock()
				winnerID = inst.ID
				winMu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 reuse winner under contention, got %d", wins.Load())
	}
	if rt.createCalls != 0 {
		t.Fatalf("expected 0 new GPU allocations under reuse contention, got %d", rt.createCalls)
	}

	// 2. Simulate underlying reused session disconnecting: watchdog MUST NOT silently allocate a new GPU!
	sess.Status = models.SessionLost
	if err := st.SaveSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := mgr.GetInstance(winnerID)
		if err == nil && cur.State == models.AppStateError {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	cur, err := mgr.GetInstance(winnerID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.State != models.AppStateError || !strings.Contains(cur.ErrorMessage, "session_lost_awaiting_decision") {
		t.Fatalf("expected error awaiting decision on reused disconnect, got state=%s err=%q", cur.State, cur.ErrorMessage)
	}
	if rt.createCalls != 0 {
		t.Fatalf("CRITICAL: watchdog silently allocated %d new GPU(s) on reused session disconnect!", rt.createCalls)
	}
}

func TestHardVRAMCompatibilityRejectsUndersizedGPU(t *testing.T) {
	_, mgr, _, _ := newP0Fixture(t, models.AcceleratorT4)

	// FLUX.2 needs 24GB VRAM, T4 only has 16GB -> rejected unless ignore_vram_warning=true.
	_, _, err := mgr.CreateOperation(context.Background(), models.CreateOperationRequest{
		Kind: models.OperationKindAppLaunch,
		Launch: &models.AppLaunchRequest{
			TemplateID:      "comfyui",
			PreferredGPU:    models.AcceleratorT4,
			SelectedModelID: "flux2-dev-fp8",
		},
	}, "")
	if !errors.Is(err, appstore.ErrOperationInvalid) || !strings.Contains(err.Error(), "model_vram_incompatible") {
		t.Fatalf("expected model_vram_incompatible error for FLUX.2 on T4, got %v", err)
	}
}

func TestComfyModelInstallPreflightConfirmAndWhitelist(t *testing.T) {
	rt, mgr, _, sess := newP0Fixture(t, models.AcceleratorA100)

	// Inject deterministic HTTP HEAD responder (zero live network required).
	mgr.SetPreflightHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			hdr := make(http.Header)
			hdr.Set("Content-Length", "2147483648") // 2 GiB
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        hdr,
				ContentLength: 2147483648,
				Body:          http.NoBody,
			}, nil
		}),
	})

	// Launch running ComfyUI on the reused A100 first.
	inst, err := mgr.Launch(context.Background(), models.AppLaunchRequest{
		TemplateID:      "comfyui",
		SessionID:       sess.ID,
		SelectedModelID: "blank",
	})
	if err != nil {
		t.Fatalf("launch comfyui failed: %v", err)
	}

	// Preflight mixed batch: 1 valid HF model + 1 untrusted domain + 1 missing-URL custom node.
	op, _, err := mgr.CreateOperation(context.Background(), models.CreateOperationRequest{
		Kind: models.OperationKindComfyModelInstall,
		ComfyModel: &models.ComfyModelInstallRequest{
			InstanceID:   inst.ID,
			WorkflowName: "MiniMax H3",
			Items: []models.ComfyModelInstallInputItem{
				{
					Filename: "minimax_h3_vae.safetensors",
					Category: "vae",
					URL:      "https://huggingface.co/Comfy-Org/minimax/blob/main/vae/minimax_h3_vae.safetensors",
				},
				{
					Filename: "evil.safetensors",
					Category: "checkpoints",
					URL:      "https://evil.example.com/evil.safetensors",
				},
				{
					Filename: "custom_unknown_node",
					Category: "",
					URL:      "",
				},
			},
		},
	}, "idem-comfy-install-1")
	if err != nil {
		t.Fatalf("CreateOperation(comfy_model_install) failed: %v", err)
	}
	if op.Phase != models.OpPhaseAwaitingConfirmation || op.Plan == nil {
		t.Fatalf("expected awaiting_confirmation with plan, got phase=%s plan=%+v", op.Phase, op.Plan)
	}
	if len(op.Plan.Items) != 1 || len(op.Plan.UnknownItems) != 2 {
		t.Fatalf("expected 1 valid item & 2 non-blocking unknown items, got valid=%d unknown=%d", len(op.Plan.Items), len(op.Plan.UnknownItems))
	}
	// Verify `/blob/` normalized to `/resolve/`.
	if !strings.Contains(op.Plan.Items[0].URL, "/resolve/") {
		t.Fatalf("expected HF /blob/ normalized to /resolve/, got %s", op.Plan.Items[0].URL)
	}
	if !op.Plan.DiskSufficient || op.Plan.TotalDownloadBytes != 2147483648 {
		t.Fatalf("unexpected disk plan: %+v", op.Plan)
	}

	// Wrong plan_version must be rejected with ErrOperationConflict.
	if _, err := mgr.PatchOperation(context.Background(), op.ID, models.PatchOperationRequest{
		Action:      "confirm",
		PlanVersion: "plan_wrong",
	}); !errors.Is(err, appstore.ErrOperationConflict) {
		t.Fatalf("expected ErrOperationConflict on wrong plan_version, got %v", err)
	}

	// Confirm with exact plan_version -> installs onto remote GPU without allocating any new GPU!
	confirmed, err := mgr.PatchOperation(context.Background(), op.ID, models.PatchOperationRequest{
		Action:      "confirm",
		PlanVersion: op.Plan.PlanVersion,
	})
	if err != nil {
		t.Fatalf("confirm failed: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, gErr := mgr.GetOperation(confirmed.ID, 0)
		if gErr == nil && cur.Phase == models.OpPhaseReady {
			confirmed = cur
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if confirmed.Phase != models.OpPhaseReady {
		t.Fatalf("expected comfy model install op to reach ready, got %s (err=%s)", confirmed.Phase, confirmed.Error)
	}
	if rt.createCalls != 0 {
		t.Fatalf("expected 0 new GPU allocations during model install, got %d", rt.createCalls)
	}
	rt.mu.Lock()
	installedCount := len(rt.installedModels)
	rt.mu.Unlock()
	if installedCount != 1 {
		t.Fatalf("expected 1 remote model download script execution, got %d", installedCount)
	}
}

func TestCuratedComfyCloudPresetsAndBridgeSameOriginScoping(t *testing.T) {
	// 1. Verify every curated 2026 hot ComfyUI preset (including MiniMax H3 5-piece bundle) uses
	// allowlisted categories and valid HTTPS URLs.
	presets := appstore.CuratedComfyCloudPresets()
	if len(presets) < 4 {
		t.Fatalf("expected at least 4 curated ComfyUI cloud presets, got %d", len(presets))
	}
	foundMiniMax := false
	for _, p := range presets {
		if p.ID == "minimax-h3-int8" {
			foundMiniMax = true
			if len(p.Items) != 5 {
				t.Fatalf("expected 5 items in MiniMax H3 bundle, got %d", len(p.Items))
			}
		}
		for _, it := range p.Items {
			if _, _, ok := appstore.NormalizeComfyModelCategory(it.Category); !ok {
				t.Fatalf("preset %s item %s has invalid category %q", p.ID, it.Filename, it.Category)
			}
			if _, _, _, err := appstore.ValidateComfyModelInstallURL(it.URL); err != nil {
				t.Fatalf("preset %s item %s has invalid URL %q: %v", p.ID, it.Filename, it.URL, err)
			}
		}
	}
	if !foundMiniMax {
		t.Fatal("expected minimax-h3-int8 in CuratedComfyCloudPresets")
	}

	// 2. Verify live local bridge `/_colabhive/cloud-download/*` enforces same-origin & instance scoping.
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	eng := runtime.NewConcreteEngine(st, nil, nil, nil, runtime.Options{DemoMode: true, DisableBackgroundLoops: true})
	t.Cleanup(func() { _ = eng.Close(); _ = st.Close() })
	now := time.Now().UTC()
	exp := now.Add(time.Hour)
	sess := &models.RuntimeSession{
		ID:             "sess_bridge_test",
		Name:           "bridge-g4",
		Endpoint:       "bridge-ep",
		Accelerator:    models.AcceleratorG4,
		Status:         models.SessionIdle,
		LeaseID:        "lease_bridge_1",
		LeaseHolder:    "workbench-ui",
		LeaseExpiresAt: &exp,
		CreatedAt:      now,
	}
	if err := st.SaveSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	rt := &p0FakeRuntime{Engine: eng, diskFreeBytes: 120 * 1024 * 1024 * 1024}
	mgr := appstore.NewManager(nil, rt, nil, nil, appstore.Config{
		DataDir:                t.TempDir(),
		DisableUserHomePlugins: true,
		DemoMode:               true,
		CloudMode:              false, // bind real isolated loopback bridge for this test
	})
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.SetPreflightHTTPClient(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			hdr := make(http.Header)
			hdr.Set("Content-Length", "1073741824") // 1 GiB
			return &http.Response{StatusCode: http.StatusOK, Header: hdr, ContentLength: 1073741824, Body: http.NoBody}, nil
		}),
	})

	inst, err := mgr.Launch(ctx, models.AppLaunchRequest{
		TemplateID:      "comfyui",
		SessionID:       sess.ID,
		SelectedModelID: "blank",
	})
	if err != nil {
		t.Fatalf("launch comfyui with bridge failed: %v", err)
	}
	if !inst.LocalBridgeActive || inst.LocalURL == "" {
		t.Fatalf("expected active local bridge URL, got %+v", inst)
	}

	// Cross-origin request MUST be rejected with 403 Forbidden.
	badReq, _ := http.NewRequest(http.MethodGet, inst.LocalURL+"/_colabhive/cloud-download/presets", nil)
	badReq.Header.Set("Origin", "https://evil.example.com")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		// Inside restricted sandbox without loopback access, skip live HTTP assertions cleanly.
		if strings.Contains(err.Error(), "forbidden by its access permissions") {
			t.Skip("sandbox blocks loopback HTTP dial")
		}
		t.Fatalf("cross-origin probe failed: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin cloud-download, got %d", badResp.StatusCode)
	}

	// Same-origin presets + preflight + confirm succeed cleanly without any admin token!
	okReq, _ := http.NewRequest(http.MethodGet, inst.LocalURL+"/_colabhive/cloud-download/presets", nil)
	okReq.Header.Set("Origin", inst.LocalURL)
	okResp, err := http.DefaultClient.Do(okReq)
	if err != nil {
		t.Fatalf("same-origin presets failed: %v", err)
	}
	defer okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 presets, got %d", okResp.StatusCode)
	}
	var pBody struct {
		InstanceID string                             `json:"instance_id"`
		Presets    []appstore.CuratedComfyCloudPreset `json:"presets"`
	}
	if err := json.NewDecoder(okResp.Body).Decode(&pBody); err != nil {
		t.Fatalf("decode presets: %v", err)
	}
	if pBody.InstanceID != inst.ID || len(pBody.Presets) < 4 {
		t.Fatalf("unexpected presets response: %+v", pBody)
	}

	// Preflight 1 MiniMax H3 file through bridge -> confirm -> reaches ready with 0 fresh GPUs allocated.
	prePayload := `{"workflow_name":"MiniMax H3","items":[{"filename":"minimax_h3_audio_vae_fp32.safetensors","category":"vae","url":"https://huggingface.co/Comfy-Org/MiniMax-H3/resolve/main/vae/minimax_h3_audio_vae_fp32.safetensors"}]}`
	preReq, _ := http.NewRequest(http.MethodPost, inst.LocalURL+"/_colabhive/cloud-download/preflight", strings.NewReader(prePayload))
	preReq.Header.Set("Content-Type", "application/json")
	preReq.Header.Set("Origin", inst.LocalURL)
	preResp, err := http.DefaultClient.Do(preReq)
	if err != nil {
		t.Fatalf("bridge preflight failed: %v", err)
	}
	defer preResp.Body.Close()
	if preResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 from bridge preflight, got %d", preResp.StatusCode)
	}
	var op models.Operation
	if err := json.NewDecoder(preResp.Body).Decode(&op); err != nil {
		t.Fatalf("decode preflight op: %v", err)
	}
	if op.InstanceID != inst.ID || op.Plan == nil || op.Plan.PlanVersion == "" {
		t.Fatalf("unexpected bridge preflight op: %+v", op)
	}

	confPayload, _ := json.Marshal(map[string]string{"op_id": op.ID, "plan_version": op.Plan.PlanVersion})
	confReq, _ := http.NewRequest(http.MethodPost, inst.LocalURL+"/_colabhive/cloud-download/confirm", strings.NewReader(string(confPayload)))
	confReq.Header.Set("Content-Type", "application/json")
	confReq.Header.Set("Origin", inst.LocalURL)
	confResp, err := http.DefaultClient.Do(confReq)
	if err != nil {
		t.Fatalf("bridge confirm failed: %v", err)
	}
	confResp.Body.Close()
	if confResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from bridge confirm, got %d", confResp.StatusCode)
	}

	// Poll bridge status endpoint until ready.
	_ = httptest.NewRecorder()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		stResp, sErr := http.Get(inst.LocalURL + "/_colabhive/cloud-download/status?id=" + op.ID)
		if sErr == nil {
			var cur models.Operation
			_ = json.NewDecoder(stResp.Body).Decode(&cur)
			stResp.Body.Close()
			if cur.Phase == models.OpPhaseReady {
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("bridge cloud-download operation did not reach ready in time")
}
