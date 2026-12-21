package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/runtime"
)

type mcpGPUGrabber interface {
	SubmitGPUGrab(ctx context.Context, req models.GPUGrabRequest) (*models.GPUGrabTicket, bool, error)
	GetGPUGrabTicket(ctx context.Context, ticketID string, apiKeyID string, waitSec int) (*models.GPUGrabTicket, error)
	ListGPUGrabTickets(ctx context.Context, apiKeyID string, activeOnly bool) []*models.GPUGrabTicket
	CancelGPUGrabTicket(ctx context.Context, ticketID string, apiKeyID string) (*models.GPUGrabTicket, error)
}

type grabLoopTracker struct {
	count       int
	windowStart time.Time
}

func allowedAcceleratorSchemaEnum() []string {
	out := make([]string, 0, len(models.AllAccelerators))
	for _, a := range models.AllAccelerators {
		out = append(out, string(a))
	}
	return out
}

func argStrictInt(args map[string]any, key string, def int) (int, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return def, nil
	}
	switch v := raw.(type) {
	case float64:
		if v != float64(int(v)) {
			return 0, fmt.Errorf("parameter %q must be an integer, got fractional value %v", key, v)
		}
		return int(v), nil
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case json.Number:
		iv, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("parameter %q must be an integer: %w", key, err)
		}
		return int(iv), nil
	default:
		return 0, fmt.Errorf("parameter %q must be an integer, got %T", key, raw)
	}
}

func argStrictOptionalStr(args map[string]any, key string) (string, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("parameter %q must be a string, got %T", key, raw)
	}
	return strings.TrimSpace(s), nil
}

func isSingleColabAccountArg(sel string) bool {
	trimmed := strings.TrimSpace(sel)
	if trimmed == "" || strings.EqualFold(trimmed, "all") {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "group:") || strings.HasPrefix(lower, "tag:") || strings.HasPrefix(lower, "provider:") {
		return false
	}
	return true
}

