package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/colabhive/colabhive/internal/appstore"
	"github.com/colabhive/colabhive/internal/checkpoint"
	"github.com/colabhive/colabhive/internal/models"
)

// RegisterV11AppsAndCheckpointRoutes mounts ColabHive v1.1 Pillar 2 (Plugin-Based 1-Click AI App Store &
// Private Port Bridge) and Pillar 4 (Auto-Checkpoint Relay & Shareable Savings Receipt) routes.
func RegisterV11AppsAndCheckpointRoutes(
	mux *http.ServeMux,
	apps *appstore.Manager,
	ckpt *checkpoint.Manager,
	st models.Store,
	pool models.AccountPoolService,
	rt models.RuntimeEngine,
	cloudMode bool,
) {
	if mux == nil {
		return
	}
	if apps != nil {
		apps.SetCloudMode(cloudMode)
	}

	// -------------------------------------------------------------------------
	// Pillar 2: Plugin-Based 1-Click AI App Store & Private Port Bridge
	// -------------------------------------------------------------------------

	mux.HandleFunc("GET /api/v1/apps/templates", func(w http.ResponseWriter, r *http.Request) {
		if apps != nil {
			writeJSON(w, http.StatusOK, apps.ListTemplates())
			return
		}
		writeJSON(w, http.StatusOK, appstore.CuratedTemplates())
	})

	mux.HandleFunc("GET /api/v1/apps/plugins", func(w http.ResponseWriter, r *http.Request) {
		if apps == nil {
			writeJSON(w, http.StatusOK, []appstore.AppPluginManifest{})
			return
		}
		writeJSON(w, http.StatusOK, apps.ListPlugins())
	})

	mux.HandleFunc("POST /api/v1/apps/plugins", func(w http.ResponseWriter, r *http.Request) {
		if apps == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "app store manager is not initialized")
			return
		}
		var manifest appstore.AppPluginManifest
		if err := decodeJSONBodyLimit(r, &manifest, appstore.MaxPluginManifestBytes); err != nil {
			if errors.Is(err, errRequestBodyTooLarge) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, appstore.ErrPluginManifestTooLarge.Error())
				return
			}
			writeJSONError(w, http.StatusBadRequest, "invalid plugin manifest JSON: "+err.Error())
			return
		}
		tpl, err := apps.InstallPlugin(manifest)
		if err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, tpl)
	})

	mux.HandleFunc("DELETE /api/v1/apps/plugins/{id}", func(w http.ResponseWriter, r *http.Request) {
		if apps == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "app store manager is not initialized")
			return
		}
		id := strings.TrimSpace(r.PathValue("id"))
		if err := apps.DeletePlugin(id); err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"deleted": true,
			"id":      id,
		})
	})

	mux.HandleFunc("GET /api/v1/apps/instances", func(w http.ResponseWriter, r *http.Request) {
		if apps == nil {
			writeJSON(w, http.StatusOK, []*models.AppInstance{})
			return
		}
		writeJSON(w, http.StatusOK, apps.ListInstances())
	})

	mux.HandleFunc("GET /api/v1/apps/instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		if apps == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "app store manager is not initialized")
			return
		}
		id := strings.TrimSpace(r.PathValue("id"))
		inst, err := apps.GetInstance(id)
		if err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, inst)
	})

	mux.HandleFunc("PATCH /api/v1/apps/instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		if apps == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "app store manager is not initialized")
			return
		}
		id := strings.TrimSpace(r.PathValue("id"))
		var patch appstore.AppInstanceConfigPatch
		if err := decodeJSONBodyLimit(r, &patch, 64<<10); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON request body: "+err.Error())
			return
		}
		inst, err := apps.UpdateConfig(r.Context(), id, patch)
		if err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, inst)
	})

	mux.HandleFunc("POST /api/v1/apps/launch", func(w http.ResponseWriter, r *http.Request) {
		if apps == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "app store manager is not initialized")
			return
		}
		var req models.AppLaunchRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON request body: "+err.Error())
			return
		}
		if strings.TrimSpace(req.SessionID) != "" && req.QueueRetryEnabled {
			// AGY-16: attaching to an explicit existing GPU session is a 0ms reuse; a GPU waitlist retry
			// would silently allocate a DIFFERENT session, so the combination is contradictory.
			writeJSONError(w, http.StatusBadRequest, "invalid launch request: session_id (reuse an existing GPU session) cannot be combined with queue_retry_enabled (wait for a new GPU)")
			return
		}
		if cloudMode {
			// Hardened cloud mode: lock off host 127.0.0.1 port binding to prevent loopback probing.
			req.PreferredLocalPort = 0
		}
		inst, err := apps.Launch(r.Context(), req)
		if err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, inst)
	})

	stopInstanceHandler := func(w http.ResponseWriter, r *http.Request) {
		if apps == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "app store manager is not initialized")
			return
		}
		id := strings.TrimSpace(r.PathValue("id"))
		inst, err := stopAppInstanceWithOptions(r.Context(), apps, id, parseAppStopOptions(r))
		if err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, inst)
	}
	mux.HandleFunc("POST /api/v1/apps/instances/{id}/stop", stopInstanceHandler)
	mux.HandleFunc("DELETE /api/v1/apps/instances/{id}", stopInstanceHandler)

	mux.HandleFunc("POST /api/v1/apps/instances/{id}/restart", func(w http.ResponseWriter, r *http.Request) {
		if apps == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "app store manager is not initialized")
			return
		}
		id := strings.TrimSpace(r.PathValue("id"))
		inst, err := apps.Restart(r.Context(), id)
		if err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, inst)
	})

	// -------------------------------------------------------------------------
	// v1.2.1 Minimal Unified Operations API (3 routes: POST/GET/PATCH /api/v1/operations)
	// -------------------------------------------------------------------------

	mux.HandleFunc("POST /api/v1/operations", func(w http.ResponseWriter, r *http.Request) {
		if apps == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "app store manager is not initialized")
			return
		}
		var req models.CreateOperationRequest
		if err := decodeJSONBodyLimit(r, &req, 256<<10); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid operation JSON: "+err.Error())
			return
		}
		if cloudMode && req.Launch != nil {
			req.Launch.PreferredLocalPort = 0
		}
		if r.Host != "" && !cloudMode {
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			apps.SetControlPlaneOrigin(scheme + "://" + r.Host)
		}
		idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		op, deduplicated, err := apps.CreateOperation(r.Context(), req, idemKey)
		if err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		statusCode := http.StatusAccepted
		if deduplicated {
			statusCode = http.StatusOK
		} else if req.Kind == models.OperationKindComfyModelInstall {
			statusCode = http.StatusCreated
		}
		writeJSON(w, statusCode, op)
	})

	mux.HandleFunc("GET /api/v1/operations", func(w http.ResponseWriter, r *http.Request) {
		if apps == nil {
			writeJSON(w, http.StatusOK, []*models.Operation{})
			return
		}
		q := r.URL.Query()
		if id := strings.TrimSpace(q.Get("id")); id != "" {
			cursor := 0
			if rawCur := strings.TrimSpace(q.Get("log_cursor")); rawCur != "" {
				for _, ch := range rawCur {
					if ch >= '0' && ch <= '9' {
						cursor = cursor*10 + int(ch-'0')
					} else {
						cursor = 0
						break
					}
				}
			}
			op, err := apps.GetOperation(id, cursor)
			if err != nil {
				writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
				return
			}
			writeJSON(w, http.StatusOK, op)
			return
		}
		activeOnly := isTruthyQueryFlag(q.Get("active_only"))
		writeJSON(w, http.StatusOK, apps.ListOperations(activeOnly))
	})

	mux.HandleFunc("PATCH /api/v1/operations/{id}", func(w http.ResponseWriter, r *http.Request) {
		if apps == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "app store manager is not initialized")
			return
		}
		id := strings.TrimSpace(r.PathValue("id"))
		var req models.PatchOperationRequest
		if err := decodeJSONBodyLimit(r, &req, 64<<10); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid patch JSON: "+err.Error())
			return
		}
		op, err := apps.PatchOperation(r.Context(), id, req)
		if err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, op)
	})

	// Web Proxy endpoints (`/apps/proxy/{id}/` & `/apps/proxy/{id}/{rest...}`).
	// P0 Same-Origin XSS isolation: in cloud mode (or any non-demo protected deployment),
	// interactive Studio HTML MUST NOT be served on the control-plane origin -> return HTTP 422 JSON.
	mux.HandleFunc("/apps/proxy/{id}", func(w http.ResponseWriter, r *http.Request) {
		if cloudMode {
			writeJSONError(w, http.StatusUnprocessableEntity, appstore.ErrIsolatedOriginRequired.Error())
			return
		}
		if apps != nil {
			if err := apps.CheckSameOriginProxyAllowed(r); err != nil {
				writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
				return
			}
		}
		id := strings.TrimSpace(r.PathValue("id"))
		if !isSafePathSegment(id) {
			writeJSONError(w, http.StatusBadRequest, "invalid app instance id")
			return
		}
		target := "/apps/proxy/" + id + "/"
		if r.URL != nil && r.URL.RawQuery != "" {
			if cleanQ := appstore.SanitizeProxyRawQuery(r.URL.RawQuery); cleanQ != "" {
				target += "?" + cleanQ
			}
		}
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	})

	mux.HandleFunc("/apps/proxy/{id}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		if cloudMode {
			writeJSONError(w, http.StatusUnprocessableEntity, appstore.ErrIsolatedOriginRequired.Error())
			return
		}
		if apps == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "app store manager is not initialized")
			return
		}
		if err := apps.CheckSameOriginProxyAllowed(r); err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		id := strings.TrimSpace(r.PathValue("id"))
		if !isSafePathSegment(id) {
			writeJSONError(w, http.StatusBadRequest, "invalid app instance id")
			return
		}
		rest := r.PathValue("rest")
		apps.ServeProxyHTTP(w, r, id, rest)
	})

	// -------------------------------------------------------------------------
	// Pillar 4: Auto-Checkpoint Preemption Relay & Shareable Savings Receipt
	// -------------------------------------------------------------------------

	mux.HandleFunc("GET /api/v1/checkpoints/policy", func(w http.ResponseWriter, r *http.Request) {
		if ckpt == nil {
			writeJSON(w, http.StatusOK, models.DefaultCheckpointPolicy())
			return
		}
		writeJSON(w, http.StatusOK, ckpt.GetPolicy())
	})

	updatePolicyHandler := func(w http.ResponseWriter, r *http.Request) {
		if ckpt == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "checkpoint manager is not initialized")
			return
		}
		req := ckpt.GetPolicy()
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON request body: "+err.Error())
			return
		}
		updated, err := ckpt.UpdatePolicy(req)
		if err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
	mux.HandleFunc("PUT /api/v1/checkpoints/policy", updatePolicyHandler)
	mux.HandleFunc("PATCH /api/v1/checkpoints/policy", updatePolicyHandler)
	mux.HandleFunc("POST /api/v1/checkpoints/policy", updatePolicyHandler)

	mux.HandleFunc("GET /api/v1/checkpoints", func(w http.ResponseWriter, r *http.Request) {
		if ckpt == nil {
			writeJSON(w, http.StatusOK, []*models.CheckpointRecord{})
			return
		}
		writeJSON(w, http.StatusOK, ckpt.ListCheckpoints())
	})

	mux.HandleFunc("POST /api/v1/checkpoints/sync", func(w http.ResponseWriter, r *http.Request) {
		if ckpt == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "checkpoint manager is not initialized")
			return
		}
		var req models.CheckpointSyncRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON request body: "+err.Error())
			return
		}
		rec, err := ckpt.SyncSessionCheckpoint(r.Context(), req)
		if err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, rec)
	})

	mux.HandleFunc("POST /api/v1/checkpoints/{id}/resume", func(w http.ResponseWriter, r *http.Request) {
		if ckpt == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "checkpoint manager is not initialized")
			return
		}
		id := strings.TrimSpace(r.PathValue("id"))
		var req models.CheckpointResumeRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON request body: "+err.Error())
			return
		}
		rec, err := ckpt.ResumeFromCheckpoint(r.Context(), id, req)
		if err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, rec)
	})

	savingsHandler := func(w http.ResponseWriter, r *http.Request) {
		stats, err := checkpoint.ComputeSavingsReceipt(r.Context(), st, pool, rt, ckpt)
		if err != nil {
			writeJSONError(w, mapV11AppsErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, stats)
	}
	mux.HandleFunc("GET /api/v1/stats/savings-card", savingsHandler)
	mux.HandleFunc("GET /api/v1/stats/savings-receipt", savingsHandler)
}

