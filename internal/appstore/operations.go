package appstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/colabhive/colabhive/internal/checkpoint"
	"github.com/colabhive/colabhive/internal/models"
)

var (
	// ErrOperationNotFound is returned (HTTP 404) when an operation ID does not exist.
	ErrOperationNotFound = errors.New("operation not found")

	// ErrOperationConflict is returned (HTTP 409) on idempotency mismatch, generation mismatch,
	// expired/mismatched plan version, or trying to cancel an already-ready operation.
	ErrOperationConflict = errors.New("operation conflict")

	// ErrOperationInvalid is returned (HTTP 400) for malformed operation payloads.
	ErrOperationInvalid = errors.New("invalid operation request")
)

const (
	maxAsyncLaunchCeiling  = 45 * time.Minute
	comfyPlanTTL           = 20 * time.Minute
	comfyDownloadCeiling   = 35 * time.Minute
	maxOperationLogs       = 160
	comfyDiskHeadroomBytes = 1024 * 1024 * 1024 // 1 GB safety headroom
)

type managedOperation struct {
	mu             sync.Mutex
	op             *models.Operation
	payloadHash    string
	cancelFn       context.CancelFunc
	launchReq      *models.AppLaunchRequest
	installReq     *models.ComfyModelInstallRequest
	targetSession  string
	targetLeaseID  string
	targetAppDir   string
	targetPort     int
	reusedSession  bool
	activeDownload bool
}

// SetControlPlaneOrigin configures the local ColabHive UI origin linked from non-intrusive
// companion extensions (e.g. "http://127.0.0.1:7860"). Never carries any credentials.
func (m *Manager) SetControlPlaneOrigin(origin string) {
	trimmed := strings.TrimRight(strings.TrimSpace(origin), "/")
	if trimmed == "" {
		return
	}
	m.mu.Lock()
	m.controlPlaneOrigin = trimmed
	m.mu.Unlock()
}

// SetPreflightHTTPClient overrides the HTTP client used for model HEAD preflight (used in tests).
func (m *Manager) SetPreflightHTTPClient(hc *http.Client) {
	m.mu.Lock()
	m.preflightHTTPClient = hc
	m.mu.Unlock()
}

func (m *Manager) getPreflightHTTPClient() *http.Client {
	m.mu.RLock()
	hc := m.preflightHTTPClient
	m.mu.RUnlock()
	if hc != nil {
		return hc
	}
	return &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 6 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "https" {
				return errors.New("blocked non-HTTPS redirect")
			}
			return nil
		},
	}
}

func hashCanonicalPayload(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func cloneOperation(op *models.Operation) *models.Operation {
	if op == nil {
		return nil
	}
	cp := *op
	if op.Binding != nil {
		b := *op.Binding
		cp.Binding = &b
	}
	if op.Progress != nil {
		p := *op.Progress
		if op.Progress.Percent != nil {
			v := *op.Progress.Percent
			p.Percent = &v
		}
		cp.Progress = &p
	}
	if op.Cleanup != nil {
		c := *op.Cleanup
		cp.Cleanup = &c
	}
	if op.Plan != nil {
		pl := *op.Plan
		pl.Items = append([]models.ComfyModelInstallItem(nil), op.Plan.Items...)
		pl.UnknownItems = append([]models.ComfyModelUnknownItem(nil), op.Plan.UnknownItems...)
		cp.Plan = &pl
	}
	if op.Instance != nil {
		cp.Instance = cloneAppInstance(op.Instance)
	}
	if len(op.Logs) > 0 {
		cp.Logs = append([]string(nil), op.Logs...)
	}
	if op.CompletedAt != nil {
		t := *op.CompletedAt
		cp.CompletedAt = &t
	}
	return &cp
}

func appendOpLogLocked(op *models.Operation, line string) {
	msg := strings.TrimSpace(checkpoint.RedactEmailStrings(line))
	if msg == "" {
		return
	}
	if len(op.Logs) > 0 && strings.HasSuffix(op.Logs[len(op.Logs)-1], msg) {
		return
	}
	stamped := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg)
	op.Logs = append(op.Logs, stamped)
	op.LogTotal++
	if len(op.Logs) > maxOperationLogs {
		op.Logs = append([]string(nil), op.Logs[len(op.Logs)-maxOperationLogs:]...)
	}
}

func (m *Manager) publishOperationEvent(op *models.Operation) {
	if m.hub == nil || op == nil {
		return
	}
	m.hub.Publish(models.WSEvent{
		Type:      models.WSEventOperation,
		Timestamp: time.Now().UTC(),
		Payload:   cloneOperation(op),
	})
}