func (s *Server) registerGrabQueueTools() {
	s.registerTool(ToolDefinition{
		Name: "colab_grab_gpu",
		Description: "Enqueue a centralized, anti-ban background GPU reservation ticket (recommended whenever A100/G4/H100 faces Google 503 shortages — NEVER busy-loop create_runtime!). " +
			"Single-flight sliding-window poller sweeps ALL healthy & newly added accounts in parallel without hammering Google, claims same-API-key warm-pool GPUs in 0ms when released, and holds acquired Colab flagship GPUs in Warm Pool until you claim them. " +
			"To enqueue multiple parallel GPUs from the same session, pass distinct `name` / `lease_holder` (or `idempotency_key`) and OMIT `account` — NEVER pin individual Colab emails as a workaround.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"gpu":                     map[string]any{"type": "string", "enum": allowedAcceleratorSchemaEnum(), "default": "A100"},
				"name":                    map[string]any{"type": "string", "description": "Optional friendly session name once acquired (use distinct names/lease_holders to queue multiple parallel GPUs from one session)."},
				"high_mem":                map[string]any{"type": "boolean", "default": true, "description": "Request high-RAM VM shape (default true). On Colab A100: true probes the A100-80GB / 167GB RAM pool (~13.1 CU/h) first; false targets the separate A100-40GB / 83.5GB RAM pool (~9.6 CU/h). When high_mem=true and min_vram_gb<=40, retries after 80GB 503 shortages automatically alternate probing the 40GB pool."},
				"min_vram_gb":             map[string]any{"type": "integer", "minimum": 0, "maximum": 1024, "description": "Optional minimum GPU VRAM in GB (e.g. 40 or 80). Setting >40 on Colab A100 enforces 80GB-only shape=hm probing and prevents Warm Pool handoff of 40GB STANDARD A100s."},
				"strict_gpu":              map[string]any{"type": "boolean", "description": "Defaults true for G4/H100/A100 so slower GPUs are never silently substituted."},
				"auto_fallback":           map[string]any{"type": "boolean", "default": false},
				"max_wait_min":            map[string]any{"type": "integer", "default": 30, "description": "Maximum minutes to keep probing politely in background (1..180, default 30)."},
				"hold_warm_min":           map[string]any{"type": "integer", "default": 20, "description": "Minutes to hold a newly acquired Colab flagship GPU in Warm Pool awaiting claim (5..60, default 20; Colab only)."},
				"wait_sec":                map[string]any{"type": "integer", "default": 0, "description": "Optional initial bounded long-poll wait in seconds (0..55) before returning ticket status."},
				"provider":                map[string]any{"type": "string", "enum": []string{"colab", "ssh"}},
				"gpu_count":               map[string]any{"type": "integer"},
				"gpu_indices":             map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
				"max_price_usd_hr":        map[string]any{"type": "number"},
				"allow_external_fallback": map[string]any{"type": "boolean", "default": false, "description": "Allow bursting to connected SSH GPU hosts when Colab has no slots."},
				"strategy":                map[string]any{"type": "string", "default": "waste-zero"},
				"account":                 map[string]any{"type": "string", "description": "Optional account selector. STRONGLY PREFER OMITTING this on Colab so ColabHive sweeps all healthy & newly added accounts in parallel! On Colab, passing a single email defaults to soft preference (probed first, auto-spills over to the full pool when busy/cooling) unless strict_account=true."},
				"strict_account":          map[string]any{"type": "boolean", "default": false, "description": "Only when true (or provider='ssh') hard-locks the grab exclusively to `account` without spilling over to other healthy accounts. Leave false (default) for Colab."},
				"priority":                map[string]any{"type": "string", "enum": []string{"high", "normal", "low"}, "default": "normal", "description": "Queue priority tier (high > normal > low)."},
				"caller_group":            map[string]any{"type": "string", "description": "Optional fleet/group tag (e.g. 'antigravity', 'orca') for Fair-Share round-robin scheduling."},
				"lease_holder":            map[string]any{"type": "string", "description": "Exclusive lock owner tag (auto-derived if omitted; use distinct lease_holder per worker when queuing multiple parallel GPUs from one session)."},
				"lease_task":              map[string]any{"type": "string", "description": "Short description of your task shown in ColabHive UI while locked."},
				"lease_ttl_min":           map[string]any{"type": "integer", "default": 30, "description": "Exclusive lease TTL in minutes (5..180, auto-renewed on every colab_exec)."},
				"idempotency_key":         map[string]any{"type": "string", "description": "Optional key to deduplicate repeat grab requests."},
			},
		},
	}, s.toolGrabGPU)

	s.registerTool(ToolDefinition{
		Name: "colab_grab_status",
		Description: "Inspect or bounded-long-poll (`wait_sec` 0..55s) a background GPU grab ticket created by `colab_grab_gpu`, or list active grab tickets when `ticket_id` is omitted. " +
			"When status is `READY`, use the returned `session_id` directly with `colab_exec` / `execute_code`.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"ticket_id":   map[string]any{"type": "string", "description": "Ticket ID returned by colab_grab_gpu. Omit to list active grab tickets."},
				"wait_sec":    map[string]any{"type": "integer", "default": 0, "description": "Bounded long-poll duration in seconds (0..55). Wakes immediately when GPU is acquired."},
				"active_only": map[string]any{"type": "boolean", "default": true, "description": "When listing without ticket_id, return only queued/probing tickets."},
			},
		},
	}, s.toolGrabStatus)

	s.registerTool(ToolDefinition{
		Name:        "colab_grab_cancel",
		Description: "Cancel an active background GPU grab ticket with zero Compute Unit burn.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"ticket_id": map[string]any{"type": "string"},
			},
			"required": []string{"ticket_id"},
		},
	}, s.toolGrabCancel)
}

