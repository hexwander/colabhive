package mcp

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

const maxRetainedPoolChanges = 24

type poolAccountSnapshot struct {
	enabled     bool
	schedulable bool
	groups      []string
}

type poolChangeEvent struct {
	revision    int64
	accountID   string
	provider    models.ProviderType
	groups      []string
	summaryText string
	at          time.Time
}

func describeAddedAccountForAgent(acc *models.Account, redactIdentity bool) string {
	if acc == nil {
		return "compute node"
	}
	prov := models.NormalizeProviderType(string(acc.Provider))
	switch prov {
	case models.ProviderSSH:
		total := 0
		free := 0
		modelName := ""
		if acc.ProviderMeta != nil {
			total = len(acc.ProviderMeta.GPUSlots)
			for _, g := range acc.ProviderMeta.GPUSlots {
				if modelName == "" && strings.TrimSpace(g.Name) != "" {
					modelName = strings.TrimSpace(g.Name)
				}
				if g.Idle {
					free++
				}
			}
			if total == 0 && acc.ProviderMeta.GPUCount > 0 {
				total = acc.ProviderMeta.GPUCount
				free = acc.ProviderMeta.FreeGPUCount
			}
		}
		gpuDesc := "GPU host"
		if total > 0 && modelName != "" {
			gpuDesc = fmt.Sprintf("%dx %s (%d free)", total, modelName, free)
		} else if total > 0 {
			gpuDesc = fmt.Sprintf("%d GPUs (%d free)", total, free)
		}
		if !redactIdentity && strings.TrimSpace(acc.Alias) != "" {
			return fmt.Sprintf("SSH %q [%s]", strings.TrimSpace(acc.Alias), gpuDesc)
		}
		return fmt.Sprintf("SSH [%s]", gpuDesc)
	default:
		tier := string(acc.SubscriptionTier)
		if tier == "" {
			tier = "COLAB"
		}
		cu := acc.SchedulableCU
		if cu <= 0 {
			cu = acc.PaidCUBalance
		}
		if cu > 0 {
			return fmt.Sprintf("Colab %s (+%.0f CU)", tier, cu)
		}
		return fmt.Sprintf("Colab %s", tier)
	}
}

// syncPoolCatalogAndDetectChanges compares live accounts from s.pool against the last
// observed snapshot and records newly added or newly re-enabled schedulable compute nodes.
func (s *Server) syncPoolCatalogAndDetectChanges(ctx context.Context) (currentRev int64, totalActive int) {
	if s.pool == nil {
		return 0, 0
	}
	accs, err := s.pool.ListAccounts(ctx)
	if err != nil {
		return 0, 0
	}

	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.poolSnapInitialized {
		s.knownAccounts = make(map[string]poolAccountSnapshot, len(accs))
		for _, a := range accs {
			if a == nil || a.ID == "" {
				continue
			}
			prov := a.EffectiveProvider()
			if prov != models.ProviderColab && prov != models.ProviderSSH {
				continue
			}
			sched := a.Enabled && a.Health.IsSchedulable()
			s.knownAccounts[a.ID] = poolAccountSnapshot{
				enabled:     a.Enabled,
				schedulable: sched,
				groups:      append([]string(nil), a.Groups...),
			}
			if sched {
				totalActive++
			}
		}
		s.poolSnapInitialized = true
		return s.poolRevision, totalActive
	}

	liveIDs := make(map[string]bool, len(accs))
	for _, a := range accs {
		if a == nil || a.ID == "" {
			continue
		}
		prov := a.EffectiveProvider()
		if prov != models.ProviderColab && prov != models.ProviderSSH {
			// Ignore archived legacy unsupported providers in live pool notifications (M09).
			continue
		}
		liveIDs[a.ID] = true
		sched := a.Enabled && a.Health.IsSchedulable()
		if sched {
			totalActive++
		}
		prev, existed := s.knownAccounts[a.ID]
		// Emit a pool-update event ONLY when a newly added or recovered node is actually schedulable (M09).
		if (!existed && sched) || (existed && !prev.schedulable && sched) {
			s.poolRevision++
			s.poolChanges = append(s.poolChanges, poolChangeEvent{
				revision:    s.poolRevision,
				accountID:   a.ID,
				provider:    prov,
				groups:      append([]string(nil), a.Groups...),
				summaryText: describeAddedAccountForAgent(a, true),
				at:          now,
			})
			if len(s.poolChanges) > maxRetainedPoolChanges {
				s.poolChanges = append([]poolChangeEvent(nil), s.poolChanges[len(s.poolChanges)-maxRetainedPoolChanges:]...)
			}
		}
		s.knownAccounts[a.ID] = poolAccountSnapshot{
			enabled:     a.Enabled,
			schedulable: sched,
			groups:      append([]string(nil), a.Groups...),
		}
	}

	// Clean up removed accounts from snapshot so re-adding later is recognized cleanly.
	for id := range s.knownAccounts {
		if !liveIDs[id] {
			delete(s.knownAccounts, id)
		}
	}
	return s.poolRevision, totalActive
}

