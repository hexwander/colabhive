package runtime

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

const (
	// Google Colab documented hard runtime duration ceilings ("at most", not SLAs):
	// Free / Pay-As-You-Go / Pro: up to 12 hours; Pro+ / AI Ultra background execution: up to 24 hours.
	ColabStandardMaxLifetime   = 12 * time.Hour
	ColabBackgroundMaxLifetime = 24 * time.Hour

	// MinWarmPoolRemainingLifetime prevents parking or handing off a Colab flagship GPU
	// that is already within 2 hours of Google's hard recycle ceiling.
	MinWarmPoolRemainingLifetime = 2 * time.Hour

	// Lifetime warning thresholds surfaced to MCP agents and desktop UI.
	LifetimeExpiringSoonRemaining = 2 * time.Hour
	LifetimeCriticalRemaining     = 45 * time.Minute

	// IdleReclaimThreshold is the conservative idle/low-GPU window used when attributing
	// an unexpected upstream VM disappearance to idle timeout vs capacity preemption.
	IdleReclaimThreshold = 40 * time.Minute

	// HardLifetimeReapGrace is the safety margin past Google Colab's hard 12h/24h VM ceiling
	// (14h / 26h total wall-clock age) after which Google has 100% guaranteed recycled the VM,
	// allowing stuck DRAINING or un-syncable AUTH_EXPIRED/REVOKED sessions to archive cleanly.
	HardLifetimeReapGrace = 2 * time.Hour
)

// EstimateSessionMaxLifetimeSec returns the expected hard VM lifetime ceiling in seconds
// for a session based on its compute provider and Google Colab subscription tier.
// Returns 0 when the provider has no fixed Google-style wall-clock recycle ceiling
// (e.g. persistent SSH GPU machines without a rental expiry date).
func EstimateSessionMaxLifetimeSec(sess *models.RuntimeSession, acc *models.Account) int64 {
	if sess == nil {
		return 0
	}
	prov := effectiveSessionProvider(sess, acc)
	switch prov {
	case models.ProviderColab, "":
		if acc != nil {
			switch acc.SubscriptionTier {
			case models.TierProPlus, models.TierAIUltra:
				return int64(ColabBackgroundMaxLifetime / time.Second)
			}
		}
		return int64(ColabStandardMaxLifetime / time.Second)
	case models.ProviderSSH:
		if acc != nil && acc.Guardrails.ExpiresAt != nil && !sess.CreatedAt.IsZero() {
			dur := acc.Guardrails.ExpiresAt.Sub(sess.CreatedAt)
			if dur > 0 {
				return int64(dur / time.Second)
			}
			return 1
		}
		return 0
	default:
		// Non-Colab runtimes do not impose Google Colab's 12h/24h hard recycle cap.
		return 0
	}
}

// PopulateSessionLifetime refreshes UptimeSec, IdleSec, MaxLifetimeSec, RemainingLifetimeSec,
// and LifetimeStage on sess using current wall-clock time `now`.
func PopulateSessionLifetime(sess *models.RuntimeSession, acc *models.Account, now time.Time) {
	if sess == nil {
		return
	}
	if now.IsZero() {
		now = warmPoolNow()
	}

	refEnd := now
	if sess.StoppedAt != nil && (sess.Status == models.SessionStopped || sess.Status == models.SessionLost) {
		refEnd = *sess.StoppedAt
	}
	if !sess.CreatedAt.IsZero() {
		up := int64(refEnd.Sub(sess.CreatedAt).Seconds())
		if up < 0 {
			up = 0
		}
		sess.UptimeSec = up
	}

	lastAct := sess.CreatedAt
	if sess.LastExecutionAt != nil && !sess.LastExecutionAt.IsZero() && sess.LastExecutionAt.After(lastAct) {
		lastAct = *sess.LastExecutionAt
	}
	if !lastAct.IsZero() {
		idle := int64(refEnd.Sub(lastAct).Seconds())
		if idle < 0 {
			idle = 0
		}
		sess.IdleSec = idle
	}

	maxSec := EstimateSessionMaxLifetimeSec(sess, acc)
	sess.MaxLifetimeSec = maxSec
	if maxSec > 0 {
		rem := maxSec - sess.UptimeSec
		if rem < 0 {
			rem = 0
		}
		sess.RemainingLifetimeSec = rem

		if sess.Status == models.SessionStopped || sess.Status == models.SessionLost {
			if sess.LifetimeStage == "" {
				sess.LifetimeStage = computeLifetimeStage(sess.UptimeSec, maxSec, rem)
			}
		} else {
			sess.LifetimeStage = computeLifetimeStage(sess.UptimeSec, maxSec, rem)
		}
	} else {
		sess.RemainingLifetimeSec = 0
		if sess.LifetimeStage == "" || (sess.Status != models.SessionStopped && sess.Status != models.SessionLost) {
			sess.LifetimeStage = models.LifetimeStageHealthy
		}
	}
	PopulateSessionLeaseState(sess, now)
}

func computeLifetimeStage(uptimeSec, maxSec, remSec int64) models.LifetimeStage {
	if maxSec <= 0 {
		return models.LifetimeStageHealthy
	}
	usedRatio := float64(uptimeSec) / float64(maxSec)
	if remSec <= int64(LifetimeCriticalRemaining/time.Second) || usedRatio >= 0.90 {
		return models.LifetimeStageCritical
	}
	if remSec <= int64(LifetimeExpiringSoonRemaining/time.Second) || usedRatio >= 0.75 {
		return models.LifetimeStageExpiringSoon
	}
	return models.LifetimeStageHealthy
}

