package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

const (
	DefaultLeaseTTL       = 30 * time.Minute
	MinLeaseTTL           = 5 * time.Minute
	MaxLeaseTTL           = 180 * time.Minute
	DefaultIdleReclaimTTL = 15 * time.Minute
	ActiveGPUUtilFloor    = 0.08 // >= 8% GPU load confirms genuine active compute & auto-extends lease
	IdleGPUUtilCeiling    = 0.03 // <= 3% GPU load confirms card is truly idle
)

type drainOwner struct {
	opID      string
	startedAt time.Time
}

func (e *Engine) beginSessionDrain(ctx context.Context, sess *models.RuntimeSession, expectedLeaseID string, onlyDraining bool, reason models.TerminationReason, check func(*models.RuntimeSession) (bool, error)) (string, error) {
	opID := models.NewPrefixedID("drain_")
	var claimed bool
	var rejectErr error
	_, err := e.mutateSessionState(ctx, sess, true, func(cur *models.RuntimeSession) bool {
		claimed, rejectErr = false, nil
		if expectedLeaseID != "" && cur.LeaseID != expectedLeaseID {
			rejectErr = models.ErrSessionLeaseMismatch
			return false
		}
		if cur.Status == models.SessionStopped || (cur.Status == models.SessionLost && check != nil) || (onlyDraining && cur.Status != models.SessionDraining) {
			return false
		}
		now := warmPoolNow()
		if onlyDraining && (cur.Provider == models.ProviderSSH || cur.SSHHost != "") && now.Sub(cur.UpdatedAt) < time.Minute {
			return false
		}
		if check != nil {
			var allowed bool
			allowed, rejectErr = check(cur)
			if !allowed || rejectErr != nil {
				return false
			}
		}
		e.drainMu.Lock()
		defer e.drainMu.Unlock()
		if owner, ok := e.drainOwners[cur.ID]; ok && owner.opID != opID && now.Sub(owner.startedAt) <= 5*time.Minute {
			if !onlyDraining {
				rejectErr = models.ErrSessionCleanupPending
			}
			return false
		}
		if e.drainOwners == nil {
			e.drainOwners = make(map[string]drainOwner)
		}
		e.drainOwners[cur.ID] = drainOwner{opID: opID, startedAt: now}
		claimed = true
		cur.Status = models.SessionDraining
		cur.WarmPoolHeld, cur.WarmPoolUntil = false, nil
		if cur.TerminationReason == "" && reason != "" {
			cur.TerminationReason = reason
		}
		cur.UpdatedAt = now
		PopulateSessionLeaseState(cur, now)
		return true
	})
	if err != nil || rejectErr != nil || !claimed {
		e.endSessionDrain(sess.ID, opID)
		if rejectErr != nil {
			return "", rejectErr
		}
		return "", err
	}
	return opID, nil
}

func (e *Engine) ownsSessionDrain(id, opID string) bool {
	e.drainMu.Lock()
	defer e.drainMu.Unlock()
	return opID != "" && e.drainOwners[id].opID == opID
}

func (e *Engine) endSessionDrain(id, opID string) {
	e.drainMu.Lock()
	defer e.drainMu.Unlock()
	if e.drainOwners[id].opID == opID {
		delete(e.drainOwners, id)
	}
}

func isServiceLeaseHolder(holder string) bool {
	holder = strings.ToLower(strings.TrimSpace(holder))
	return strings.HasPrefix(holder, "appstore:") || strings.HasPrefix(holder, "llmgw")
}

func serviceAwareLeaseTTL(holder string, ttl time.Duration) time.Duration {
	if ttl == 0 && isServiceLeaseHolder(holder) {
		return MaxLeaseTTL
	}
	return clampLeaseTTL(ttl)
}

func setNewSessionLease(sess *models.RuntimeSession, holder, task string, ttl time.Duration, now time.Time) {
	exp := now.Add(ttl)
	sess.LeaseID = models.NewPrefixedID("lease_")
	sess.LeaseHolder = holder
	sess.LeaseTask = strings.TrimSpace(task)
	sess.LeaseAcquiredAt = &now
	sess.LeaseExpiresAt = &exp
	sess.LeaseState = models.LeaseStateLocked
}

// Overridable in unit tests for deterministic idle-hog reclaim verification.
var idleLeaseReclaimDur = DefaultIdleReclaimTTL

// isSessionGPUActivelyComputing reports whether sess is clearly executing real GPU/worker compute
// so the lease watchdog auto-extends its lease instead of interrupting a long training/eval job.
func isSessionGPUActivelyComputing(sess *models.RuntimeSession, now time.Time) bool {
	if sess == nil {
		return false
	}
	if sess.Status == models.SessionBusy {
		return true
	}
	if sess.Worker != nil && sess.Worker.Alive && !sess.Worker.ZombieDetected {
		return true
	}
	if sess.Resources != nil && !sess.Resources.SampledAt.IsZero() && now.Sub(sess.Resources.SampledAt) <= 5*time.Minute {
		for _, g := range sess.Resources.GPUs {
			if g.GPUUtilization >= ActiveGPUUtilFloor {
				return true
			}
		}
	}
	return false
}

// isSessionGPUConfirmedIdle reports whether fresh telemetry proves sess has zero active worker
// and <= 3% GPU compute load across all GPUs (safe for early idle-hog reclaim when others queue).
func isSessionGPUConfirmedIdle(sess *models.RuntimeSession, now time.Time) bool {
	if sess == nil || sess.Status != models.SessionIdle {
		return false
	}
	if sess.Worker != nil && sess.Worker.Alive && !sess.Worker.ZombieDetected {
		return false
	}
	if sess.Resources == nil || sess.Resources.SampledAt.IsZero() || now.Sub(sess.Resources.SampledAt) > 5*time.Minute || len(sess.Resources.GPUs) == 0 {
		return false
	}
	for _, g := range sess.Resources.GPUs {
		if g.GPUUtilization > IdleGPUUtilCeiling {
			return false
		}
	}
	return true
}

