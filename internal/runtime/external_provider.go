package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/sshtunnel"
)

const (
	inlineCodeB64Threshold = 16 * 1024
)

// providerSecretAcquirer is an optional interface type-asserted on e.pool so existing
// mocks implementing models.AccountPoolService remain 100% backward-compatible while
// pool.Service exposes zero-leak decrypted secrets for SSH GPU hosts.
type providerSecretAcquirer interface {
	AcquireProviderSecret(ctx context.Context, accountID string) (secret string, proxyURL string, err error)
}

// cloudModeChecker is optionally implemented by *pool.Service so `--mode cloud` propagated
// to the pool automatically enforces SSH private-LAN SSRF protection inside runtime.Engine.
type cloudModeChecker interface {
	IsCloudMode() bool
}

// sshGPUReservationStore is optionally implemented by *store.SQLiteStore to enforce
// persistent, cross-process atomic (account_id, gpu_index) reservations on multi-GPU SSH hosts.
type sshGPUReservationStore interface {
	ReserveSSHGPUs(ctx context.Context, accountID, sessionID string, gpuIndices []int) error
	ReleaseSSHGPUs(ctx context.Context, sessionID string) error
	ListReservedSSHGPUs(ctx context.Context, accountID string) (map[int]string, error)
}

type atomicSSHSessionStore interface {
	SaveSSHSessionWithReservations(context.Context, *models.RuntimeSession) error
}

func (e *Engine) sshAccountProvisionLock(accountID string) *sync.Mutex {
	e.sshAccProvMu.Lock()
	defer e.sshAccProvMu.Unlock()
	if e.sshAccLocks == nil {
		e.sshAccLocks = make(map[string]*sync.Mutex)
	}
	m, ok := e.sshAccLocks[accountID]
	if !ok {
		m = &sync.Mutex{}
		e.sshAccLocks[accountID] = m
	}
	return m
}

func (e *Engine) listReservedSSHGPUsForAccount(ctx context.Context, accountID string) map[int]bool {
	reserved := make(map[int]bool)
	if resStore, ok := e.st.(sshGPUReservationStore); ok {
		if m, err := resStore.ListReservedSSHGPUs(ctx, accountID); err == nil {
			for idx := range m {
				reserved[idx] = true
			}
		}
	}
	if sessions, err := e.st.ListSessions(ctx); err == nil {
		for _, s := range sessions {
			if s == nil || s.AccountID != accountID {
				continue
			}
			if s.Status == models.SessionStopped || s.Status == models.SessionLost {
				continue
			}
			for _, idx := range s.GPUIndices {
				reserved[idx] = true
			}
		}
	}
	return reserved
}

func (e *Engine) releaseSSHGPUReservations(ctx context.Context, sessionID string) {
	if resStore, ok := e.st.(sshGPUReservationStore); ok {
		_ = resStore.ReleaseSSHGPUs(ctx, sessionID)
	}
}

func (e *Engine) shouldBlockPrivateLANSSH() bool {
	if e.opts.BlockPrivateLANSSH {
		return true
	}
	if e.pool != nil {
		if cm, ok := e.pool.(cloudModeChecker); ok && cm.IsCloudMode() {
			return true
		}
	}
	return false
}

type sshSecretPayload struct {
	Password             string `json:"password,omitempty"`
	PrivateKey           string `json:"private_key,omitempty"`
	Passphrase           string `json:"passphrase,omitempty"`
	PrivateKeyPassphrase string `json:"private_key_passphrase,omitempty"`
}

// effectiveSessionProvider returns the canonical ProviderType for a session/account pair,
// defaulting legacy or unset rows to ProviderColab.
func effectiveSessionProvider(sess *models.RuntimeSession, acc *models.Account) models.ProviderType {
	if sess != nil && strings.TrimSpace(string(sess.Provider)) != "" {
		return models.NormalizeProviderType(string(sess.Provider))
	}
	if acc != nil {
		return acc.EffectiveProvider()
	}
	return models.ProviderColab
}

func isExternalProvider(p models.ProviderType) bool {
	return p == models.ProviderSSH
}

func (e *Engine) getSSHClient(sessionID string) *sshtunnel.Client {
	if sessionID == "" {
		return nil
	}
	e.sshMu.RLock()
	defer e.sshMu.RUnlock()
	if e.sshClients == nil {
		return nil
	}
	return e.sshClients[sessionID]
}

func (e *Engine) setSSHClient(sessionID string, client *sshtunnel.Client) *sshtunnel.Client {
	if sessionID == "" || client == nil {
		return client
	}
	observedFP := ""
	if client != nil {
		observedFP = strings.TrimSpace(client.ObservedHostKeyFP())
	}
	e.sshMu.Lock()
	if e.sshClients == nil {
		e.sshClients = make(map[string]*sshtunnel.Client)
	}
	if e.sshHostKeyFPs == nil {
		e.sshHostKeyFPs = make(map[string]string)
	}
	old := e.sshClients[sessionID]
	if old == nil {
		e.sshClients[sessionID] = client
	}
	if observedFP != "" && e.sshHostKeyFPs[sessionID] == "" {
		e.sshHostKeyFPs[sessionID] = observedFP
	}
	e.sshMu.Unlock()
	if old != nil && old != client {
		_ = client.Close()
		return old
	}
	return client
}

func (e *Engine) getSSHHostKeyFP(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	e.sshMu.RLock()
	defer e.sshMu.RUnlock()
	if e.sshHostKeyFPs == nil {
		return ""
	}
	return e.sshHostKeyFPs[sessionID]
}

func (e *Engine) closeAndDeleteSSHClient(sessionID string) {
	if sessionID == "" {
		return
	}
	e.sshMu.Lock()
	var client *sshtunnel.Client
	if e.sshClients != nil {
		client = e.sshClients[sessionID]
		delete(e.sshClients, sessionID)
	}
	if e.sshHostKeyFPs != nil {
		delete(e.sshHostKeyFPs, sessionID)
	}
	e.sshMu.Unlock()
	if client != nil {
		_ = client.Close()
	}
}

func (e *Engine) closeAllSSHClients() {
	e.sshMu.Lock()
	clients := make([]*sshtunnel.Client, 0, len(e.sshClients))
	for id, c := range e.sshClients {
		delete(e.sshClients, id)
		if c != nil {
			clients = append(clients, c)
		}
	}
	for id := range e.sshHostKeyFPs {
		delete(e.sshHostKeyFPs, id)
	}
	e.sshMu.Unlock()
	for _, c := range clients {
		_ = c.Close()
	}
}

