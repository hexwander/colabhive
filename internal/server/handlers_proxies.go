package server

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/proxy"
)

type proxyImportRequest struct {
	RawText    string `json:"raw_text"`
	Protocol   string `json:"protocol,omitempty"`    // "http" (default, Webshare) | "socks5" | "https"
	NamePrefix string `json:"name_prefix,omitempty"` // e.g. "Webshare"
	AutoTest   bool   `json:"auto_test,omitempty"`
}

type proxyImportResponse struct {
	ImportedCount    int                   `json:"imported_count"`
	DuplicateCount   int                   `json:"duplicate_count"`
	InvalidCount     int                   `json:"invalid_count"`
	InvalidLines     []string              `json:"invalid_lines,omitempty"`
	HealthyCount     int                   `json:"healthy_count"`
	UnreachableCount int                   `json:"unreachable_count"`
	Proxies          []*models.ProxyConfig `json:"proxies"`
}

type proxyTestAllRequest struct {
	IDs []string `json:"ids,omitempty"`
}

type proxyTestAllResponse struct {
	Total            int                        `json:"total"`
	HealthyCount     int                        `json:"healthy_count"`
	UnreachableCount int                        `json:"unreachable_count"`
	Results          []*models.ProxyProbeResult `json:"results"`
	Proxies          []*models.ProxyConfig      `json:"proxies"`
}

type proxyAutoAssignRequest struct {
	Mode              string `json:"mode,omitempty"`               // "healthy_only" (default) | "all"
	OverwriteExisting bool   `json:"overwrite_existing,omitempty"` // true = rebalance all Colab accounts evenly
	ClearAll          bool   `json:"clear_all,omitempty"`          // true = unbind all Colab accounts back to Direct
}

type proxyAutoAssignResponse struct {
	AssignedCount  int                   `json:"assigned_count"`
	SkippedCount   int                   `json:"skipped_count"`
	ClearedCount   int                   `json:"cleared_count"`
	HealthyProxies int                   `json:"healthy_proxies"`
	Regions        []string              `json:"regions,omitempty"`
	Proxies        []*models.ProxyConfig `json:"proxies"`
}

func (s *Server) listProxiesInternal(ctx context.Context) ([]*models.ProxyConfig, error) {
	if s.pool != nil {
		return s.pool.ListProxies(ctx)
	}
	if s.st != nil {
		return s.st.ListProxies(ctx)
	}
	return []*models.ProxyConfig{}, nil
}

func (s *Server) saveProxyInternal(ctx context.Context, cfg *models.ProxyConfig) (*models.ProxyConfig, error) {
	if s.pool != nil {
		return s.pool.SaveProxy(ctx, cfg)
	}
	if cfg.ID == "" {
		cfg.ID = models.NewPrefixedID("prx_")
	}
	if cfg.CreatedAt.IsZero() {
		cfg.CreatedAt = time.Now().UTC()
	}
	if proto, _, err := proxy.ParseProtocol(cfg.URL); err == nil {
		cfg.Protocol = proto
	}
	cfg.MaskedURL = proxy.MaskProxyURL(cfg.URL)
	if cfg.LastCheckedAt == nil {
		cfg.Healthy = true
	}
	if s.st != nil {
		if err := s.st.SaveProxy(ctx, cfg); err != nil {
			return nil, err
		}
		if loaded, err := s.st.GetProxy(ctx, cfg.ID); err == nil && loaded != nil {
			return loaded, nil
		}
	}
	return cfg, nil
}

func (s *Server) probeAndPersistProxy(ctx context.Context, cfg *models.ProxyConfig) *models.ProxyProbeResult {
	if cfg == nil {
		return &models.ProxyProbeResult{Healthy: false, Error: "proxy not found", CheckedAt: time.Now().UTC()}
	}
	var (
		res *models.ProxyProbeResult
		err error
	)
	if s.pool != nil {
		res, err = s.pool.TestProxy(ctx, cfg.URL)
	} else {
		res, err = proxy.ProbeProxy(ctx, cfg.URL)
	}
	now := time.Now().UTC()
	if res == nil {
		res = &models.ProxyProbeResult{
			Healthy:   false,
			CheckedAt: now,
		}
	}
	if err != nil && res.Error == "" {
		res.Error = err.Error()
		res.Healthy = false
	}
	res.ProxyID = cfg.ID

	updated := *cfg
	updated.Healthy = res.Healthy
	updated.LatencyMs = res.LatencyMs
	if res.ExitIP != "" {
		updated.ExitIP = res.ExitIP
	}
	if res.Region != "" {
		updated.Region = res.Region
		// Enrich generic auto-generated names like "Webshare #1" with detected country code ("Webshare · US #1")
		if idx := strings.LastIndex(updated.Name, " #"); idx > 0 && !strings.Contains(updated.Name[:idx], "·") {
			cc := strings.TrimSpace(strings.Split(res.Region, "·")[0])
			if len(cc) >= 2 && len(cc) <= 4 {
				updated.Name = updated.Name[:idx] + " · " + cc + updated.Name[idx:]
			}
		}
	}
	checkedAt := res.CheckedAt
	if checkedAt.IsZero() {
		checkedAt = now
	}
	updated.LastCheckedAt = &checkedAt
	updated.LastError = res.Error
	_, _ = s.saveProxyInternal(ctx, &updated)
	return res
}

