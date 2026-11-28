package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/runtime"
)

type mcpLeaseManager interface {
	CheckSessionLeaseAccess(sess *models.RuntimeSession, callerHolder string, forceSteal bool) error
	AcquireOrRenewSessionLease(ctx context.Context, idOrName, holder, task string, ttl time.Duration, forceSteal bool) (*models.RuntimeSession, error)
	ReleaseSessionLease(ctx context.Context, idOrName, callerHolder string, forceSteal bool, warmTTL time.Duration) (*runtime.LeaseReleaseResult, error)
}

func (s *Server) registerLeaseTools() {
	s.registerTool(ToolDefinition{
		Name: "colab_release_gpu",
		Description: "Cleanly release your exclusive GPU lease when finished so other waiting agents (Antigravity Swarm / Orca) can reuse the scarce GPU in 0ms without fighting Google 503 queues! " +
			"Kills stray GPU processes via nvidia-smi, restarts the Jupyter kernel, verifies VRAM is free (keeping /root/.cache/huggingface weights), and immediately hands off to the #1 fair-share queued grab ticket or parks in Warm Pool. " +
			"Persistent SSH GPU slots are unlocked immediately for the next agent.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":       map[string]any{"type": "string", "description": "Session ID or name to release (optional if bound to your sticky session)."},
				"session_id":    map[string]any{"type": "string"},
				"runtime":       map[string]any{"type": "string"},
				"warm_ttl_min":  map[string]any{"type": "integer", "description": "Optional Warm Pool standby TTL in minutes (5..120, default policy TTL) if no agent is currently queued."},
				"lease_holder":  map[string]any{"type": "string", "description": "Optional explicit lease holder name matching the lock."},
				"force_steal":   map[string]any{"type": "boolean", "default": false, "description": "Admin override to forcibly release another agent's active lease."},
			},
		},
	}, s.toolReleaseGPU)

	s.registerTool(ToolDefinition{
		Name:        "colab_lease_renew",
		Description: "Extend your exclusive multi-agent lease TTL on a running GPU session (5..180 min) and optionally update its visible task label.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":       map[string]any{"type": "string"},
				"session_id":    map[string]any{"type": "string"},
				"runtime":       map[string]any{"type": "string"},
				"lease_holder":  map[string]any{"type": "string"},
				"lease_task":    map[string]any{"type": "string", "description": "Short task description shown in ColabHive UI so other agents know what is running."},
				"lease_ttl_min": map[string]any{"type": "integer", "default": 30, "description": "Lease extension duration in minutes (5..180, default 30)."},
				"force_steal":   map[string]any{"type": "boolean", "default": false},
			},
		},
	}, s.toolRenewLease)
}

// sessionMutatingTools enumerates every MCP tool that mutates (executes on, edits, restarts, writes
// files to, installs into, stops, releases, or renews) an existing runtime session. Each of these MUST
// enforce the exclusive multi-agent lease through checkSessionLeaseConflict (directly or via
// resolveMutableTargetSession / enforceSessionLeaseByID). Read-only tools (get_cells, colab_file_list,
// colab_file_ls, colab_file_download, colab_session_status, colab_session_url, list_runtimes) are
// intentionally excluded so observers can always inspect a locked GPU.
var sessionMutatingTools = []string{
	"execute_code",
	"colab_exec",
	"add_code_cell",
	"add_text_cell",
	"update_cell",
	"run_code_cell",
	"delete_cell",
	"move_cell",
	"colab_kernel_restart",
	"colab_kernel_interrupt",
	"colab_file_upload",
	"colab_file_rm",
	"colab_install_packages",
	"delete_runtime",
	"colab_session_stop",
	"colab_release_gpu",
	"colab_lease_renew",
}

// resolveMutableTargetSession resolves + authorizes the caller's target session for a session-mutating
// tool and enforces the exclusive lease in one place. When another agent holds an active lease it
// returns a structured GPU_LOCKED_BY_OTHER_AGENT result (lockedRes != nil) and the tool MUST return it
// without touching the session.
func (s *Server) resolveMutableTargetSession(ctx context.Context, cctx callContext, args map[string]any) (sid string, lockedRes *CallToolResult, err error) {
	sid, err = s.resolveTargetSessionID(ctx, cctx, args)
	if err != nil {
		return "", nil, err
	}
	if res, locked := s.enforceSessionLeaseByID(ctx, cctx, sid, args); locked {
		return sid, res, nil
	}
	return sid, nil, nil
}