func (e *Engine) acquireExternalSecret(ctx context.Context, acc *models.Account) (string, string, error) {
	if acc == nil || strings.TrimSpace(acc.ID) == "" {
		return "", "", errors.New("runtime: external provider account not found")
	}
	fallbackProxy := ""
	if acc.Proxy != nil {
		fallbackProxy = strings.TrimSpace(acc.Proxy.URL)
	}
	if e.pool != nil {
		acq, ok := e.pool.(providerSecretAcquirer)
		if !ok {
			return "", "", errors.New("runtime: account pool does not support AcquireProviderSecret")
		}
		sec, pURL, err := acq.AcquireProviderSecret(ctx, acc.ID)
		if err != nil {
			return "", "", err
		}
		if strings.TrimSpace(pURL) == "" {
			pURL = fallbackProxy
		}
		return sec, pURL, nil
	}
	if strings.TrimSpace(acc.EncryptedProviderSecret) != "" {
		return acc.EncryptedProviderSecret, fallbackProxy, nil
	}
	return "", "", fmt.Errorf("runtime: missing credentials for external account %s", acc.ID)
}

func parseSSHSecretJSON(raw string) (password string, privateKeyPEM string, passphrase string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", "", errors.New("runtime: empty SSH secret payload")
	}
	var p sshSecretPayload
	if err := json.Unmarshal([]byte(trimmed), &p); err != nil {
		return "", "", "", fmt.Errorf("runtime: decode SSH secret JSON: %w", err)
	}
	passphrase = p.Passphrase
	if passphrase == "" {
		passphrase = p.PrivateKeyPassphrase
	}
	if p.Password == "" && strings.TrimSpace(p.PrivateKey) == "" {
		return "", "", "", errors.New("runtime: SSH secret must include password or private_key")
	}
	return p.Password, p.PrivateKey, passphrase, nil
}

func minFreeVRAMMBForTier(tier models.AcceleratorType) int {
	switch tier {
	case models.AcceleratorG4:
		return 72000
	case models.AcceleratorH100:
		return 64000
	case models.AcceleratorA100:
		return 32000
	case models.AcceleratorL4:
		return 18000
	case models.AcceleratorT4:
		return 11000
	default:
		return 0
	}
}

func formatGPUIndicesCSV(indices []int) string {
	if len(indices) == 0 {
		return ""
	}
	parts := make([]string, len(indices))
	for i, idx := range indices {
		parts[i] = strconv.Itoa(idx)
	}
	return strings.Join(parts, ",")
}

func sanitizeEndpointSlug(raw string) string {
	var b strings.Builder
	for i := 0; i < len(raw) && b.Len() < 32; i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "node"
	}
	return strings.ToLower(out)
}

func resolveRemoteSessionWorkDir(ctx context.Context, client *sshtunnel.Client, baseWorkDir, sshUser, sessID string) string {
	home := "/root"
	if sshUser != "" && sshUser != "root" && !strings.ContainsAny(sshUser, "/\\ \t\r\n$~`*?;'\"|&<>(){}") {
		home = "/home/" + sshUser
	}
	resolveHome := func() string {
		if client != nil {
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			res, err := client.Exec(probeCtx, `printf '%s' "$HOME"`, nil)
			cancel()
			if err == nil && res != nil {
				if h := strings.TrimSpace(res.Stdout); strings.HasPrefix(h, "/") && !strings.ContainsAny(h, "\r\n\x00$~`*?;'\"|&<>(){}") {
					h = strings.TrimRight(path.Clean(h), "/")
					if h != "" && h != "/" {
						return h
					}
				}
			}
		}
		return home
	}

	base := strings.TrimSpace(baseWorkDir)
	if base == "" {
		base = "~/.colabhive_work"
	}
	resolvedHome := ""
	if strings.HasPrefix(base, "~") {
		resolvedHome = resolveHome()
		if base == "~" {
			base = path.Join(resolvedHome, ".colabhive_work")
		} else if strings.HasPrefix(base, "~/") {
			base = path.Join(resolvedHome, strings.TrimPrefix(base, "~/"))
		}
	}
	if !strings.HasPrefix(base, "/") {
		base = "/" + base
	}
	cleanBase := path.Clean(base)
	if err := sshtunnel.ValidateSafeWorkDir(cleanBase); err != nil {
		if resolvedHome == "" {
			resolvedHome = resolveHome()
		}
		cleanBase = path.Join(resolvedHome, ".colabhive_work")
		if sshtunnel.ValidateSafeWorkDir(cleanBase) != nil {
			cleanBase = "/root/.colabhive_work"
		}
	}
	candidate := path.Join(cleanBase, sessID)
	if sshtunnel.ValidateSafeWorkDir(candidate) != nil {
		return path.Join("/root/.colabhive_work", sanitizeEndpointSlug(sessID))
	}
	return candidate
}

func nodeProbeToVMResources(probe *sshtunnel.NodeProbeInfo, pickedIndices []int) *models.VMResourceTelemetry {
	if probe == nil {
		return nil
	}
	pickedSet := make(map[int]bool, len(pickedIndices))
	for _, idx := range pickedIndices {
		pickedSet[idx] = true
	}
	gpus := make([]models.VMGPUTelemetry, 0, len(pickedIndices))
	// Only expose GPUs actually assigned to this session; CPU-only sessions (empty pickedIndices)
	// must NOT display co-tenants' host GPUs!
	if len(pickedSet) > 0 {
		for _, g := range probe.GPUs {
			if !pickedSet[g.Index] {
				continue
			}
			totalBytes := int64(g.VRAMTotalMB) * 1024 * 1024
			usedBytes := int64(g.VRAMUsedMB) * 1024 * 1024
			memUtil := 0.0
			if totalBytes > 0 {
				memUtil = float64(usedBytes) / float64(totalBytes)
			}
			gpus = append(gpus, models.VMGPUTelemetry{
				Name:              g.Name,
				MemoryUsedBytes:   usedBytes,
				MemoryTotalBytes:  totalBytes,
				GPUUtilization:    float64(g.UtilizationPct) / 100.0,
				MemoryUtilization: memUtil,
				TemperatureC:      g.TempC,
				PowerWatts:        g.PowerWatts,
				EverUsed:          usedBytes > 0 || g.UtilizationPct > 0,
			})
		}
	}
	const gbBytes = 1024.0 * 1024.0 * 1024.0
	diskTotal := int64(probe.DiskTotalGB * gbBytes)
	diskUsed := int64(probe.DiskUsedGB * gbBytes)
	diskFree := int64(probe.FreeDiskGB * gbBytes)
	if diskTotal <= 0 && diskFree > 0 {
		diskTotal = diskFree
	}
	return &models.VMResourceTelemetry{
		MemoryTotalBytes: int64(probe.RAMTotalGB * gbBytes),
		MemoryUsedBytes:  int64(probe.RAMUsedGB * gbBytes),
		MemoryFreeBytes:  int64(probe.RAMFreeGB * gbBytes),
		DiskTotalBytes:   diskTotal,
		DiskUsedBytes:    diskUsed,
		DiskFreeBytes:    diskFree,
		CPUCores:         probe.CPUCores,
		CPUModel:         probe.CPUModel,
		LoadAvg1m:        probe.LoadAvg1m,
		GPUs:             gpus,
		SampledAt:        time.Now().UTC(),
	}
}