func sessionLeaseLastActivity(sess *models.RuntimeSession) time.Time {
	if sess == nil {
		return time.Time{}
	}
	last := sess.CreatedAt
	if sess.LeaseAcquiredAt != nil && sess.LeaseAcquiredAt.After(last) {
		last = *sess.LeaseAcquiredAt
	}
	if sess.LastExecutionAt != nil && sess.LastExecutionAt.After(last) {
		last = *sess.LastExecutionAt
	}
	return last
}

// SessionLockedError is returned when an agent attempts to execute on, mutate, or stop
// a GPU session that currently holds an unexpired exclusive lease belonging to another agent.
type SessionLockedError struct {
	SessionID string
	Holder    string
	Task      string
	ExpiresAt *time.Time
}

func (e *SessionLockedError) Error() string {
	exp := "active"
	if e.ExpiresAt != nil && !e.ExpiresAt.IsZero() {
		exp = "until " + e.ExpiresAt.UTC().Format(time.RFC3339)
	}
	taskNote := ""
	if strings.TrimSpace(e.Task) != "" {
		taskNote = fmt.Sprintf(" (task: %s)", strings.TrimSpace(e.Task))
	}
	return fmt.Sprintf("session %s is exclusively locked by %q%s %s — call colab_grab_gpu to queue for the next available/warm GPU instead of colliding",
		e.SessionID, e.Holder, taskNote, exp)
}

func clampLeaseTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return DefaultLeaseTTL
	}
	if ttl < MinLeaseTTL {
		return MinLeaseTTL
	}
	if ttl > MaxLeaseTTL {
		return MaxLeaseTTL
	}
	return ttl
}

type leaseHolderCtxKey struct{}

// WithLeaseHolder attaches an explicit exclusive-lease holder identity to ctx so
// runtime helpers like InstallPackages (whose public signature does not take a
// LeaseHolder parameter) can preserve caller identity when executing on a
// grab-reserved warm-pool GPU.
func WithLeaseHolder(ctx context.Context, holder string) context.Context {
	trimmed := strings.TrimSpace(holder)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, leaseHolderCtxKey{}, trimmed)
}

// LeaseHolderFromContext extracts an explicit lease holder previously attached via WithLeaseHolder.
func LeaseHolderFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(leaseHolderCtxKey{}).(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// DeriveLeaseHolder computes a stable, readable exclusive-lease owner tag from explicit
// lease_holder, MCP clientName, and stickyKey (e.g. "antigravity:a1b2c3", "orca:worker-2").
func DeriveLeaseHolder(explicitHolder, callerName, stickyKey string) string {
	if h := strings.TrimSpace(explicitHolder); h != "" {
		return h
	}
	cn := strings.TrimSpace(callerName)
	sk := strings.TrimSpace(stickyKey)
	if cn != "" && sk != "" {
		suffix := sk
		if len(suffix) > 8 {
			suffix = suffix[len(suffix)-8:]
		}
		if strings.Contains(strings.ToLower(cn), strings.ToLower(suffix)) {
			return cn
		}
		return cn + ":" + suffix
	}
	if sk != "" {
		return sk
	}
	return cn
}

// NormalizeCallerGroup extracts a fair-share scheduling group ("antigravity", "orca",
// "codex", "claude", "cursor", or custom prefix) for multi-fleet fair queueing.
func NormalizeCallerGroup(explicitGroup, callerName, leaseHolder string) string {
	if g := strings.ToLower(strings.TrimSpace(explicitGroup)); g != "" {
		return g
	}
	combined := strings.ToLower(strings.TrimSpace(leaseHolder) + " " + strings.TrimSpace(callerName))
	switch {
	case strings.Contains(combined, "orca"):
		return "orca"
	case strings.Contains(combined, "antigravity") || strings.Contains(combined, "swarm"):
		return "antigravity"
	case strings.Contains(combined, "codex"):
		return "codex"
	case strings.Contains(combined, "claude"):
		return "claude"
	case strings.Contains(combined, "cursor"):
		return "cursor"
	}
	raw := strings.TrimSpace(leaseHolder)
	if raw == "" {
		raw = strings.TrimSpace(callerName)
	}
	if idx := strings.IndexAny(raw, ":/ "); idx > 0 {
		return strings.ToLower(strings.TrimSpace(raw[:idx]))
	}
	if raw != "" {
		return strings.ToLower(raw)
	}
	return "default"
}

// NormalizeGrabPriority normalizes grab queue priority into "high", "normal", or "low".
func NormalizeGrabPriority(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "high", "urgent", "p0", "p1":
		return "high"
	case "low", "batch", "background", "p3":
		return "low"
	default:
		return "normal"
	}
}

func grabPriorityRank(p string) int {
	switch NormalizeGrabPriority(p) {
	case "high":
		return 3
	case "low":
		return 1
	default:
		return 2
	}
}