func formatLifetimeDuration(sec int64) string {
	if sec <= 0 {
		return "0m"
	}
	if sec < 3600 {
		m := sec / 60
		if m < 1 {
			return fmt.Sprintf("%ds", sec)
		}
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%.1fh", float64(sec)/3600.0)
}

func buildLifetimeWarningBanner(sess *models.RuntimeSession) string {
	if sess == nil || sess.Status == models.SessionStopped || sess.Status == models.SessionLost {
		return ""
	}
	if sess.MaxLifetimeSec <= 0 {
		return ""
	}
	if sess.LifetimeStage != models.LifetimeStageExpiringSoon && sess.LifetimeStage != models.LifetimeStageCritical {
		return ""
	}
	prov := effectiveSessionProviderStr(sess)
	if prov == string(models.ProviderSSH) {
		return fmt.Sprintf(
			"⏳ RENTAL EXPIRY WARNING (%s): SSH %s session %s has ~%s remaining before scheduled host expiry. Save outputs/checkpoints and run workspace cleanup before checkout.",
			sess.LifetimeStage, sess.Accelerator, sess.ID, formatLifetimeDuration(sess.RemainingLifetimeSec),
		)
	}
	return fmt.Sprintf(
		"⏳ LIFETIME WARNING (%s): Colab %s session %s has run %s / %s (~%s left before Google hard recycle). Save checkpoints to Drive or download locally now, or migrate long jobs to a fresh VM / SSH node.",
		sess.LifetimeStage, sess.Accelerator, sess.ID,
		formatLifetimeDuration(sess.UptimeSec),
		formatLifetimeDuration(sess.MaxLifetimeSec),
		formatLifetimeDuration(sess.RemainingLifetimeSec),
	)
}

func joinMCPBanners(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			kept = append(kept, t)
		}
	}
	return strings.Join(kept, "\n")
}

func buildReclaimedSessionErrorResult(sess *models.RuntimeSession) *CallToolResult {
	reason := sess.TerminationReason
	if reason == "" {
		if sess.Status == models.SessionLost {
			reason = models.TerminationUpstreamPreempted
		} else {
			reason = models.TerminationUserStopped
		}
	}
	errCode := "SESSION_STOPPED"
	banner := fmt.Sprintf(
		"⚠️ SESSION STOPPED (%s, %s, reason=%s, ran %s): Refusing to silently execute on a new blank VM. Create a new session with colab_session_create or colab_grab_gpu.",
		sess.ID, sess.Accelerator, reason, formatLifetimeDuration(sess.UptimeSec),
	)
	if sess.Status == models.SessionLost {
		errCode = "SESSION_RECLAIMED_UPSTREAM"
		banner = fmt.Sprintf(
			"⚠️ SESSION RECLAIMED BY GOOGLE (%s, %s, reason=%s, ran %s): Upstream VM was recycled and local /content & GPU memory were wiped. Refusing to silently execute on a blank VM. Create a new session (colab_session_create or colab_grab_gpu) and resume from your latest checkpoint.",
			sess.ID, sess.Accelerator, reason, formatLifetimeDuration(sess.UptimeSec),
		)
	}
	payload := map[string]any{
		"error_code":         errCode,
		"session_id":         sess.ID,
		"session_name":       sess.Name,
		"gpu":                string(sess.Accelerator),
		"status":             string(sess.Status),
		"termination_reason": string(reason),
		"status_message":     sess.StatusMessage,
		"uptime_sec":         sess.UptimeSec,
		"max_lifetime_sec":   sess.MaxLifetimeSec,
		"idle_sec":           sess.IdleSec,
		"stopped_at":         sess.StoppedAt,
		"recovery_hint":      "Call colab_session_create (or colab_grab_gpu for scarce A100/G4/H100 queues) to obtain a fresh VM, then restore your latest checkpoint before resuming.",
	}
	res := jsonToolResultWithBanner(banner, payload)
	res.IsError = true
	return res
}