// ListOperations returns active and recent terminal operations sorted newest-first.
func (m *Manager) ListOperations(activeOnly bool) []*models.Operation {
	m.opsMu.RLock()
	entries := make([]*managedOperation, 0, len(m.ops))
	for _, mo := range m.ops {
		if mo != nil {
			entries = append(entries, mo)
		}
	}
	m.opsMu.RUnlock()

	out := make([]*models.Operation, 0, len(entries))
	for _, mo := range entries {
		mo.mu.Lock()
		if !activeOnly || !isTerminalOpPhase(mo.op.Phase) {
			out = append(out, cloneOperation(mo.op))
		}
		mo.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// GetOperation returns a single operation snapshot, optionally slicing logs after logCursor.
func (m *Manager) GetOperation(id string, logCursor int) (*models.Operation, error) {
	m.opsMu.RLock()
	mo := m.ops[strings.TrimSpace(id)]
	m.opsMu.RUnlock()
	if mo == nil {
		return nil, ErrOperationNotFound
	}
	mo.mu.Lock()
	cp := cloneOperation(mo.op)
	mo.mu.Unlock()
	if logCursor > 0 && len(cp.Logs) > 0 {
		dropped := cp.LogTotal - len(cp.Logs)
		if dropped < 0 {
			dropped = 0
		}
		rel := logCursor - dropped
		if rel >= len(cp.Logs) {
			cp.Logs = nil
		} else if rel > 0 {
			cp.Logs = cp.Logs[rel:]
		}
	}
	return cp, nil
}

func isTerminalOpPhase(p models.OperationPhase) bool {
	switch p {
	case models.OpPhaseReady, models.OpPhaseCanceled, models.OpPhaseFailed, models.OpPhaseCleanupFailed:
		return true
	default:
		return false
	}
}

// CreateOperation implements `POST /api/v1/operations` for both persistent async `app_launch`
// and two-phase preflight-then-confirm `comfy_model_install`.
func (m *Manager) CreateOperation(
	ctx context.Context,
	req models.CreateOperationRequest,
	idempotencyKey string,
) (*models.Operation, bool, error) {
	idemKey := strings.TrimSpace(idempotencyKey)
	payloadHash := hashCanonicalPayload(req)

	if idemKey != "" {
		m.opsMu.RLock()
		existingID := m.opIdem[idemKey]
		existingMO := m.ops[existingID]
		m.opsMu.RUnlock()
		if existingMO != nil {
			existingMO.mu.Lock()
			if existingMO.payloadHash != payloadHash {
				existingMO.mu.Unlock()
				return nil, false, fmt.Errorf("%w: idempotency key %q reused with different payload", ErrOperationConflict, idemKey)
			}
			snap := cloneOperation(existingMO.op)
			existingMO.mu.Unlock()
			return snap, true, nil
		}
	}

	switch req.Kind {
	case models.OperationKindAppLaunch:
		if req.Launch == nil {
			return nil, false, fmt.Errorf("%w: launch payload is required for kind=app_launch", ErrOperationInvalid)
		}
		op, err := m.createAppLaunchOperation(ctx, *req.Launch, idemKey, payloadHash)
		return op, false, err
	case models.OperationKindComfyModelInstall:
		if req.ComfyModel == nil {
			return nil, false, fmt.Errorf("%w: comfy_model payload is required for kind=comfy_model_install", ErrOperationInvalid)
		}
		op, err := m.createComfyModelInstallOperation(ctx, *req.ComfyModel, idemKey, payloadHash)
		return op, false, err
	default:
		return nil, false, fmt.Errorf("%w: unsupported operation kind %q", ErrOperationInvalid, req.Kind)
	}
}

func (m *Manager) createAppLaunchOperation(
	ctx context.Context,
	launchReq models.AppLaunchRequest,
	idemKey string,
	payloadHash string,
) (*models.Operation, error) {
	// Fast synchronous validation BEFORE persisting accepted operation.
	if strings.TrimSpace(launchReq.TemplateID) == "" {
		return nil, fmt.Errorf("%w: template_id is required", ErrOperationInvalid)
	}
	if strings.TrimSpace(launchReq.SessionID) != "" && launchReq.QueueRetryEnabled {
		return nil, fmt.Errorf("%w: session_id (reuse) cannot be combined with queue_retry_enabled", ErrOperationInvalid)
	}
	if launchReq.GPUCount > 0 && len(launchReq.GPUIndices) > 0 && len(launchReq.GPUIndices) != launchReq.GPUCount {
		return nil, fmt.Errorf("%w: gpu_count (%d) does not match gpu_indices length (%d)", ErrOperationInvalid, launchReq.GPUCount, len(launchReq.GPUIndices))
	}
	tpl, _, ok := m.resolveTemplateAndPlugin(launchReq.TemplateID)
	if !ok {
		return nil, fmt.Errorf("%w: unknown app template %q", ErrOperationInvalid, launchReq.TemplateID)
	}
	modelCfg, mErr := resolveLaunchModelConfig(tpl, launchReq)
	if mErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrOperationInvalid, mErr)
	}

	// Enforce hard model VRAM check unless explicitly overridden by user.
	requiredVRAM := modelMinVRAMForConfig(tpl, modelCfg.id)
	targetGPU := launchReq.PreferredGPU
	if strings.TrimSpace(launchReq.SessionID) != "" && m.rt != nil {
		if sess, sErr := m.rt.GetSession(ctx, strings.TrimSpace(launchReq.SessionID)); sErr == nil && sess != nil {
			targetGPU = sess.Accelerator
		}
	}
	if targetGPU == "" {
		if modelCfg.recommendedGPU != "" {
			targetGPU = modelCfg.recommendedGPU
		} else {
			targetGPU = tpl.RecommendedGPU
		}
	}
	if requiredVRAM > 0 && !launchReq.IgnoreVRAMWarning {
		availVRAM := AcceleratorVRAMGB(targetGPU)
		if availVRAM > 0 && availVRAM < requiredVRAM {
			return nil, fmt.Errorf("%w: model_vram_incompatible: selected GPU %s (%dGB) is below model minimum (%dGB VRAM); pick a larger GPU or set ignore_vram_warning=true", ErrOperationInvalid, targetGPU, availVRAM, requiredVRAM)
		}
	}

	opID := models.NewPrefixedID("op_")
	launchReq.LaunchOpID = opID
	now := time.Now().UTC()
	bindingGen := m.bindingSeq.Add(1)
	reused := strings.TrimSpace(launchReq.SessionID) != ""
	pct := 5
	initialPhase := models.OpPhaseAllocating
	stepEn := fmt.Sprintf("Allocating %s GPU...", targetGPU)
	stepZh := fmt.Sprintf("正在申请 %s 云端显卡...", targetGPU)
	if reused {
		initialPhase = models.OpPhaseAttaching
		stepEn = fmt.Sprintf("Attaching existing GPU session %s...", launchReq.SessionID)
		stepZh = fmt.Sprintf("正在直连复用已有显卡 %s...", launchReq.SessionID)
	}

	op := &models.Operation{
		ID:                opID,
		Kind:              models.OperationKindAppLaunch,
		Phase:             models.OpPhaseAccepted,
		Revision:          1,
		ControlGeneration: 1,
		IdempotencyKey:    idemKey,
		TemplateID:        tpl.ID,
		TargetLabel:       firstStr(tpl.NameZh, tpl.Name),
		Binding: &models.OperationBinding{
			OperationID:       opID,
			SessionID:         strings.TrimSpace(launchReq.SessionID),
			BindingGeneration: bindingGen,
			ReusedSession:     reused,
			TemplateID:        tpl.ID,
		},
		Progress: &models.OperationProgress{
			Stage:      "acquire_gpu",
			StageIndex: 1,
			StageTotal: 4,
			Percent:    &pct,
			Message:    stepEn,
			MessageZh:  stepZh,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	appendOpLogLocked(op, stepZh)

	// CRITICAL P0 FIX: Decouple launch lifecycle completely from incoming HTTP `r.Context()`!
	// Refreshing or closing the browser drawer will NEVER abort the cloud deployment.
	opCtx, opCancel := context.WithTimeout(m.stopCtx, maxAsyncLaunchCeiling)
	mo := &managedOperation{
		op:            op,
		payloadHash:   payloadHash,
		cancelFn:      opCancel,
		launchReq:     &launchReq,
		reusedSession: reused,
		targetSession: strings.TrimSpace(launchReq.SessionID),
	}

	m.opsMu.Lock()
	if m.ops == nil {
		m.ops = make(map[string]*managedOperation)
	}
	if m.opIdem == nil {
		m.opIdem = make(map[string]string)
	}
	m.ops[opID] = mo
	if idemKey != "" {
		m.opIdem[idemKey] = opID
	}
	m.opsMu.Unlock()

	snap := cloneOperation(op)
	m.publishOperationEvent(snap)

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer opCancel()

		mo.mu.Lock()
		if mo.op.Phase == models.OpPhaseAccepted {
			mo.op.Phase = initialPhase
			mo.op.Revision++
			mo.op.UpdatedAt = time.Now().UTC()
		}
		m.publishOperationEvent(cloneOperation(mo.op))
		mo.mu.Unlock()

		inst, err := m.Launch(opCtx, launchReq)

		mo.mu.Lock()
		nowEnd := time.Now().UTC()
		if inst != nil {
			mo.op.InstanceID = inst.ID
			mo.op.Instance = cloneAppInstance(inst)
			if mo.op.Binding != nil {
				mo.op.Binding.InstanceID = inst.ID
				if inst.SessionID != "" {
					mo.op.Binding.SessionID = inst.SessionID
				}
				if inst.LeaseID != "" {
					mo.op.Binding.LeaseID = inst.LeaseID
				}
			}
		}

		if err == nil && inst != nil {
			// If cancel raced right at the finish line and won, honor cancel state cleanly.
			if mo.op.Phase == models.OpPhaseCancelRequested || mo.op.Phase == models.OpPhaseCanceled {
				mo.mu.Unlock()
				return
			}
			full := 100
			mo.op.Phase = models.OpPhaseReady
			mo.op.Progress = &models.OperationProgress{
				Stage:      "ready",
				StageIndex: 4,
				StageTotal: 4,
				Percent:    &full,
				Message:    inst.StatusStep,
				MessageZh:  inst.StatusStepZh,
			}
			appendOpLogLocked(mo.op, firstStr(inst.StatusStepZh, "部署已完成"))
		} else {
			canceled := errors.Is(err, context.Canceled) || mo.op.Phase == models.OpPhaseCancelRequested
			cleanup := buildOperationCleanupReceipt(inst, mo.reusedSession, err, canceled)
			mo.op.Cleanup = cleanup
			if canceled {
				if cleanup.Status == "cleanup_failed" {
					mo.op.Phase = models.OpPhaseCleanupFailed
				} else {
					mo.op.Phase = models.OpPhaseCanceled
				}
				mo.op.Error = ""
				appendOpLogLocked(mo.op, firstStr(cleanup.MessageZh, "已取消部署"))
			} else {
				if cleanup.Status == "cleanup_failed" {
					mo.op.Phase = models.OpPhaseCleanupFailed
				} else {
					mo.op.Phase = models.OpPhaseFailed
				}
				if err != nil {
					mo.op.Error = sanitizeAppStoreError(err)
					appendOpLogLocked(mo.op, "部署失败："+mo.op.Error)
				}
			}
		}
		mo.op.Revision++
		mo.op.UpdatedAt = nowEnd
		mo.op.CompletedAt = &nowEnd
		finalSnap := cloneOperation(mo.op)
		mo.mu.Unlock()
		m.publishOperationEvent(finalSnap)
	}()

	return snap, nil
}

func buildOperationCleanupReceipt(inst *models.AppInstance, reused bool, err error, canceled bool) *models.OperationCleanup {
	if inst != nil && inst.CleanupStatus != "" {
		switch inst.CleanupStatus {
		case "detached":
			return &models.OperationCleanup{
				Status:       "detached",
				RetainedGPU:  true,
				StillBilling: true,
				Message:      "App stopped; reused GPU session remains online (may still be billing).",
				MessageZh:    "已停止应用 · 复用的云端显卡仍在线（如在计费请按需在工作台释放）",
			}
		case "released":
			return &models.OperationCleanup{
				Status:       "released",
				RetainedGPU:  false,
				StillBilling: false,
				Message:      "App stopped and cloud GPU session released.",
				MessageZh:    "已关闭并释放云端显卡",
			}
		case "cleanup_failed":
			return &models.OperationCleanup{
				Status:       "cleanup_failed",
				RetainedGPU:  true,
				StillBilling: true,
				Error:        inst.ErrorMessage,
				Message:      "Cleanup failed — GPU session may still be active; retry Stop.",
				MessageZh:    "清理显卡失败，请重试停止释放（不会因此新开显卡）",
			}
		case "none":
			return &models.OperationCleanup{
				Status:       "none",
				RetainedGPU:  false,
				StillBilling: false,
				Message:      "Canceled before GPU allocation.",
				MessageZh:    "已取消启动（尚未分配云端显卡）",
			}
		}
	}
	if inst == nil || inst.SessionID == "" {
		if reused {
			return &models.OperationCleanup{
				Status:       "detached",
				RetainedGPU:  true,
				StillBilling: true,
				Message:      "Reused GPU session preserved.",
				MessageZh:    "复用的云端显卡已保留（仍在线）",
			}
		}
		return &models.OperationCleanup{
			Status:       "none",
			RetainedGPU:  false,
			StillBilling: false,
			Message:      "No cloud GPU session was held.",
			MessageZh:    "未占用云端显卡会话",
		}
	}
	if canceled {
		return &models.OperationCleanup{
			Status:       "cleanup_pending",
			RetainedGPU:  true,
			StillBilling: true,
			Message:      "Cleanup in progress for cloud GPU session.",
			MessageZh:    "正在清理云端显卡会话…",
		}
	}
	errMsg := ""
	if err != nil {
		errMsg = sanitizeAppStoreError(err)
	}
	return &models.OperationCleanup{
		Status:       "cleanup_failed",
		RetainedGPU:  true,
		StillBilling: true,
		Error:        errMsg,
		Message:      "Cleanup outcome unconfirmed — verify GPU session in Workbench.",
		MessageZh:    "清理状态待确认，请在工作台核查显卡是否已释放",
	}
}

// syncLaunchOperationProgress mirrors instance-level bootstrap updates onto its linked async Operation.
func (m *Manager) syncLaunchOperationProgress(inst *models.AppInstance) {
	if inst == nil || strings.TrimSpace(inst.LaunchOpID) == "" {
		return
	}
	m.opsMu.RLock()
	mo := m.ops[inst.LaunchOpID]
	m.opsMu.RUnlock()
	if mo == nil {
		return
	}
	mo.mu.Lock()
	if isTerminalOpPhase(mo.op.Phase) || mo.op.Phase == models.OpPhaseCancelRequested {
		mo.mu.Unlock()
		return
	}
	mo.op.InstanceID = inst.ID
	mo.op.Instance = cloneAppInstance(inst)
	if mo.op.Binding != nil {
		mo.op.Binding.InstanceID = inst.ID
		if inst.SessionID != "" {
			mo.op.Binding.SessionID = inst.SessionID
		}
		if inst.LeaseID != "" {
			mo.op.Binding.LeaseID = inst.LeaseID
		}
	}
	if inst.Progress != nil {
		p := *inst.Progress
		if inst.Progress.Percent != nil {
			v := *inst.Progress.Percent
			p.Percent = &v
		}
		mo.op.Progress = &p
		switch p.Stage {
		case "acquire_gpu":
			if strings.Contains(inst.StatusStep, "Waitlist") || strings.Contains(inst.StatusStepZh, "候补") {
				mo.op.Phase = models.OpPhaseWaiting
			} else if mo.reusedSession {
				mo.op.Phase = models.OpPhaseAttaching
			} else {
				mo.op.Phase = models.OpPhaseAllocating
			}
		case "setup_env":
			mo.op.Phase = models.OpPhasePreparing
		case "download_models":
			mo.op.Phase = models.OpPhaseAssets
		case "verify":
			mo.op.Phase = models.OpPhaseVerifying
		}
	} else {
		pct := inst.ProgressPct
		stage := "acquire_gpu"
		stageIdx := 1
		if pct >= 90 {
			stage = "verify"
			stageIdx = 4
			mo.op.Phase = models.OpPhaseVerifying
		} else if pct >= 62 {
			stage = "download_models"
			stageIdx = 3
			mo.op.Phase = models.OpPhaseAssets
		} else if pct >= 45 {
			stage = "setup_env"
			stageIdx = 2
			mo.op.Phase = models.OpPhasePreparing
		} else if strings.Contains(inst.StatusStepZh, "候补") {
			mo.op.Phase = models.OpPhaseWaiting
		}
		mo.op.Progress = &models.OperationProgress{
			Stage:      stage,
			StageIndex: stageIdx,
			StageTotal: 4,
			Percent:    &pct,
			Message:    inst.StatusStep,
			MessageZh:  inst.StatusStepZh,
		}
	}
	if len(inst.DeployLogs) > 0 {
		appendOpLogLocked(mo.op, inst.DeployLogs[len(inst.DeployLogs)-1])
	}
	mo.op.Revision++
	mo.op.UpdatedAt = time.Now().UTC()
	snap := cloneOperation(mo.op)
	mo.mu.Unlock()
	m.publishOperationEvent(snap)
}

// createComfyModelInstallOperation runs read-only preflight for cloud-side ComfyUI model installation
// and transitions the operation to `awaiting_confirmation` with an explicit `plan_version`.
func (m *Manager) createComfyModelInstallOperation(
	ctx context.Context,
	req models.ComfyModelInstallRequest,
	idemKey string,
	payloadHash string,
) (*models.Operation, error) {
	instID := strings.TrimSpace(req.InstanceID)
	if instID == "" {
		return nil, fmt.Errorf("%w: instance_id is required", ErrOperationInvalid)
	}
	if len(req.Items) == 0 {
		return nil, fmt.Errorf("%w: at least one model item is required", ErrOperationInvalid)
	}
	if len(req.Items) > 24 {
		return nil, fmt.Errorf("%w: at most 24 models may be installed in a single operation", ErrOperationInvalid)
	}

	m.mu.RLock()
	mi, exists := m.instances[instID]
	var instSnap *models.AppInstance
	var provider models.ProviderType
	var leaseID string
	if exists && mi != nil && mi.inst != nil {
		instSnap = cloneAppInstance(mi.inst)
		provider = mi.inst.Provider
		leaseID = mi.inst.LeaseID
	}
	m.mu.RUnlock()

	if instSnap == nil {
		return nil, ErrAppInstanceNotFound
	}
	if instSnap.TemplateID != "comfyui" {
		return nil, fmt.Errorf("%w: instance %s is %q, not comfyui", ErrOperationInvalid, instID, instSnap.TemplateID)
	}
	if instSnap.State != models.AppStateRunning || instSnap.SessionID == "" {
		return nil, fmt.Errorf("%w: comfyui instance %s is not running with an active cloud GPU session", ErrOperationConflict, instID)
	}
	// Codex security boundary: on shared SSH hosts without isolated per-session ComfyUI model dirs,
	// do not blindly write into a shared `/content/ComfyUI/models` directory.
	if provider == models.ProviderSSH {
		return nil, fmt.Errorf("%w: cloud model installer is disabled on shared SSH hosts until per-session model directory isolation is enabled", ErrOperationInvalid)
	}

	appDir := "/content/ComfyUI"
	validItems := make([]models.ComfyModelInstallItem, 0, len(req.Items))
	unknownItems := make([]models.ComfyModelUnknownItem, 0)
	seen := make(map[string]struct{})

	for _, raw := range req.Items {
		rawName := strings.TrimSpace(raw.Filename)
		rawURL := strings.TrimSpace(raw.URL)
		if rawURL == "" {
			unknownItems = append(unknownItems, models.ComfyModelUnknownItem{
				Name:     firstStr(rawName, "unknown_item"),
				Category: strings.TrimSpace(raw.Category),
				Reason:   "No trusted download URL provided; handle manually.",
				ReasonZh: "未提供可信下载链接，需手动处理（不阻塞其余模型安装）",
			})
			continue
		}

		cleanURL, host, derivedName, urlErr := ValidateComfyModelInstallURL(rawURL)
		if urlErr != nil {
			unknownItems = append(unknownItems, models.ComfyModelUnknownItem{
				Name:     firstStr(rawName, rawURL),
				Category: strings.TrimSpace(raw.Category),
				Reason:   urlErr.Error(),
				ReasonZh: "链接不在可信模型源白名单或格式无效：" + urlErr.Error(),
			})
			continue
		}

		cat, _, catOK := NormalizeComfyModelCategory(raw.Category)
		if !catOK {
			// Default fallback to checkpoints only if raw category was empty; reject explicit traversal/unknown!
			if strings.TrimSpace(raw.Category) == "" {
				cat = "checkpoints"
			} else {
				unknownItems = append(unknownItems, models.ComfyModelUnknownItem{
					Name:     firstStr(rawName, derivedName),
					Category: raw.Category,
					Reason:   fmt.Sprintf("Unrecognized model category %q", raw.Category),
					ReasonZh: fmt.Sprintf("无法识别的模型目录类别「%s」，需手动确认", raw.Category),
				})
				continue
			}
		}

		finalName := derivedName
		if rawName != "" {
			if checked, nErr := ValidateModelFilename(rawName); nErr == nil {
				finalName = checked
			}
		}
		dedupKey := cat + "/" + strings.ToLower(finalName)
		if _, dup := seen[dedupKey]; dup {
			continue
		}
		seen[dedupKey] = struct{}{}

		validItems = append(validItems, models.ComfyModelInstallItem{
			Filename:   finalName,
			Category:   cat,
			URL:        cleanURL,
			SourceHost: host,
			Status:     "pending",
		})
	}

	// Read-only preflight 1: Probe HEAD content-length for each valid item (best-effort; never fabricates size).
	hc := m.getPreflightHTTPClient()
	for i := range validItems {
		size, known := probeRemoteFileSize(ctx, hc, validItems[i].URL)
		validItems[i].SizeBytes = size
		validItems[i].SizeKnown = known
	}

	// Read-only preflight 2: Inspect existing files & real free disk space on the bound cloud GPU VM.
	diskFree, diskKnown, presentMap := m.probeRemoteComfyDiskAndFiles(ctx, instSnap.SessionID, appDir, validItems)
	var totalDownloadBytes int64
	unknownSizeCount := 0
	for i := range validItems {
		key := validItems[i].Category + "/" + validItems[i].Filename
		if presentMap[key] {
			validItems[i].AlreadyPresent = true
			validItems[i].Status = "present"
			continue
		}
		if validItems[i].SizeKnown && validItems[i].SizeBytes > 0 {
			totalDownloadBytes += validItems[i].SizeBytes
		} else {
			unknownSizeCount++
		}
	}

	diskSufficient := true
	if diskKnown && totalDownloadBytes > 0 {
		diskSufficient = diskFree >= totalDownloadBytes+comfyDiskHeadroomBytes
	}

	sessionVRAM := AcceleratorVRAMGB(instSnap.AssignedGPU)
	requiredVRAM := EstimateModelVRAMGB(totalDownloadBytes)
	vramSufficient := sessionVRAM == 0 || requiredVRAM == 0 || sessionVRAM >= requiredVRAM

	now := time.Now().UTC()
	opID := models.NewPrefixedID("op_")
	planVer := models.NewPrefixedID("plan_")
	plan := &models.ComfyModelInstallPlan{
		PlanVersion:        planVer,
		InstanceID:         instSnap.ID,
		SessionID:          instSnap.SessionID,
		WorkflowName:       strings.TrimSpace(req.WorkflowName),
		TargetDir:          appDir + "/models",
		Items:              validItems,
		UnknownItems:       unknownItems,
		TotalDownloadBytes: totalDownloadBytes,
		UnknownSizeCount:   unknownSizeCount,
		DiskFreeBytes:      diskFree,
		DiskKnown:          diskKnown,
		DiskSufficient:     diskSufficient,
		RequiredVRAMGB:     requiredVRAM,
		SessionVRAMGB:      sessionVRAM,
		VRAMSufficient:     vramSufficient,
		CreatedAt:          now,
		ExpiresAt:          now.Add(comfyPlanTTL),
	}

	op := &models.Operation{
		ID:                opID,
		Kind:              models.OperationKindComfyModelInstall,
		Phase:             models.OpPhaseAwaitingConfirmation,
		Revision:          1,
		ControlGeneration: 1,
		IdempotencyKey:    idemKey,
		InstanceID:        instSnap.ID,
		TemplateID:        "comfyui",
		TargetLabel:       fmt.Sprintf("ComfyUI 云端装模型（%s）", instSnap.AssignedGPU),
		Binding: &models.OperationBinding{
			OperationID:       opID,
			InstanceID:        instSnap.ID,
			SessionID:         instSnap.SessionID,
			LeaseID:           leaseID,
			BindingGeneration: m.bindingSeq.Add(1),
			ReusedSession:     instSnap.ReusedSession,
			TemplateID:        "comfyui",
		},
		Plan:      plan,
		CreatedAt: now,
		UpdatedAt: now,
	}
	appendOpLogLocked(op, fmt.Sprintf("预检完成：可安装 %d 项，需手动处理 %d 项，等待确认后开始写入云端 GPU", len(validItems), len(unknownItems)))

	mo := &managedOperation{
		op:            op,
		payloadHash:   payloadHash,
		installReq:    &req,
		targetSession: instSnap.SessionID,
		targetLeaseID: leaseID,
		targetAppDir:  appDir,
		targetPort:    instSnap.RemotePort,
		reusedSession: instSnap.ReusedSession,
	}

	m.opsMu.Lock()
	if m.ops == nil {
		m.ops = make(map[string]*managedOperation)
	}
	if m.opIdem == nil {
		m.opIdem = make(map[string]string)
	}
	m.ops[opID] = mo
	if idemKey != "" {
		m.opIdem[idemKey] = opID
	}
	m.opsMu.Unlock()

	snap := cloneOperation(op)
	m.publishOperationEvent(snap)
	return snap, nil
}

func probeRemoteFileSize(ctx context.Context, hc *http.Client, rawURL string) (int64, bool) {
	if hc == nil {
		return 0, false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodHead, rawURL, nil)
	if err != nil {
		return 0, false
	}
	req.Header.Set("User-Agent", "ColabHive/1.2.1")
	resp, err := hc.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 400 && resp.ContentLength > 0 {
		return resp.ContentLength, true
	}
	if cl := strings.TrimSpace(resp.Header.Get("Content-Length")); cl != "" {
		if n, parseErr := strconv.ParseInt(cl, 10, 64); parseErr == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}

func (m *Manager) probeRemoteComfyDiskAndFiles(
	ctx context.Context,
	sessionID string,
	appDir string,
	items []models.ComfyModelInstallItem,
) (diskFree int64, diskKnown bool, present map[string]bool) {
	present = make(map[string]bool)
	if m.rt == nil || sessionID == "" {
		return 0, false, present
	}
	type checkSpec struct {
		Key  string `json:"key"`
		Path string `json:"path"`
	}
	specs := make([]checkSpec, 0, len(items))
	for _, it := range items {
		_, sub, ok := NormalizeComfyModelCategory(it.Category)
		if !ok {
			continue
		}
		specs = append(specs, checkSpec{
			Key:  it.Category + "/" + it.Filename,
			Path: appDir + "/" + sub + "/" + it.Filename,
		})
	}
	specsJSON, _ := json.Marshal(specs)
	script := fmt.Sprintf(`import json, os, shutil
specs = json.loads(%s)
target = %s
try:
    os.makedirs(target, exist_ok=True)
    free_b = int(shutil.disk_usage(target).free)
except Exception:
    free_b = -1
present = {}
for item in specs:
    p = item["path"]
    present[item["key"]] = bool(os.path.isfile(p) and os.path.getsize(p) > 0)
print("COLABHIVE_MODEL_PREFLIGHT:" + json.dumps({"disk_free": free_b, "present": present}))
`, strconv.Quote(string(specsJSON)), strconv.Quote(appDir))

	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res, err := m.rt.ExecuteCode(probeCtx, models.KernelExecRequest{
		SessionID:               sessionID,
		Code:                    script,
		Silent:                  false,
		StoreHistory:            false,
		IdleTimeoutSec:          15,
		CallerName:              "comfy-model-preflight",
		SuppressOutputBroadcast: true,
	})
	if err != nil || res == nil {
		return 0, false, present
	}
	idx := strings.Index(res.Stdout, "COLABHIVE_MODEL_PREFLIGHT:")
	if idx < 0 {
		return 0, false, present
	}
	line := res.Stdout[idx+len("COLABHIVE_MODEL_PREFLIGHT:"):]
	if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
		line = line[:nl]
	}
	var parsed struct {
		DiskFree int64           `json:"disk_free"`
		Present  map[string]bool `json:"present"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(line)), &parsed) != nil {
		return 0, false, present
	}
	if parsed.DiskFree >= 0 {
		diskFree = parsed.DiskFree
		diskKnown = true
	}
	for k, v := range parsed.Present {
		present[k] = v
	}
	return diskFree, diskKnown, present
}

// PatchOperation implements `PATCH /api/v1/operations/{id}` for `confirm` and `cancel`.
func (m *Manager) PatchOperation(ctx context.Context, id string, req models.PatchOperationRequest) (*models.Operation, error) {
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "confirm":
		return m.confirmComfyModelInstallOperation(ctx, id, req.PlanVersion)
	case "cancel":
		return m.cancelOperation(ctx, id, req.ExpectedControlGeneration, req.ReleaseGPU)
	default:
		return nil, fmt.Errorf("%w: unsupported action %q (allowed: confirm, cancel)", ErrOperationInvalid, req.Action)
	}
}

func (m *Manager) confirmComfyModelInstallOperation(ctx context.Context, id string, planVersion string) (*models.Operation, error) {
	m.opsMu.RLock()
	mo := m.ops[strings.TrimSpace(id)]
	m.opsMu.RUnlock()
	if mo == nil {
		return nil, ErrOperationNotFound
	}

	mo.mu.Lock()
	if mo.op.Kind != models.OperationKindComfyModelInstall || mo.op.Plan == nil {
		mo.mu.Unlock()
		return nil, fmt.Errorf("%w: operation %s does not accept plan confirmation", ErrOperationConflict, id)
	}
	// Idempotent confirm when already downloading or ready with matching planVersion.
	if (mo.op.Phase == models.OpPhaseAssets || mo.op.Phase == models.OpPhaseReady) &&
		(planVersion == "" || planVersion == mo.op.Plan.PlanVersion) {
		snap := cloneOperation(mo.op)
		mo.mu.Unlock()
		return snap, nil
	}
	if mo.op.Phase != models.OpPhaseAwaitingConfirmation {
		phase := mo.op.Phase
		mo.mu.Unlock()
		return nil, fmt.Errorf("%w: operation %s is in phase %q and cannot be confirmed", ErrOperationConflict, id, phase)
	}
	if strings.TrimSpace(planVersion) == "" || strings.TrimSpace(planVersion) != mo.op.Plan.PlanVersion {
		mo.mu.Unlock()
		return nil, fmt.Errorf("%w: plan_version mismatch", ErrOperationConflict)
	}
	if time.Now().UTC().After(mo.op.Plan.ExpiresAt) {
		mo.mu.Unlock()
		return nil, fmt.Errorf("%w: model install plan has expired; run preflight again", ErrOperationConflict)
	}

	// Verify instance is still running on the exact same session & lease.
	m.mu.RLock()
	mi := m.instances[mo.op.InstanceID]
	validTarget := mi != nil && mi.inst != nil &&
		mi.inst.State == models.AppStateRunning &&
		mi.inst.SessionID == mo.targetSession &&
		(mo.targetLeaseID == "" || mi.inst.LeaseID == mo.targetLeaseID)
	m.mu.RUnlock()
	if !validTarget {
		mo.mu.Unlock()
		return nil, fmt.Errorf("%w: target ComfyUI instance %s changed session or is no longer running", ErrOperationConflict, mo.op.InstanceID)
	}

	// Filter items that actually need downloading.
	pendingCount := 0
	for _, it := range mo.op.Plan.Items {
		if !it.AlreadyPresent {
			pendingCount++
		}
	}
	if pendingCount == 0 {
		full := 100
		now := time.Now().UTC()
		mo.op.Phase = models.OpPhaseReady
		mo.op.Progress = &models.OperationProgress{
			Stage:      "ready",
			StageIndex: 4,
			StageTotal: 4,
			Percent:    &full,
			Message:    "All requested models are already installed on this cloud GPU.",
			MessageZh:  "所选模型已全部存在于这台云端 GPU，无需重复下载",
		}
		mo.op.Revision++
		mo.op.UpdatedAt = now
		mo.op.CompletedAt = &now
		snap := cloneOperation(mo.op)
		mo.mu.Unlock()
		m.publishOperationEvent(snap)
		return snap, nil
	}

	opCtx, opCancel := context.WithTimeout(m.stopCtx, comfyDownloadCeiling)
	mo.cancelFn = opCancel
	mo.activeDownload = true
	zero := 0
	mo.op.Phase = models.OpPhaseAssets
	mo.op.ControlGeneration++
	mo.op.Progress = &models.OperationProgress{
		Stage:      "download_models",
		StageIndex: 3,
		StageTotal: 4,
		AssetIndex: 1,
		AssetTotal: pendingCount,
		Percent:    &zero,
		Message:    fmt.Sprintf("Downloading %d model(s) directly to cloud GPU...", pendingCount),
		MessageZh:  fmt.Sprintf("正在将 %d 个模型直接下载到云端 GPU...", pendingCount),
	}
	appendOpLogLocked(mo.op, fmt.Sprintf("已确认安装计划，开始将 %d 个模型直接下载到云端 GPU（不走本地硬盘）", pendingCount))
	mo.op.Revision++
	mo.op.UpdatedAt = time.Now().UTC()
	snap := cloneOperation(mo.op)
	mo.mu.Unlock()

	m.adjustInstanceActiveDownloads(mo.op.InstanceID, +1)
	m.publishOperationEvent(snap)

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer opCancel()
		defer m.adjustInstanceActiveDownloads(mo.op.InstanceID, -1)
		m.runComfyModelInstallWorker(opCtx, mo)
	}()

	return snap, nil
}

func (m *Manager) adjustInstanceActiveDownloads(instanceID string, delta int) {
	m.mu.Lock()
	if mi := m.instances[instanceID]; mi != nil {
		mi.activeDownloads += delta
		if mi.activeDownloads < 0 {
			mi.activeDownloads = 0
		}
		if mi.inst != nil {
			mi.inst.LastActiveAt = time.Now().UTC()
		}
	}
	m.mu.Unlock()
}

func (m *Manager) runComfyModelInstallWorker(ctx context.Context, mo *managedOperation) {
	mo.mu.Lock()
	plan := *mo.op.Plan
	items := append([]models.ComfyModelInstallItem(nil), plan.Items...)
	sessID := mo.targetSession
	appDir := mo.targetAppDir
	remotePort := mo.targetPort
	if remotePort <= 0 {
		remotePort = 8188
	}
	mo.mu.Unlock()

	toDownload := make([]int, 0, len(items))
	for idx, it := range items {
		if !it.AlreadyPresent {
			toDownload = append(toDownload, idx)
		}
	}
	totalToDownload := len(toDownload)
	var batchErr error

	for seqIdx, itemIdx := range toDownload {
		if ctx.Err() != nil {
			batchErr = ctx.Err()
			break
		}
		it := items[itemIdx]
		_, relSubdir, ok := NormalizeComfyModelCategory(it.Category)
		if !ok {
			batchErr = fmt.Errorf("invalid category %q", it.Category)
			break
		}

		mo.mu.Lock()
		mo.op.Plan.Items[itemIdx].Status = "downloading"
		pct := int(float64(seqIdx) / float64(totalToDownload) * 100.0)
		mo.op.Progress = &models.OperationProgress{
			Stage:      "download_models",
			StageIndex: 3,
			StageTotal: 4,
			AssetIndex: seqIdx + 1,
			AssetTotal: totalToDownload,
			AssetName:  it.Filename,
			TotalBytes: it.SizeBytes,
			Percent:    &pct,
			Message:    fmt.Sprintf("Downloading (%d/%d) %s to cloud GPU...", seqIdx+1, totalToDownload, it.Filename),
			MessageZh:  fmt.Sprintf("正在云端下载模型 (%d/%d)：%s", seqIdx+1, totalToDownload, it.Filename),
		}
		appendOpLogLocked(mo.op, fmt.Sprintf("开始云端下载 (%d/%d) %s → %s/%s", seqIdx+1, totalToDownload, it.Filename, appDir, relSubdir))
		mo.op.Revision++
		mo.op.UpdatedAt = time.Now().UTC()
		snap := cloneOperation(mo.op)
		mo.mu.Unlock()
		m.publishOperationEvent(snap)

		dlErr := m.executeRemoteSingleComfyModelDownload(ctx, sessID, appDir, relSubdir, it.Filename, it.URL, remotePort)
		if dlErr != nil {
			mo.mu.Lock()
			mo.op.Plan.Items[itemIdx].Status = "failed"
			mo.op.Plan.Items[itemIdx].Error = sanitizeAppStoreError(dlErr)
			mo.mu.Unlock()
			batchErr = dlErr
			break
		}

		mo.mu.Lock()
		mo.op.Plan.Items[itemIdx].Status = "installed"
		mo.op.Plan.Items[itemIdx].AlreadyPresent = true
		donePct := int(float64(seqIdx+1) / float64(totalToDownload) * 100.0)
		mo.op.Progress = &models.OperationProgress{
			Stage:           "download_models",
			StageIndex:      3,
			StageTotal:      4,
			AssetIndex:      seqIdx + 1,
			AssetTotal:      totalToDownload,
			AssetName:       it.Filename,
			DownloadedBytes: it.SizeBytes,
			TotalBytes:      it.SizeBytes,
			Percent:         &donePct,
			Message:         fmt.Sprintf("Installed (%d/%d) %s on cloud GPU", seqIdx+1, totalToDownload, it.Filename),
			MessageZh:       fmt.Sprintf("已装入云端 GPU (%d/%d)：%s", seqIdx+1, totalToDownload, it.Filename),
		}
		appendOpLogLocked(mo.op, fmt.Sprintf("已完成云端落盘 (%d/%d)：%s", seqIdx+1, totalToDownload, it.Filename))
		mo.op.Revision++
		mo.op.UpdatedAt = time.Now().UTC()
		snapDone := cloneOperation(mo.op)
		mo.mu.Unlock()
		m.publishOperationEvent(snapDone)

		// Bump instance activity timestamp so idle watchdog never interrupts multi-file installs.
		m.mu.Lock()
		if mi := m.instances[plan.InstanceID]; mi != nil && mi.inst != nil {
			mi.inst.LastActiveAt = time.Now().UTC()
		}
		m.mu.Unlock()
	}

	now := time.Now().UTC()
	mo.mu.Lock()
	mo.activeDownload = false
	if batchErr == nil {
		full := 100
		mo.op.Phase = models.OpPhaseReady
		mo.op.Progress = &models.OperationProgress{
			Stage:      "ready",
			StageIndex: 4,
			StageTotal: 4,
			AssetIndex: totalToDownload,
			AssetTotal: totalToDownload,
			Percent:    &full,
			Message:    fmt.Sprintf("Installed %d model(s) onto cloud GPU. Refresh ComfyUI canvas and click Run.", totalToDownload),
			MessageZh:  fmt.Sprintf("已将 %d 个模型装入云端 GPU（未重启显卡），回到 ComfyUI 点刷新/运行即可使用", totalToDownload),
		}
		appendOpLogLocked(mo.op, mo.op.Progress.MessageZh)
	} else if errors.Is(batchErr, context.Canceled) || mo.op.Phase == models.OpPhaseCancelRequested {
		mo.op.Phase = models.OpPhaseCanceled
		mo.op.Cleanup = &models.OperationCleanup{
			Status:       "none",
			RetainedGPU:  true,
			StillBilling: true,
			Message:      "Model install canceled; existing models and cloud GPU preserved.",
			MessageZh:    "已取消本次模型下载，已装模型与云端显卡不受影响",
		}
		appendOpLogLocked(mo.op, "已取消本次模型下载（已装模型与显卡均保留）")
	} else {
		mo.op.Phase = models.OpPhaseFailed
		mo.op.Error = sanitizeAppStoreError(batchErr)
		appendOpLogLocked(mo.op, "模型下载失败："+mo.op.Error)
	}
	mo.op.Revision++
	mo.op.UpdatedAt = now
	mo.op.CompletedAt = &now
	finalSnap := cloneOperation(mo.op)
	mo.mu.Unlock()
	m.publishOperationEvent(finalSnap)
}

func (m *Manager) executeRemoteSingleComfyModelDownload(
	ctx context.Context,
	sessionID string,
	appDir string,
	relSubdir string,
	filename string,
	cleanURL string,
	remotePort int,
) error {
	if m.rt == nil {
		return errors.New("runtime engine is unavailable")
	}
	safeSubdir, err := ensureSafeRelSubdir(relSubdir)
	if err != nil {
		return err
	}
	safeName, err := ValidateModelFilename(filename)
	if err != nil {
		return err
	}
	validURL, _, _, err := ValidateComfyModelInstallURL(cleanURL)
	if err != nil {
		return err
	}

	script := fmt.Sprintf(`import http.client, ipaddress, os, shutil, urllib.error, urllib.parse, urllib.request

app_dir = %s
rel_subdir = %s
fname = %s
url_str = %s
port = %d

dest_dir = os.path.join(app_dir, rel_subdir)
os.makedirs(dest_dir, exist_ok=True)
dest_path = os.path.join(dest_dir, fname)
tmp_path = dest_path + ".colabhive.downloading"

if os.path.isfile(dest_path) and os.path.getsize(dest_path) > 0:
    print("COLABHIVE_MODEL_OK:already_present")
else:
    class _SafeRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, req, fp, code, msg, headers, newurl):
            nxt = super().redirect_request(req, fp, code, msg, headers, newurl)
            if nxt is None:
                return None
            p = urllib.parse.urlparse(nxt.full_url)
            h = (p.hostname or "").lower()
            if p.scheme != "https" or not h or h in ("localhost", "127.0.0.1", "::1"):
                raise RuntimeError("blocked unsafe redirect destination")
            try:
                ip = ipaddress.ip_address(h)
                if ip.is_private or ip.is_loopback or ip.is_link_local or ip.is_reserved:
                    raise RuntimeError("blocked private IP redirect destination")
            except ValueError:
                pass
            if not (p.scheme == "https" and h in ("huggingface.co", "hf.co") and (p.port is None or p.port == 443)):
                nxt.remove_header("Authorization")
                nxt.remove_header("authorization")
                nxt.unredirected_hdrs.pop("Authorization", None)
                nxt.unredirected_hdrs.pop("authorization", None)
            return nxt

    opener = urllib.request.build_opener(_SafeRedirect())
    parsed = urllib.parse.urlparse(url_str)
    host = (parsed.hostname or "").lower()
    headers = {"User-Agent": "ColabHive/1.2.1"}
    hf_tok = os.environ.get("HF_TOKEN", "").strip()
    if hf_tok and host in ("huggingface.co", "hf.co"):
        headers["Authorization"] = f"Bearer {hf_tok}"

    req = urllib.request.Request(url_str, headers=headers)
    total_written = 0
    expected_len = None
    try:
        with opener.open(req, timeout=600) as resp:
            code = getattr(resp, "status", resp.getcode())
            if code != 200:
                raise RuntimeError(f"HTTP {code} downloading {fname}")
            cl = resp.headers.get("Content-Length")
            if cl and cl.isdigit():
                expected_len = int(cl)
                free_b = shutil.disk_usage(dest_dir).free
                if free_b < expected_len + 1024 * 1024 * 1024:
                    raise RuntimeError(f"insufficient cloud disk space for {fname}: need {expected_len/1e9:.2f}GB + 1GB headroom, only {free_b/1e9:.2f}GB free")
            with open(tmp_path, "wb") as out:
                while True:
                    chunk = resp.read(1024 * 1024)
                    if not chunk:
                        break
                    out.write(chunk)
                    total_written += len(chunk)
        if total_written <= 0:
            raise RuntimeError(f"downloaded file {fname} is empty")
        if expected_len is not None and expected_len > 0 and total_written != expected_len:
            raise RuntimeError(f"truncated download for {fname}: got {total_written} of {expected_len} bytes")
        if os.path.exists(dest_path) and os.path.getsize(dest_path) > 0:
            os.remove(tmp_path)
        else:
            os.replace(tmp_path, dest_path)
        # Best-effort cache poke on ComfyUI (never restarts VM)
        try:
            conn = http.client.HTTPConnection("127.0.0.1", port, timeout=3.0)
            conn.request("GET", "/object_info/UNETLoader")
            conn.getresponse().read(128)
            conn.close()
        except Exception:
            pass
        print(f"COLABHIVE_MODEL_OK:{total_written}")
    except Exception:
        if os.path.exists(tmp_path):
            try:
                os.remove(tmp_path)
            except OSError:
                pass
        raise
`, strconv.Quote(appDir), strconv.Quote(safeSubdir), strconv.Quote(safeName), strconv.Quote(validURL), remotePort)

	res, execErr := m.rt.ExecuteCode(ctx, models.KernelExecRequest{
		SessionID:               sessionID,
		Code:                    script,
		Silent:                  false,
		StoreHistory:            false,
		IdleTimeoutSec:          900,
		CallerName:              "comfy-model-install",
		SuppressOutputBroadcast: true,
	})
	if execErr != nil {
		return execErr
	}
	if res != nil && strings.EqualFold(res.Status, "error") {
		if res.ExecutionError != nil {
			return fmt.Errorf("%s: %s", res.ExecutionError.Name, res.ExecutionError.Value)
		}
		return errors.New(firstStr(strings.TrimSpace(res.Stderr), "remote model download failed"))
	}
	return nil
}

func (m *Manager) cancelOperation(ctx context.Context, id string, expectedGen int64, releaseGPU bool) (*models.Operation, error) {
	m.opsMu.RLock()
	mo := m.ops[strings.TrimSpace(id)]
	m.opsMu.RUnlock()
	if mo == nil {
		return nil, ErrOperationNotFound
	}

	mo.mu.Lock()
	if expectedGen > 0 && mo.op.ControlGeneration != expectedGen {
		curGen := mo.op.ControlGeneration
		mo.mu.Unlock()
		return nil, fmt.Errorf("%w: control_generation mismatch (expected %d, current %d)", ErrOperationConflict, expectedGen, curGen)
	}
	// CRITICAL CODEX INVARIANT: Cancel NEVER forwards Stop to an already-ready operation!
	if mo.op.Phase == models.OpPhaseReady {
		mo.mu.Unlock()
		return nil, fmt.Errorf("%w: operation %s is already ready; use Stop to shut down the running app", ErrOperationConflict, id)
	}
	if mo.op.Phase == models.OpPhaseCanceled || mo.op.Phase == models.OpPhaseFailed || mo.op.Phase == models.OpPhaseCleanupFailed {
		snap := cloneOperation(mo.op)
		mo.mu.Unlock()
		return snap, nil
	}

	// Unconfirmed plan cancels cleanly with zero GPU impact.
	if mo.op.Phase == models.OpPhaseAwaitingConfirmation {
		now := time.Now().UTC()
		mo.op.Phase = models.OpPhaseCanceled
		mo.op.ControlGeneration++
		mo.op.Cleanup = &models.OperationCleanup{
			Status:       "none",
			RetainedGPU:  true,
			StillBilling: true,
			Message:      "Model install plan canceled before download started.",
			MessageZh:    "已取消安装计划（尚未开始下载）",
		}
		mo.op.Revision++
		mo.op.UpdatedAt = now
		mo.op.CompletedAt = &now
		snap := cloneOperation(mo.op)
		mo.mu.Unlock()
		m.publishOperationEvent(snap)
		return snap, nil
	}

	mo.op.Phase = models.OpPhaseCancelRequested
	mo.op.ControlGeneration++
	mo.op.Revision++
	mo.op.UpdatedAt = time.Now().UTC()
	cancelFn := mo.cancelFn
	instID := mo.op.InstanceID
	kind := mo.op.Kind
	opID := mo.op.ID
	appendOpLogLocked(mo.op, "收到取消请求，正在安全中止并核验清理状态…")
	snap := cloneOperation(mo.op)
	mo.mu.Unlock()

	m.publishOperationEvent(snap)
	if cancelFn != nil {
		cancelFn()
	}

	if kind == models.OperationKindAppLaunch && instID != "" {
		_, _ = m.StopInstance(ctx, instID, models.AppStopOptions{
			Force:              true,
			ReleaseGPU:         releaseGPU,
			ExpectedLaunchOpID: opID,
		})
	}

	mo.mu.Lock()
	curSnap := cloneOperation(mo.op)
	mo.mu.Unlock()
	return curSnap, nil
}

func modelMinVRAMForConfig(tpl models.AppTemplate, modelID string) int {
	for _, opt := range tpl.ModelOptions {
		if strings.EqualFold(strings.TrimSpace(opt.ID), strings.TrimSpace(modelID)) {
			return opt.MinVRAMGB
		}
	}
	return tpl.MinVRAMGB
}

// ParseSafeControlOrigin normalizes a loopback HTTP origin for companion UIs.
func ParseSafeControlOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "http://127.0.0.1:7860"
	}
	return u.Scheme + "://" + u.Host
}