// PopulateSessionLeaseState updates derived LeaseState on sess using wall-clock time `now`.
func PopulateSessionLeaseState(sess *models.RuntimeSession, now time.Time) {
	if sess == nil {
		return
	}
	if now.IsZero() {
		now = warmPoolNow()
	}
	reuseErr := sessionReuseError(sess, now)
	eligible := reuseErr == nil
	sess.ReuseEligible = &eligible
	sess.ReuseBlockReason = ""
	if reuseErr != nil {
		sess.ReuseBlockReason = reuseErr.Error()
	}
	if sess.Status == models.SessionStopped || sess.Status == models.SessionLost {
		sess.LeaseState = ""
		return
	}
	if strings.TrimSpace(sess.LeaseHolder) != "" {
		if sess.LeaseExpiresAt == nil || now.Before(*sess.LeaseExpiresAt) {
			sess.LeaseState = models.LeaseStateLocked
			return
		}
	}
	if sess.WarmPoolHeld && sess.WarmPoolUntil != nil && now.Before(*sess.WarmPoolUntil) && sess.Status == models.SessionIdle {
		sess.LeaseState = models.LeaseStateWarmAvailable
		return
	}
	sess.LeaseState = models.LeaseStateFree
}

func isAutoStickyHexSuffix(s string) bool {
	if len(s) != 8 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func splitAutoStickyHolder(h string) (base, suffix string, ok bool) {
	h = strings.TrimSpace(h)
	idx := strings.LastIndex(h, ":")
	if idx <= 0 || idx >= len(h)-1 {
		return "", "", false
	}
	base = strings.TrimSpace(h[:idx])
	suffix = strings.TrimSpace(h[idx+1:])
	if base == "" || !isAutoStickyHexSuffix(suffix) {
		return "", "", false
	}
	return base, suffix, true
}

func isGenericLeaseClientName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	switch n {
	case "", "default", "agent", "client", "user", "workbench", "workbench-ui",
		"mcp", "mcp-client", "mcp-http-client", "mcp-stdio-client",
		"antigravity", "antigravity-client", "codex", "codex-cli",
		"claude", "claude-code", "cursor", "orca", "colab-cli",
		"go-http-client", "go-http-client/1.1", "python-httpx", "python-requests",
		"python-urllib", "curl", "node", "undici", "axios", "aiohttp", "httpx", "urllib":
		return true
	}
	for _, pref := range []string{"go-http-client/", "python-requests/", "python-httpx/", "python-urllib/", "curl/", "mozilla/", "mcp-http-", "mcp-stdio-"} {
		if strings.HasPrefix(n, pref) {
			return true
		}
	}
	return false
}

// LeaseHolderMatches reports whether callerHolder represents the same logical agent as sessHolder
// while preserving strict isolation between parallel agents sharing generic client names (e.g.
// "antigravity-client:1111aaaa" vs "antigravity-client:2222bbbb") and explicit sub-identities
// (e.g. "antigravity:w1" vs "antigravity:w2").
func LeaseHolderMatches(sessHolder, callerHolder string) bool {
	h := strings.TrimSpace(sessHolder)
	c := strings.TrimSpace(callerHolder)
	if h == "" || c == "" {
		return false
	}
	if strings.EqualFold(h, c) {
		return true
	}
	hBase, _, hAuto := splitAutoStickyHolder(h)
	cBase, _, cAuto := splitAutoStickyHolder(c)
	// Case A: explicit bare lease_holder ("explorer-w40-reason") vs auto-derived ("explorer-w40-reason:d1aef649").
	if !strings.Contains(h, ":") && cAuto && strings.EqualFold(cBase, h) {
		return true
	}
	// Case B: dedicated named agent auto-derived ("explorer-w40-reason:15b7e64c") vs explicit bare ("explorer-w40-reason").
	if hAuto && !strings.Contains(c, ":") && !isGenericLeaseClientName(hBase) && strings.EqualFold(hBase, c) {
		return true
	}
	// Case C: dedicated named agent reconnecting across short-lived HTTP MCP scripts
	// ("explorer-w40-reason:15b7e64c" vs "explorer-w40-reason:d1aef649").
	if hAuto && cAuto && !isGenericLeaseClientName(hBase) && strings.EqualFold(hBase, cBase) {
		return true
	}
	return false
}

// stickyHolderMatchesKey reports whether callerHolder matches sessStickyKey either directly or via
// the 8-hex suffix auto-appended by DeriveLeaseHolder from that exact MCP stickyKey.
func stickyHolderMatchesKey(callerHolder, sessStickyKey string) bool {
	c := strings.TrimSpace(callerHolder)
	sk := strings.TrimSpace(sessStickyKey)
	if c == "" || sk == "" {
		return false
	}
	if strings.EqualFold(c, sk) {
		return true
	}
	_, suffix, ok := splitAutoStickyHolder(c)
	if !ok {
		return false
	}
	lowSK := strings.ToLower(sk)
	if !strings.HasPrefix(lowSK, "mcp-http-") && !strings.HasPrefix(lowSK, "mcp-stdio-") {
		return false
	}
	if len(sk) < 8 {
		return false
	}
	return strings.EqualFold(suffix, sk[len(sk)-8:])
}

func hasActiveExclusiveLease(sess *models.RuntimeSession, now time.Time) bool {
	if sess == nil || strings.TrimSpace(sess.LeaseHolder) == "" {
		return false
	}
	if now.IsZero() {
		now = warmPoolNow()
	}
	return sess.LeaseExpiresAt == nil || now.Before(*sess.LeaseExpiresAt)
}