func groupsOverlapCI(accGroups, allowedGroups []string) bool {
	if len(allowedGroups) == 0 {
		return true
	}
	for _, want := range allowedGroups {
		wt := strings.TrimSpace(want)
		if wt == "" {
			continue
		}
		for _, g := range accGroups {
			if strings.EqualFold(wt, strings.TrimSpace(g)) {
				return true
			}
		}
	}
	return false
}

// consumePoolUpdateBannerForSession returns a one-shot banner whenever new accounts or
// SSH GPU hosts were added AFTER this MCP session started.
// Returns "" on a session's first call (seeding its baseline) and on pool_quota_summary calls.
func (s *Server) consumePoolUpdateBannerForSession(ctx context.Context, cctx callContext, toolName string) string {
	if s.pool == nil {
		return ""
	}
	curRev, totalActive := s.syncPoolCatalogAndDetectChanges(ctx)
	sessionKey := strings.TrimSpace(cctx.stickyKey)
	if sessionKey == "" {
		sessionKey = "anon:" + cctx.apiKeyID()
	}

	s.mu.Lock()
	if s.lastSeenPoolRev == nil {
		s.lastSeenPoolRev = make(map[string]int64)
	}
	lastSeen, knownSession := s.lastSeenPoolRev[sessionKey]
	if !knownSession {
		// Seed baseline for new session: do not nag about accounts that existed before it connected.
		s.lastSeenPoolRev[sessionKey] = curRev
		s.mu.Unlock()
		return ""
	}
	if curRev <= lastSeen {
		s.mu.Unlock()
		return ""
	}

	var matched []poolChangeEvent
	allowedGroups := cctx.allowedGroups()
	for _, ev := range s.poolChanges {
		if ev.revision <= lastSeen {
			continue
		}
		if len(allowedGroups) > 0 && !groupsOverlapCI(ev.groups, allowedGroups) {
			continue
		}
		matched = append(matched, ev)
	}
	activeForCaller := totalActive
	if len(allowedGroups) > 0 {
		activeForCaller = 0
		for _, snap := range s.knownAccounts {
			if snap.schedulable && groupsOverlapCI(snap.groups, allowedGroups) {
				activeForCaller++
			}
		}
	}
	s.lastSeenPoolRev[sessionKey] = curRev
	s.mu.Unlock()

	// If the caller is already calling pool_quota_summary / get_subscription, they are getting the fresh list directly.
	if toolName == "pool_quota_summary" || toolName == "get_subscription" || len(matched) == 0 {
		return ""
	}

	labels := make([]string, 0, len(matched))
	hasExternal := false
	for _, ev := range matched {
		labels = append(labels, ev.summaryText)
		if ev.provider != models.ProviderColab {
			hasExternal = true
		}
	}
	hint := "New capacity is immediately live in routing; call pool_quota_summary for updated capacity."
	if hasExternal {
		hint = "New capacity is immediately live; call pool_quota_summary or pass provider='ssh' / allow_external_fallback=true."
	}
	return fmt.Sprintf(
		"✨ POOL UPDATED (+%d new compute node(s): %s; active pool=%d): %s",
		len(matched), strings.Join(labels, ", "), activeForCaller, hint,
	)
}