func (s *Server) consumeRecentReclaimedStickySession(ctx context.Context, cctx callContext) *models.RuntimeSession {
	if s.runtime == nil || strings.TrimSpace(cctx.stickyKey) == "" {
		return nil
	}
	list, err := s.runtime.ListSessions(ctx, models.SessionFilter{ActiveOnly: false})
	if err != nil || len(list) == 0 {
		return nil
	}
	cutoff := time.Now().UTC().Add(-2 * time.Hour)
	wantKey := cctx.apiKeyID()
	var newest *models.RuntimeSession
	for _, sess := range list {
		if sess == nil || sess.Status != models.SessionLost || sess.AdoptedExternal {
			continue
		}
		if strings.TrimSpace(sess.StickyKey) != strings.TrimSpace(cctx.stickyKey) {
			continue
		}
		if strings.TrimSpace(sess.APIKeyID) != wantKey {
			continue
		}
		refTime := sess.UpdatedAt
		if sess.StoppedAt != nil && !sess.StoppedAt.IsZero() {
			refTime = *sess.StoppedAt
		}
		if refTime.Before(cutoff) {
			continue
		}
		if newest == nil {
			newest = sess
		} else {
			curRef := newest.UpdatedAt
			if newest.StoppedAt != nil {
				curRef = *newest.StoppedAt
			}
			if refTime.After(curRef) {
				newest = sess
			}
		}
	}
	if newest == nil {
		return nil
	}

	ackKey := cctx.stickyKey + "\x00" + newest.ID
	s.mu.Lock()
	if s.reclaimAcked == nil {
		s.reclaimAcked = make(map[string]bool)
	}
	if s.reclaimAckedAt == nil {
		s.reclaimAckedAt = make(map[string]time.Time)
	}
	if s.reclaimAcked[ackKey] {
		s.mu.Unlock()
		return nil
	}
	s.reclaimAcked[ackKey] = true
	s.reclaimAckedAt[ackKey] = time.Now().UTC()
	s.mu.Unlock()
	return newest
}

func (s *Server) recordCreateCapacityFailureAndHint(stickyKey string, gpu models.AcceleratorType, err error) error {
	if err == nil || !isFlagshipGPU(gpu) || !isTransientShortageError(err) {
		return err
	}
	key := strings.TrimSpace(stickyKey) + "\x00" + string(gpu)
	now := time.Now().UTC()

	s.mu.Lock()
	if s.grabFailureStreak == nil {
		s.grabFailureStreak = make(map[string]grabLoopTracker)
	}
	tr := s.grabFailureStreak[key]
	if tr.windowStart.IsZero() || now.Sub(tr.windowStart) > 2*time.Minute {
		tr = grabLoopTracker{count: 1, windowStart: now}
	} else {
		tr.count++
	}
	s.grabFailureStreak[key] = tr
	count := tr.count
	s.mu.Unlock()

	if count >= 2 {
		return fmt.Errorf(
			"%w\n\n🛑 STOP BUSY-LOOPING create_runtime (transient failure #%d for %s within 2m). "+
				"Instead of calling create_runtime repeatedly, call colab_grab_gpu(gpu=%q, max_wait_min=30) ONCE to enqueue a centralized polite background grab ticket "+
				"(auto-deduped, 0ms warm-pool handoff, anti-ban backoff), then wait cleanly with colab_grab_status(ticket_id, wait_sec=45) — or set allow_external_fallback=true to burst onto SSH GPU machines.",
			err, count, gpu, gpu,
		)
	}
	return err
}

func (s *Server) resetCreateCapacityStreak(stickyKey string, gpu models.AcceleratorType) {
	key := strings.TrimSpace(stickyKey) + "\x00" + string(gpu)
	s.mu.Lock()
	if s.grabFailureStreak != nil {
		delete(s.grabFailureStreak, key)
	}
	s.mu.Unlock()
}

