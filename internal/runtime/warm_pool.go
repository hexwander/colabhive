package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/colabhive/colabhive/internal/models"
)

const (
	defaultWarmPoolTTLMin      = 20
	minWarmPoolTTLMin          = 5
	maxWarmPoolTTLMin          = 120
	defaultManualWarmExtendMin = 30
	maxManualWarmPoolTTLMin    = 360 // Up to 6h total manual warm-pool protection from now
	queuedNonScarceHandoffTTL  = 90 * time.Second
)

var (
	warmPoolVRAMLimitMiB      int64 = 2048
	warmPoolVRAMInitialPolls        = 3
	warmPoolVRAMPostKillPolls       = 5
	warmPoolVRAMCheckInterval       = 600 * time.Millisecond
)

// ErrWarmPoolIneligible is returned when ReleaseToWarmPool is called on a session that cannot be
// safely held in the scarce Google Colab GPU warm pool (e.g. SSH nodes,
// non-flagship T4/L4/CPU sessions, or externally adopted browser runtimes).
var ErrWarmPoolIneligible = errors.New("runtime: session is not eligible for scarce Colab GPU warm pool")

// warmPoolNow returns the current UTC time (overridable in unit tests for deterministic TTL tests).
var warmPoolNow = func() time.Time { return time.Now().UTC() }

// isScarceWarmPoolGPU reports whether acc is a scarce flagship GPU tier eligible for warm-pool handoff.
func isScarceWarmPoolGPU(acc models.AcceleratorType) bool {
	switch acc {
	case models.AcceleratorG4, models.AcceleratorH100, models.AcceleratorA100:
		return true
	default:
		return false
	}
}

// isScarceColabWarmPoolEligible strictly limits warm-pool holding to ColabHive-managed Google Colab
// flagship GPUs (G4, H100, A100). Persistent SSH machines are NEVER parked in the Colab warm pool.
func isScarceColabWarmPoolEligible(sess *models.RuntimeSession, acc *models.Account) bool {
	if sess == nil || sess.AdoptedExternal {
		return false
	}
	if effectiveSessionProvider(sess, acc) != models.ProviderColab {
		return false
	}
	return isScarceWarmPoolGPU(sess.Accelerator)
}

// isColabGPUHandoffEligible reports whether a ColabHive-managed Google Colab GPU (including L4/T4)
// can be sanitized and handed straight to an already-waiting compatible grab-queue ticket instead
// of being destroyed into an upstream 503 storm.
func isColabGPUHandoffEligible(sess *models.RuntimeSession, acc *models.Account) bool {
	if sess == nil || sess.AdoptedExternal {
		return false
	}
	if effectiveSessionProvider(sess, acc) != models.ProviderColab {
		return false
	}
	return sess.Accelerator != "" && sess.Accelerator != models.AcceleratorCPU
}

func clampWarmPoolTTLMin(minVal int) int {
	if minVal <= 0 {
		return defaultWarmPoolTTLMin
	}
	if minVal < minWarmPoolTTLMin {
		return minWarmPoolTTLMin
	}
	if minVal > maxWarmPoolTTLMin {
		return maxWarmPoolTTLMin
	}
	return minVal
}

func clampWarmPoolTTL(ttl time.Duration, policyTTLMin int) time.Duration {
	if ttl <= 0 {
		return time.Duration(clampWarmPoolTTLMin(policyTTLMin)) * time.Minute
	}
	minDur := time.Duration(minWarmPoolTTLMin) * time.Minute
	maxDur := time.Duration(maxWarmPoolTTLMin) * time.Minute
	if ttl < minDur {
		return minDur
	}
	if ttl > maxDur {
		return maxDur
	}
	return ttl
}

func (e *Engine) warmPoolPolicy(ctx context.Context) (enabled bool, ttlMin int) {
	if e.rtr == nil {
		return false, defaultWarmPoolTTLMin
	}
	pol, err := e.rtr.GetPolicy(ctx)
	if err != nil || pol == nil {
		return false, defaultWarmPoolTTLMin
	}
	return pol.WarmPoolScarceGPUs, clampWarmPoolTTLMin(pol.WarmPoolTTLMin)
}

func (e *Engine) shouldParkInWarmPoolOnStop(ctx context.Context, sess *models.RuntimeSession, acc *models.Account) bool {
	if sess == nil || sess.WarmPoolHeld {
		return false
	}
	if sess.Status == models.SessionStopped || sess.Status == models.SessionLost || sess.Status == models.SessionZombieAlert {
		return false
	}
	if !isScarceColabWarmPoolEligible(sess, acc) {
		return false
	}
	if !hasSufficientWarmPoolLifetime(sess, acc, warmPoolNow()) {
		return false
	}
	enabled, _ := e.warmPoolPolicy(ctx)
	return enabled
}

// ReleaseToWarmPool parks a live scarce Google Colab GPU session (G4 / H100 / A100) into the
// zero-wait warm pool instead of calling Google UnassignRuntime. It restarts the Jupyter kernel
// (flushing Python RAM & GPU VRAM while preserving /content & /root/.cache/huggingface), unbinds
// sticky routing, sets WarmPoolHeld=true and WarmPoolUntil=now+clampedTTL (5..120m, default 20m),
// and keeps 15m keepalive active until claimed or expired.
//
// Strictly refuses SSH nodes, non-scarce GPUs, and external runtimes.
func (e *Engine) ReleaseToWarmPool(ctx context.Context, idOrName string, ttl time.Duration) (*models.RuntimeSession, error) {
	return e.releaseToWarmPoolInternal(ctx, idOrName, ttl, true, "")
}

func (e *Engine) releaseToWarmPoolInternal(ctx context.Context, idOrName string, ttl time.Duration, notifyGrabQueue bool, opID string) (*models.RuntimeSession, error) {
	return e.releaseToWarmPoolWithOptions(ctx, idOrName, ttl, notifyGrabQueue, opID, false)
}