func (s *Server) probeProxiesConcurrent(ctx context.Context, targets []*models.ProxyConfig) []*models.ProxyProbeResult {
	if len(targets) == 0 {
		return []*models.ProxyProbeResult{}
	}
	results := make([]*models.ProxyProbeResult, len(targets))
	const maxWorkers = 8
	sem := make(chan struct{}, maxWorkers)
	var wg sync.WaitGroup
	for i, p := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, cfg *models.ProxyConfig) {
			defer wg.Done()
			defer func() { <-sem }()
			probeCtx, cancel := context.WithTimeout(ctx, 16*time.Second)
			defer cancel()
			results[idx] = s.probeAndPersistProxy(probeCtx, cfg)
		}(i, p)
	}
	wg.Wait()
	return results
}

func (s *Server) handleImportProxies(w http.ResponseWriter, r *http.Request) {
	var req proxyImportRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.RawText) == "" {
		writeJSONError(w, http.StatusBadRequest, "raw_text is required")
		return
	}
	defaultProto := strings.ToLower(strings.TrimSpace(req.Protocol))
	if defaultProto == "" {
		defaultProto = "socks5"
	}
	prefix := strings.TrimSpace(req.NamePrefix)
	if prefix == "" {
		prefix = "Proxy"
	}

	existing, err := s.listProxiesInternal(r.Context())
	if err != nil {
		writeJSONError(w, mapServiceErrorStatus(err), err.Error())
		return
	}
	seenHostPort := make(map[string]bool, len(existing)+32)
	for _, p := range existing {
		if p != nil {
			seenHostPort[proxy.HostPortKey(p.URL)] = true
		}
	}

	lines := strings.Split(strings.ReplaceAll(req.RawText, "\r\n", "\n"), "\n")
	if len(lines) > 500 {
		writeJSONError(w, http.StatusBadRequest, "maximum 500 proxy lines per import batch")
		return
	}

	imported := make([]*models.ProxyConfig, 0, len(lines))
	invalidLines := make([]string, 0)
	duplicateCount := 0
	seq := len(existing)

	for idx, rawLine := range lines {
		trimmed := strings.TrimSpace(strings.TrimPrefix(rawLine, "\uFEFF"))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
			continue
		}
		canonURL, hpKey, pErr := proxy.ParseProxyLine(trimmed, defaultProto)
		if pErr != nil || canonURL == "" {
			if len(invalidLines) < 20 {
				invalidLines = append(invalidLines, fmt.Sprintf("line %d: %v", idx+1, pErr))
			}
			continue
		}
		if seenHostPort[hpKey] {
			duplicateCount++
			continue
		}
		seenHostPort[hpKey] = true
		seq++
		saved, sErr := s.saveProxyInternal(r.Context(), &models.ProxyConfig{
			Name: fmt.Sprintf("%s #%d", prefix, seq),
			URL:  canonURL,
		})
		if sErr != nil {
			if len(invalidLines) < 20 {
				invalidLines = append(invalidLines, fmt.Sprintf("line %d: %v", idx+1, sErr))
			}
			continue
		}
		imported = append(imported, saved)
	}

	healthyCount := 0
	unreachableCount := 0
	if req.AutoTest && len(imported) > 0 {
		probeRes := s.probeProxiesConcurrent(r.Context(), imported)
		for _, pr := range probeRes {
			if pr != nil && pr.Healthy {
				healthyCount++
			} else {
				unreachableCount++
			}
		}
	}

	finalList, _ := s.listProxiesInternal(r.Context())
	if finalList == nil {
		finalList = []*models.ProxyConfig{}
	}
	writeJSON(w, http.StatusOK, proxyImportResponse{
		ImportedCount:    len(imported),
		DuplicateCount:   duplicateCount,
		InvalidCount:     len(invalidLines),
		InvalidLines:     invalidLines,
		HealthyCount:     healthyCount,
		UnreachableCount: unreachableCount,
		Proxies:          finalList,
	})
}