func buildGrabTicketBanner(t *models.GPUGrabTicket, deduplicated bool) string {
	if t == nil {
		return ""
	}
	switch t.Status {
	case models.GrabTicketReady:
		warmNote := ""
		if t.WarmPoolHeld && t.WarmPoolUntil != nil {
			warmNote = fmt.Sprintf(" (held warm until %s; call colab_exec(session=%q) to claim immediately)", t.WarmPoolUntil.Format(time.RFC3339), t.SessionID)
		}
		return fmt.Sprintf("🎯 GPU GRAB READY: acquired %s (%s) -> session_id=%s%s.", t.AssignedGPU, t.AssignedProvider, t.SessionID, warmNote)
	case models.GrabTicketQueued, models.GrabTicketProbing:
		prefix := "⏳ GPU GRAB QUEUED"
		if deduplicated {
			prefix = "♻️ EXISTING GPU GRAB TICKET RETURNED (DEDUPLICATED)"
		}
		softNote := ""
		if strings.TrimSpace(t.PreferredAccount) != "" && strings.TrimSpace(t.AccountSelector) == "" {
			softNote = fmt.Sprintf(" [soft preference: %s -> auto-spilling across full pool including new accounts]", t.PreferredAccount)
		}
		return fmt.Sprintf(
			"%s: ticket=%s for %s (queue_pos=%d, attempts=%d, next_probe_in=%ds)%s. Do NOT busy-loop create_runtime; call colab_grab_status(ticket_id=%q, wait_sec=45) or check again after ~%ds.",
			prefix, t.ID, t.Accelerator, t.QueuePosition, t.Attempts, t.NextProbeInSec, softNote, t.ID, t.RecommendedPollAfterSec,
		)
	case models.GrabTicketCancelled:
		if strings.TrimSpace(t.StatusMessage) != "" {
			return fmt.Sprintf("🛑 GPU GRAB CANCELLED: ticket=%s (%s).", t.ID, t.StatusMessage)
		}
		return fmt.Sprintf("🛑 GPU GRAB CANCELLED: ticket=%s.", t.ID)
	case models.GrabTicketExpired:
		return fmt.Sprintf("⌛ GPU GRAB EXPIRED: ticket=%s timed out after %dm (%d attempts). Consider allow_external_fallback=true or a longer max_wait_min.", t.ID, t.MaxWaitMin, t.Attempts)
	case models.GrabTicketFailed:
		return fmt.Sprintf("❌ GPU GRAB FAILED: ticket=%s (%s).", t.ID, t.LastError)
	default:
		return ""
	}
}