// CheckSessionLeaseAccess verifies whether callerHolder is permitted to execute on or mutate sess.
// Returns *SessionLockedError when sess has an active unexpired exclusive lease held by someone else.
func (e *Engine) CheckSessionLeaseAccess(sess *models.RuntimeSession, callerHolder string, forceSteal bool) error {
	if forceSteal || sess == nil {
		return nil
	}
	if sess.Status == models.SessionStopped || sess.Status == models.SessionLost {
		return nil
	}
	holder := strings.TrimSpace(sess.LeaseHolder)
	if holder == "" {
		return nil
	}
	now := warmPoolNow()
	if sess.LeaseExpiresAt != nil && !now.Before(*sess.LeaseExpiresAt) {
		// Lease expired without renewal — allow re-claim to prevent deadlocks if an agent crashed.
		return nil
	}
	caller := strings.TrimSpace(callerHolder)
	if LeaseHolderMatches(holder, caller) {
		return nil
	}
	// Also allow match when caller matches StickyKey (or was auto-derived from the same MCP StickyKey).
	if stickyHolderMatchesKey(caller, sess.StickyKey) {
		return nil
	}
	return &SessionLockedError{
		SessionID: sess.ID,
		Holder:    holder,
		Task:      sess.LeaseTask,
		ExpiresAt: sess.LeaseExpiresAt,
	}
}

// AcquireOrRenewSessionLease atomically checks ownership and claims or renews an exclusive
// multi-agent lease on sess inside a single serialized/CAS state transition so two concurrent
// callers can NEVER both succeed on the same session (R01).
func (e *Engine) AcquireOrRenewSessionLease(
	ctx context.Context,
	idOrName string,
	holder string,
	task string,
	ttl time.Duration,
	forceSteal bool,
) (*models.RuntimeSession, error) {
	cleanHolder := strings.TrimSpace(holder)
	if cleanHolder == "" {
		return nil, fmt.Errorf("lease_holder is required")
	}
	sess, err := e.GetSession(ctx, idOrName)
	if err != nil {
		return nil, err
	}

	effTTL := serviceAwareLeaseTTL(cleanHolder, ttl)
	var rejectErr error

	updated, mErr := e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		rejectErr = nil
		if cur.Status == models.SessionStopped || cur.Status == models.SessionLost || cur.Status == models.SessionDraining {
			rejectErr = fmt.Errorf("session %s is %s and cannot be leased", cur.ID, cur.Status)
			return false
		}
		if lErr := e.CheckSessionLeaseAccess(cur, cleanHolder, forceSteal); lErr != nil {
			rejectErr = lErr
			return false
		}
		now := warmPoolNow()
		exp := now.Add(effTTL)
		sameOwner := LeaseHolderMatches(cur.LeaseHolder, cleanHolder) || stickyHolderMatchesKey(cleanHolder, cur.StickyKey)
		isNewHolder := !sameOwner || cur.LeaseID == ""
		if isNewHolder {
			cur.LeaseID = models.NewPrefixedID("lease_")
			cur.LeaseAcquiredAt = &now
			cur.StickyKey = ""
			cur.LeaseHolder = cleanHolder
		} else if strings.TrimSpace(cur.LeaseHolder) == "" {
			cur.LeaseHolder = cleanHolder
		} else if _, _, cleanIsAuto := splitAutoStickyHolder(cleanHolder); !cleanIsAuto {
			cur.LeaseHolder = cleanHolder
		}
		if strings.TrimSpace(task) != "" {
			cur.LeaseTask = strings.TrimSpace(task)
		}
		cur.LeaseExpiresAt = &exp
		cur.WarmPoolHeld, cur.WarmPoolUntil = false, nil
		PopulateSessionLeaseState(cur, now)
		cur.UpdatedAt = now
		return true
	})
	if rejectErr != nil {
		return nil, rejectErr
	}
	if mErr != nil {
		return nil, mErr
	}
	if updated != nil && (updated.Status == models.SessionStopped || updated.Status == models.SessionLost) {
		return nil, fmt.Errorf("session %s is %s and cannot be leased", updated.ID, updated.Status)
	}
	e.publishEvent(models.WSEventSessionUpdated, updated)
	return updated, nil
}

func (e *Engine) RenewSessionLeaseIfMatch(ctx context.Context, sessionID, expectedLeaseID, holder string, ttl time.Duration) error {
	sess, err := e.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	var rejectErr error
	_, err = e.mutateSessionState(ctx, sess, true, func(cur *models.RuntimeSession) bool {
		rejectErr = nil
		if expectedLeaseID == "" || cur.LeaseID != expectedLeaseID || !LeaseHolderMatches(cur.LeaseHolder, holder) {
			rejectErr = models.ErrSessionLeaseMismatch
			return false
		}
		if cur.Status == models.SessionStopped || cur.Status == models.SessionLost || cur.Status == models.SessionDraining {
			rejectErr = models.ErrSessionCleanupPending
			return false
		}
		now := warmPoolNow()
		exp := now.Add(serviceAwareLeaseTTL(holder, ttl))
		cur.LeaseExpiresAt = &exp
		cur.LastExecutionAt = &now
		cur.WarmPoolHeld, cur.WarmPoolUntil = false, nil
		cur.UpdatedAt = now
		PopulateSessionLeaseState(cur, now)
		return true
	})
	if err != nil {
		return err
	}
	return rejectErr
}