// provisionExternalSession dispatches session creation for external SSH GPU hosts.
func (e *Engine) provisionExternalSession(
	ctx context.Context,
	acc *models.Account,
	prov models.ProviderType,
	tier models.AcceleratorType,
	requestedTier models.AcceleratorType,
	shape models.MachineShape,
	_ models.HardwareSpec,
	sessName string,
	req models.SessionAllocRequest,
) (*models.RuntimeSession, error) {
	if err := e.beginAccountProvision(acc.ID); err != nil {
		return nil, err
	}
	defer e.endAccountProvision(acc.ID)

	switch prov {
	case models.ProviderSSH:
		return e.provisionSSHSession(ctx, acc, tier, requestedTier, shape, sessName, req)
	default:
		return nil, fmt.Errorf("runtime: unsupported external provider %q", prov)
	}
}

func (e *Engine) provisionSSHSession(
	ctx context.Context,
	acc *models.Account,
	tier models.AcceleratorType,
	requestedTier models.AcceleratorType,
	shape models.MachineShape,
	sessName string,
	req models.SessionAllocRequest,
) (*models.RuntimeSession, error) {
	stepStart := time.Now().UTC()
	if acc == nil || acc.ProviderMeta == nil {
		return nil, errors.New("runtime: SSH account missing provider_meta")
	}
	if acc.ProviderMeta.RentalExpiresAt != nil && !stepStart.Before(*acc.ProviderMeta.RentalExpiresAt) {
		return nil, fmt.Errorf("runtime: SSH node %s rental expired at %s", acc.ID, acc.ProviderMeta.RentalExpiresAt.UTC().Format(time.RFC3339))
	}
	host := strings.TrimSpace(acc.ProviderMeta.SSHHost)
	if host == "" {
		return nil, errors.New("runtime: SSH account missing ssh_host")
	}
	port := acc.ProviderMeta.SSHPort
	if port <= 0 {
		port = 22
	}
	user := strings.TrimSpace(acc.ProviderMeta.SSHUser)
	if user == "" {
		user = "root"
	}
	expectedFP := strings.TrimSpace(acc.ProviderMeta.SSHHostKeyFP)

	rawSecret, proxyURL, err := e.acquireExternalSecret(ctx, acc)
	if err != nil {
		return nil, fmt.Errorf("runtime: acquire SSH credentials for %s: %w", acc.ID, err)
	}
	password, privKeyPEM, passphrase, err := parseSSHSecretJSON(rawSecret)
	if err != nil {
		return nil, err
	}

	sshClient, err := sshtunnel.Dial(ctx, sshtunnel.Config{
		Host:              host,
		Port:              port,
		User:              user,
		Password:          password,
		PrivateKeyPEM:     privKeyPEM,
		KeyPassphrase:     passphrase,
		ExpectedHostKeyFP: expectedFP,
		ProxyURL:          proxyURL,
		BlockPrivateLAN:   e.shouldBlockPrivateLANSSH(),
	})
	if err != nil {
		return nil, fmt.Errorf("runtime: dial SSH node %s:%d: %w", host, port, err)
	}

	committed := false
	sessID := models.NewPrefixedID("sess_")
	reservedGPUs := false
	defer func() {
		if !committed {
			if reservedGPUs {
				e.releaseSSHGPUReservations(context.Background(), sessID)
			}
			e.closeAndDeleteSSHClient(sessID)
			_ = sshClient.Close()
		}
	}()

	// Serialize SSH GPU probing + slot selection + SQLite reservation per host account
	// so two concurrent/consecutive requests on an idle 8x GPU rig NEVER collide on GPU #0!
	accProvMu := e.sshAccountProvisionLock(acc.ID)
	accProvMu.Lock()
	defer accProvMu.Unlock()

	baseWorkDir := strings.TrimSpace(acc.ProviderMeta.SSHWorkDir)
	if (baseWorkDir == "" || baseWorkDir == "~/.colabhive_work") &&
		strings.TrimSpace(acc.ProviderMeta.RecommendedWorkDir) != "" &&
		sshtunnel.ValidateSafeWorkDir(strings.TrimSpace(acc.ProviderMeta.RecommendedWorkDir)) == nil {
		baseWorkDir = strings.TrimSpace(acc.ProviderMeta.RecommendedWorkDir)
	}

	probe, err := sshtunnel.ProbeNode(ctx, sshClient, baseWorkDir)
	if err != nil {
		return nil, fmt.Errorf("runtime: probe GPUs on SSH node %s:%d: %w", host, port, err)
	}

	gpuCount := req.GPUCount
	if gpuCount <= 0 {
		gpuCount = 1
	}

	var (
		pickedGPUs    []int
		actualTier    = tier
		remoteGPUName string
		variant       = models.VariantGPU
	)

	if tier == models.AcceleratorCPU {
		// CPU-only workloads must NOT claim a GPU slot even on GPU-equipped SSH hosts.
		variant = models.VariantDefault
		remoteGPUName = "CPU"
	} else if len(probe.GPUs) == 0 {
		return nil, fmt.Errorf("runtime: SSH node %s:%d reported 0 GPUs", host, port)
	} else {
		reservedSet := e.listReservedSSHGPUsForAccount(ctx, acc.ID)
		maxHostGPUs := acc.EffectiveMaxConcurrentVMs()
		if !acc.CustomMaxConcurrentVMs && len(probe.GPUs) > maxHostGPUs {
			maxHostGPUs = len(probe.GPUs)
		}
		if len(reservedSet)+gpuCount > maxHostGPUs {
			return nil, fmt.Errorf("runtime: SSH node %s:%d GPU quota reached (%d/%d GPUs reserved, requested %d)",
				host, port, len(reservedSet), maxHostGPUs, gpuCount)
		}

		minVRAMMB := minFreeVRAMMBForTier(tier)
		if req.MinVRAMGB > 0 {
			wantMB := (req.MinVRAMGB * 1024 * 9) / 10
			if wantMB > minVRAMMB {
				minVRAMMB = wantMB
			}
		}
		picked, pErr := sshtunnel.PickFreeGPUsWithExclusions(probe.GPUs, gpuCount, minVRAMMB, req.GPUIndices, reservedSet)
		if pErr != nil && minVRAMMB > 0 && req.AutoFallback && req.MinVRAMGB <= 0 {
			picked, pErr = sshtunnel.PickFreeGPUsWithExclusions(probe.GPUs, gpuCount, 0, req.GPUIndices, reservedSet)
		}
		if pErr != nil {
			return nil, fmt.Errorf("runtime: select %d free GPU(s) on SSH node %s:%d: %w", gpuCount, host, port, pErr)
		}

		slotByIdx := make(map[int]sshtunnel.GPUSlot, len(probe.GPUs))
		for _, s := range probe.GPUs {
			slotByIdx[s.Index] = s
		}
		// Multi-tenant protection (e.g. 8x A100 rental): when caller did not pin explicit GPU indices,
		// refuse to collide with busy GPUs on a multi-GPU host!
		if len(probe.GPUs) > 1 && len(req.GPUIndices) == 0 {
			for _, idx := range picked {
				if slot, ok := slotByIdx[idx]; ok && !sshtunnel.IsGPUSlotIdle(slot) {
					return nil, fmt.Errorf("runtime: SSH node %s:%d has insufficient idle GPUs (GPU %d busy: %d/%d MiB, %d%% util)",
						host, port, slot.Index, slot.VRAMUsedMB, slot.VRAMTotalMB, slot.UtilizationPct)
				}
			}
		}

		_, atomicReservation := e.st.(atomicSSHSessionStore)
		if resStore, ok := e.st.(sshGPUReservationStore); ok && !atomicReservation {
			if rErr := resStore.ReserveSSHGPUs(ctx, acc.ID, sessID, picked); rErr != nil {
				return nil, fmt.Errorf("runtime: reserve GPUs %v on SSH node %s:%d: %w", picked, host, port, rErr)
			}
			reservedGPUs = true
		}

		pickedGPUs = picked
		if firstSlot, ok := slotByIdx[picked[0]]; ok {
			remoteGPUName = firstSlot.Name
			normTier, _ := models.NormalizeExternalGPUName(firstSlot.Name, firstSlot.VRAMTotalMB)
			if normTier != "" {
				actualTier = normTier
			}
		}
	}

	remoteWorkDir := resolveRemoteSessionWorkDir(ctx, sshClient, baseWorkDir, user, sessID)
	// Prepare isolated 0700 session workspace directory (avoid touching shared system `/content` unless writable).
	prepCmd := fmt.Sprintf("mkdir -p -- %s && chmod 700 -- %s 2>/dev/null || true", sshtunnel.ShellQuote(remoteWorkDir), sshtunnel.ShellQuote(remoteWorkDir))
	_, _ = sshClient.Exec(ctx, prepCmd, nil)

	hourlyCost := 0.0
	if acc.ProviderMeta.CostUSDPerHr > 0 && !math.IsNaN(acc.ProviderMeta.CostUSDPerHr) && !math.IsInf(acc.ProviderMeta.CostUSDPerHr, 0) {
		hourlyCost = acc.ProviderMeta.CostUSDPerHr
		if strings.EqualFold(strings.TrimSpace(acc.ProviderMeta.Currency), "CNY") {
			hourlyCost = math.Round((hourlyCost/7.20)*10000) / 10000
		}
	}

	doneAt := time.Now().UTC()
	sess := &models.RuntimeSession{
		ID:                   sessID,
		Name:                 sessName,
		AccountID:            acc.ID,
		AccountEmail:         acc.Email,
		Backend:              models.BackendTunnelAPI,
		Endpoint:             fmt.Sprintf("ssh-%s-%d", sanitizeEndpointSlug(host), port),
		Variant:              variant,
		RequestedAccelerator: requestedTier,
		Accelerator:          actualTier,
		FallbackApplied:      actualTier != requestedTier,
		Shape:                shape,
		Status:               models.SessionIdle,
		BurnRateCUHr:         0,
		ExperimentID:         req.ExperimentID,
		ShardIndex:           req.ShardIndex,
		StickyKey:            req.StickyKey,
		APIKeyID:             req.APIKeyID,
		KeepaliveHealthy:     true,
		LastKeepaliveAt:      &doneAt,
		Resources:            nodeProbeToVMResources(probe, pickedGPUs),
		Provider:             models.ProviderSSH,
		GPUIndices:           append([]int(nil), pickedGPUs...),
		SSHHost:              host,
		SSHPort:              port,
		RemoteWorkDir:        remoteWorkDir,
		HourlyCostUSD:        hourlyCost,
		HourlyCostNative:     acc.ProviderMeta.CostUSDPerHr,
		HourlyCostCurrency:   acc.ProviderMeta.Currency,
		RemoteGPUName:        remoteGPUName,
		Timeline: []models.ExecutionStep{
			{
				ID:          "step_ssh_connect",
				Label:       fmt.Sprintf("Connect SSH %s (%s:%d · GPUs %s)", firstNonEmpty(remoteGPUName, string(actualTier)), host, port, firstNonEmpty(formatGPUIndicesCSV(pickedGPUs), "cpu")),
				Status:      "completed",
				DurationMs:  doneAt.Sub(stepStart).Milliseconds(),
				StartedAt:   stepStart,
				CompletedAt: &doneAt,
				Detail:      fmt.Sprintf("%s:%d", host, port),
			},
		},
		Cells:     []models.NotebookCell{},
		CreatedAt: stepStart,
		UpdatedAt: doneAt,
	}

	e.setSSHClient(sess.ID, sshClient)
	if err := e.persistNewSessionAndBind(ctx, acc, sess, req); err != nil {
		return nil, err
	}
	committed = true
	return sess, nil
}