func (e *Engine) releaseToWarmPoolWithOptions(ctx context.Context, idOrName string, ttl time.Duration, notifyGrabQueue bool, opID string, allowQueuedNonScarce bool) (*models.RuntimeSession, error) {
	target := strings.TrimSpace(idOrName)
	if target == "" {
		return nil, ErrSessionNotFound
	}
	sess, err := e.GetSession(ctx, target)
	if err != nil {
		return nil, err
	}
	if sess.Status == models.SessionStopped || sess.Status == models.SessionLost {
		return nil, fmt.Errorf("runtime: session %s is %s and cannot enter warm pool", sess.ID, sess.Status)
	}

	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	eligible := isScarceColabWarmPoolEligible(sess, acc)
	if !eligible && allowQueuedNonScarce {
		eligible = isColabGPUHandoffEligible(sess, acc)
	}
	if !eligible {
		return nil, fmt.Errorf("%w: session %s (provider=%s, gpu=%s)",
			ErrWarmPoolIneligible, sess.ID, effectiveSessionProvider(sess, acc), sess.Accelerator)
	}
	if !hasSufficientWarmPoolLifetime(sess, acc, warmPoolNow()) {
		return nil, fmt.Errorf("%w: session %s has less than %dh remaining before Google Colab hard runtime recycle ceiling",
			ErrWarmPoolIneligible, sess.ID, int(MinWarmPoolRemainingLifetime/time.Hour))
	}

	_, policyTTLMin := e.warmPoolPolicy(ctx)
	var effectiveTTL time.Duration
	if allowQueuedNonScarce && !isScarceWarmPoolGPU(sess.Accelerator) {
		if ttl > 0 && ttl <= queuedNonScarceHandoffTTL {
			effectiveTTL = ttl
		} else {
			effectiveTTL = queuedNonScarceHandoffTTL
		}
	} else {
		effectiveTTL = clampWarmPoolTTL(ttl, policyTTLMin)
	}
	ownDrain := opID == ""
	prevWarmHeld := sess.WarmPoolHeld
	prevWarmUntil := sess.WarmPoolUntil
	if ownDrain {
		opID, err = e.beginSessionDrain(ctx, sess, "", false, "", nil)
		if err != nil {
			return nil, err
		}
		defer e.endSessionDrain(sess.ID, opID)
	}
	if !e.ownsSessionDrain(sess.ID, opID) {
		return nil, models.ErrSessionCleanupPending
	}

	// Flush GPU VRAM & Python RAM while keeping /content and Hugging Face caches hot on disk.
	if err := e.cleanWarmPoolGPU(ctx, acc, sess); err != nil {
		if ownDrain {
			// Roll back our DRAINING transition back to IDLE so a transient kernel-restart error during
			// explicit ReleaseToWarmPool does NOT leave the scarce GPU stuck in DRAINING for the watchdog
			// to silently destroy via ForceDestroyIfDraining!
			rbCtx, rbCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = e.mutateSessionState(rbCtx, sess, false, func(cur *models.RuntimeSession) bool {
				if cur.Status != models.SessionDraining || !e.ownsSessionDrain(cur.ID, opID) {
					return false
				}
				cur.Status = models.SessionIdle
				cur.WarmPoolHeld = prevWarmHeld
				cur.WarmPoolUntil = prevWarmUntil
				cur.UpdatedAt = warmPoolNow()
				PopulateSessionLeaseState(cur, cur.UpdatedAt)
				return true
			})
			rbCancel()
		}
		return nil, fmt.Errorf("runtime: clean GPU before warm pool release for %s: %w", sess.ID, err)
	}

	if sess.StickyKey != "" && e.rtr != nil {
		e.unbindStickyForCaller(ctx, sess.StickyKey, sess.APIKeyID)
	}

	e.warmPoolMu.Lock()

	now := warmPoolNow()
	until := now.Add(effectiveTTL)
	step := models.ExecutionStep{
		ID:          models.NewPrefixedID("step_"),
		Label:       fmt.Sprintf("Parked %s in Warm Pool (TTL %dm · HF Cache Preserved)", sess.Accelerator, int(effectiveTTL/time.Minute)),
		Status:      "completed",
		DurationMs:  0,
		StartedAt:   now,
		CompletedAt: &now,
		Detail:      until.Format(time.RFC3339),
	}

	updated, saveErr := e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		if cur.Status != models.SessionDraining || !e.ownsSessionDrain(cur.ID, opID) {
			return false
		}
		cur.WarmPoolHeld = true
		cur.WarmPoolUntil = &until
		cur.LeaseID = ""
		cur.LeaseHolder = ""
		cur.LeaseTask = ""
		cur.LeaseAcquiredAt = nil
		cur.LeaseExpiresAt = nil
		cur.LeaseState = models.LeaseStateWarmAvailable
		cur.Status = models.SessionIdle
		cur.TerminationReason = ""
		cur.StatusMessage = fmt.Sprintf("Warm pool standby until %s (VRAM cleaned · HF cache preserved)", until.Format(time.RFC3339))
		cur.StickyKey = ""
		cur.ExperimentID = ""
		cur.ShardIndex = nil
		cur.Worker = nil
		cur.KeepaliveHealthy = true
		cur.LastKeepaliveAt = &now
		cur.Timeline = append(cur.Timeline, step)
		cur.UpdatedAt = now
		cur.UptimeSec = computeUptimeSec(cur)
		PopulateSessionLeaseState(cur, now)
		return true
	})
	e.warmPoolMu.Unlock()
	if saveErr != nil {
		return nil, saveErr
	}
	if updated.Status != models.SessionIdle || !updated.WarmPoolHeld {
		return nil, fmt.Errorf("runtime: session %s became %s before warm pool release", updated.ID, updated.Status)
	}

	e.publishEvent(models.WSEventSessionUpdated, updated)
	if notifyGrabQueue {
		if _, _, handed := e.handoffWarmSessionToGrabQueue(ctx, updated); handed {
			if fresh, fErr := e.GetSession(ctx, updated.ID); fErr == nil && fresh != nil {
				return fresh, nil
			}
		}
		e.notifyGrabQueueWarmPoolReady()
	}
	return updated, nil
}

// ExtendWarmPoolTTL atomically extends an active Warm Pool session's protection deadline by
// addTTL (additive on top of max(now, WarmPoolUntil), capped at 6h from now and within Google's
// estimated hard VM ceiling) WITHOUT restarting the kernel or clearing any exclusive reservation.
func (e *Engine) ExtendWarmPoolTTL(ctx context.Context, idOrName string, addTTL time.Duration) (*models.RuntimeSession, error) {
	target := strings.TrimSpace(idOrName)
	if target == "" {
		return nil, ErrSessionNotFound
	}
	sess, err := e.GetSession(ctx, target)
	if err != nil {
		return nil, err
	}
	if sess.Status == models.SessionStopped || sess.Status == models.SessionLost || sess.Status == models.SessionDraining || sess.Status == models.SessionZombieAlert {
		return nil, fmt.Errorf("runtime: session %s is %s and cannot extend warm pool protection", sess.ID, sess.Status)
	}
	if !sess.WarmPoolHeld {
		return nil, fmt.Errorf("%w: session %s is not currently held in warm pool", ErrWarmPoolIneligible, sess.ID)
	}
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	if sess.AdoptedExternal || effectiveSessionProvider(sess, acc) != models.ProviderColab {
		return nil, fmt.Errorf("%w: session %s cannot extend warm pool protection", ErrWarmPoolIneligible, sess.ID)
	}
	if addTTL <= 0 {
		addTTL = time.Duration(defaultManualWarmExtendMin) * time.Minute
	}
	maxTotal := time.Duration(maxManualWarmPoolTTLMin) * time.Minute
	if addTTL > maxTotal {
		addTTL = maxTotal
	}

	e.warmPoolMu.Lock()
	now := warmPoolNow()
	maxUntil := now.Add(maxTotal)
	if maxLifeSec := EstimateSessionMaxLifetimeSec(sess, acc); maxLifeSec > 0 && !sess.CreatedAt.IsZero() {
		hardEnd := sess.CreatedAt.Add(time.Duration(maxLifeSec) * time.Second)
		if hardEnd.After(now.Add(15*time.Minute)) && hardEnd.Before(maxUntil) {
			maxUntil = hardEnd
		}
	}

	var extendedOK bool
	var mutated bool
	updated, saveErr := e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		extendedOK = false
		mutated = false
		if !cur.WarmPoolHeld || cur.Status == models.SessionStopped || cur.Status == models.SessionLost || cur.Status == models.SessionDraining || cur.Status == models.SessionZombieAlert {
			return false
		}
		base := now
		if cur.WarmPoolUntil != nil && cur.WarmPoolUntil.After(base) {
			base = *cur.WarmPoolUntil
		}
		cand := base.Add(addTTL)
		if cand.After(maxUntil) {
			cand = maxUntil
		}
		if cur.WarmPoolUntil != nil && !cand.After(*cur.WarmPoolUntil) {
			extendedOK = true
			return false
		}
		newUntil := cand
		cur.WarmPoolUntil = &newUntil
		if strings.TrimSpace(cur.LeaseHolder) != "" && (cur.LeaseExpiresAt == nil || newUntil.After(*cur.LeaseExpiresAt)) {
			leaseExp := newUntil
			cur.LeaseExpiresAt = &leaseExp
		}
		addMin := int(math.Round(addTTL.Minutes()))
		cur.StatusMessage = fmt.Sprintf("Warm pool protection extended (+%dm) until %s", addMin, newUntil.Format(time.RFC3339))
		cur.Timeline = append(cur.Timeline, models.ExecutionStep{
			ID:          models.NewPrefixedID("step_"),
			Label:       fmt.Sprintf("Extended Warm Pool Protection (+%dm)", addMin),
			Status:      "completed",
			DurationMs:  0,
			StartedAt:   now,
			CompletedAt: &now,
			Detail:      newUntil.Format(time.RFC3339),
		})
		cur.UpdatedAt = now
		cur.UptimeSec = computeUptimeSec(cur)
		PopulateSessionLeaseState(cur, now)
		extendedOK = true
		mutated = true
		return true
	})
	e.warmPoolMu.Unlock()
	if saveErr != nil {
		return nil, saveErr
	}
	if !extendedOK || updated == nil {
		return nil, fmt.Errorf("%w: session %s is no longer held in warm pool", ErrWarmPoolIneligible, sess.ID)
	}
	if mutated {
		e.publishEvent(models.WSEventSessionUpdated, updated)
	}
	return updated, nil
}