func (e *Engine) RebindOwnedSession(ctx context.Context, sessionID, expectedLeaseID, holder string) (*models.RuntimeSession, error) {
	holder = strings.TrimSpace(holder)
	if holder == "" {
		return nil, fmt.Errorf("invalid lease_holder: must not be empty")
	}
	sess, err := e.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var rejectErr error
	updated, err := e.mutateSessionState(ctx, sess, true, func(cur *models.RuntimeSession) bool {
		rejectErr = nil
		if expectedLeaseID == "" || cur.LeaseID != expectedLeaseID {
			rejectErr = models.ErrSessionLeaseMismatch
			return false
		}
		if cur.Status == models.SessionStopped || cur.Status == models.SessionLost || cur.Status == models.SessionDraining {
			rejectErr = models.ErrSessionCleanupPending
			return false
		}
		now := warmPoolNow()
		setNewSessionLease(cur, holder, cur.LeaseTask, serviceAwareLeaseTTL(holder, 0), now)
		cur.WarmPoolHeld, cur.WarmPoolUntil = false, nil
		cur.UpdatedAt = now
		PopulateSessionLeaseState(cur, now)
		return true
	})
	if err != nil || rejectErr != nil {
		return nil, errors.Join(err, rejectErr)
	}
	e.publishEvent(models.WSEventSessionUpdated, updated)
	return updated, nil
}

// isUserInitiatedLeaseHolder reports whether holder belongs to a manual Workbench UI
// session or grab ticket that the local user explicitly asked to reuse in App Store / LLM Deployer.
func isUserInitiatedLeaseHolder(holder string) bool {
	h := strings.ToLower(strings.TrimSpace(holder))
	return h == "workbench-ui" || h == "ui" || h == "manual"
}

type AttachSessionResult struct {
	Session              *models.RuntimeSession `json:"-"`
	LeaseID              string                 `json:"attach_lease_id,omitempty"`
	LeaseHolder          string                 `json:"attach_lease_holder,omitempty"`
	PriorLeaseHolder     string                 `json:"prior_lease_holder,omitempty"`
	PriorLeaseID         string                 `json:"prior_lease_id,omitempty"`
	PriorLeaseTask       string                 `json:"prior_lease_task,omitempty"`
	PriorLeaseAcquiredAt *time.Time             `json:"prior_lease_acquired_at,omitempty"`
	PriorLeaseExpiresAt  *time.Time             `json:"prior_lease_expires_at,omitempty"`
	PriorWarmPoolHeld    bool                   `json:"prior_warm_pool_held,omitempty"`
	PriorWarmPoolUntil   *time.Time             `json:"prior_warm_pool_until,omitempty"`
}

func sessionReuseError(sess *models.RuntimeSession, now time.Time) error {
	if sess.Status == models.SessionDraining {
		return fmt.Errorf("%w: %w", models.ErrSessionNotReusable, models.ErrSessionCleanupPending)
	}
	if sess.Status == models.SessionBusy {
		return models.ErrSessionBusy
	}
	if sess.Status != models.SessionIdle {
		return fmt.Errorf("%w: session is %s", models.ErrSessionNotReusable, sess.Status)
	}
	if (sess.Worker != nil && sess.Worker.Alive) || isSessionGPUActivelyComputing(sess, now) {
		return fmt.Errorf("%w: active compute", models.ErrSessionBusy)
	}
	holder := strings.TrimSpace(sess.LeaseHolder)
	locked := &SessionLockedError{SessionID: sess.ID, Holder: holder, Task: sess.LeaseTask, ExpiresAt: sess.LeaseExpiresAt}
	if isServiceLeaseHolder(holder) {
		return fmt.Errorf("%w: %w", models.ErrSessionNotReusable, locked)
	}
	if holder != "" && !isUserInitiatedLeaseHolder(holder) && (sess.LeaseExpiresAt == nil || now.Before(*sess.LeaseExpiresAt)) {
		return locked
	}
	if sess.AdoptedExternal || sess.ExperimentID != "" || sess.APIKeyID != "" {
		return fmt.Errorf("%w: session belongs to an external runtime, experiment, or API key", models.ErrSessionNotReusable)
	}
	return nil
}

func (e *Engine) AttachExistingSession(
	ctx context.Context,
	idOrName string,
	holder string,
	task string,
	ttl time.Duration,
) (*AttachSessionResult, error) {
	cleanHolder := strings.TrimSpace(holder)
	if cleanHolder == "" {
		return nil, fmt.Errorf("invalid lease_holder: must not be empty")
	}
	sess, err := e.GetSession(ctx, idOrName)
	if err != nil {
		return nil, err
	}

	effTTL := serviceAwareLeaseTTL(cleanHolder, ttl)
	var rejectErr error
	var result AttachSessionResult

	updated, mErr := e.mutateSessionState(ctx, sess, true, func(cur *models.RuntimeSession) bool {
		now := warmPoolNow()
		if e.isAccountDraining(cur.AccountID) {
			rejectErr = fmt.Errorf("%w: account %s is currently draining for maintenance", models.ErrSessionNotReusable, cur.AccountID)
			return false
		}
		rejectErr = sessionReuseError(cur, now)
		if rejectErr == nil && e.sessionHasActiveExecutions(cur.ID) {
			rejectErr = models.ErrSessionBusy
		}
		if rejectErr != nil {
			return false
		}

		result = AttachSessionResult{
			PriorLeaseHolder: cur.LeaseHolder, PriorLeaseID: cur.LeaseID, PriorLeaseTask: cur.LeaseTask,
			PriorLeaseAcquiredAt: cur.LeaseAcquiredAt, PriorLeaseExpiresAt: cur.LeaseExpiresAt,
			PriorWarmPoolHeld: cur.WarmPoolHeld, PriorWarmPoolUntil: cur.WarmPoolUntil,
		}
		cur.WarmPoolHeld = false
		cur.WarmPoolUntil = nil
		setNewSessionLease(cur, cleanHolder, task, effTTL, now)
		PopulateSessionLeaseState(cur, now)
		cur.StatusMessage = fmt.Sprintf("Attached existing GPU session to %s", cleanHolder)
		cur.UpdatedAt = now
		return true
	})
	if rejectErr != nil {
		return nil, rejectErr
	}
	if mErr != nil {
		return nil, mErr
	}
	e.publishEvent(models.WSEventSessionUpdated, updated)
	result.Session, result.LeaseID, result.LeaseHolder = updated, updated.LeaseID, updated.LeaseHolder
	return &result, nil
}