// getOrReconnectSSHClient retrieves the pooled *sshtunnel.Client for an external SSH session,
// transparently reconnecting if needed.
func (e *Engine) getOrReconnectSSHClient(ctx context.Context, acc *models.Account, sess *models.RuntimeSession) (*sshtunnel.Client, error) {
	if sess == nil {
		return nil, ErrSessionNotFound
	}
	if existing := e.getSSHClient(sess.ID); existing != nil {
		if err := existing.Connect(ctx); err == nil {
			return existing, nil
		} else if !errors.Is(err, sshtunnel.ErrClientClosed) {
			return nil, err
		}
		e.sshMu.Lock()
		if e.sshClients[sess.ID] == existing {
			delete(e.sshClients, sess.ID)
		}
		e.sshMu.Unlock()
	}

	prov := effectiveSessionProvider(sess, acc)
	if prov != models.ProviderSSH {
		return nil, fmt.Errorf("runtime: session %s is not an SSH-backed external session", sess.ID)
	}
	host := strings.TrimSpace(sess.SSHHost)
	port := sess.SSHPort
	user := "root"
	expectedFP := ""
	pinnedAlgo := ""
	if acc != nil && acc.ProviderMeta != nil {
		if host == "" {
			host = strings.TrimSpace(acc.ProviderMeta.SSHHost)
		}
		if port <= 0 {
			port = acc.ProviderMeta.SSHPort
		}
		if strings.TrimSpace(acc.ProviderMeta.SSHUser) != "" {
			user = strings.TrimSpace(acc.ProviderMeta.SSHUser)
		}
		expectedFP = strings.TrimSpace(acc.ProviderMeta.SSHHostKeyFP)
		pinnedAlgo = strings.TrimSpace(acc.ProviderMeta.SSHHostKeyAlgo)
	}
	if expectedFP == "" {
		expectedFP = e.getSSHHostKeyFP(sess.ID)
	}
	if port <= 0 {
		port = 22
	}
	if host == "" {
		return nil, fmt.Errorf("runtime: session %s missing SSH host", sess.ID)
	}

	rawSecret, proxyURL, err := e.acquireExternalSecret(ctx, acc)
	if err != nil {
		return nil, fmt.Errorf("runtime: acquire SSH credentials for %s: %w", sess.ID, err)
	}
	pw, keyPEM, pass, err := parseSSHSecretJSON(rawSecret)
	if err != nil {
		return nil, err
	}
	cfg := sshtunnel.Config{
		Host:              host,
		Port:              port,
		User:              user,
		Password:          pw,
		PrivateKeyPEM:     keyPEM,
		KeyPassphrase:     pass,
		ExpectedHostKeyFP: expectedFP,
		PinnedHostKeyAlgo: pinnedAlgo,
		ProxyURL:          proxyURL,
		BlockPrivateLAN:   e.shouldBlockPrivateLANSSH(),
	}

	client, err := sshtunnel.Dial(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return e.setSSHClient(sess.ID, client), nil
}

// stopExternalSessionVerified stops managed processes belonging strictly to sess.ID (verifying
// COLABHIVE_SESSION_ID in /proc/<pid>/environ to prevent PID-reuse kills of co-tenants, sending
// TERM then KILL to the process group), releases SQLite GPU reservations, and checks nvidia-smi
// before reporting vramCleaned=true.
func (e *Engine) stopExternalSessionVerified(
	ctx context.Context,
	acc *models.Account,
	sess *models.RuntimeSession,
	prov models.ProviderType,
) (vramCleaned bool, err error) {
	switch prov {
	case models.ProviderSSH:
		if sess == nil {
			return false, ErrSessionNotFound
		}
		hasEndpoint := strings.TrimSpace(sess.SSHHost) != "" || (acc != nil && acc.ProviderMeta != nil && strings.TrimSpace(acc.ProviderMeta.SSHHost) != "")
		client := e.getSSHClient(sess.ID)
		if hasEndpoint || client != nil {
			var connectErr error
			client, connectErr = e.getOrReconnectSSHClient(ctx, acc, sess)
			if connectErr != nil {
				return false, fmt.Errorf("reconnect for SSH cleanup: %w", connectErr)
			}
		}
		if client != nil {
			killCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			qSess := sshtunnel.ShellQuote("COLABHIVE_SESSION_ID=" + sess.ID)
			var script strings.Builder
			script.WriteString(`_owned_pids=""; `)
			// 1. Find any live process carrying COLABHIVE_SESSION_ID=<sess.ID> in /proc/*/environ (PID-reuse safe!).
			fmt.Fprintf(&script, `for ep in /proc/[0-9]*/environ; do [ -r "$ep" ] || continue; if tr '\0' '\n' < "$ep" 2>/dev/null | grep -Fqx %s; then p="${ep#/proc/}"; p="${p%%/environ}"; _owned_pids="$_owned_pids $p"; fi; done; `, qSess)
			// 2. Also collect PIDs from this session's isolated managed.pids if their /proc/<p>/environ matches or is unreadable (non-Linux fallback).
			if wd := strings.TrimSpace(sess.RemoteWorkDir); wd != "" && sshtunnel.ValidateSafeWorkDir(wd) == nil {
				qWD := sshtunnel.ShellQuote(wd)
				fmt.Fprintf(&script, `for pf in %s/*.pid %s/managed.pids %s/apps/*/*.pid %s/ollama/*.pid; do [ -f "$pf" ] || continue; while read -r p _; do case "$p" in ''|*[!0-9]*) continue;; esac; if tr '\0' '\n' < "/proc/$p/environ" 2>/dev/null | grep -Fqx %s; then _owned_pids="$_owned_pids $p"; fi; done < "$pf"; done; `, qWD, qWD, qWD, qWD, qSess)
			}
			// 3. Send TERM to process groups & PIDs, brief grace, escalate to KILL.
			script.WriteString(`for p in $_owned_pids; do pg=$(ps -o pgid= -p "$p" 2>/dev/null | tr -d ' '); [ -n "$pg" ] && [ "$pg" != "0" ] && [ "$pg" != "1" ] && kill -TERM -- "-$pg" 2>/dev/null || true; kill -TERM "$p" 2>/dev/null || true; done; `)
			script.WriteString(`if [ -n "$_owned_pids" ]; then sleep 1; for p in $_owned_pids; do if kill -0 "$p" 2>/dev/null; then pg=$(ps -o pgid= -p "$p" 2>/dev/null | tr -d ' '); [ -n "$pg" ] && [ "$pg" != "0" ] && [ "$pg" != "1" ] && kill -KILL -- "-$pg" 2>/dev/null || true; kill -KILL "$p" 2>/dev/null || true; fi; done; fi; `)
			// 4. Verify via nvidia-smi that none of our owned PIDs still occupy GPU VRAM.
			if len(sess.GPUIndices) == 0 && sess.Accelerator == models.AcceleratorCPU {
				script.WriteString(`printf 'CH_CLEAN_OK=0\n'`)
			} else if len(sess.GPUIndices) > 0 {
				fmt.Fprintf(&script, `_gpids=$(timeout 3 nvidia-smi --id=%s --query-compute-apps=pid --format=csv,noheader 2>/dev/null) || exit 1; _still=0; for p in $_owned_pids; do if printf '%%s\n' "$_gpids" | tr -d ' \r' | grep -Fxq "$p"; then _still=1; fi; done; printf 'CH_CLEAN_OK=%%s\n' "$_still"`, sshtunnel.ShellQuote(formatGPUIndicesCSV(sess.GPUIndices)))
			} else {
				script.WriteString(`_gpids=$(timeout 3 nvidia-smi --query-compute-apps=pid --format=csv,noheader 2>/dev/null) || exit 1; _still=0; for p in $_owned_pids; do if printf '%s\n' "$_gpids" | tr -d ' \r' | grep -Fxq "$p"; then _still=1; fi; done; printf 'CH_CLEAN_OK=%s\n' "$_still"`)
			}

			res, execErr := client.Exec(killCtx, script.String(), nil)
			cancel()
			if execErr != nil {
				return false, fmt.Errorf("execute SSH cleanup: %w", execErr)
			}
			if res == nil || res.ExitCode != 0 || lastNonEmptyLine(res.Stdout) != "CH_CLEAN_OK=0" {
				return false, fmt.Errorf("SSH cleanup could not verify GPU is clean: %w", models.ErrSessionCleanupPending)
			}
			vramCleaned = true
		}
		if ledger, ok := e.st.(sshGPUReservationStore); ok {
			if err := ledger.ReleaseSSHGPUs(ctx, sess.ID); err != nil {
				return false, fmt.Errorf("release verified SSH GPU reservation: %w", err)
			}
		}
		e.closeAndDeleteSSHClient(sess.ID)
		return vramCleaned, nil

	default:
		return false, nil
	}
}

func lastNonEmptyLine(raw string) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

func (e *Engine) releaseExternalSessionUnverified(ctx context.Context, sessID string) {
	if ledger, ok := e.st.(sshGPUReservationStore); ok {
		_ = ledger.ReleaseSSHGPUs(ctx, sessID)
	}
	e.closeAndDeleteSSHClient(sessID)
}

// ============================================================================
// Unified External Session Execution, Files, Packages & Direct-TCPIP Tunnels
// ============================================================================

func isSafeEnvVarName(k string) bool {
	if k == "" || len(k) > 128 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isAlpha && c != '_' {
				return false
			}
		} else if !isAlpha && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

func (e *Engine) executeExternalCode(
	ctx context.Context,
	acc *models.Account,
	sess *models.RuntimeSession,
	mem *sessionMemState,
	req models.KernelExecRequest,
	code string,
) (*models.KernelExecResult, error) {
	client, err := e.getOrReconnectSSHClient(ctx, acc, sess)
	if err != nil {
		return nil, err
	}

	idleTimeout := time.Duration(0)
	if req.IdleTimeoutSec > 0 {
		idleTimeout = time.Duration(req.IdleTimeoutSec * float64(time.Second))
	}

	workDir := strings.TrimSpace(sess.RemoteWorkDir)
	if workDir == "" {
		workDir = "/tmp"
	}

	env := map[string]string{
		"PYTHONUNBUFFERED":     "1",
		"COLABHIVE_WORK_DIR":   workDir,
		"COLABHIVE_SESSION_ID": sess.ID,
	}
	for k, v := range req.Env {
		if isSafeEnvVarName(k) && strings.IndexByte(v, 0) == -1 {
			env[k] = v
		}
	}
	// Enforce multi-tenant GPU isolation strictly from the session's assigned GPUIndices.
	// Always pair CUDA_VISIBLE_DEVICES with CUDA_DEVICE_ORDER=PCI_BUS_ID so indices match nvidia-smi
	// on heterogeneous multi-GPU rigs (e.g. RTX 3090 + 4090 mixed hosts).
	if len(sess.GPUIndices) > 0 {
		env["CUDA_DEVICE_ORDER"] = "PCI_BUS_ID"
		env["CUDA_VISIBLE_DEVICES"] = formatGPUIndicesCSV(sess.GPUIndices)
	} else if sess.Accelerator == models.AcceleratorCPU || sess.Variant == models.VariantDefault {
		env["CUDA_VISIBLE_DEVICES"] = ""
	}

	execID := uuid.NewString()
	mem.mu.Lock()
	mem.execCount++
	execCount := mem.execCount
	mem.mu.Unlock()

	sshPathPrefix := fmt.Sprintf(
		`export PATH="%s/.venv/bin:$HOME/miniconda3/bin:$HOME/anaconda3/bin:$HOME/mambaforge/bin:$HOME/miniforge3/bin:/opt/conda/bin:$HOME/.local/bin:/usr/local/nvidia/bin:/usr/local/cuda/bin:$PATH"; `,
		workDir,
	)
	codeB64 := base64.StdEncoding.EncodeToString([]byte(code))
	var cmd string
	if len(codeB64) <= inlineCodeB64Threshold {
		pyRunner := fmt.Sprintf(
			"import base64, os; os.makedirs(%q, exist_ok=True); os.chdir(%q); exec(compile(base64.b64decode(%q).decode('utf-8'), '<colabhive>', 'exec'), {'__name__': '__main__'})",
			workDir, workDir, codeB64,
		)
		cmd = sshPathPrefix + "python3 -u -c " + sshtunnel.ShellQuote(pyRunner)
	} else {
		scriptPath := path.Join(workDir, ".ch_exec_"+strings.ReplaceAll(execID, "-", "")[:12]+".py")
		if uErr := client.UploadBytes(ctx, scriptPath, []byte(code)); uErr != nil {
			return nil, fmt.Errorf("runtime: upload remote execution script: %w", uErr)
		}
		cmd = sshPathPrefix + fmt.Sprintf(
			"mkdir -p -- %s && cd %s && python3 -u %s; __ch_rc=$?; rm -f -- %s 2>/dev/null || true; exit $__ch_rc",
			sshtunnel.ShellQuote(workDir),
			sshtunnel.ShellQuote(workDir),
			sshtunnel.ShellQuote(scriptPath),
			sshtunnel.ShellQuote(scriptPath),
		)
	}

	streamOpts := sshtunnel.ExecStreamOptions{
		IdleTimeout: idleTimeout,
		OnStdout: func(chunk string) {
			if chunk == "" {
				return
			}
			if req.OnStdout != nil {
				req.OnStdout(chunk)
			}
			if !req.SuppressOutputBroadcast {
				e.publishStreamChunk(sess, "stdout", chunk, nil)
			}
		},
		OnStderr: func(chunk string) {
			if chunk != "" && !req.SuppressOutputBroadcast {
				e.publishStreamChunk(sess, "stderr", chunk, nil)
			}
		},
	}

	res, execErr := client.ExecStream(ctx, cmd, env, streamOpts)

	if execErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(execErr, &exitErr) && res != nil {
			exitCode := res.ExitCode
			val := strings.TrimSpace(res.Stderr)
			if val == "" {
				val = fmt.Sprintf("remote python exited with code %d", exitCode)
			}
			var tb []string
			if strings.TrimSpace(res.Stderr) != "" {
				tb = strings.Split(strings.TrimRight(res.Stderr, "\n"), "\n")
			}
			return &models.KernelExecResult{
				Session:        sess.Name,
				ExecutionID:    execID,
				ExecutionCount: execCount,
				Status:         "error",
				Stdout:         res.Stdout,
				Stderr:         res.Stderr,
				ExecutionError: &models.KernelExecError{
					Name:      "SystemExit",
					Value:     val,
					Traceback: tb,
					ExitCode:  &exitCode,
				},
				DurationMs: res.Duration.Milliseconds(),
			}, nil
		}
		return nil, execErr
	}

	stdoutStr := ""
	stderrStr := ""
	var durMs int64
	if res != nil {
		stdoutStr = res.Stdout
		stderrStr = res.Stderr
		durMs = res.Duration.Milliseconds()
	}
	return &models.KernelExecResult{
		Session:        sess.Name,
		ExecutionID:    execID,
		ExecutionCount: execCount,
		Status:         "ok",
		Stdout:         stdoutStr,
		Stderr:         stderrStr,
		DurationMs:     durMs,
	}, nil
}