// AdoptExternalSessionToManaged promotes an externally started browser Colab VM (`AdoptedExternal: true`)
// into a first-class ColabHive-managed session WITHOUT restarting its kernel or interrupting any active
// workload or Agent lease. Once adopted:
//   - Full 60s TFE + 3m silent Jupyter kernel keepalive applies automatically.
//   - Scarce GPUs (A100/G4/H100) gain Warm Pool protection, manual +30m/+1h extension, and 0ms handoff.
//   - If `holdWarmMin > 0` and the session is an idle, unleased scarce Colab GPU with sufficient lifetime,
//     it immediately enters Warm Pool protection for `holdWarmMin` minutes (capped at 360m) and hands off
//     in 0ms if a compatible grab-queue ticket is already waiting.
func (e *Engine) AdoptExternalSessionToManaged(ctx context.Context, idOrName string, holdWarmMin int) (*models.RuntimeSession, error) {
	target := strings.TrimSpace(idOrName)
	if target == "" {
		return nil, ErrSessionNotFound
	}
	sess, err := e.GetSession(ctx, target)
	if err != nil {
		return nil, err
	}
	if sess.Status == models.SessionStopped || sess.Status == models.SessionLost || sess.Status == models.SessionDraining || sess.Status == models.SessionZombieAlert {
		return nil, fmt.Errorf("%w: session %s is %s and cannot be adopted", ErrWarmPoolIneligible, sess.ID, sess.Status)
	}
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	if effectiveSessionProvider(sess, acc) != models.ProviderColab {
		return nil, fmt.Errorf("%w: session %s is not a Google Colab session", ErrWarmPoolIneligible, sess.ID)
	}
	if acc != nil && acc.IsContributor {
		return nil, fmt.Errorf("%w: contributor external sessions cannot be taken over into managed mode", ErrWarmPoolIneligible)
	}

	now := warmPoolNow()
	if holdWarmMin > maxManualWarmPoolTTLMin {
		holdWarmMin = maxManualWarmPoolTTLMin
	}
	var parkedWarmUnleased bool
	var adoptedOK bool

	e.warmPoolMu.Lock()
	updated, saveErr := e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		adoptedOK = false
		parkedWarmUnleased = false
		if cur.Status == models.SessionStopped || cur.Status == models.SessionLost || cur.Status == models.SessionDraining || cur.Status == models.SessionZombieAlert {
			return false
		}
		wasExternal := cur.AdoptedExternal
		cur.AdoptedExternal = false
		cur.KeepaliveHealthy = true
		cur.LastKeepaliveAt = &now

		// If caller requested Warm Pool protection and the GPU is currently idle & unleased,
		// activate Warm Pool standby immediately without restarting the kernel.
		if holdWarmMin > 0 &&
			cur.Status == models.SessionIdle &&
			strings.TrimSpace(cur.LeaseHolder) == "" &&
			isScarceColabWarmPoolEligible(cur, acc) &&
			hasSufficientWarmPoolLifetime(cur, acc, now) {
			until := now.Add(time.Duration(holdWarmMin) * time.Minute)
			if maxLifeSec := EstimateSessionMaxLifetimeSec(cur, acc); maxLifeSec > 0 && !cur.CreatedAt.IsZero() {
				hardEnd := cur.CreatedAt.Add(time.Duration(maxLifeSec) * time.Second)
				if hardEnd.After(now.Add(15*time.Minute)) && hardEnd.Before(until) {
					until = hardEnd
				}
			}
			cur.WarmPoolHeld = true
			cur.WarmPoolUntil = &until
			cur.LeaseState = models.LeaseStateWarmAvailable
			cur.StatusMessage = fmt.Sprintf("Adopted into ColabHive Warm Pool (auto keep-alive + extendable until %s)", until.Format(time.RFC3339))
			parkedWarmUnleased = true
		} else if wasExternal {
			cur.StatusMessage = "Adopted browser Colab VM into ColabHive management (auto keep-alive & warm-pool enabled)"
		}

		if wasExternal || parkedWarmUnleased {
			label := "Adopted Browser VM into ColabHive Management"
			if parkedWarmUnleased {
				label = fmt.Sprintf("Adopted Browser VM into Warm Pool (+%dm)", holdWarmMin)
			}
			cur.Timeline = append(cur.Timeline, models.ExecutionStep{
				ID:          models.NewPrefixedID("step_"),
				Label:       label,
				Status:      "completed",
				DurationMs:  0,
				StartedAt:   now,
				CompletedAt: &now,
				Detail:      cur.Endpoint,
			})
		}
		cur.UpdatedAt = now
		cur.UptimeSec = computeUptimeSec(cur)
		PopulateSessionLeaseState(cur, now)
		adoptedOK = true
		return true
	})
	e.warmPoolMu.Unlock()

	if saveErr != nil {
		return nil, saveErr
	}
	if !adoptedOK || updated == nil {
		return nil, fmt.Errorf("%w: session %s could not be adopted", ErrWarmPoolIneligible, sess.ID)
	}
	e.syncAccountSessionRollup(ctx, updated.AccountID, now)
	e.publishEvent(models.WSEventSessionUpdated, updated)

	if parkedWarmUnleased && !e.isShuttingDown() {
		if _, _, handed := e.handoffWarmSessionToGrabQueue(ctx, updated); handed {
			if fresh, gErr := e.GetSession(ctx, updated.ID); gErr == nil && fresh != nil {
				return fresh, nil
			}
		} else {
			e.notifyGrabQueueWarmPoolReady()
		}
	}
	return updated, nil
}

// reapExpiredWarmPoolSession atomically verifies under warmPoolMu that sessID is still held in the
// warm pool and expired before transitioning it to DRAINING and invoking ForceDestroySession.
// This prevents a TOCTOU race where the watchdog destroys a warm VM that a concurrent CreateSession
// just claimed.
func (e *Engine) reapExpiredWarmPoolSession(ctx context.Context, sessID string, now time.Time) bool {
	if e.st == nil || strings.TrimSpace(sessID) == "" {
		return false
	}
	e.warmPoolMu.Lock()
	sess, err := e.st.GetSession(ctx, sessID)
	if err != nil || sess == nil {
		e.warmPoolMu.Unlock()
		return false
	}
	shouldReap := false
	updated, mutErr := e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		shouldReap = false
		if !cur.WarmPoolHeld || cur.Status == models.SessionStopped || cur.Status == models.SessionLost {
			return false
		}
		if cur.WarmPoolUntil != nil && now.Before(*cur.WarmPoolUntil) {
			return false
		}
		cur.WarmPoolHeld = false
		cur.WarmPoolUntil = nil
		cur.Status = models.SessionDraining
		cur.TerminationReason = models.TerminationWarmPoolTTL
		cur.StatusMessage = "Warm pool TTL expired — releasing GPU"
		cur.UpdatedAt = now
		shouldReap = true
		return true
	})
	e.warmPoolMu.Unlock()

	if mutErr != nil || updated == nil || !shouldReap || updated.Status != models.SessionDraining {
		return false
	}
	_ = e.ForceDestroyIfDraining(ctx, sessID)
	return true
}