// DetachExistingSession cleanly releases an attached app/LLM lease on a pre-existing GPU
// session WITHOUT destroying the VM (used when app bootstrap fails or is canceled mid-deploy
// so the user's hard-won manually-grabbed GPU is preserved intact for retry).
func (e *Engine) DetachExistingSession(
	ctx context.Context,
	idOrName string,
	attachment AttachSessionResult,
) error {
	sess, err := e.GetSession(ctx, idOrName)
	if err != nil {
		return err
	}
	var rejectErr error
	updated, mErr := e.mutateSessionState(ctx, sess, true, func(cur *models.RuntimeSession) bool {
		rejectErr = nil
		if attachment.LeaseID == "" || cur.LeaseID != attachment.LeaseID {
			rejectErr = models.ErrSessionLeaseMismatch
			return false
		}
		if cur.Status == models.SessionDraining || cur.Status == models.SessionStopped || cur.Status == models.SessionLost {
			rejectErr = models.ErrSessionCleanupPending
			return false
		}
		now := warmPoolNow()
		cur.WarmPoolHeld, cur.WarmPoolUntil = false, nil
		if attachment.PriorWarmPoolHeld && attachment.PriorWarmPoolUntil != nil && now.Before(*attachment.PriorWarmPoolUntil) {
			cur.WarmPoolHeld, cur.WarmPoolUntil = true, attachment.PriorWarmPoolUntil
		}
		if attachment.PriorLeaseHolder != "" && attachment.PriorLeaseExpiresAt != nil && now.Before(*attachment.PriorLeaseExpiresAt) {
			cur.LeaseID, cur.LeaseHolder, cur.LeaseTask = attachment.PriorLeaseID, attachment.PriorLeaseHolder, attachment.PriorLeaseTask
			cur.LeaseAcquiredAt, cur.LeaseExpiresAt = attachment.PriorLeaseAcquiredAt, attachment.PriorLeaseExpiresAt
		} else {
			cur.LeaseID = ""
			cur.LeaseHolder = ""
			cur.LeaseTask = ""
			cur.LeaseAcquiredAt = nil
			cur.LeaseExpiresAt = nil
		}
		PopulateSessionLeaseState(cur, now)
		cur.StatusMessage = "Detached service — preserved existing GPU session"
		cur.UpdatedAt = now
		return true
	})
	if mErr != nil {
		return mErr
	}
	if rejectErr != nil {
		return rejectErr
	}
	if updated != nil {
		e.publishEvent(models.WSEventSessionUpdated, updated)
	}
	return nil
}

// ForceUnlockSessionLease immediately breaks an exclusive lease (admin UI or explicit override).
func (e *Engine) ForceUnlockSessionLease(ctx context.Context, idOrName string) (*models.RuntimeSession, error) {
	sess, err := e.GetSession(ctx, idOrName)
	if err != nil {
		return nil, err
	}
	now := warmPoolNow()
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)

	// If a compatible grab ticket is actively waiting in the queue for this exact Colab GPU
	// and the VM still has sufficient lifetime, clean VRAM and hand it off in 0ms instead of
	// leaving an unlocked dirty GPU ignored by the queue!
	if sess.Status != models.SessionStopped &&
		sess.Status != models.SessionLost &&
		isColabGPUHandoffEligible(sess, acc) &&
		hasSufficientWarmPoolLifetime(sess, acc, now) &&
		e.hasCompatibleActiveGrabTicketForSession(sess, acc) {
		relRes, relErr := e.ReleaseSessionLease(ctx, sess.ID, "", true, 0)
		if relErr == nil && relRes != nil && relRes.Session != nil {
			return relRes.Session, nil
		}
	}

	updated, mErr := e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		cur.LeaseID = ""
		cur.LeaseHolder = ""
		cur.LeaseTask = ""
		cur.LeaseAcquiredAt = nil
		cur.LeaseExpiresAt = nil
		PopulateSessionLeaseState(cur, now)
		cur.UpdatedAt = now
		return true
	})
	if mErr != nil {
		return nil, mErr
	}
	e.publishEvent(models.WSEventSessionUpdated, updated)
	return updated, nil
}

// LeaseReleaseResult summarizes what happened when an agent returned a GPU via ReleaseSessionLease.
type LeaseReleaseResult struct {
	Session           *models.RuntimeSession `json:"session,omitempty"`
	Action            string                 `json:"action"` // "handed_off" | "parked_warm" | "destroyed" | "unlocked"
	HandedOffTicketID string                 `json:"handed_off_ticket_id,omitempty"`
	HandedOffHolder   string                 `json:"handed_off_holder,omitempty"`
	VRAMCleaned       bool                   `json:"vram_cleaned"`
	Message           string                 `json:"message"`
}