func resolveExternalRemotePath(sess *models.RuntimeSession, remotePath string) string {
	cleaned := strings.TrimSpace(strings.ReplaceAll(remotePath, "\\", "/"))
	workDir := ""
	if sess != nil {
		workDir = strings.TrimSpace(sess.RemoteWorkDir)
	}
	if workDir == "" {
		workDir = "/tmp"
	}
	if cleaned == "" || cleaned == "." {
		return workDir
	}
	if strings.HasPrefix(cleaned, "/") {
		return path.Clean(cleaned)
	}
	return path.Join(workDir, cleaned)
}

// resolveExternalMutatingPath validates raw input BEFORE path.Join cleans away `..` segments,
// blocking traversal escapes (`../..`), shell expansions (`~`, `$`), `.ssh` tampering, and system writes.
func resolveExternalMutatingPath(sess *models.RuntimeSession, remotePath string, requireWorkspaceJail bool) (string, error) {
	raw := strings.TrimSpace(strings.ReplaceAll(remotePath, "\\", "/"))
	if raw == "" || raw == "." {
		return "", fmt.Errorf("%w: target path cannot be empty or workspace root", sshtunnel.ErrUnsafeRemotePath)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == 0 || raw[i] == '\r' || raw[i] == '\n' {
			return "", fmt.Errorf("%w: path contains NUL or newline", sshtunnel.ErrUnsafeRemotePath)
		}
	}
	if strings.HasPrefix(raw, "~") || strings.Contains(raw, "$") {
		return "", fmt.Errorf("%w: shell expansion not allowed in path %q", sshtunnel.ErrUnsafeRemotePath, raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal '..' is forbidden in %q", sshtunnel.ErrUnsafeRemotePath, raw)
		}
	}

	workDir := ""
	if sess != nil {
		workDir = strings.TrimSpace(sess.RemoteWorkDir)
	}
	if workDir == "" {
		workDir = "/tmp"
	}

	var target string
	if strings.HasPrefix(raw, "/") {
		target = path.Clean(raw)
	} else {
		target = path.Join(workDir, raw)
	}

	if requireWorkspaceJail {
		return sshtunnel.ValidateDeletablePathInWorkspace(target, workDir)
	}
	// For uploads, block overwriting SSH credentials or sensitive system directories.
	for _, seg := range strings.Split(strings.TrimPrefix(target, "/"), "/") {
		if seg == ".ssh" {
			return "", fmt.Errorf("%w: refusing to write inside .ssh directory (%q)", sshtunnel.ErrUnsafeRemotePath, target)
		}
	}
	for _, sysPfx := range []string{"/etc/", "/usr/", "/var/", "/bin/", "/sbin/", "/lib/", "/lib64/", "/boot/", "/dev/", "/proc/", "/sys/", "/run/"} {
		if strings.HasPrefix(target, sysPfx) {
			return "", fmt.Errorf("%w: refusing to write inside system path %q", sshtunnel.ErrUnsafeRemotePath, target)
		}
	}
	return target, nil
}