func (e *Engine) sweepStrayGPUProcesses(ctx context.Context, sess *models.RuntimeSession, extraPID int) error {
	pidInit := "set()"
	if extraPID > 1 {
		pidInit = fmt.Sprintf("{%d}", extraPID)
	}
	sanitizeCode := fmt.Sprintf(`import os, signal, subprocess, time
my_pid = os.getpid()
pids = %s
try:
    out = subprocess.check_output(["nvidia-smi", "--query-compute-apps=pid", "--format=csv,noheader"], text=True, timeout=4)
    for ln in out.splitlines():
        s = ln.strip()
        if s.isdigit():
            p = int(s)
            if p > 1 and p != my_pid:
                pids.add(p)
except Exception:
    pass
for sig in (signal.SIGTERM, signal.SIGKILL):
    for p in list(pids):
        if p > 1 and p != my_pid:
            try:
                os.kill(p, sig)
            except Exception:
                pass
    if sig == signal.SIGTERM and pids:
        time.sleep(0.4)
`, pidInit)
	killCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	result, killErr := e.executeOnSessionInternal(killCtx, sess, models.KernelExecRequest{
		SessionID:               sess.ID,
		Code:                    sanitizeCode,
		Silent:                  true,
		StoreHistory:            false,
		IdleTimeoutSec:          6,
		SuppressOutputBroadcast: true,
	}, sanitizeCode, "", sessionExecOptions{allowDraining: true})
	cancel()
	if killErr != nil {
		return killErr
	}
	if result == nil || result.Status == "error" {
		return fmt.Errorf("warm pool worker cleanup failed")
	}
	return nil
}

func (e *Engine) checkWarmPoolVRAMClean(
	ctx context.Context,
	httpClient *http.Client,
	proxyURL string,
	proxyTok string,
	attempts int,
) (clean bool, occupiedGPU string, occupiedMiB int64) {
	if attempts <= 0 {
		attempts = 1
	}
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 && warmPoolVRAMCheckInterval > 0 {
			timer := time.NewTimer(warmPoolVRAMCheckInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false, occupiedGPU, occupiedMiB
			case <-timer.C:
			}
		}
		resCtx, resCancel := context.WithTimeout(ctx, 3*time.Second)
		resTel, rErr := e.fetchVMResources(resCtx, httpClient, proxyURL, proxyTok)
		resCancel()
		if rErr != nil || resTel == nil {
			// Best-effort out-of-band check: treat unsupported/404 telemetry proxies as clean.
			return true, "", 0
		}
		occupiedGPU = ""
		occupiedMiB = 0
		for _, g := range resTel.GPUs {
			usedMiB := g.MemoryUsedBytes / (1024 * 1024)
			if usedMiB > warmPoolVRAMLimitMiB && usedMiB > occupiedMiB {
				occupiedGPU = g.Name
				occupiedMiB = usedMiB
			}
		}
		if occupiedMiB <= warmPoolVRAMLimitMiB {
			return true, "", 0
		}
	}
	return false, occupiedGPU, occupiedMiB
}

func (e *Engine) cleanWarmPoolGPU(ctx context.Context, acc *models.Account, sess *models.RuntimeSession) error {
	mem := e.getOrCreateMemState(sess.ID, sess.ProxyToken)
	if e.isDemoSession(acc, sess) {
		mem.mu.Lock()
		mem.execCount = 0
		mem.workerCmd = ""
		mem.mu.Unlock()
		return nil
	}

	// 1. If a tracked background worker PID was spawned, sweep it and any stray nvidia-smi compute
	// PIDs before restarting the Jupyter kernel.
	if sess.Worker != nil && sess.Worker.PID > 0 {
		if err := e.sweepStrayGPUProcesses(ctx, sess, sess.Worker.PID); err != nil {
			return err
		}
	}

	// 2. Restart Jupyter kernel over REST (flushes Python RAM & in-kernel CUDA context while
	// preserving /content and /root/.cache/huggingface without requiring a WebSocket connection).
	if sess.ProxyURL != "" && sess.KernelID != "" {
		proxyTok, httpClient, _, err := e.prepareSessionProxyClient(ctx, acc, sess, mem)
		if err != nil {
			return err
		}
		if err := e.postJupyterKernelAction(ctx, httpClient, sess.ProxyURL, proxyTok, sess.KernelID, "restart"); err != nil {
			return err
		}

		// 3. Poll out-of-band `/api/colab/resources` with a short grace window so the NVIDIA driver
		// can finish asynchronous VRAM reclamation (40-80 GB allocations take 1-2s to settle).
		clean, occGPU, occMiB := e.checkWarmPoolVRAMClean(ctx, httpClient, sess.ProxyURL, proxyTok, warmPoolVRAMInitialPolls)
		if !clean {
			// Detached background jobs (e.g., `nohup python ... &` launched via colab_exec when
			// sess.Worker is nil) survive Jupyter kernel restarts. Sweep stray nvidia-smi compute
			// PIDs on the freshly restarted idle kernel and re-poll VRAM before giving up!
			if sweepErr := e.sweepStrayGPUProcesses(ctx, sess, 0); sweepErr == nil {
				clean, occGPU, occMiB = e.checkWarmPoolVRAMClean(ctx, httpClient, sess.ProxyURL, proxyTok, warmPoolVRAMPostKillPolls)
			}
			if !clean {
				return fmt.Errorf("GPU %s VRAM remained occupied after kernel restart (%d MiB > %d MiB)", occGPU, occMiB, warmPoolVRAMLimitMiB)
			}
		}
	}

	mem.mu.Lock()
	mem.execCount = 0
	mem.workerCmd = ""
	mem.mu.Unlock()
	return nil
}

type warmProbeStatus int

const (
	warmProbeAlive warmProbeStatus = iota
	warmProbeGone
	warmProbeUnknown
)

func (e *Engine) verifyWarmPoolSessionAlive(ctx context.Context, acc *models.Account, sess *models.RuntimeSession) bool {
	return e.probeWarmPoolSessionStatus(ctx, acc, sess) == warmProbeAlive
}

// probeWarmPoolSessionStatus distinguishes confirmed upstream deletion (404/410 -> warmProbeGone)
// from transient timeouts/5xx/proxy/auth errors (warmProbeUnknown) so transient glitches briefly
// quarantine a parked GPU instead of falsely marking it LOST and leaking an adopted VM (R05).
func (e *Engine) probeWarmPoolSessionStatus(ctx context.Context, acc *models.Account, sess *models.RuntimeSession) warmProbeStatus {
	if sess == nil || sess.Status != models.SessionIdle {
		return warmProbeGone
	}
	if e.isDemoSession(acc, sess) {
		return warmProbeAlive
	}
	if sess.ProxyURL == "" {
		if sess.KeepaliveHealthy {
			return warmProbeAlive
		}
		return warmProbeUnknown
	}

	mem := e.getOrCreateMemState(sess.ID, sess.ProxyToken)
	probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	proxyTok, httpClient, _, err := e.prepareSessionProxyClient(probeCtx, acc, sess, mem)
	if err != nil {
		return warmProbeUnknown
	}

	targetURL := strings.TrimRight(sess.ProxyURL, "/") + "/api/kernels"
	if sess.KernelID != "" {
		targetURL += "/" + sess.KernelID
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return warmProbeUnknown
	}
	setProxyHeaders(req, proxyTok)
	resp, err := httpClient.Do(req)
	if err != nil {
		return warmProbeUnknown
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return warmProbeAlive
	}
	// Fallback to /api/kernels list if single-kernel GET isn't implemented on a minimal proxy.
	if sess.KernelID != "" && resp.StatusCode == http.StatusNotFound {
		listReq, lErr := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(sess.ProxyURL, "/")+"/api/kernels", nil)
		if lErr == nil {
			setProxyHeaders(listReq, proxyTok)
			if lResp, dErr := httpClient.Do(listReq); dErr == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(lResp.Body, 64<<10))
				_ = lResp.Body.Close()
				if lResp.StatusCode >= 200 && lResp.StatusCode < 300 {
					return warmProbeAlive
				}
				if lResp.StatusCode == http.StatusNotFound || lResp.StatusCode == http.StatusGone {
					return warmProbeGone
				}
				return warmProbeUnknown
			}
			return warmProbeUnknown
		}
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return warmProbeGone
	}
	return warmProbeUnknown
}