// ReleaseSessionLease implements the clean "finish & hand off" lifecycle for multi-agent GPU sharing:
//   - Verifies exclusive lease ownership (unless forceSteal=true).
//   - For scarce Colab GPUs (G4/H100/A100) with >= 2h remaining lifetime: kills stray GPU processes,
//     restarts Jupyter kernel, verifies VRAM cleanliness (keeping HF caches), and immediately hands
//     the card in 0ms to the highest-priority fair-share waiting grab ticket (across Antigravity & Orca),
//     or parks it in WARM_AVAILABLE pool if no ticket is waiting.
//   - If GPU sanitization fails (wedged VRAM) or VM is near 12h/24h expiry or paid RunPod/Vast.ai:
//     force-destroys immediately so neither broken cards nor cloud bills leak.
//   - For persistent SSH nodes: clears the lease so the next agent can claim the freed GPU slot cleanly.
//
// ReclaimIdleOrExpiredLeaseConditional performs a CAS-guarded lease reclamation for the watchdog:
// it atomically re-verifies inside mutateSessionState that the session is still IDLE, still holds
// expectedLeaseID, is not actively computing, and still satisfies the expiry/idle condition before
// marking DRAINING and invoking ReleaseSessionLease — preventing watchdog snapshots from killing
// a concurrently renewed or freshly BUSY VM (R02).
func (e *Engine) ReclaimIdleOrExpiredLeaseConditional(
	ctx context.Context,
	sessionID string,
	expectedLeaseID string,
	requireExpired bool,
	idleReclaimDur time.Duration,
) (*LeaseReleaseResult, bool, error) {
	sess, err := e.GetSession(ctx, sessionID)
	if err != nil || sess == nil {
		return nil, false, err
	}
	opID, mErr := e.beginSessionDrain(ctx, sess, "", false, "", func(cur *models.RuntimeSession) (bool, error) {
		if cur.WarmPoolHeld || cur.Status != models.SessionIdle {
			return false, nil
		}
		if strings.TrimSpace(cur.LeaseHolder) == "" {
			return false, nil
		}
		if expectedLeaseID != "" && cur.LeaseID != expectedLeaseID {
			return false, nil
		}
		now := warmPoolNow()
		if isSessionGPUActivelyComputing(cur, now) {
			return false, nil
		}
		if requireExpired {
			if cur.LeaseExpiresAt == nil || now.Before(*cur.LeaseExpiresAt) {
				return false, nil
			}
		} else {
			if isServiceLeaseHolder(cur.LeaseHolder) || !isSessionGPUConfirmedIdle(cur, now) {
				return false, nil
			}
			lastAct := sessionLeaseLastActivity(cur)
			if lastAct.IsZero() || now.Sub(lastAct) < idleReclaimDur {
				return false, nil
			}
		}
		cur.StatusMessage = "Reclaiming expired/idle GPU lease for waiting queue"
		return true, nil
	})
	if mErr != nil || opID == "" {
		return nil, false, mErr
	}
	defer e.endSessionDrain(sess.ID, opID)
	res, rErr := e.releaseDrainingSession(ctx, sess, opID, 0)
	return res, true, rErr
}

func (e *Engine) ReleaseSessionLease(
	ctx context.Context,
	idOrName string,
	callerHolder string,
	forceSteal bool,
	warmTTL time.Duration,
) (*LeaseReleaseResult, error) {
	sess, err := e.GetSession(ctx, idOrName)
	if err != nil {
		return nil, err
	}
	opID, err := e.beginSessionDrain(ctx, sess, "", false, "", func(cur *models.RuntimeSession) (bool, error) {
		return true, e.CheckSessionLeaseAccess(cur, callerHolder, forceSteal)
	})
	if err != nil {
		return nil, err
	}
	if opID == "" {
		return &LeaseReleaseResult{
			Session: sess,
			Action:  "destroyed",
			Message: fmt.Sprintf("Session %s is already %s", sess.ID, sess.Status),
		}, nil
	}
	defer e.endSessionDrain(sess.ID, opID)
	return e.releaseDrainingSession(ctx, sess, opID, warmTTL)
}