// enforceSessionLeaseByID loads sid and applies checkSessionLeaseConflict. Missing sessions are left to
// the tool itself (which reports not-found); any other lookup failure fails closed.
func (s *Server) enforceSessionLeaseByID(ctx context.Context, cctx callContext, sid string, args map[string]any) (*CallToolResult, bool) {
	if s.runtime == nil || strings.TrimSpace(sid) == "" {
		return nil, false
	}
	if lm, ok := s.runtime.(mcpLeaseManager); !ok || lm == nil {
		return nil, false
	}
	sess, err := s.runtime.GetSession(ctx, sid)
	if err != nil {
		if errors.Is(err, models.ErrSessionNotFound) || strings.Contains(strings.ToLower(err.Error()), "not found") {
			return nil, false
		}
		return errorToolResult(err), true
	}
	if sess == nil {
		return nil, false
	}
	return s.checkSessionLeaseConflict(sess, cctx, args)
}

// isStatelessOwningPrincipal reports whether the caller is a stateless Streamable HTTP request (no
// Mcp-Session-Id, hence a throwaway per-request sticky key) authenticated with the SAME scoped API key that
// owns sess, without claiming an explicit lease_holder, AND sess itself only carries an auto-generated
// stateless HTTP lease (`mcp-http-*`). If any agent holds an explicit lease_holder, persistent MCP session,
// or named stdio client lease, omitting `Mcp-Session-Id` NEVER bypasses that exclusive lock.
func isStatelessOwningPrincipal(sess *models.RuntimeSession, cctx callContext, args map[string]any) bool {
	if sess == nil || !cctx.statelessHTTP || cctx.apiKey == nil {
		return false
	}
	if strings.TrimSpace(argStr(args, "lease_holder")) != "" {
		return false
	}
	holder := strings.TrimSpace(sess.LeaseHolder)
	if holder != "" && !strings.HasPrefix(holder, "mcp-http-") && !strings.HasPrefix(holder, "mcp-client:") {
		return false
	}
	owner := strings.TrimSpace(sess.APIKeyID)
	return owner != "" && !sess.AdoptedExternal && owner == cctx.apiKey.ID
}

func deriveMCPCallerLeaseHolder(cctx callContext, args map[string]any) string {
	return runtime.DeriveLeaseHolder(argStr(args, "lease_holder"), cctx.clientName, cctx.stickyKey)
}

// checkSessionLeaseConflict enforces exclusive multi-agent GPU locking.
// Returns (lockedToolResult, true) when another agent holds an active unexpired lease on sess.
func (s *Server) checkSessionLeaseConflict(sess *models.RuntimeSession, cctx callContext, args map[string]any) (*CallToolResult, bool) {
	if sess == nil {
		return nil, false
	}
	lm, ok := s.runtime.(mcpLeaseManager)
	if !ok || lm == nil {
		return nil, false
	}
	if isStatelessOwningPrincipal(sess, cctx, args) {
		return nil, false
	}
	forceSteal := argBool(args, "force_steal", false) && cctx.apiKey == nil
	callerHolder := deriveMCPCallerLeaseHolder(cctx, args)
	err := lm.CheckSessionLeaseAccess(sess, callerHolder, forceSteal)
	if err == nil {
		return nil, false
	}
	var lockedErr *runtime.SessionLockedError
	if !errors.As(err, &lockedErr) {
		return errorToolResult(err), true
	}
	banner := fmt.Sprintf(
		"🔒 GPU LOCKED BY OTHER AGENT (%s, %s): exclusively held by %q%s. Do NOT run code or stop this GPU; call colab_grab_gpu(gpu=%q) to join the fair queue and receive a clean GPU automatically as soon as one opens or is released.",
		sess.ID,
		sess.Accelerator,
		lockedErr.Holder,
		func() string {
			if lockedErr.ExpiresAt != nil {
				return " until " + lockedErr.ExpiresAt.UTC().Format(time.RFC3339)
			}
			return ""
		}(),
		sess.Accelerator,
	)
	payload := map[string]any{
		"error_code":       "GPU_LOCKED_BY_OTHER_AGENT",
		"session_id":       sess.ID,
		"gpu":              string(sess.Accelerator),
		"locked_by":        lockedErr.Holder,
		"lease_task":       lockedErr.Task,
		"lease_expires_at": lockedErr.ExpiresAt,
		"your_holder":      callerHolder,
		"recommended_next": fmt.Sprintf("Call colab_grab_gpu(gpu=%q, max_wait_min=60) without pinning an account email so ColabHive allocates or hands off the next clean %s fairly.", sess.Accelerator, sess.Accelerator),
	}
	res := jsonToolResultWithBanner(banner, payload)
	res.IsError = true
	return res, true
}