type accountScheduleChecker interface {
	CanScheduleAccount(acc *models.Account, requested models.AcceleratorType) (bool, string)
}

// safePoolCanScheduleAccount invokes pool.CanScheduleAccount while safely recovering from
// nil-interface panics on partial test mocks that embed models.AccountPoolService without overriding it.
func safePoolCanScheduleAccount(pool models.AccountPoolService, acc *models.Account, requested models.AcceleratorType) (allowed bool, called bool) {
	sc, ok := pool.(accountScheduleChecker)
	if !ok || sc == nil {
		return true, false
	}
	defer func() {
		if r := recover(); r != nil {
			allowed = true
			called = false
		}
	}()
	okSched, _ := sc.CanScheduleAccount(acc, requested)
	return okSched, true
}

func warmPoolEffectiveAPIKeyDailyUsed(key *models.AgentAPIKey, now time.Time) float64 {
	if key == nil {
		return 0
	}
	today := now.UTC().Format("2006-01-02")
	if key.DailyUsageDate != "" && key.DailyUsageDate != today {
		return 0
	}
	return key.UsedCUToday
}

func warmPoolEffectiveDailyDonated(g models.ContributorGuardrails, now time.Time) float64 {
	today := now.UTC().Format("2006-01-02")
	if g.DailyUsageDate != "" && g.DailyUsageDate != today {
		return 0
	}
	return g.DonatedCUUsedToday
}

func warmPoolWithinScheduleWindow(win *models.ScheduleWindow, utcNow time.Time) bool {
	if win == nil || !win.Enabled {
		return true
	}
	loc := time.UTC
	if tz := strings.TrimSpace(win.Timezone); tz != "" {
		if loaded, err := time.LoadLocation(tz); err == nil {
			loc = loaded
		}
	}
	local := utcNow.In(loc)
	parseHHMM := func(raw string) (int, bool) {
		parts := strings.Split(strings.TrimSpace(raw), ":")
		if len(parts) != 2 {
			return 0, false
		}
		hh, err1 := strconv.Atoi(parts[0])
		mm, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
			return 0, false
		}
		return hh*60 + mm, true
	}
	startMin, okStart := parseHHMM(win.StartHour)
	endMin, okEnd := parseHHMM(win.EndHour)
	if !okStart || !okEnd {
		return true
	}
	curMin := local.Hour()*60 + local.Minute()
	dayAllowed := func(wd time.Weekday) bool {
		if len(win.DaysOfWeek) == 0 {
			return true
		}
		for _, d := range win.DaysOfWeek {
			if d == int(wd) {
				return true
			}
		}
		return false
	}
	if startMin == endMin {
		return dayAllowed(local.Weekday())
	}
	if startMin < endMin {
		return dayAllowed(local.Weekday()) && curMin >= startMin && curMin < endMin
	}
	if curMin >= startMin {
		return dayAllowed(local.Weekday())
	}
	if curMin < endMin {
		prevDay := (local.Weekday() + 6) % 7
		return dayAllowed(prevDay)
	}
	return false
}

func intersectWarmPoolGroups(reqGroups, keyGroups []string) []string {
	if len(keyGroups) == 0 {
		return append([]string(nil), reqGroups...)
	}
	if len(reqGroups) == 0 {
		return append([]string(nil), keyGroups...)
	}
	var out []string
	for _, rg := range reqGroups {
		rt := strings.TrimSpace(rg)
		if rt == "" {
			continue
		}
		for _, kg := range keyGroups {
			if strings.EqualFold(rt, strings.TrimSpace(kg)) {
				out = append(out, rt)
				break
			}
		}
	}
	return out
}

func (e *Engine) warmPoolMatchesAccountConstraints(
	acc *models.Account,
	sess *models.RuntimeSession,
	req models.SessionAllocRequest,
	effectiveAllowedGroups []string,
	now time.Time,
) bool {
	if acc == nil || !acc.Enabled {
		return false
	}
	// Do not hand off VMs belonging to revoked, auth-expired, quarantined, proxy-broken, or paused accounts.
	switch acc.Health {
	case models.HealthRevokedByUser,
		models.HealthAuthExpired,
		models.HealthQuarantinedDenylist,
		models.HealthProxyError,
		models.HealthPausedManual,
		models.HealthPausedCapReached,
		models.HealthPausedScheduleWindow:
		return false
	}

	// Enforce contributor & account guardrails (paused, expiry, schedule window, allowed GPUs, CU floors/caps).
	g := acc.Guardrails
	if g.Paused {
		return false
	}
	if g.ExpiresAt != nil && !now.Before(*g.ExpiresAt) {
		return false
	}
	if g.ScheduleWindow != nil && g.ScheduleWindow.Enabled && !warmPoolWithinScheduleWindow(g.ScheduleWindow, now) {
		return false
	}
	if len(g.AllowedGPUs) > 0 && !containsAcceleratorRuntime(g.AllowedGPUs, sess.Accelerator) {
		return false
	}
	if acc.IsContributor && !g.AllowPaidCUBurn {
		return false
	}
	if g.MaxDonatedCUTotal > 0 && g.DonatedCUUsedTotal >= g.MaxDonatedCUTotal {
		return false
	}
	if g.MaxDonatedCUDaily > 0 && warmPoolEffectiveDailyDonated(g, now) >= g.MaxDonatedCUDaily {
		return false
	}
	if g.MinReserveCU > 0 {
		burnRate := sess.BurnRateCUHr
		if burnRate <= 0 {
			if spec, ok := models.GetHardwareSpec(sess.Accelerator); ok {
				burnRate = spec.DefaultBurnRateCUHr
			}
		}
		minRunway := math.Max(2.0, burnRate*0.25)
		if acc.PaidCUBalance-g.MinReserveCU < minRunway {
			return false
		}
	}

	// If pool implements CanScheduleAccount, also consult it with ActiveAssignments decremented by 1
	// (since reusing this already-allocated warm VM consumes zero additional concurrent slots).
	if e.pool != nil {
		adjAcc := *acc
		if adjAcc.ActiveAssignments > 0 {
			adjAcc.ActiveAssignments--
		}
		if adjAcc.Health == models.HealthMaxConcurrency {
			adjAcc.Health = models.HealthActiveWorking
			adjAcc.CooldownUntil = nil
		}
		if allowed, called := safePoolCanScheduleAccount(e.pool, &adjAcc, sess.Accelerator); called && !allowed {
			return false
		}
	}

	for _, ex := range req.ExcludedAccountIDs {
		if strings.TrimSpace(ex) == acc.ID {
			return false
		}
	}
	pairKey := acc.ID + ":" + string(sess.Accelerator)
	for _, exPair := range req.ExcludedAccountTiers {
		if strings.TrimSpace(exPair) == pairKey {
			return false
		}
	}

	if sel := strings.TrimSpace(req.AccountSelector); sel != "" {
		lowSel := strings.ToLower(sel)
		matched := false
		switch {
		case strings.HasPrefix(lowSel, "id:"):
			matched = acc.ID == strings.TrimSpace(sel[3:])
		case strings.HasPrefix(lowSel, "tag:"):
			wantTag := strings.TrimSpace(sel[4:])
			for _, t := range acc.Tags {
				if strings.EqualFold(strings.TrimSpace(t), wantTag) {
					matched = true
					break
				}
			}
		case strings.HasPrefix(lowSel, "group:"):
			wantGrp := strings.TrimSpace(sel[6:])
			for _, grp := range acc.Groups {
				if strings.EqualFold(strings.TrimSpace(grp), wantGrp) {
					matched = true
					break
				}
			}
		case strings.HasPrefix(lowSel, "provider:"):
			wantProv := models.NormalizeProviderType(strings.TrimSpace(sel[9:]))
			matched = acc.EffectiveProvider() == wantProv
		default:
			matched = acc.ID == sel || strings.EqualFold(acc.Email, sel) || strings.EqualFold(acc.Alias, sel)
		}
		if !matched {
			return false
		}
	}

	if len(effectiveAllowedGroups) > 0 {
		allowed := false
		for _, wantGrp := range effectiveAllowedGroups {
			wg := strings.TrimSpace(wantGrp)
			if wg == "" {
				continue
			}
			for _, grp := range acc.Groups {
				if strings.EqualFold(strings.TrimSpace(grp), wg) {
					allowed = true
					break
				}
			}
			if allowed {
				break
			}
		}
		if !allowed {
			return false
		}
	}

	return true
}