func (e *Engine) releaseDrainingSession(ctx context.Context, sess *models.RuntimeSession, opID string, warmTTL time.Duration) (*LeaseReleaseResult, error) {
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	prov := effectiveSessionProvider(sess, acc)
	now := warmPoolNow()

	// Persistent SSH multi-GPU nodes: stop session processes, verify GPU cleanup via nvidia-smi,
	// release SQLite GPU reservations, and report honest cleanup status.
	if prov == models.ProviderSSH {
		var vramCleaned bool
		if dErr := e.destroyDrainingSession(ctx, sess, models.TerminationUserStopped, "Released SSH GPU slot for next agent", &vramCleaned); dErr != nil {
			return nil, dErr
		}
		finalSess, _ := e.GetSession(ctx, sess.ID)
		msg := fmt.Sprintf("Released SSH %s slot; verified GPU memory is clear for other agents", sess.Accelerator)
		if !vramCleaned {
			msg = fmt.Sprintf("Released SSH %s slot (remote GPU cleanup could not be verified via nvidia-smi; check remote processes if VRAM remains busy)", sess.Accelerator)
		}
		return &LeaseReleaseResult{
			Session:     finalSess,
			Action:      "unlocked",
			VRAMCleaned: vramCleaned,
			Message:     msg,
		}, nil
	}

	// Scarce Colab flagship GPU (G4 / H100 / A100) OR any Colab GPU (e.g., L4/T4) that already has a
	// compatible waiting grab ticket in the queue -> sanitize VRAM & hand off instead of destroying into 503s!
	scarceEligible := isScarceColabWarmPoolEligible(sess, acc)
	queuedHandoffEligible := !scarceEligible &&
		isColabGPUHandoffEligible(sess, acc) &&
		e.hasCompatibleActiveGrabTicketForSession(sess, acc)
	if (scarceEligible || queuedHandoffEligible) && hasSufficientWarmPoolLifetime(sess, acc, now) {
		effectiveWarmTTL := warmTTL
		if queuedHandoffEligible {
			effectiveWarmTTL = queuedNonScarceHandoffTTL
		}
		parked, wErr := e.releaseToWarmPoolWithOptions(ctx, sess.ID, effectiveWarmTTL, false, opID, queuedHandoffEligible)
		if wErr != nil {
			// Sanitization failed (e.g., stuck CUDA/VRAM) -> destroy rather than handing off a broken VM!
			if dErr := e.destroyDrainingSession(ctx, sess, models.TerminationUserStopped, "Destroyed after GPU sanitization failed: "+wErr.Error(), nil); dErr != nil {
				return nil, fmt.Errorf("sanitize and destroy session %s: %w", sess.ID, errors.Join(wErr, dErr))
			}
			finalSess, _ := e.GetSession(ctx, sess.ID)
			return &LeaseReleaseResult{
				Session: finalSess,
				Action:  "destroyed",
				Message: fmt.Sprintf("GPU cleanup failed (%v); destroyed %s to avoid handing off a broken VM", wErr, sess.Accelerator),
			}, nil
		}

		// Synchronously check & hand off in 0ms to the #1 fair-share waiting grab ticket (zero race)!
		if ticketID, newHolder, handed := e.handoffWarmSessionToGrabQueue(ctx, parked); handed {
			fresh, _ := e.GetSession(ctx, parked.ID)
			if fresh == nil {
				fresh = parked
			}
			return &LeaseReleaseResult{
				Session:           fresh,
				Action:            "handed_off",
				HandedOffTicketID: ticketID,
				HandedOffHolder:   newHolder,
				VRAMCleaned:       true,
				Message:           fmt.Sprintf("Cleaned VRAM & handed %s directly in 0ms to waiting ticket %s (holder: %s)", sess.Accelerator, ticketID, newHolder),
			}, nil
		}

		if queuedHandoffEligible {
			// If a compatible ticket is still mid-PROBING, keep a brief 90s handoff window & wake the queue;
			// if all waiting tickets disappeared during VRAM cleanup, reclaim back to DRAINING under
			// warmPoolMu and destroy cleanly using our active opID (zero idle burn, zero drain collision).
			if e.hasCompatibleActiveGrabTicketForSession(parked, acc) {
				e.notifyGrabQueueWarmPoolReady()
				return &LeaseReleaseResult{
					Session:     parked,
					Action:      "parked_warm",
					VRAMCleaned: true,
					Message:     fmt.Sprintf("Cleaned VRAM & staged %s for waiting grab queue (%ds handoff window)", sess.Accelerator, int(queuedNonScarceHandoffTTL/time.Second)),
				}, nil
			}
			var reclaimedForDestroy bool
			e.warmPoolMu.Lock()
			reclaimedSess, recErr := e.mutateSessionState(ctx, parked, false, func(cur *models.RuntimeSession) bool {
				reclaimedForDestroy = false
				if !cur.WarmPoolHeld || cur.Status != models.SessionIdle || cur.LeaseHolder != "" {
					return false
				}
				cur.WarmPoolHeld = false
				cur.WarmPoolUntil = nil
				cur.Status = models.SessionDraining
				cur.UpdatedAt = warmPoolNow()
				reclaimedForDestroy = true
				return true
			})
			e.warmPoolMu.Unlock()
			if recErr != nil || reclaimedSess == nil || !reclaimedForDestroy || reclaimedSess.Status != models.SessionDraining {
				if recErr != nil {
					return nil, recErr
				}
				// A concurrent grab worker claimed it right before teardown.
				fresh, _ := e.GetSession(ctx, parked.ID)
				if fresh == nil {
					fresh = parked
				}
				return &LeaseReleaseResult{
					Session:     fresh,
					Action:      "handed_off",
					VRAMCleaned: true,
					Message:     fmt.Sprintf("Cleaned VRAM & handed %s directly to waiting grab queue", sess.Accelerator),
				}, nil
			}
			if dErr := e.destroyDrainingSession(ctx, parked, models.TerminationUserStopped, "Released non-scarce Colab VM after waiting grab ticket cleared", nil); dErr != nil {
				return nil, dErr
			}
			finalSess, _ := e.GetSession(ctx, parked.ID)
			return &LeaseReleaseResult{
				Session: finalSess,
				Action:  "destroyed",
				Message: "Released non-scarce Colab VM after waiting grab ticket cleared",
			}, nil
		}

		e.notifyGrabQueueWarmPoolReady()
		return &LeaseReleaseResult{
			Session:     parked,
			Action:      "parked_warm",
			VRAMCleaned: true,
			Message:     fmt.Sprintf("Cleaned VRAM & parked %s in Warm Pool (HF cache preserved; available for 0ms claim by any agent)", sess.Accelerator),
		}, nil
	}

	// Non-scarce Colab GPUs (T4/L4/CPU) or near-expiry flagship GPUs (< 2h left): destroy cleanly.
	reasonMsg := "Released non-scarce or near-expiry Colab VM"
	if isScarceWarmPoolGPU(sess.Accelerator) {
		reasonMsg = "Released scarce Colab GPU with <2h remaining before Google 12h/24h hard recycle"
	}
	if dErr := e.destroyDrainingSession(ctx, sess, models.TerminationUserStopped, reasonMsg, nil); dErr != nil {
		return nil, dErr
	}
	finalSess, _ := e.GetSession(ctx, sess.ID)
	return &LeaseReleaseResult{
		Session: finalSess,
		Action:  "destroyed",
		Message: reasonMsg,
	}, nil
}