// hasSufficientWarmPoolLifetime reports whether a scarce Colab session still has enough
// estimated time before Google's 12h/24h hard recycle ceiling (>= 2 hours) to safely park
// in the warm pool or hand off to a new workload.
func hasSufficientWarmPoolLifetime(sess *models.RuntimeSession, acc *models.Account, now time.Time) bool {
	if sess == nil {
		return false
	}
	cp := *sess
	PopulateSessionLifetime(&cp, acc, now)
	if cp.MaxLifetimeSec <= 0 {
		return true
	}
	return cp.RemainingLifetimeSec >= int64(MinWarmPoolRemainingLifetime/time.Second)
}

// isColabSessionPastHardLifetime reports whether a Google Colab session has exceeded Google's
// hard wall-clock runtime ceiling (12h Standard/Pro or 24h Pro+/Ultra) by at least
// HardLifetimeReapGrace (2h), guaranteeing Google has already recycled the VM upstream.
// Persistent SSH hosts without an explicit rental expiry always return false.
func isColabSessionPastHardLifetime(sess *models.RuntimeSession, acc *models.Account, now time.Time) bool {
	if sess == nil || sess.CreatedAt.IsZero() {
		return false
	}
	if effectiveSessionProvider(sess, acc) != models.ProviderColab {
		return false
	}
	maxSec := EstimateSessionMaxLifetimeSec(sess, acc)
	if maxSec <= 0 {
		return false
	}
	hardEnd := sess.CreatedAt.Add(time.Duration(maxSec)*time.Second + HardLifetimeReapGrace)
	return now.After(hardEnd)
}

func isAccountUnsyncableForColab(acc *models.Account) bool {
	if acc == nil || !acc.Enabled {
		return true
	}
	return acc.Health == models.HealthAuthExpired || acc.Health == models.HealthRevokedByUser
}

// ClassifyUpstreamReclaim attributes why an active session disappeared from Google's
// `/tun/m/assignments` (or failed upstream liveness while parked).
func ClassifyUpstreamReclaim(sess *models.RuntimeSession, acc *models.Account, now time.Time) (models.TerminationReason, string) {
	if sess == nil {
		return models.TerminationUpstreamPreempted, "VM preempted or recycled upstream"
	}
	cp := *sess
	PopulateSessionLifetime(&cp, acc, now)

	if cp.MaxLifetimeSec > 0 && float64(cp.UptimeSec) >= 0.88*float64(cp.MaxLifetimeSec) {
		limitH := cp.MaxLifetimeSec / 3600
		return models.TerminationMaxLifetimeReached, fmt.Sprintf(
			"VM reached Google Colab ~%dh max runtime lifetime (ran %.1fh) and was recycled upstream",
			limitH, float64(cp.UptimeSec)/3600.0,
		)
	}

	gpuLow := true
	if sess.Resources != nil && len(sess.Resources.GPUs) > 0 {
		gpuLow = false
		allLow := true
		for _, g := range sess.Resources.GPUs {
			if g.GPUUtilization > 0.03 {
				allLow = false
				break
			}
		}
		gpuLow = allLow
	}
	workerIdle := sess.Worker == nil || !sess.Worker.Alive
	if cp.IdleSec >= int64(IdleReclaimThreshold/time.Second) && gpuLow && workerIdle {
		return models.TerminationIdleTimeoutReclaimed, fmt.Sprintf(
			"VM reclaimed upstream by Google after %dm idle / low GPU activity",
			cp.IdleSec/60,
		)
	}

	if cp.UptimeSec > 0 {
		return models.TerminationUpstreamPreempted, fmt.Sprintf(
			"VM preempted or recycled upstream by Google capacity scheduler after %.1fh",
			float64(cp.UptimeSec)/3600.0,
		)
	}
	return models.TerminationUpstreamPreempted, "VM preempted or recycled upstream by Google capacity scheduler"
}

func (e *Engine) enrichSessionLifetime(ctx context.Context, sess *models.RuntimeSession) {
	if sess == nil {
		return
	}
	var acc *models.Account
	if strings.TrimSpace(sess.AccountID) != "" {
		acc = e.lookupAccountBestEffort(ctx, sess.AccountID)
	}
	PopulateSessionLifetime(sess, acc, warmPoolNow())
}

// DeleteExperiment removes a finished/failed historical experiment record from the store.
// Refuses to delete an experiment while it is still provisioning or has running shards so live GPUs are never orphaned (R18).
func (e *Engine) DeleteExperiment(ctx context.Context, id string) error {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return fmt.Errorf("experiment id is required")
	}
	if e.st == nil {
		return fmt.Errorf("store unavailable")
	}
	e.expMu.Lock()
	defer e.expMu.Unlock()

	exp, err := e.st.GetExperiment(ctx, cleanID)
	if err != nil {
		return err
	}
	if exp != nil {
		if exp.Status == models.ExperimentProvisioning {
			return fmt.Errorf("cannot delete experiment %q while shards are still provisioning; wait or teardown first", cleanID)
		}
		if exp.RunningShards > 0 || exp.Status == models.ExperimentRunning {
			return fmt.Errorf("cannot delete experiment %q while %d shard(s) are still running; teardown first", cleanID, exp.RunningShards)
		}
		for _, sh := range exp.Shards {
			if sh.Status == "PROVISIONING" || sh.Status == "RUNNING" {
				return fmt.Errorf("cannot delete experiment %q while shard %d is %s; teardown first", cleanID, sh.ShardID, sh.Status)
			}
		}
	}
	return e.st.DeleteExperiment(ctx, cleanID)
}