func (s *Server) toolGrabGPU(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	grabber, ok := s.runtime.(mcpGPUGrabber)
	if !ok || grabber == nil {
		return nil, traceSummary{}, errors.New("background GPU grab queue is unavailable on this runtime engine")
	}

	rawGPU := firstStr(argStr(args, "gpu"), argStr(args, "tpu"), argStr(args, "accelerator"), string(models.AcceleratorA100))
	reqGPU, err := models.NormalizeAccelerator(rawGPU)
	if err != nil {
		return nil, traceSummary{}, err
	}

	rawProv := strings.TrimSpace(argStr(args, "provider"))
	var normProv models.ProviderType
	if rawProv != "" {
		normProv = models.NormalizeProviderType(rawProv)
		switch normProv {
		case models.ProviderColab, models.ProviderSSH:
		default:
			return nil, traceSummary{reqGPU: reqGPU}, fmt.Errorf("invalid provider %q (allowed: colab, ssh)", rawProv)
		}
	}

	autoFallback := argBool(args, "auto_fallback", false)
	_, hasAutoFallback := argOptionalBool(args, "auto_fallback")
	_, hasStrictGPU := argOptionalBool(args, "strict_gpu")
	if !hasAutoFallback && !hasStrictGPU && reqGPU == models.AcceleratorG4 {
		// Browser parity: requesting G4 automatically falls back to A100 High-RAM
		// (80GB) when G4 has no backends, instead of staying strict and failing.
		autoFallback = true
	}
	strictDefault := isFlagshipGPU(reqGPU) && !autoFallback
	strictGPU := argBool(args, "strict_gpu", strictDefault)
	if strictGPU {
		autoFallback = false
	}

	gpuIndices, idxErr := argIntSlice(args, "gpu_indices")
	if idxErr != nil {
		return nil, traceSummary{reqGPU: reqGPU}, idxErr
	}
	gpuCount, err := argStrictInt(args, "gpu_count", 0)
	if err != nil {
		return nil, traceSummary{reqGPU: reqGPU}, err
	}
	maxWaitMin, err := argStrictInt(args, "max_wait_min", 30)
	if err != nil {
		return nil, traceSummary{reqGPU: reqGPU}, err
	}
	holdWarmMin, err := argStrictInt(args, "hold_warm_min", 20)
	if err != nil {
		return nil, traceSummary{reqGPU: reqGPU}, err
	}
	leaseTTLMin, err := argStrictInt(args, "lease_ttl_min", 30)
	if err != nil {
		return nil, traceSummary{reqGPU: reqGPU}, err
	}
	waitSec, err := argStrictInt(args, "wait_sec", 0)
	if err != nil {
		return nil, traceSummary{reqGPU: reqGPU}, err
	}
	minVRAMGB, err := argStrictInt(args, "min_vram_gb", 0)
	if err != nil {
		return nil, traceSummary{reqGPU: reqGPU}, err
	}
	if minVRAMGB < 0 || minVRAMGB > 1024 {
		return nil, traceSummary{reqGPU: reqGPU}, fmt.Errorf("invalid min_vram_gb %d: must be between 0 and 1024", minVRAMGB)
	}
	highMem := argBool(args, "high_mem", true)
	if reqGPU == models.AcceleratorA100 && minVRAMGB > 40 {
		highMem = true
	}

	strictAccount := argBool(args, "strict_account", false)
	rawAccount := strings.TrimSpace(cctx.effectiveAccount(argStr(args, "account")))
	accountSelector := rawAccount
	preferredAccount := ""
	softPreferred := false
	if rawAccount != "" && normProv != models.ProviderSSH && isSingleColabAccountArg(rawAccount) && !strictAccount {
		// On Colab, treat an explicit single-account selector as a soft preference by default so
		// Agents never strand themselves on one cooling/503 account while other healthy or newly
		// added Ultra accounts sit idle. Set strict_account=true only when hard-pinning is required.
		preferredAccount = rawAccount
		accountSelector = ""
		softPreferred = true
	}

	grabReq := models.GPUGrabRequest{
		Name:                  firstStr(argStr(args, "name"), argStr(args, "session")),
		Accelerator:           reqGPU,
		HighMem:               highMem,
		MinVRAMGB:             minVRAMGB,
		StrictGPU:             strictGPU,
		AutoFallback:          autoFallback,
		Strategy:              cctx.effectiveStrategy(argStr(args, "strategy")),
		AccountSelector:       accountSelector,
		PreferredAccount:      preferredAccount,
		StrictAccount:         strictAccount || (accountSelector != "" && normProv == models.ProviderSSH),
		AllowedGroups:         cctx.allowedGroups(),
		Provider:              normProv,
		GPUCount:              gpuCount,
		GPUIndices:            gpuIndices,
		MaxPriceUSDHr:         argFloat(args, "max_price_usd_hr", 0),
		AllowExternalFallback: argBool(args, "allow_external_fallback", false),
		MaxWaitMin:            maxWaitMin,
		HoldWarmMin:           holdWarmMin,
		Priority:              argStr(args, "priority"),
		CallerGroup:           argStr(args, "caller_group"),
		LeaseHolder:           deriveMCPCallerLeaseHolder(cctx, args),
		LeaseTask:             argStr(args, "lease_task"),
		LeaseTTLMin:           leaseTTLMin,
		StickyKey:             cctx.stickyKey,
		APIKeyID:              cctx.apiKeyID(),
		CallerName:            cctx.clientName,
		IdempotencyKey:        argStr(args, "idempotency_key"),
	}

	ticket, deduplicated, err := grabber.SubmitGPUGrab(ctx, grabReq)
	if err != nil {
		return nil, traceSummary{reqGPU: reqGPU}, err
	}

	if waitSec > 0 && (ticket.Status == models.GrabTicketQueued || ticket.Status == models.GrabTicketProbing) {
		if polled, pErr := grabber.GetGPUGrabTicket(ctx, ticket.ID, cctx.apiKeyID(), waitSec); pErr == nil && polled != nil {
			ticket = polled
		}
	}

	payload := map[string]any{
		"ticket":        ticket,
		"deduplicated":  deduplicated,
		"handoff_scope": "same_api_key",
	}
	if softPreferred {
		payload["account_pin_mode"] = "soft_preference"
		payload["account_routing_note"] = fmt.Sprintf(
			"Colab account %q is treated as a soft preference (probed first when ready, automatically spilling over to all other healthy & newly added accounts). Omit 'account' for parallel workers (use distinct 'name'/'lease_holder' instead), or set strict_account=true only when hard-pinning is truly required.",
			rawAccount,
		)
	}
	if ticket.Status == models.GrabTicketReady {
		payload["session_id"] = ticket.SessionID
		s.resetCreateCapacityStreak(cctx.stickyKey, reqGPU)
	}
	return jsonToolResultWithBanner(buildGrabTicketBanner(ticket, deduplicated), payload), traceSummary{
		sessionID:   ticket.SessionID,
		reqGPU:      reqGPU,
		assignedGPU: ticket.AssignedGPU,
	}, nil
}