func (e *Engine) listExternalFiles(ctx context.Context, acc *models.Account, sess *models.RuntimeSession, remotePath string) ([]models.RemoteFileEntry, error) {
	client, err := e.getOrReconnectSSHClient(ctx, acc, sess)
	if err != nil {
		return nil, err
	}
	target := resolveExternalRemotePath(sess, remotePath)
	rawEntries, err := client.ListDir(ctx, target)
	if err != nil {
		return nil, err
	}
	out := make([]models.RemoteFileEntry, 0, len(rawEntries))
	for _, item := range rawEntries {
		kind := "file"
		if item.IsDir {
			kind = "directory"
		}
		var modPtr *time.Time
		if !item.ModTime.IsZero() {
			t := item.ModTime
			modPtr = &t
		}
		out = append(out, models.RemoteFileEntry{
			Name:         item.Name,
			Path:         item.Path,
			Type:         kind,
			SizeBytes:    item.Size,
			LastModified: modPtr,
		})
	}
	sortRemoteEntries(out)
	return out, nil
}

func (e *Engine) uploadExternalFile(ctx context.Context, acc *models.Account, sess *models.RuntimeSession, remotePath string, data []byte) error {
	target, err := resolveExternalMutatingPath(sess, remotePath, false)
	if err != nil {
		return err
	}
	client, err := e.getOrReconnectSSHClient(ctx, acc, sess)
	if err != nil {
		return err
	}
	return client.UploadBytes(ctx, target, data)
}