func (s *Server) toolReleaseGPU(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, err := s.resolveTargetSessionID(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	sess, err := s.authorizeSession(ctx, cctx, sid)
	if err != nil {
		return nil, traceSummary{}, err
	}
	lm, ok := s.runtime.(mcpLeaseManager)
	if !ok || lm == nil {
		return nil, traceSummary{}, errors.New("GPU lease release is unavailable on this runtime engine")
	}

	if lockedRes, locked := s.checkSessionLeaseConflict(sess, cctx, args); locked {
		return lockedRes, traceSummary{sessionID: sess.ID, assignedGPU: sess.Accelerator}, nil
	}

	callerHolder := deriveMCPCallerLeaseHolder(cctx, args)
	forceSteal := argBool(args, "force_steal", false) && cctx.apiKey == nil
	var warmTTL time.Duration
	mins, mErr := argStrictInt(args, "warm_ttl_min", 0)
	if mErr != nil {
		return nil, traceSummary{sessionID: sess.ID, assignedGPU: sess.Accelerator}, mErr
	}
	if mins > 0 {
		warmTTL = time.Duration(mins) * time.Minute
	}

	rel, rErr := lm.ReleaseSessionLease(ctx, sess.ID, callerHolder, forceSteal, warmTTL)
	if rErr != nil {
		return nil, traceSummary{sessionID: sess.ID, assignedGPU: sess.Accelerator}, rErr
	}

	banner := ""
	switch rel.Action {
	case "handed_off":
		banner = fmt.Sprintf("⚡ GPU HANDOFF COMPLETE: cleaned %s VRAM (HF cache preserved) and transferred exclusive lock to queued ticket %s (%s).", sess.Accelerator, rel.HandedOffTicketID, rel.HandedOffHolder)
	case "parked_warm":
		banner = fmt.Sprintf("♨️ GPU SANITIZED & PARKED IN WARM POOL: %s VRAM cleaned (HF cache preserved) and marked WARM_AVAILABLE for fast reuse within the same API key scope.", sess.Accelerator)
	case "unlocked":
		if rel.VRAMCleaned {
			banner = fmt.Sprintf("🔓 SSH GPU SLOT RELEASED: %s slot cleaned & verified free for other agents.", sess.Accelerator)
		} else {
			banner = fmt.Sprintf("🔓 SSH GPU SLOT RELEASED (unverified VRAM cleanup): %s — %s", sess.Accelerator, rel.Message)
		}
	default:
		banner = fmt.Sprintf("🛑 GPU RELEASED & DESTROYED: %s", rel.Message)
	}

	payload := map[string]any{
		"session_id":           sess.ID,
		"gpu":                  string(sess.Accelerator),
		"action":               rel.Action,
		"released":             true,
		"vram_cleaned":         rel.VRAMCleaned,
		"cleanup_verified":     rel.VRAMCleaned,
		"handoff_scope":        "same_api_key",
		"handed_off_ticket_id": rel.HandedOffTicketID,
		"handed_off_holder":    rel.HandedOffHolder,
		"message":              rel.Message,
	}
	if rel.Session != nil {
		payload["warm_pool_held"] = rel.Session.WarmPoolHeld
		payload["warm_pool_until"] = rel.Session.WarmPoolUntil
		payload["lease_state"] = string(rel.Session.LeaseState)
	}

	return jsonToolResultWithBanner(banner, payload), traceSummary{
		sessionID:    sess.ID,
		accountID:    sess.AccountID,
		accountEmail: sess.AccountEmail,
		assignedGPU:  sess.Accelerator,
	}, nil
}

func (s *Server) toolRenewLease(ctx context.Context, cctx callContext, args map[string]any) (*CallToolResult, traceSummary, error) {
	sid, err := s.resolveTargetSessionID(ctx, cctx, args)
	if err != nil {
		return nil, traceSummary{}, err
	}
	sess, err := s.authorizeSession(ctx, cctx, sid)
	if err != nil {
		return nil, traceSummary{}, err
	}
	lm, ok := s.runtime.(mcpLeaseManager)
	if !ok || lm == nil {
		return nil, traceSummary{}, errors.New("GPU lease manager is unavailable on this runtime engine")
	}

	if lockedRes, locked := s.checkSessionLeaseConflict(sess, cctx, args); locked {
		return lockedRes, traceSummary{sessionID: sess.ID, assignedGPU: sess.Accelerator}, nil
	}

	holder := deriveMCPCallerLeaseHolder(cctx, args)
	if holder == "" {
		holder = "agent"
	}
	ttlMin, tErr := argStrictInt(args, "lease_ttl_min", 30)
	if tErr != nil {
		return nil, traceSummary{sessionID: sess.ID, assignedGPU: sess.Accelerator}, tErr
	}
	forceSteal := argBool(args, "force_steal", false) && cctx.apiKey == nil
	updated, rErr := lm.AcquireOrRenewSessionLease(ctx, sess.ID, holder, argStr(args, "lease_task"), time.Duration(ttlMin)*time.Minute, forceSteal)
	if rErr != nil {
		return nil, traceSummary{sessionID: sess.ID, assignedGPU: sess.Accelerator}, rErr
	}
	outSess := updated
	if cctx.apiKey != nil {
		outSess = redactSessionForScopedKey(updated)
	}
	return jsonToolResult(wrapMCPSession(outSess)), traceSummary{
		sessionID:    sess.ID,
		accountID:    sess.AccountID,
		accountEmail: sess.AccountEmail,
		assignedGPU:  sess.Accelerator,
	}, nil
}