// errAppLaunchOpMismatch is returned when a stop/cancel request carries a launch_op_id that no
// longer matches the instance (a newer launch replaced it), so the newer launch is never torn down.
var errAppLaunchOpMismatch = errors.New("app instance launch operation mismatch")

// appInstanceStopper is the option-aware stop API (owned vs borrowed/reused GPU + launch-op fencing).
type appInstanceStopper interface {
	StopInstance(ctx context.Context, id string, opts models.AppStopOptions) (*models.AppInstance, error)
}

// appInstanceLegacyStopper is the pre-v1.2 stop API (force only).
type appInstanceLegacyStopper interface {
	StopWithOptions(ctx context.Context, id string, force bool) (*models.AppInstance, error)
}

type appInstanceGetter interface {
	GetInstance(id string) (*models.AppInstance, error)
}

func isTruthyQueryFlag(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes":
		return true
	default:
		return false
	}
}

// parseAppStopOptions parses `?force=`, `?release_gpu=` and `?launch_op_id=` stop/cancel query params.
func parseAppStopOptions(r *http.Request) models.AppStopOptions {
	var opts models.AppStopOptions
	if r == nil || r.URL == nil {
		return opts
	}
	q := r.URL.Query()
	opts.Force = isTruthyQueryFlag(q.Get("force"))
	opts.ReleaseGPU = isTruthyQueryFlag(q.Get("release_gpu"))
	opts.ExpectedLaunchOpID = strings.TrimSpace(q.Get("launch_op_id"))
	return opts
}