func (e *Engine) downloadExternalFile(ctx context.Context, acc *models.Account, sess *models.RuntimeSession, remotePath string) ([]byte, error) {
	client, err := e.getOrReconnectSSHClient(ctx, acc, sess)
	if err != nil {
		return nil, err
	}
	target := resolveExternalRemotePath(sess, remotePath)
	return client.DownloadBytes(ctx, target)
}

func (e *Engine) deleteExternalFile(ctx context.Context, acc *models.Account, sess *models.RuntimeSession, remotePath string) error {
	target, err := resolveExternalMutatingPath(sess, remotePath, true)
	if err != nil {
		return err
	}
	client, err := e.getOrReconnectSSHClient(ctx, acc, sess)
	if err != nil {
		return err
	}
	workDir := ""
	if sess != nil {
		workDir = strings.TrimSpace(sess.RemoteWorkDir)
	}
	return client.DeletePathInWorkspace(ctx, target, workDir)
}

func (e *Engine) installExternalPackages(
	ctx context.Context,
	acc *models.Account,
	sess *models.RuntimeSession,
	mem *sessionMemState,
	packages []string,
	requirementsTxt string,
) (*models.KernelExecResult, error) {
	client, err := e.getOrReconnectSSHClient(ctx, acc, sess)
	if err != nil {
		return nil, err
	}

	var args []string
	if strings.TrimSpace(requirementsTxt) != "" {
		trimmedReq := strings.TrimSpace(requirementsTxt)
		remoteReqPath := resolveExternalRemotePath(sess, "requirements.txt")
		if strings.HasPrefix(trimmedReq, "/") && !strings.Contains(trimmedReq, "\n") {
			remoteReqPath = trimmedReq
		} else {
			if uErr := client.UploadBytes(ctx, remoteReqPath, []byte(trimmedReq+"\n")); uErr != nil {
				return nil, uErr
			}
		}
		args = append(args, "-r", remoteReqPath)
	}
	for _, p := range packages {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			args = append(args, trimmed)
		}
	}
	if len(args) == 0 {
		return nil, errors.New("at least one package or requirements_txt must be supplied")
	}

	quotedArgs := make([]string, len(args))
	for i, a := range args {
		quotedArgs[i] = sshtunnel.ShellQuote(a)
	}
	joinedArgs := strings.Join(quotedArgs, " ")
	workDir := strings.TrimSpace(sess.RemoteWorkDir)
	if workDir == "" {
		workDir = "/tmp"
	}
	qVenv := sshtunnel.ShellQuote(path.Join(workDir, ".venv"))
	// Install into a per-session isolated venv inheriting system/conda PyTorch (`--system-site-packages`)
	// so shared hosts' global Python is NEVER polluted and Ubuntu 24.04 PEP 668 works out of the box!
	cmd := fmt.Sprintf(
		`export PATH="$HOME/miniconda3/bin:$HOME/anaconda3/bin:$HOME/mambaforge/bin:$HOME/miniforge3/bin:/opt/conda/bin:$HOME/.local/bin:$PATH"; `+
			`VENV=%s; `+
			`if command -v uv >/dev/null 2>&1; then `+
			`([ -d "$VENV" ] || uv venv --system-site-packages "$VENV") && uv pip install --python "$VENV/bin/python" %s && echo 'Installation Complete (via isolated uv venv)!'; `+
			`else `+
			`([ -d "$VENV" ] || python3 -m venv --system-site-packages "$VENV" 2>/dev/null || true); `+
			`if [ -x "$VENV/bin/pip" ]; then "$VENV/bin/pip" install %s && echo 'Installation Complete (via isolated venv pip)!'; `+
			`else python3 -m pip install --user %s && echo 'Installation Complete (via user pip)!'; fi; `+
			`fi`,
		qVenv, joinedArgs, joinedArgs, joinedArgs,
	)

	execCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	res, execErr := client.ExecStream(execCtx, cmd, map[string]string{
		"PYTHONUNBUFFERED":     "1",
		"COLABHIVE_WORK_DIR":   workDir,
		"COLABHIVE_SESSION_ID": sess.ID,
	}, sshtunnel.ExecStreamOptions{
		IdleTimeout: 3 * time.Minute,
		OnStdout: func(chunk string) {
			if chunk != "" {
				e.publishStreamChunk(sess, "stdout", chunk, nil)
			}
		},
	})
	mem.mu.Lock()
	mem.execCount++
	execCount := mem.execCount
	mem.mu.Unlock()

	execID := uuid.NewString()
	if execErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(execErr, &exitErr) && res != nil {
			ec := res.ExitCode
			return &models.KernelExecResult{
				Session:        sess.Name,
				ExecutionID:    execID,
				ExecutionCount: execCount,
				Status:         "error",
				Stdout:         res.Stdout,
				Stderr:         res.Stderr,
				ExecutionError: &models.KernelExecError{
					Name:     "SystemExit",
					Value:    firstNonEmpty(strings.TrimSpace(res.Stderr), execErr.Error()),
					ExitCode: &ec,
				},
				DurationMs: res.Duration.Milliseconds(),
			}, nil
		}
		return nil, execErr
	}
	stdoutStr := ""
	stderrStr := ""
	var durMs int64
	if res != nil {
		stdoutStr = res.Stdout
		stderrStr = res.Stderr
		durMs = res.Duration.Milliseconds()
	}
	return &models.KernelExecResult{
		Session:        sess.Name,
		ExecutionID:    execID,
		ExecutionCount: execCount,
		Status:         "ok",
		Stdout:         stdoutStr,
		Stderr:         stderrStr,
		DurationMs:     durMs,
	}, nil
}