func (e *Engine) isAccountDraining(accountID string) bool {
	if accountID == "" {
		return false
	}
	e.inFlightMu.Lock()
	defer e.inFlightMu.Unlock()
	return e.drainingAccs != nil && e.drainingAccs[accountID] > 0
}

// tryClaimWarmPoolSession performs a zero-wait cross-session lease handoff for scarce Colab GPUs
// (G4, H100, A100) BEFORE hitting Google's /tun/m/assign endpoint. Strictly enforces tenant
// isolation (sess.APIKeyID == req.APIKeyID), scoped AgentAPIKey permissions/budgets, contributor
// guardrails, provider/tier/account constraints, unexpired TTL, and live VM health verification.
type routerPendingCounter interface {
	PendingCountForAPIKey(keyID string) int
}

// sessionEffectiveVRAMGB estimates a session's per-GPU VRAM in GiB from live hardware telemetry
// when available, falling back to Google Colab's verified machine-shape/endpoint mapping
// (A100 HIGH_RAM / `-hm-` = 80 GB vs A100 STANDARD / `-s-` = 40 GB) and catalog specs.
func sessionEffectiveVRAMGB(sess *models.RuntimeSession) int {
	if sess == nil {
		return 0
	}
	if sess.Resources != nil && len(sess.Resources.GPUs) > 0 && sess.Resources.GPUs[0].MemoryTotalBytes > 0 {
		return int(math.Round(float64(sess.Resources.GPUs[0].MemoryTotalBytes) / (1024 * 1024 * 1024)))
	}
	if sess.Accelerator == models.AcceleratorA100 {
		ep := strings.ToLower(strings.TrimSpace(sess.Endpoint))
		if sess.Shape == models.ShapeHighRAM || strings.Contains(ep, "-hm-") {
			return 80
		}
		if sess.Shape == models.ShapeStandard || strings.Contains(ep, "-s-") {
			return 40
		}
		return 40
	}
	if spec, ok := models.GetHardwareSpec(sess.Accelerator); ok && spec.VRAMGB > 0 {
		return spec.VRAMGB
	}
	return 0
}

// warmSessionSatisfiesMinVRAM reports whether sess meets an explicit minVRAMGB floor.
// When minVRAMGB <= 0, any warm GPU of the matching accelerator tier is eligible.
func warmSessionSatisfiesMinVRAM(sess *models.RuntimeSession, minVRAMGB int) bool {
	if minVRAMGB <= 0 {
		return true
	}
	return sessionEffectiveVRAMGB(sess) >= minVRAMGB
}

func warmSessionMatchesRequestedShape(sess *models.RuntimeSession, highMem bool) bool {
	if sess == nil {
		return false
	}
	if highMem {
		return sess.Shape == models.ShapeHighRAM || strings.Contains(strings.ToLower(sess.Endpoint), "-hm-")
	}
	return sess.Shape == models.ShapeStandard || strings.Contains(strings.ToLower(sess.Endpoint), "-s-")
}

func (e *Engine) tryClaimWarmPoolSession(
	ctx context.Context,
	req models.SessionAllocRequest,
	requestedAcc models.AcceleratorType,
	sessName string,
) (*models.RuntimeSession, bool, error) {
	return e.tryClaimWarmPoolSessionInternal(ctx, req, requestedAcc, sessName, "")
}

func (e *Engine) tryClaimSpecificWarmPoolSession(
	ctx context.Context,
	req models.SessionAllocRequest,
	requestedAcc models.AcceleratorType,
	sessName string,
	targetSessionID string,
) (*models.RuntimeSession, bool, error) {
	return e.tryClaimWarmPoolSessionInternal(ctx, req, requestedAcc, sessName, strings.TrimSpace(targetSessionID))
}