// buildHybridProvidersSummary produces a compact multi-provider overview (Colab + SSH multi-GPU
// free slots) so agents see all newly connected compute hosts in one glance.
func buildHybridProvidersSummary(accounts []*models.Account) map[string]any {
	colabCount, colabHealthy := 0, 0
	colabTotalCU, colabSchedCU := 0.0, 0.0

	sshHosts, sshHealthy, sshTotalGPUs, sshFreeGPUs := 0, 0, 0, 0
	sshTotalCPU := 0
	sshTotalRAMGB, sshFreeRAMGB := 0.0, 0.0
	sshTotalDiskGB, sshFreeDiskGB := 0.0, 0.0
	sshGPUCounts := make(map[string][2]int) // model -> [total, free]
	sshNodes := make([]map[string]any, 0, 4)

	for _, a := range accounts {
		if a == nil || a.Health == models.HealthRevokedByUser {
			continue
		}
		sched := a.Enabled && a.Health.IsSchedulable()
		switch models.NormalizeProviderType(string(a.Provider)) {
		case models.ProviderSSH:
			sshHosts++
			if sched {
				sshHealthy++
			}
			if a.ProviderMeta != nil {
				m := a.ProviderMeta
				nodeTotalGPUs, nodeFreeGPUs := 0, 0
				for _, g := range m.GPUSlots {
					sshTotalGPUs++
					nodeTotalGPUs++
					if g.Idle && sched {
						sshFreeGPUs++
						nodeFreeGPUs++
					}
					name := strings.TrimSpace(g.Name)
					if name == "" {
						name = string(g.Tier)
					}
					if name == "" {
						name = "GPU"
					}
					pair := sshGPUCounts[name]
					pair[0]++
					if g.Idle && sched {
						pair[1]++
					}
					sshGPUCounts[name] = pair
				}
				if sched {
					sshTotalCPU += m.CPUCores
					sshTotalRAMGB += m.RAMTotalGB
					sshFreeRAMGB += m.RAMFreeGB
					sshTotalDiskGB += m.DiskTotalGB
					sshFreeDiskGB += m.DiskFreeGB
				}
				nodeEntry := map[string]any{
					"vendor":      m.RemoteVendor,
					"healthy":     sched,
					"gpus_total":  nodeTotalGPUs,
					"gpus_free":   nodeFreeGPUs,
					"auth_mode":   m.SSHAuthMode,
				}
				if m.DefaultGPUName != "" {
					nodeEntry["gpu_model"] = m.DefaultGPUName
				}
				if m.CPUCores > 0 {
					nodeEntry["cpu_cores"] = m.CPUCores
				}
				if m.RAMTotalGB > 0 {
					nodeEntry["ram_total_gb"] = math.Round(m.RAMTotalGB*10) / 10
					nodeEntry["ram_free_gb"] = math.Round(m.RAMFreeGB*10) / 10
				}
				if m.DiskTotalGB > 0 || m.DiskFreeGB > 0 {
					nodeEntry["disk_total_gb"] = math.Round(m.DiskTotalGB*10) / 10
					nodeEntry["disk_free_gb"] = math.Round(m.DiskFreeGB*10) / 10
				}
				if m.CUDAVersion != "" {
					nodeEntry["cuda_version"] = m.CUDAVersion
				}
				sshNodes = append(sshNodes, nodeEntry)
			}
		case models.ProviderColab:
			colabCount++
			colabTotalCU += a.PaidCUBalance
			if sched {
				colabHealthy++
				schedCU := a.SchedulableCU
				if schedCU <= 0 && a.PaidCUBalance > a.Guardrails.MinReserveCU {
					schedCU = a.PaidCUBalance - a.Guardrails.MinReserveCU
				}
				colabSchedCU += schedCU
			}
		}
	}

	sshModels := make([]string, 0, len(sshGPUCounts))
	modelNames := make([]string, 0, len(sshGPUCounts))
	for name := range sshGPUCounts {
		modelNames = append(modelNames, name)
	}
	sort.Strings(modelNames)
	for _, name := range modelNames {
		pair := sshGPUCounts[name]
		sshModels = append(sshModels, fmt.Sprintf("%dx %s (%d free)", pair[0], name, pair[1]))
	}

	sshSummary := map[string]any{
		"hosts":         sshHosts,
		"healthy_hosts": sshHealthy,
		"total_gpus":    sshTotalGPUs,
		"free_gpus":     sshFreeGPUs,
		"gpu_models":    sshModels,
	}
	if sshTotalCPU > 0 {
		sshSummary["total_cpu_cores"] = sshTotalCPU
	}
	if sshTotalRAMGB > 0 {
		sshSummary["total_ram_gb"] = math.Round(sshTotalRAMGB*10) / 10
		sshSummary["free_ram_gb"] = math.Round(sshFreeRAMGB*10) / 10
	}
	if sshTotalDiskGB > 0 || sshFreeDiskGB > 0 {
		sshSummary["total_disk_gb"] = math.Round(sshTotalDiskGB*10) / 10
		sshSummary["free_disk_gb"] = math.Round(sshFreeDiskGB*10) / 10
	}
	if len(sshNodes) > 0 {
		sshSummary["nodes"] = sshNodes
	}

	return map[string]any{
		"colab": map[string]any{
			"accounts":       colabCount,
			"healthy":        colabHealthy,
			"total_cu":       math.Round(colabTotalCU*100) / 100,
			"schedulable_cu": math.Round(colabSchedCU*100) / 100,
		},
		"ssh": sshSummary,
	}
}