// sshPortTunnelDialer wraps a pooled session *sshtunnel.Client so callers dial 127.0.0.1:<remotePort>
// over SSH direct-tcpip (with transparent reconnect) while Close() closes only this dialer handle
// without tearing down the session's shared SSH connection.
type sshPortTunnelDialer struct {
	eng        *Engine
	sessionID  string
	targetAddr string

	mu     sync.RWMutex
	client *sshtunnel.Client
	closed atomic.Bool
}

func (d *sshPortTunnelDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	if d.closed.Load() {
		return nil, net.ErrClosed
	}
	if network == "" {
		network = "tcp"
	}
	d.mu.RLock()
	cur := d.client
	d.mu.RUnlock()

	var err error
	if cur != nil {
		conn, dErr := cur.DialContext(ctx, network, d.targetAddr)
		if dErr == nil {
			return conn, nil
		}
		err = dErr
	}
	if d.closed.Load() || ctx.Err() != nil || d.eng == nil || d.sessionID == "" {
		if err != nil {
			return nil, err
		}
		return nil, net.ErrClosed
	}
	// Transparently re-establish the pooled SSH client if it was closed or dropped.
	sess, sErr := d.eng.GetSession(ctx, d.sessionID)
	if sErr != nil || sess == nil || sess.Status == models.SessionStopped || sess.Status == models.SessionLost {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("runtime: session %s is no longer active", d.sessionID)
	}
	acc := d.eng.lookupAccountBestEffort(ctx, sess.AccountID)
	fresh, rErr := d.eng.getOrReconnectSSHClient(ctx, acc, sess)
	if rErr != nil {
		if err != nil {
			return nil, err
		}
		return nil, rErr
	}
	d.mu.Lock()
	d.client = fresh
	d.mu.Unlock()
	return fresh.DialContext(ctx, network, d.targetAddr)
}

func (d *sshPortTunnelDialer) Close() error {
	d.closed.Store(true)
	return nil
}

// OpenRemoteTunnel opens a direct-tcpip tunnel dialer targeting 127.0.0.1:<remotePort> on an
// active external SSH runtime session.
func (e *Engine) OpenRemoteTunnel(ctx context.Context, sessionID string, remotePort int) (models.RemoteTunnelDialer, error) {
	if remotePort <= 0 || remotePort > 65535 {
		return nil, fmt.Errorf("runtime: invalid remote tunnel port %d", remotePort)
	}
	sess, err := e.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if sess.Status == models.SessionStopped || sess.Status == models.SessionLost {
		return nil, fmt.Errorf("runtime: session %s is %s", sess.ID, sess.Status)
	}
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	prov := effectiveSessionProvider(sess, acc)
	if !isExternalProvider(prov) {
		return nil, fmt.Errorf("runtime: session %s (provider=%s) does not use SSH direct-tcpip tunneling", sess.ID, prov)
	}
	client, err := e.getOrReconnectSSHClient(ctx, acc, sess)
	if err != nil {
		return nil, fmt.Errorf("runtime: open remote tunnel for %s: %w", sess.ID, err)
	}
	return &sshPortTunnelDialer{
		eng:        e,
		sessionID:  sess.ID,
		client:     client,
		targetAddr: fmt.Sprintf("127.0.0.1:%d", remotePort),
	}, nil
}

// syncExternalSessions refreshes active SSH runtime sessions without ever
// sending them to Google Colab's `/tun/m/assignments` API.
func (e *Engine) syncExternalSessions(ctx context.Context) bool {
	if e.st == nil {
		return false
	}
	sessions, err := e.st.ListSessions(ctx)
	if err != nil {
		return false
	}
	now := time.Now().UTC()

	for _, sess := range sessions {
		if ctx.Err() != nil {
			break
		}
		if sess == nil || sess.Status == models.SessionStopped || sess.Status == models.SessionLost || sess.Status == models.SessionDraining {
			continue
		}
		acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
		if e.isDemoSession(acc, sess) {
			continue
		}
		prov := effectiveSessionProvider(sess, acc)
		if !isExternalProvider(prov) {
			continue
		}

		client := e.getSSHClient(sess.ID)
		if client == nil {
			if c, cErr := e.getOrReconnectSSHClient(ctx, acc, sess); cErr == nil {
				client = c
			}
		}
		if client == nil {
			_, _ = e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
				if cur.Status == models.SessionDraining {
					return false
				}
				cur.KeepaliveHealthy = false
				cur.UptimeSec = computeUptimeSec(cur)
				cur.UpdatedAt = now
				return true
			})
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		var probe *sshtunnel.NodeProbeInfo
		var pErr error
		if e.sshHostPool != nil {
			probe, pErr = e.sshHostPool.ProbeTelemetryCached(probeCtx, sess.AccountID, client, 45*time.Second)
		} else {
			probe, pErr = sshtunnel.ProbeNodeTelemetry(probeCtx, client)
		}
		cancel()
		_, _ = e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
			if cur.Status == models.SessionDraining {
				return false
			}
			if pErr == nil && probe != nil {
				cur.Resources = nodeProbeToVMResources(probe, cur.GPUIndices)
				cur.KeepaliveHealthy = true
				cur.LastKeepaliveAt = &now
			} else {
				cur.KeepaliveHealthy = client.IsConnected()
			}
			cur.UptimeSec = computeUptimeSec(cur)
			cur.UpdatedAt = now
			return true
		})
		e.publishEvent(models.WSEventSessionUpdated, sess)
	}

	return false
}