// stopAppInstanceWithOptions dispatches to the option-aware StopInstance API when the app manager
// supports it, falling back to the legacy StopWithOptions(force) API with a best-effort launch-op fence.
func stopAppInstanceWithOptions(ctx context.Context, target any, id string, opts models.AppStopOptions) (*models.AppInstance, error) {
	if stopper, ok := target.(appInstanceStopper); ok {
		return stopper.StopInstance(ctx, id, opts)
	}
	legacy, ok := target.(appInstanceLegacyStopper)
	if !ok {
		return nil, errors.New("app store manager does not support stopping instances")
	}
	if opts.ExpectedLaunchOpID != "" {
		if getter, gOk := target.(appInstanceGetter); gOk {
			inst, err := getter.GetInstance(id)
			if err != nil {
				return nil, err
			}
			if inst != nil && strings.TrimSpace(inst.LaunchOpID) != "" && inst.LaunchOpID != opts.ExpectedLaunchOpID {
				return nil, fmt.Errorf("%w: instance %s belongs to launch %q, not %q", errAppLaunchOpMismatch, id, inst.LaunchOpID, opts.ExpectedLaunchOpID)
			}
		}
	}
	return legacy.StopWithOptions(ctx, id, opts.Force)
}

func mapV11AppsErrorStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	// Typed runtime/session reuse & ownership errors first (stable contract, independent of wording).
	if errors.Is(err, models.ErrSessionNotFound) {
		return http.StatusNotFound
	}
	var lockedHolder interface{ LockedHolder() string }
	if errors.Is(err, models.ErrSessionBusy) ||
		errors.Is(err, models.ErrSessionNotReusable) ||
		errors.Is(err, models.ErrSessionLeaseMismatch) ||
		errors.Is(err, models.ErrSessionCleanupPending) ||
		errors.Is(err, errAppLaunchOpMismatch) ||
		errors.As(err, &lockedHolder) {
		return http.StatusConflict
	}
	if errors.Is(err, models.ErrUnsupportedProvider) {
		return http.StatusBadRequest
	}
	if errors.Is(err, appstore.ErrAppInstanceNotFound) ||
		errors.Is(err, appstore.ErrAppPluginNotFound) ||
		errors.Is(err, appstore.ErrOperationNotFound) ||
		errors.Is(err, checkpoint.ErrCheckpointNotFound) {
		return http.StatusNotFound
	}
	if errors.Is(err, appstore.ErrOperationInvalid) {
		return http.StatusBadRequest
	}
	if errors.Is(err, appstore.ErrIsolatedOriginRequired) {
		return http.StatusUnprocessableEntity
	}
	if errors.Is(err, appstore.ErrPluginManifestTooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	if errors.Is(err, appstore.ErrPreStopCheckpointSyncFailed) ||
		errors.Is(err, appstore.ErrSessionAlreadyInUse) ||
		errors.Is(err, appstore.ErrOperationConflict) {
		return http.StatusConflict
	}
	lowerMsg := strings.ToLower(strings.TrimSpace(err.Error()))
	if strings.Contains(lowerMsg, "exclusively locked") || strings.Contains(lowerMsg, "cannot be reused") ||
		strings.Contains(lowerMsg, "launch operation mismatch") || strings.Contains(lowerMsg, "launch_op_id mismatch") {
		return http.StatusConflict
	}
	if strings.HasPrefix(lowerMsg, "invalid ") {
		return http.StatusBadRequest
	}
	return mapServiceErrorStatus(err)
}