func (s *Server) toolGrabStatus(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	grabber, ok := s.runtime.(mcpGPUGrabber)
	if !ok || grabber == nil {
		return nil, traceSummary{}, errors.New("background GPU grab queue is unavailable on this runtime engine")
	}

	ticketID, idErr := argStrictOptionalStr(args, "ticket_id")
	if idErr != nil {
		return nil, traceSummary{}, idErr
	}
	if ticketID == "" {
		activeOnly := argBool(args, "active_only", true)
		tickets := grabber.ListGPUGrabTickets(ctx, cctx.apiKeyID(), activeOnly)
		return jsonToolResult(map[string]any{
			"tickets": tickets,
			"count":   len(tickets),
		}), traceSummary{}, nil
	}

	waitSec, wErr := argStrictInt(args, "wait_sec", 0)
	if wErr != nil {
		return nil, traceSummary{}, wErr
	}
	ticket, err := grabber.GetGPUGrabTicket(ctx, ticketID, cctx.apiKeyID(), waitSec)
	if err != nil {
		if errors.Is(err, runtime.ErrGrabTicketForbidden) {
			return nil, traceSummary{}, errors.New("forbidden: GPU grab ticket belongs to a different API key")
		}
		if errors.Is(err, runtime.ErrGrabTicketNotFound) {
			return nil, traceSummary{}, fmt.Errorf("GPU grab ticket %q not found", ticketID)
		}
		return nil, traceSummary{}, err
	}

	payload := map[string]any{"ticket": ticket}
	if ticket.Status == models.GrabTicketReady {
		payload["session_id"] = ticket.SessionID
		s.resetCreateCapacityStreak(cctx.stickyKey, ticket.Accelerator)
	}
	return jsonToolResultWithBanner(buildGrabTicketBanner(ticket, false), payload), traceSummary{
		sessionID:   ticket.SessionID,
		reqGPU:      ticket.Accelerator,
		assignedGPU: ticket.AssignedGPU,
	}, nil
}

func (s *Server) toolGrabCancel(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	grabber, ok := s.runtime.(mcpGPUGrabber)
	if !ok || grabber == nil {
		return nil, traceSummary{}, errors.New("background GPU grab queue is unavailable on this runtime engine")
	}
	ticketID, idErr := argStrictOptionalStr(args, "ticket_id")
	if idErr != nil {
		return nil, traceSummary{}, idErr
	}
	if ticketID == "" {
		return nil, traceSummary{}, errors.New("'ticket_id' is required")
	}
	ticket, err := grabber.CancelGPUGrabTicket(ctx, ticketID, cctx.apiKeyID())
	if err != nil {
		if errors.Is(err, runtime.ErrGrabTicketForbidden) {
			return nil, traceSummary{}, errors.New("forbidden: GPU grab ticket belongs to a different API key")
		}
		if errors.Is(err, runtime.ErrGrabTicketNotFound) {
			return nil, traceSummary{}, fmt.Errorf("GPU grab ticket %q not found", ticketID)
		}
		return nil, traceSummary{}, err
	}
	outcome := "cancelled"
	nextAction := ""
	if ticket.Status == models.GrabTicketReady {
		outcome = "too_late_already_ready"
		nextAction = fmt.Sprintf("Ticket already acquired session %s; call colab_release_gpu(session=%q) to release the GPU.", ticket.SessionID, ticket.SessionID)
	}
	payload := map[string]any{
		"ticket":         ticket,
		"cancel_outcome": outcome,
	}
	if nextAction != "" {
		payload["next_action"] = nextAction
	}
	return jsonToolResultWithBanner(buildGrabTicketBanner(ticket, false), payload), traceSummary{reqGPU: ticket.Accelerator}, nil
}

// Keep json import explicitly referenced for compile hygiene if needed.
var _ = json.Marshal
