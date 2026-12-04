package pool

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/proxy"
)

const (
	proxyConsecutiveFailThreshold = 2
	proxyFailStreakWindow         = 10 * time.Minute
)

type proxyFailRecord struct {
	count      int
	lastFailAt time.Time
}

// ReportProxySuccess clears any accumulated runtime failure streak for proxyID so transient
// one-off network hiccups never trip auto-failover.
func (s *Service) ReportProxySuccess(proxyID string) {
	pid := strings.TrimSpace(proxyID)
	if pid == "" {
		return
	}
	s.proxyFailMu.Lock()
	delete(s.proxyFails, pid)
	s.proxyFailMu.Unlock()
}

// ReportProxyFailure tracks consecutive runtime transport/proxy failures for failedProxyID on accountID.
// Once consecutive failures reach `proxyConsecutiveFailThreshold` (2 within 10m):
//  1. Marks `failedProxyID` as `Healthy = false` in SQLite with the failure reason.
//  2. Automatically rebinds `accountID` (and any other Colab account sharing that same dead proxy)
//     to the lowest-load (preferring completely idle, then lowest-latency) healthy backup proxy.
//  3. Restores the switched account's health to `HEALTHY` (clearing cooldown so the grab queue
//     immediately retries on the new backup proxy) and broadcasts `WSEventProxyFailover` so the UI
//     surfaces a live toast alert.
//  4. If NO healthy backup proxy remains, marks the account `PROXY_ERROR` (5m cooldown) and still
//     broadcasts `WSEventProxyFailover` (`Switched: false`) to alert the user.
//
// IMPORTANT: Must NOT be called while holding `s.accountMutex(accountID)`.
func (s *Service) ReportProxyFailure(
	ctx context.Context,
	accountID string,
	failedProxyID string,
	reason string,
) *models.ProxyFailoverEvent {
	if s.st == nil {
		return nil
	}
	accID := strings.TrimSpace(accountID)
	pid := strings.TrimSpace(failedProxyID)
	if accID == "" {
		return nil
	}

	acc, err := s.st.GetAccount(ctx, accID)
	if err != nil || acc == nil || acc.EffectiveProvider() != models.ProviderColab {
		return nil
	}
	if pid == "" {
		pid = strings.TrimSpace(acc.ProxyID)
	}
	if pid == "" || strings.TrimSpace(acc.ProxyID) != pid {
		// Account is Direct or already switched to a different proxy by a concurrent goroutine.
		return nil
	}

	now := s.now()
	s.proxyFailMu.Lock()
	if s.proxyFails == nil {
		s.proxyFails = make(map[string]proxyFailRecord)
	}
	rec := s.proxyFails[pid]
	if rec.lastFailAt.IsZero() || now.Sub(rec.lastFailAt) > proxyFailStreakWindow {
		rec = proxyFailRecord{count: 1, lastFailAt: now}
	} else {
		rec.count++
		rec.lastFailAt = now
	}
	s.proxyFails[pid] = rec
	streak := rec.count
	if streak < proxyConsecutiveFailThreshold {
		s.proxyFailMu.Unlock()
		return nil
	}
	// Reset streak immediately so concurrent failures on the same proxy don't spam duplicate events.
	delete(s.proxyFails, pid)
	s.proxyFailMu.Unlock()

	cleanReason := strings.TrimSpace(reason)
	if len(cleanReason) > 220 {
		cleanReason = cleanReason[:217] + "..."
	}

	// 1. Mark the dead proxy unhealthy in SQLite.
	failedProxy, _ := s.st.GetProxy(ctx, pid)
	failedName := pid
	failedMasked := ""
	if failedProxy != nil {
		if strings.TrimSpace(failedProxy.Name) != "" {
			failedName = failedProxy.Name
		}
		failedMasked = firstNonEmptyStr(failedProxy.MaskedURL, proxy.MaskProxyURL(failedProxy.URL))
		updatedProxy := *failedProxy
		updatedProxy.Healthy = false
		updatedProxy.LastCheckedAt = &now
		updatedProxy.LastError = fmt.Sprintf("Auto-disabled after %d consecutive runtime failures: %s", streak, cleanReason)
		_ = s.st.SaveProxy(ctx, &updatedProxy)
	}

	// 2. Collect all Colab accounts & healthy spare proxies.
	allProxies, _ := s.st.ListProxies(ctx)
	allAccounts, _ := s.st.ListAccounts(ctx)

	healthySpares := make([]*models.ProxyConfig, 0, len(allProxies))
	for _, p := range allProxies {
		if p == nil || p.ID == pid || !p.Healthy {
			continue
		}
		healthySpares = append(healthySpares, p)
	}

	// Count current bindings per healthy spare proxy so idle spares (bound == 0) are ALWAYS chosen first.
	boundCount := make(map[string]int, len(healthySpares))
	affectedAccs := make([]*models.Account, 0, 2)
	for _, a := range allAccounts {
		if a == nil || a.EffectiveProvider() != models.ProviderColab {
			continue
		}
		ap := strings.TrimSpace(a.ProxyID)
		if ap == pid {
			affectedAccs = append(affectedAccs, a)
		} else if ap != "" {
			boundCount[ap]++
		}
	}
	if len(affectedAccs) == 0 {
		affectedAccs = append(affectedAccs, acc)
	}
	// Ensure the triggering account is processed first so we return its exact failover event.
	sort.SliceStable(affectedAccs, func(i, j int) bool {
		return affectedAccs[i].ID == accID && affectedAccs[j].ID != accID
	})

	pickBestSpare := func() *models.ProxyConfig {
		if len(healthySpares) == 0 {
			return nil
		}
		var best *models.ProxyConfig
		bestLoad := int(^uint(0) >> 1)
		bestLat := int64(1<<62 - 1)
		for _, cand := range healthySpares {
			ld := boundCount[cand.ID]
			lat := cand.LatencyMs
			if lat <= 0 {
				lat = 999999
			}
			if best == nil || ld < bestLoad || (ld == bestLoad && lat < bestLat) || (ld == bestLoad && lat == bestLat && cand.ID < best.ID) {
				best = cand
				bestLoad = ld
				bestLat = lat
			}
		}
		return best
	}

	var primaryEvent *models.ProxyFailoverEvent
	for _, target := range affectedAccs {
		mu := s.accountMutex(target.ID)
		mu.Lock()
		fresh, gErr := s.st.GetAccount(ctx, target.ID)
		if gErr != nil || fresh == nil || strings.TrimSpace(fresh.ProxyID) != pid {
			mu.Unlock()
			continue
		}

		chosen := pickBestSpare()
		ev := &models.ProxyFailoverEvent{
			AccountID:         fresh.ID,
			AccountEmail:      fresh.Email,
			FailedProxyID:     pid,
			FailedProxyName:   failedName,
			FailedProxyMasked: failedMasked,
			ConsecutiveFails:  streak,
			Reason:            cleanReason,
			Timestamp:         now,
		}

		if chosen != nil {
			boundCount[chosen.ID]++
			fresh.ProxyID = chosen.ID
			if fresh.Health == models.HealthProxyError || fresh.Health == models.HealthCooldownRateLimit {
				fresh.Health = models.HealthHealthy
			}
			fresh.CooldownUntil = nil
			fresh.HealthReason = fmt.Sprintf("Auto-switched proxy %s -> %s (%s)", failedName, chosen.Name, chosen.Region)
			fresh.UpdatedAt = now
			if sErr := s.st.SaveAccount(ctx, fresh); sErr == nil {
				// Reload hydrated account so WSEventAccountUpdated carries the new proxy view.
				if hydrated, hErr := s.st.GetAccount(ctx, fresh.ID); hErr == nil && hydrated != nil {
					fresh = hydrated
				}
				ev.Switched = true
				ev.NewProxyID = chosen.ID
				ev.NewProxyName = chosen.Name
				ev.NewProxyRegion = chosen.Region
				ev.NewProxyMasked = firstNonEmptyStr(chosen.MaskedURL, proxy.MaskProxyURL(chosen.URL))
			}
		} else {
			until := now.Add(5 * time.Minute)
			fresh.Health = models.HealthProxyError
			fresh.CooldownUntil = &until
			fresh.HealthReason = fmt.Sprintf("Proxy %s failed (%d×) and no healthy backup proxy available: %s", failedName, streak, cleanReason)
			fresh.UpdatedAt = now
			_ = s.st.SaveAccount(ctx, fresh)
		}
		mu.Unlock()

		s.publish(models.WSEventAccountUpdated, fresh)
		s.publish(models.WSEventProxyFailover, ev)
		if target.ID == accID || primaryEvent == nil {
			primaryEvent = ev
		}
	}
	return primaryEvent
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