func (s *Server) handleTestAllProxies(w http.ResponseWriter, r *http.Request) {
	var req proxyTestAllRequest
	if r.ContentLength > 0 {
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	all, err := s.listProxiesInternal(r.Context())
	if err != nil {
		writeJSONError(w, mapServiceErrorStatus(err), err.Error())
		return
	}
	idFilter := make(map[string]bool, len(req.IDs))
	for _, id := range req.IDs {
		if t := strings.TrimSpace(id); t != "" {
			idFilter[t] = true
		}
	}
	targets := make([]*models.ProxyConfig, 0, len(all))
	for _, p := range all {
		if p == nil {
			continue
		}
		if len(idFilter) > 0 && !idFilter[p.ID] {
			continue
		}
		targets = append(targets, p)
	}

	results := s.probeProxiesConcurrent(r.Context(), targets)
	healthyCount := 0
	unreachableCount := 0
	for _, res := range results {
		if res != nil && res.Healthy {
			healthyCount++
		} else {
			unreachableCount++
		}
	}
	finalList, _ := s.listProxiesInternal(r.Context())
	if finalList == nil {
		finalList = []*models.ProxyConfig{}
	}
	writeJSON(w, http.StatusOK, proxyTestAllResponse{
		Total:            len(targets),
		HealthyCount:     healthyCount,
		UnreachableCount: unreachableCount,
		Results:          results,
		Proxies:          finalList,
	})
}

func (s *Server) handleDeleteUnhealthyProxies(w http.ResponseWriter, r *http.Request) {
	all, err := s.listProxiesInternal(r.Context())
	if err != nil {
		writeJSONError(w, mapServiceErrorStatus(err), err.Error())
		return
	}
	deleted := 0
	for _, p := range all {
		if p == nil || p.Healthy || p.LastCheckedAt == nil {
			continue
		}
		var dErr error
		if s.pool != nil {
			dErr = s.pool.DeleteProxy(r.Context(), p.ID)
		} else if s.st != nil {
			dErr = s.st.DeleteProxy(r.Context(), p.ID)
		}
		if dErr == nil {
			deleted++
		}
	}
	finalList, _ := s.listProxiesInternal(r.Context())
	if finalList == nil {
		finalList = []*models.ProxyConfig{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted_count": deleted,
		"proxies":       finalList,
	})
}

// interleaveProxiesByRegion orders proxies round-robin across detected country/region buckets
// (fastest latency first inside each region) so auto-assignment gives the account pool maximum
// geographic diversity across Google Colab edge POPs.
func interleaveProxiesByRegion(list []*models.ProxyConfig) ([]*models.ProxyConfig, []string) {
	if len(list) == 0 {
		return nil, nil
	}
	cp := append([]*models.ProxyConfig(nil), list...)
	sort.Slice(cp, func(i, j int) bool {
		li, lj := cp[i].LatencyMs, cp[j].LatencyMs
		if li <= 0 {
			li = 999999
		}
		if lj <= 0 {
			lj = 999999
		}
		if li != lj {
			return li < lj
		}
		return cp[i].ID < cp[j].ID
	})

	buckets := make(map[string][]*models.ProxyConfig)
	regionOrder := make([]string, 0, 8)
	for _, p := range cp {
		rk := strings.TrimSpace(strings.Split(p.Region, "·")[0])
		if rk == "" {
			rk = "UNKNOWN"
		}
		if _, ok := buckets[rk]; !ok {
			regionOrder = append(regionOrder, rk)
		}
		buckets[rk] = append(buckets[rk], p)
	}

	out := make([]*models.ProxyConfig, 0, len(cp))
	for len(out) < len(cp) {
		progressed := false
		for _, rk := range regionOrder {
			b := buckets[rk]
			if len(b) == 0 {
				continue
			}
			out = append(out, b[0])
			buckets[rk] = b[1:]
			progressed = true
		}
		if !progressed {
			break
		}
	}
	cleanRegions := make([]string, 0, len(regionOrder))
	for _, rk := range regionOrder {
		if rk != "UNKNOWN" {
			cleanRegions = append(cleanRegions, rk)
		}
	}
	return out, cleanRegions
}

func (s *Server) handleAutoAssignProxies(w http.ResponseWriter, r *http.Request) {
	var req proxyAutoAssignRequest
	if r.ContentLength > 0 {
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	var (
		accounts []*models.Account
		err      error
	)
	if s.pool != nil {
		accounts, err = s.pool.ListAccounts(r.Context())
	} else if s.st != nil {
		accounts, err = s.st.ListAccounts(r.Context())
	}
	if err != nil {
		writeJSONError(w, mapServiceErrorStatus(err), err.Error())
		return
	}

	saveAccProxy := func(acc *models.Account, proxyID string) error {
		if acc.ProxyID == proxyID {
			return nil
		}
		if s.pool != nil {
			pid := proxyID
			_, uErr := s.pool.UpdateAccount(r.Context(), acc.ID, models.AccountPatch{
				ProxyID: &pid,
			})
			return uErr
		}
		if s.st != nil {
			acc.ProxyID = proxyID
			acc.UpdatedAt = time.Now().UTC()
			if sErr := s.st.SaveAccount(r.Context(), acc); sErr != nil {
				return sErr
			}
			if s.hub != nil {
				s.hub.Publish(models.WSEvent{
					Type:      models.WSEventAccountUpdated,
					Timestamp: time.Now().UTC(),
					Payload:   acc,
				})
			}
		}
		return nil
	}

	if req.ClearAll {
		cleared := 0
		for _, acc := range accounts {
			if acc == nil || acc.EffectiveProvider() != models.ProviderColab || strings.TrimSpace(acc.ProxyID) == "" {
				continue
			}
			if err := saveAccProxy(acc, ""); err == nil {
				cleared++
			}
		}
		finalList, _ := s.listProxiesInternal(r.Context())
		if finalList == nil {
			finalList = []*models.ProxyConfig{}
		}
		writeJSON(w, http.StatusOK, proxyAutoAssignResponse{
			ClearedCount: cleared,
			Proxies:      finalList,
		})
		return
	}

	allProxies, err := s.listProxiesInternal(r.Context())
	if err != nil {
		writeJSONError(w, mapServiceErrorStatus(err), err.Error())
		return
	}
	healthyOnly := !strings.EqualFold(strings.TrimSpace(req.Mode), "all")
	candidates := make([]*models.ProxyConfig, 0, len(allProxies))
	healthySet := make(map[string]bool, len(allProxies))
	for _, p := range allProxies {
		if p == nil {
			continue
		}
		if p.Healthy {
			healthySet[p.ID] = true
		}
		if healthyOnly && !p.Healthy {
			continue
		}
		candidates = append(candidates, p)
	}
	if len(candidates) == 0 {
		writeJSONError(w, http.StatusBadRequest, "no healthy proxies available to assign; import and test proxies first")
		return
	}

	orderedProxies, regions := interleaveProxiesByRegion(candidates)

	// Sort Colab accounts deterministically so redistribution is predictable and balanced.
	colabAccs := make([]*models.Account, 0, len(accounts))
	for _, acc := range accounts {
		if acc == nil || acc.EffectiveProvider() != models.ProviderColab {
			continue
		}
		colabAccs = append(colabAccs, acc)
	}
	sort.Slice(colabAccs, func(i, j int) bool {
		if colabAccs[i].Enabled != colabAccs[j].Enabled {
			return colabAccs[i].Enabled
		}
		if colabAccs[i].SchedulableCU != colabAccs[j].SchedulableCU {
			return colabAccs[i].SchedulableCU > colabAccs[j].SchedulableCU
		}
		return colabAccs[i].ID < colabAccs[j].ID
	})

	loadByProxy := make(map[string]int, len(orderedProxies))
	if !req.OverwriteExisting {
		for _, acc := range colabAccs {
			pid := strings.TrimSpace(acc.ProxyID)
			if pid != "" && (!healthyOnly || healthySet[pid]) {
				loadByProxy[pid]++
			}
		}
	}

	assigned := 0
	skipped := 0
	rrCursor := 0
	for _, acc := range colabAccs {
		curPID := strings.TrimSpace(acc.ProxyID)
		if !req.OverwriteExisting && curPID != "" && (!healthyOnly || healthySet[curPID]) {
			skipped++
			continue
		}
		// Pick the region-interleaved proxy with the lowest current load.
		var chosen *models.ProxyConfig
		bestLoad := int(^uint(0) >> 1)
		for step := 0; step < len(orderedProxies); step++ {
			cand := orderedProxies[(rrCursor+step)%len(orderedProxies)]
			ld := loadByProxy[cand.ID]
			if ld < bestLoad {
				bestLoad = ld
				chosen = cand
			}
		}
		if chosen == nil {
			break
		}
		rrCursor = (rrCursor + 1) % len(orderedProxies)
		if err := saveAccProxy(acc, chosen.ID); err == nil {
			loadByProxy[chosen.ID]++
			assigned++
		}
	}

	finalList, _ := s.listProxiesInternal(r.Context())
	if finalList == nil {
		finalList = []*models.ProxyConfig{}
	}
	writeJSON(w, http.StatusOK, proxyAutoAssignResponse{
		AssignedCount:  assigned,
		SkippedCount:   skipped,
		HealthyProxies: len(orderedProxies),
		Regions:        regions,
		Proxies:        finalList,
	})
}