func (e *Engine) tryClaimWarmPoolSessionInternal(
	ctx context.Context,
	req models.SessionAllocRequest,
	requestedAcc models.AcceleratorType,
	sessName string,
	targetSessionID string,
) (*models.RuntimeSession, bool, error) {
	if e.st == nil || (!isScarceWarmPoolGPU(requestedAcc) && !req.FromGrabQueue && targetSessionID == "") {
		return nil, false, nil
	}
	// Shared-pool producer grabs intentionally acquire a brand-new GPU for the public warm pool
	// and must never re-claim an existing warm-pool card (unless claiming a specific bonus VM).
	if req.SkipWarmPool && targetSessionID == "" {
		return nil, false, nil
	}
	// If caller explicitly targeted a non-Colab provider or multi-GPU slice, skip Colab warm pool.
	if rawProv := strings.TrimSpace(string(req.Provider)); rawProv != "" && models.NormalizeProviderType(rawProv) != models.ProviderColab {
		return nil, false, nil
	}
	if req.GPUCount > 1 || len(req.GPUIndices) > 0 {
		return nil, false, nil
	}
	// Fair queue protection (No Line-Jumping): snapshot active consumer grab-queue matchers
	// BEFORE acquiring warmPoolMu so synchronous create_runtime yields any open warm-pool card
	// that a queued ticket can actually claim (matching account selector AND min_vram_gb), without
	// deadlocking when queued tickets are pinned to other accounts or require >=80GB VRAM!
	var waitingGrabMatchers []activeGrabMatcher
	if !req.FromGrabQueue {
		waitingGrabMatchers = e.activeConsumerGrabMatchers(requestedAcc, strings.TrimSpace(req.APIKeyID))
	}

	e.warmPoolMu.Lock()
	if e.warmClaiming == nil {
		e.warmClaiming = make(map[string]bool)
	}
	if e.warmQuarantine == nil {
		e.warmQuarantine = make(map[string]time.Time)
	}

	sessions, err := e.st.ListSessions(ctx)
	if err != nil {
		e.warmPoolMu.Unlock()
		return nil, false, fmt.Errorf("runtime: list sessions for warm pool admission: %w", err)
	}
	if len(sessions) == 0 {
		e.warmPoolMu.Unlock()
		return nil, false, nil
	}

	now := warmPoolNow()
	wantKeyID := strings.TrimSpace(req.APIKeyID)
	effectiveAllowedGroups := append([]string(nil), req.AllowedGroups...)

	// Validate scoped AgentAPIKey status, CU budgets, allowed GPUs/groups, and VM concurrency caps
	// (including router in-flight pending allocations) BEFORE allowing warm-pool handoff (R11).
	if wantKeyID != "" {
		key, keyErr := e.st.GetAPIKey(ctx, wantKeyID)
		if keyErr != nil || key == nil {
			e.warmPoolMu.Unlock()
			return nil, false, nil
		}
		if !key.Enabled {
			e.warmPoolMu.Unlock()
			return nil, false, fmt.Errorf("runtime: API key %q is disabled", key.ID)
		}
		if key.ExpiresAt != nil && !now.Before(*key.ExpiresAt) {
			e.warmPoolMu.Unlock()
			return nil, false, fmt.Errorf("runtime: API key %q has expired", key.ID)
		}
		if key.MaxBudgetCUTotal > 0 && key.UsedCUTotal >= key.MaxBudgetCUTotal {
			e.warmPoolMu.Unlock()
			return nil, false, fmt.Errorf("runtime: API key %q total CU budget exceeded (%.2f/%.2f)", key.ID, key.UsedCUTotal, key.MaxBudgetCUTotal)
		}
		if key.MaxBudgetCUDaily > 0 {
			usedToday := warmPoolEffectiveAPIKeyDailyUsed(key, now)
			if usedToday >= key.MaxBudgetCUDaily {
				e.warmPoolMu.Unlock()
				return nil, false, fmt.Errorf("runtime: API key %q daily CU budget exceeded (%.2f/%.2f)", key.ID, usedToday, key.MaxBudgetCUDaily)
			}
		}
		if len(key.AllowedGPUs) > 0 && !containsAcceleratorRuntime(key.AllowedGPUs, requestedAcc) {
			e.warmPoolMu.Unlock()
			if req.AutoFallback {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("runtime: requested accelerator %s is not permitted by API key %q", requestedAcc, key.ID)
		}
		if len(key.AllowedGroups) > 0 {
			effectiveAllowedGroups = intersectWarmPoolGroups(effectiveAllowedGroups, key.AllowedGroups)
			if len(effectiveAllowedGroups) == 0 {
				e.warmPoolMu.Unlock()
				return nil, false, fmt.Errorf("runtime: requested groups %v are not permitted by API key %q", req.AllowedGroups, key.ID)
			}
		}
		if key.MaxConcurrentVMs > 0 {
			activeNonWarm := 0
			for _, s := range sessions {
				if s == nil || s.WarmPoolHeld || s.Status == models.SessionStopped || s.Status == models.SessionLost {
					continue
				}
				if strings.TrimSpace(s.APIKeyID) == wantKeyID {
					activeNonWarm++
				}
			}
			pendingForKey := 0
			if pc, ok := e.rtr.(routerPendingCounter); ok && pc != nil {
				pendingForKey = pc.PendingCountForAPIKey(wantKeyID)
			}
			if activeNonWarm+pendingForKey >= key.MaxConcurrentVMs {
				e.warmPoolMu.Unlock()
				return nil, false, fmt.Errorf("runtime: API key %q has reached max concurrent VMs (%d/%d)", key.ID, activeNonWarm+pendingForKey, key.MaxConcurrentVMs)
			}
		}
	}

	type warmCandidate struct {
		sess *models.RuntimeSession
		acc  *models.Account
	}
	var candidates []warmCandidate

	for _, sess := range sessions {
		if sess == nil || !sess.WarmPoolHeld || sess.AdoptedExternal {
			continue
		}
		if targetSessionID != "" && sess.ID != targetSessionID {
			continue
		}
		if e.warmClaiming[sess.ID] {
			continue
		}
		if qUntil, quarantined := e.warmQuarantine[sess.ID]; quarantined && now.Before(qUntil) {
			continue
		}
		if sess.Status != models.SessionIdle {
			continue
		}
		if sess.Accelerator != requestedAcc {
			continue
		}
		if !warmSessionSatisfiesMinVRAM(sess, req.MinVRAMGB) {
			continue
		}
		// STRICT TENANT ISOLATION: never cross-hand a warm VM between different API keys!
		if strings.TrimSpace(sess.APIKeyID) != wantKeyID {
			continue
		}
		// Exclusive reservation check:
		//   1. A background grab-queue ticket (`FromGrabQueue == true`) is asking for a DISTINCT
		//      new GPU — it may ONLY claim an UNRESERVED warm-pool VM (or one whose reservation
		//      lease has already expired). It MUST NEVER re-claim an actively reserved warm VM,
		//      even when `LeaseHolder` matches (e.g. multiple `workbench-ui` or same-agent tickets),
		//      otherwise subsequent tickets cannibalize the same single GPU and falsely report
		//      "grab succeeded" with zero new GPU instances!
		//   2. A normal non-grab caller (`FromGrabQueue == false`, e.g. `create_runtime`) claiming
		//      its own grab-reserved VM may still match by `LeaseHolder`.
		hasActiveReservation := (strings.TrimSpace(sess.LeaseHolder) != "" || strings.TrimSpace(sess.LeaseID) != "") &&
			(sess.LeaseExpiresAt == nil || now.Before(*sess.LeaseExpiresAt))
		if hasActiveReservation {
			if req.FromGrabQueue {
				continue
			}
			holder := strings.TrimSpace(sess.LeaseHolder)
			callerHolder := DeriveLeaseHolder(req.LeaseHolder, req.CallerName, req.StickyKey)
			if holder == "" || (!LeaseHolderMatches(holder, callerHolder) && !stickyHolderMatchesKey(callerHolder, sess.StickyKey)) {
				continue
			}
		}
		if sess.WarmPoolUntil == nil || !now.Before(*sess.WarmPoolUntil) {
			continue
		}
		acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
		if !hasActiveReservation && len(waitingGrabMatchers) > 0 {
			compatibleTicketWaiting := false
			for _, m := range waitingGrabMatchers {
				if accountMatchesGrabSelector(acc, m.selector) && warmSessionSatisfiesMinVRAM(sess, m.minVRAMGB) {
					compatibleTicketWaiting = true
					break
				}
			}
			if compatibleTicketWaiting {
				continue
			}
		}
		if effectiveSessionProvider(sess, acc) != models.ProviderColab {
			continue
		}
		if !hasSufficientWarmPoolLifetime(sess, acc, now) {
			continue
		}
		if e.isAccountDraining(sess.AccountID) {
			continue
		}
		if !e.warmPoolMatchesAccountConstraints(acc, sess, req, effectiveAllowedGroups, now) {
			continue
		}
		candidates = append(candidates, warmCandidate{sess: sess, acc: acc})
	}

	if len(candidates) == 0 {
		e.warmPoolMu.Unlock()
		return nil, false, nil
	}

	// Prefer warm sessions matching requested shape (e.g. A100-80GB HIGH_RAM when high_mem=true,
	// or A100-40GB STANDARD when high_mem=false), then freshest keepalive / longest remaining TTL.
	sort.Slice(candidates, func(i, j int) bool {
		mI := warmSessionMatchesRequestedShape(candidates[i].sess, req.HighMem)
		mJ := warmSessionMatchesRequestedShape(candidates[j].sess, req.HighMem)
		if mI != mJ {
			return mI
		}
		if !candidates[i].sess.WarmPoolUntil.Equal(*candidates[j].sess.WarmPoolUntil) {
			return candidates[i].sess.WarmPoolUntil.After(*candidates[j].sess.WarmPoolUntil)
		}
		return candidates[i].sess.ID < candidates[j].sess.ID
	})
	e.warmPoolMu.Unlock()

	for _, cand := range candidates {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}

		// Reserve short-lived claim generation under warmPoolMu, then release warmPoolMu during
		// the network probe so unrelated GPU claims & TTL reaps never block on a slow proxy (R20).
		e.warmPoolMu.Lock()
		if e.warmClaiming[cand.sess.ID] {
			e.warmPoolMu.Unlock()
			continue
		}
		if qUntil, quarantined := e.warmQuarantine[cand.sess.ID]; quarantined && warmPoolNow().Before(qUntil) {
			e.warmPoolMu.Unlock()
			continue
		}
		e.warmClaiming[cand.sess.ID] = true
		e.warmPoolMu.Unlock()

		expectedLeaseID, expectedHolder := cand.sess.LeaseID, cand.sess.LeaseHolder
		callerHolder := DeriveLeaseHolder(req.LeaseHolder, req.CallerName, req.StickyKey)
		stillClaimable := func(cur *models.RuntimeSession) bool {
			if !cur.WarmPoolHeld || cur.Status != models.SessionIdle || cur.LeaseID != expectedLeaseID || cur.LeaseHolder != expectedHolder {
				return false
			}
			activeRes := (strings.TrimSpace(cur.LeaseHolder) != "" || strings.TrimSpace(cur.LeaseID) != "") &&
				(cur.LeaseExpiresAt == nil || warmPoolNow().Before(*cur.LeaseExpiresAt))
			if !activeRes {
				return true
			}
			if req.FromGrabQueue {
				return false
			}
			return strings.TrimSpace(cur.LeaseHolder) != "" && (LeaseHolderMatches(cur.LeaseHolder, callerHolder) || stickyHolderMatchesKey(callerHolder, cur.StickyKey))
		}
		probeStatus := e.probeWarmPoolSessionStatus(ctx, cand.acc, cand.sess)
		probeNow := warmPoolNow()

		if probeStatus == warmProbeUnknown {
			// Transient proxy 5xx / timeout: quarantine briefly without marking LOST (R05)!
			e.warmPoolMu.Lock()
			delete(e.warmClaiming, cand.sess.ID)
			e.warmQuarantine[cand.sess.ID] = probeNow.Add(30 * time.Second)
			e.warmPoolMu.Unlock()
			continue
		}

		if probeStatus == warmProbeGone {
			// Confirmed gone (404/410) upstream; classify reclaim reason & mark LOST.
			reason, msg := ClassifyUpstreamReclaim(cand.sess, cand.acc, probeNow)
			e.warmPoolMu.Lock()
			removed := false
			evicted, evictErr := e.mutateSessionState(ctx, cand.sess, false, func(cur *models.RuntimeSession) bool {
				removed = false
				if !stillClaimable(cur) {
					return false
				}
				cur.WarmPoolHeld = false
				cur.WarmPoolUntil = nil
				cur.Status = models.SessionLost
				cur.KeepaliveHealthy = false
				cur.TerminationReason = reason
				cur.StatusMessage = msg
				cur.StoppedAt = &probeNow
				cur.UpdatedAt = probeNow
				removed = true
				return true
			})
			delete(e.warmClaiming, cand.sess.ID)
			delete(e.warmQuarantine, cand.sess.ID)
			e.warmPoolMu.Unlock()

			if evictErr != nil || !removed {
				continue
			}
			e.deleteMemState(cand.sess.ID)
			if evicted != nil {
				e.publishEvent(models.WSEventSessionUpdated, evicted)
			} else {
				e.publishEvent(models.WSEventSessionUpdated, cand.sess)
			}
			continue
		}

		e.warmPoolMu.Lock()
		claimedOK := false
		claimed, saveErr := e.mutateSessionState(ctx, cand.sess, false, func(cur *models.RuntimeSession) bool {
			claimedOK = false
			if !stillClaimable(cur) || e.isAccountDraining(cur.AccountID) {
				return false
			}
			if strings.TrimSpace(cur.APIKeyID) != wantKeyID {
				return false
			}
			if cur.WarmPoolUntil == nil || !probeNow.Before(*cur.WarmPoolUntil) {
				return false
			}
			cur.WarmPoolHeld = false
			cur.WarmPoolUntil = nil
			cur.WarmPoolReusedCount++
			cur.Name = sessName
			cur.RequestedAccelerator = requestedAcc
			cur.FallbackApplied = false
			cur.ExperimentID = req.ExperimentID
			cur.ShardIndex = req.ShardIndex
			cur.StickyKey = req.StickyKey
			if holder := DeriveLeaseHolder(req.LeaseHolder, req.CallerName, req.StickyKey); holder != "" {
				setNewSessionLease(cur, holder, req.LeaseTask, serviceAwareLeaseTTL(holder, time.Duration(req.LeaseTTLMin)*time.Minute), probeNow)
			} else {
				cur.LeaseID, cur.LeaseHolder, cur.LeaseTask = "", "", ""
				cur.LeaseAcquiredAt, cur.LeaseExpiresAt = nil, nil
			}
			cur.Status = models.SessionIdle
			PopulateSessionLeaseState(cur, probeNow)
			cur.StatusMessage = fmt.Sprintf("Warm pool instant handoff (#%d · 0ms)", cur.WarmPoolReusedCount)
			cur.KeepaliveHealthy = true
			cur.LastKeepaliveAt = &probeNow
			cur.LastExecutionAt = &probeNow
			cur.UpdatedAt = probeNow
			cur.UptimeSec = computeUptimeSec(cur)
			cur.Timeline = append(cur.Timeline, models.ExecutionStep{
				ID:          models.NewPrefixedID("step_"),
				Label:       fmt.Sprintf("Instant Warm Pool Handoff %s (#%d · 0ms)", cur.Accelerator, cur.WarmPoolReusedCount),
				Status:      "completed",
				DurationMs:  0,
				StartedAt:   probeNow,
				CompletedAt: &probeNow,
				Detail:      cur.Endpoint,
			})
			claimedOK = true
			return true
		})
		delete(e.warmClaiming, cand.sess.ID)
		delete(e.warmQuarantine, cand.sess.ID)
		e.warmPoolMu.Unlock()

		if saveErr != nil || !claimedOK {
			continue
		}

		// Execute sticky bind, progress callback, and event publish strictly OUTSIDE warmPoolMu (R20).
		if req.StickyKey != "" && e.rtr != nil && cand.acc != nil {
			proxySummary := ""
			if cand.acc.Proxy != nil {
				proxySummary = cand.acc.Proxy.URL
			}
			_ = e.rtr.BindStickySession(ctx, models.RouteBinding{
				StickyKey:    req.StickyKey,
				ClientName:   firstNonEmpty(req.CallerName, "agent"),
				APIKeyID:     req.APIKeyID,
				Strategy:     req.Strategy,
				SessionID:    claimed.ID,
				SessionName:  claimed.Name,
				KernelID:     claimed.KernelID,
				AccountID:    cand.acc.ID,
				AccountEmail: cand.acc.Email,
				ProxySummary: proxySummary,
				Accelerator:  claimed.Accelerator,
			})
		}

		if req.OnProgress != nil {
			req.OnProgress(
				fmt.Sprintf("Instant 0ms warm pool handoff (%s · reuse #%d)", claimed.Accelerator, claimed.WarmPoolReusedCount),
				fmt.Sprintf("命中稀缺显卡热池，0ms 极速接管 %s（第 %d 次复用）", claimed.Accelerator, claimed.WarmPoolReusedCount),
			)
		}

		e.publishEvent(models.WSEventSessionUpdated, claimed)
		return claimed, true, nil
	}

	return nil, false, nil
}
