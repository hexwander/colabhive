package pool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/sshtunnel"
)

const (
	// HealthUnreachable indicates an SSH node could not be reached during probing.
	HealthUnreachable models.AccountHealth = "UNREACHABLE"
	// HealthExpired indicates a rented SSH node's RentalExpiresAt timestamp has elapsed.
	HealthExpired models.AccountHealth = "EXPIRED"

	defaultSSHWorkDir    = "~/.colabhive_work"
	externalProbeTimeout = 15 * time.Second
)

// SSHSecretPayload is serialized as JSON and encrypted with AES-256-GCM inside
// Account.EncryptedProviderSecret. It is NEVER persisted in ProviderMeta, logs, or API responses.
type SSHSecretPayload struct {
	Password   string `json:"password,omitempty"`
	PrivateKey string `json:"private_key,omitempty"`
	Passphrase string `json:"passphrase,omitempty"`
}

// ParseSSHSecret parses the decrypted JSON secret blob stored for a ProviderSSH account.
func ParseSSHSecret(secretJSON string) (SSHSecretPayload, error) {
	trimmed := strings.TrimSpace(secretJSON)
	if trimmed == "" {
		return SSHSecretPayload{}, errors.New("pool: empty SSH credential payload")
	}
	var payload SSHSecretPayload
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return SSHSecretPayload{}, fmt.Errorf("pool: invalid SSH credential payload: %w", err)
	}
	if payload.Password == "" && strings.TrimSpace(payload.PrivateKey) == "" {
		return SSHSecretPayload{}, errors.New("pool: SSH credential payload missing both password and private_key")
	}
	return payload, nil
}

// isSupportedExternalProvider reports whether p is a supported v1.2 external GPU provider (SSH).
func isSupportedExternalProvider(p models.ProviderType) bool {
	return p == models.ProviderSSH
}

// SetCloudMode toggles hardened cloud deployment restrictions (blocking loopback/LAN SSRF on SSH probes).
func (s *Service) SetCloudMode(enabled bool) {
	s.cloudMode.Store(enabled)
}

// IsCloudMode reports whether the pool service is running in hardened `--mode cloud`.
func (s *Service) IsCloudMode() bool {
	return s.cloudMode.Load()
}

func sshSecretAAD(accountID, host string, port int, user string) string {
	id := strings.TrimSpace(accountID)
	h := strings.ToLower(strings.TrimSpace(host))
	u := strings.TrimSpace(user)
	if id == "" || h == "" {
		return ""
	}
	if port <= 0 {
		port = 22
	}
	return fmt.Sprintf("ssh|%s|%s|%d|%s", id, h, port, u)
}

func sshAccountAAD(acc *models.Account) string {
	if acc == nil || acc.ProviderMeta == nil {
		return ""
	}
	return sshSecretAAD(acc.ID, acc.ProviderMeta.SSHHost, acc.ProviderMeta.SSHPort, acc.ProviderMeta.SSHUser)
}

// AcquireProviderSecret returns the decrypted provider secret (JSON credential blob for SSH)
// and sticky egress proxy URL for accountID.
// Mirrors AcquireAccessToken for zero-leak credential access by internal/runtime.
func (s *Service) AcquireProviderSecret(ctx context.Context, accountID string) (secret string, proxyURL string, err error) {
	key := strings.TrimSpace(accountID)
	if key == "" {
		return "", "", errors.New("pool: empty account id")
	}
	mu := s.accountMutex(key)
	mu.Lock()
	defer mu.Unlock()

	acc, err := s.st.GetAccount(ctx, key)
	if err != nil {
		return "", "", err
	}
	if acc == nil {
		return "", "", fmt.Errorf("pool: account %q not found", key)
	}
	if acc.Health == models.HealthRevokedByUser {
		return "", "", errors.New("pool: account has been revoked")
	}
	prov := acc.EffectiveProvider()
	if !isSupportedExternalProvider(prov) {
		return "", "", fmt.Errorf("pool: account %s uses provider %s without external provider secret", acc.ID, prov)
	}
	proxyURL = s.resolveAccountProxyURL(ctx, acc)
	if strings.TrimSpace(acc.EncryptedProviderSecret) == "" {
		return "", proxyURL, fmt.Errorf("pool: account %s has no provider secret stored", acc.ID)
	}
	plain, err := s.cipher.DecryptStringWithAAD(acc.EncryptedProviderSecret, sshAccountAAD(acc))
	if err != nil {
		return "", proxyURL, fmt.Errorf("pool: decrypt provider secret for %s: %w", acc.ID, err)
	}
	if strings.TrimSpace(plain) == "" {
		return "", proxyURL, fmt.Errorf("pool: decrypted provider secret for %s is empty", acc.ID)
	}
	return plain, proxyURL, nil
}

// ProbeSSHNode validates an SSH connection request, enforces SSRF host access rules
// (`!s.IsCloudMode()` allows private LAN rigs in local mode and blocks them in `--mode cloud`),
// connects via pure-Go SSH, runs `nvidia-smi` GPU probing, and returns normalized RemoteGPUSlots
// along with the observed SHA256 host key fingerprint for TOFU pinning.
func (s *Service) ProbeSSHNode(ctx context.Context, req models.SSHConnectRequest) (*models.SSHProbeResult, error) {
	res, err := s.probeSSHNodeInternal(ctx, req)
	if res == nil {
		return nil, err
	}
	// If validation & SSRF checks passed and only the remote dial/handshake/probe failed,
	// return Reachable=false with sanitized Error unless it's a strict security rejection.
	if err != nil {
		if errors.Is(err, sshtunnel.ErrHostAccessDenied) ||
			errors.Is(err, sshtunnel.ErrLocalKeyAccessDenied) ||
			errors.Is(err, sshtunnel.ErrInvalidSSHCommand) ||
			errors.Is(err, sshtunnel.ErrUnsafeWorkDir) ||
			errors.Is(err, sshtunnel.ErrPuTTYKeyUnsupported) ||
			errors.Is(err, sshtunnel.ErrHostKeyMismatch) {
			return res, err
		}
		return res, nil
	}
	return res, nil
}

type resolvedSSHTarget struct {
	AccountID  string
	Host       string
	Port       int
	User       string
	AuthMode   string
	KeyName    string
	WorkDir    string
	ProxyURL   string
	ExpectedFP string
	PinnedAlgo string
	SecretObj  SSHSecretPayload
}

func (s *Service) resolveSSHConnectRequest(ctx context.Context, req models.SSHConnectRequest) (*resolvedSSHTarget, error) {
	var (
		host string
		port int
		user string
		err  error
	)

	var existingByID *models.Account
	if aid := strings.TrimSpace(req.AccountID); aid != "" {
		acc, gErr := s.st.GetAccount(ctx, aid)
		if gErr != nil {
			return nil, gErr
		}
		if acc == nil {
			return nil, fmt.Errorf("pool: account %q not found", aid)
		}
		if acc.EffectiveProvider() != models.ProviderSSH {
			return nil, fmt.Errorf("pool: account %q is not an SSH GPU host", aid)
		}
		existingByID = acc
	}

	rawCmd := strings.TrimSpace(req.SSHCommand)
	rawHost := strings.TrimSpace(req.Host)

	switch {
	case rawCmd != "":
		host, port, user, err = sshtunnel.ParseSSHCommand(rawCmd)
		if err != nil {
			return nil, err
		}
	case rawHost != "":
		// Allow users who paste `ssh ...` or `user@host:port` into the host field too.
		if strings.HasPrefix(strings.ToLower(rawHost), "ssh ") ||
			strings.HasPrefix(strings.ToLower(rawHost), "ssh://") ||
			strings.Contains(rawHost, "@") ||
			strings.Count(rawHost, ":") == 1 {
			host, port, user, err = sshtunnel.ParseSSHCommand(rawHost)
			if err != nil {
				return nil, err
			}
			if req.Port > 0 {
				port = req.Port
			}
			if strings.TrimSpace(req.User) != "" {
				user = strings.TrimSpace(req.User)
			}
		} else {
			host = rawHost
			port = req.Port
			if port == 0 {
				port = 22
			}
			user = strings.TrimSpace(req.User)
			if user == "" {
				user = "root"
			}
		}
	case existingByID != nil && existingByID.ProviderMeta != nil && strings.TrimSpace(existingByID.ProviderMeta.SSHHost) != "":
		host = strings.TrimSpace(existingByID.ProviderMeta.SSHHost)
		port = req.Port
		if port == 0 {
			port = existingByID.ProviderMeta.SSHPort
		}
		if port == 0 {
			port = 22
		}
		user = strings.TrimSpace(req.User)
		if user == "" {
			user = strings.TrimSpace(existingByID.ProviderMeta.SSHUser)
		}
		if user == "" {
			user = "root"
		}
	default:
		return nil, fmt.Errorf("%w: ssh_command or host is required", sshtunnel.ErrInvalidSSHCommand)
	}

	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("%w: port %d out of range 1..65535", sshtunnel.ErrInvalidSSHCommand, port)
	}
	if err := sshtunnel.ValidateSSHHost(host); err != nil {
		return nil, err
	}
	if err := sshtunnel.ValidateSSHUser(user); err != nil {
		return nil, err
	}

	// Enforce SSRF policy: allow LAN/loopback in desktop/local mode, block in `--mode cloud`!
	allowPrivateLAN := !s.IsCloudMode()
	if err := sshtunnel.ValidateHostAccess(host, allowPrivateLAN); err != nil {
		return nil, err
	}

	// Resolve optional local ~/.ssh/<key> path (strictly desktop/local mode only).
	privKeyPEM := req.PrivateKey
	keyName := ""
	if keyPath := strings.TrimSpace(req.PrivateKeyPath); keyPath != "" {
		if s.IsCloudMode() {
			return nil, fmt.Errorf("%w: local ~/.ssh key files are disabled in cloud mode", sshtunnel.ErrHostAccessDenied)
		}
		if strings.TrimSpace(privKeyPEM) == "" {
			loadedPEM, loadedName, kErr := sshtunnel.ReadLocalSSHKey(keyPath)
			if kErr != nil {
				return nil, kErr
			}
			privKeyPEM = loadedPEM
			keyName = loadedName
		}
	}
	if strings.TrimSpace(privKeyPEM) != "" {
		if _, nErr := sshtunnel.NormalizePrivateKeyPEM(privKeyPEM); nErr != nil {
			return nil, nErr
		}
		if keyName == "" {
			keyName = "custom-key"
		}
	}

	password := req.Password
	passphrase := req.PrivateKeyPassphrase

	// Support editing an existing SSH node while preserving stored credentials (either all secrets
	// via KeepExistingSecret OR individually via KeepExistingKey / KeepExistingPassword for partial rotation, P2-3).
	// Security invariant: NEVER reuse stored password/passphrase when target host, port, or user changed,
	// otherwise modifying the target host could exfiltrate plaintext passwords to an arbitrary server.
	wantKeepPass := (req.KeepExistingSecret || req.KeepExistingPassword) && password == ""
	wantKeepKey := (req.KeepExistingSecret || req.KeepExistingKey) && privKeyPEM == ""
	if existingByID != nil && (wantKeepPass || wantKeepKey) {
		rawSec, _, secErr := s.AcquireProviderSecret(ctx, existingByID.ID)
		if secErr != nil {
			return nil, fmt.Errorf("pool: load existing SSH credentials: %w", secErr)
		}
		prevCred, pErr := ParseSSHSecret(rawSec)
		if pErr != nil {
			return nil, pErr
		}
		targetChanged := existingByID.ProviderMeta == nil ||
			!strings.EqualFold(strings.TrimSpace(existingByID.ProviderMeta.SSHHost), host) ||
			existingByID.ProviderMeta.SSHPort != port ||
			strings.TrimSpace(existingByID.ProviderMeta.SSHUser) != user
		if targetChanged && ((wantKeepPass && prevCred.Password != "") || (wantKeepKey && prevCred.Passphrase != "")) {
			return nil, errors.New("pool: SSH host, port, or user changed — please re-enter your password/passphrase instead of reusing saved secrets")
		}
		if wantKeepPass {
			password = prevCred.Password
		}
		if wantKeepKey {
			privKeyPEM = prevCred.PrivateKey
			if passphrase == "" {
				passphrase = prevCred.Passphrase
			}
			if existingByID.ProviderMeta != nil && existingByID.ProviderMeta.SSHKeyName != "" {
				keyName = existingByID.ProviderMeta.SSHKeyName
			}
		}
	}

	authMode := strings.ToLower(strings.TrimSpace(req.AuthMode))
	hasKey := strings.TrimSpace(privKeyPEM) != ""
	hasPass := password != ""
	switch authMode {
	case "":
		switch {
		case hasKey && hasPass:
			authMode = "both"
		case hasKey:
			authMode = "key"
		case hasPass:
			authMode = "password"
		default:
			return nil, errors.New("pool: invalid SSH credentials: either password or private_key is required")
		}
	case "key", "private_key":
		authMode = "key"
		if !hasKey {
			return nil, errors.New("pool: invalid SSH credentials: private_key is required for key auth_mode")
		}
		password = ""
	case "password":
		if !hasPass {
			return nil, errors.New("pool: invalid SSH credentials: password is required for password auth_mode")
		}
		privKeyPEM = ""
		passphrase = ""
		keyName = ""
	case "both", "key+password":
		authMode = "both"
		if !hasKey && !hasPass {
			return nil, errors.New("pool: invalid SSH credentials: provide private_key and/or password")
		}
		if hasKey && !hasPass {
			authMode = "key"
		} else if !hasKey && hasPass {
			authMode = "password"
		}
	default:
		return nil, fmt.Errorf("pool: invalid ssh auth_mode %q (expected password, key, or both)", req.AuthMode)
	}

	workDir := strings.TrimSpace(req.WorkDir)
	if workDir == "" && existingByID != nil && existingByID.ProviderMeta != nil {
		workDir = strings.TrimSpace(existingByID.ProviderMeta.SSHWorkDir)
	}
	if workDir == "" {
		workDir = defaultSSHWorkDir
	}
	// Pre-validate workspace path safety (allowing `~/.colabhive_work*` or `/root/autodl-tmp/.colabhive_work`).
	if _, err := expandAndValidateWorkDir(workDir, user, ""); err != nil {
		return nil, err
	}

	var proxyURL string
	proxyID := strings.TrimSpace(req.ProxyID)
	if !req.ClearProxy && proxyID == "" && existingByID != nil && (req.KeepExistingSecret || req.KeepExistingKey || req.KeepExistingPassword) {
		proxyID = strings.TrimSpace(existingByID.ProxyID)
	}
	if req.ClearProxy {
		proxyID = ""
	}
	if proxyID != "" {
		p, pErr := s.st.GetProxy(ctx, proxyID)
		if pErr != nil || p == nil {
			return nil, fmt.Errorf("pool: proxy %q not found", proxyID)
		}
		proxyURL = p.URL
	}

	expectedFP := strings.TrimSpace(req.ExpectedHostKeyFP)
	pinnedAlgo := ""
	if req.TrustNewHostKey {
		// Pin to the exact user-confirmed new fingerprint if provided (eliminates TOCTOU!).
		// Only leave empty when caller explicitly requested discovery without a prior fingerprint.
		expectedFP = strings.TrimSpace(req.ExpectedHostKeyFP)
	} else if expectedFP == "" && existingByID != nil && existingByID.ProviderMeta != nil {
		// Pin against previously trusted fingerprint only when host+port are unchanged.
		if strings.EqualFold(existingByID.ProviderMeta.SSHHost, host) && existingByID.ProviderMeta.SSHPort == port {
			expectedFP = strings.TrimSpace(existingByID.ProviderMeta.SSHHostKeyFP)
			pinnedAlgo = strings.TrimSpace(existingByID.ProviderMeta.SSHHostKeyAlgo)
		}
	}

	secretObj := SSHSecretPayload{
		Password:   password,
		PrivateKey: privKeyPEM,
		Passphrase: passphrase,
	}

	return &resolvedSSHTarget{
		AccountID:  strings.TrimSpace(req.AccountID),
		Host:       host,
		Port:       port,
		User:       user,
		AuthMode:   authMode,
		KeyName:    keyName,
		WorkDir:    workDir,
		ProxyURL:   proxyURL,
		ExpectedFP: expectedFP,
		PinnedAlgo: pinnedAlgo,
		SecretObj:  secretObj,
	}, nil
}

func (s *Service) probeSSHNodeInternal(ctx context.Context, req models.SSHConnectRequest) (*models.SSHProbeResult, error) {
	target, err := s.resolveSSHConnectRequest(ctx, req)
	if err != nil {
		return nil, err
	}

	cfg := sshtunnel.Config{
		Host:              target.Host,
		Port:              target.Port,
		User:              target.User,
		Password:          target.SecretObj.Password,
		PrivateKeyPEM:     target.SecretObj.PrivateKey,
		KeyPassphrase:     target.SecretObj.Passphrase,
		ExpectedHostKeyFP: target.ExpectedFP,
		PinnedHostKeyAlgo: target.PinnedAlgo,
		Timeout:           externalProbeTimeout,
		KeepAliveInterval: -1, // Short-lived probe connection
		ProxyURL:          target.ProxyURL,
		BlockPrivateLAN:   s.IsCloudMode(),
	}

	// Validate private key parsing upfront so malformed/encrypted PEM keys return clear errors.
	if _, err := sshtunnel.NewClient(cfg); err != nil {
		safeErr := sanitizeSSHError(err, target.SecretObj)
		if errors.Is(err, sshtunnel.ErrPassphraseRequired) || errors.Is(err, sshtunnel.ErrInvalidPassphrase) {
			return &models.SSHProbeResult{
				Reachable:       false,
				Host:            target.Host,
				Port:            target.Port,
				User:            target.User,
				AuthModeUsed:    target.AuthMode,
				NeedsPassphrase: true,
				WorkDir:         target.WorkDir,
				Error:           safeErr.Error(),
				CheckedAt:       s.now(),
			}, safeErr
		}
		return nil, fmt.Errorf("pool: invalid ssh configuration: %w", safeErr)
	}

	start := time.Now()
	client, dialErr := sshtunnel.Dial(ctx, cfg)
	latencyMs := time.Since(start).Milliseconds()
	if latencyMs <= 0 {
		latencyMs = 1
	}

	now := s.now()
	if dialErr != nil {
		safeErr := sanitizeSSHError(dialErr, target.SecretObj)
		probeRes := &models.SSHProbeResult{
			Reachable:         false,
			Host:              target.Host,
			Port:              target.Port,
			User:              target.User,
			AuthModeUsed:      target.AuthMode,
			ExpectedHostKeyFP: target.ExpectedFP,
			HostKeyChanged:    errors.Is(dialErr, sshtunnel.ErrHostKeyMismatch),
			WorkDir:           target.WorkDir,
			LatencyMs:         latencyMs,
			Error:             safeErr.Error(),
			CheckedAt:         now,
		}
		var mismatch *sshtunnel.HostKeyMismatchError
		if errors.As(dialErr, &mismatch) && mismatch != nil {
			probeRes.HostKeyChanged = true
			probeRes.HostKeyFP = mismatch.ObservedFP
			probeRes.ExpectedHostKeyFP = mismatch.ExpectedFP
			probeRes.HostKeyAlgo = mismatch.ObservedAlgo
		}
		return probeRes, safeErr
	}
	defer func() { _ = client.Close() }()

	probeInfo, probeErr := sshtunnel.ProbeNode(ctx, client, target.WorkDir)
	latencyMs = time.Since(start).Milliseconds()
	if latencyMs <= 0 {
		latencyMs = 1
	}
	if probeErr != nil {
		safeErr := sanitizeSSHError(probeErr, target.SecretObj)
		return &models.SSHProbeResult{
			Reachable:    false,
			Host:         target.Host,
			Port:         target.Port,
			User:         target.User,
			AuthModeUsed: target.AuthMode,
			HostKeyFP:    client.ObservedHostKeyFP(),
			WorkDir:      target.WorkDir,
			LatencyMs:    latencyMs,
			Error:        safeErr.Error(),
			CheckedAt:    now,
		}, safeErr
	}

	slots, freeCount := mapProbeGPUSlots(probeInfo.GPUs)
	disks := mapProbeDiskMounts(probeInfo.Disks)
	fp := probeInfo.HostKeyFP
	if fp == "" {
		fp = client.ObservedHostKeyFP()
	}

	pythonPath := probeInfo.PythonPath
	if pythonPath == "" && probeInfo.HasPython3 {
		pythonPath = "python3"
	}

	return &models.SSHProbeResult{
		Reachable:          true,
		Host:               target.Host,
		Port:               target.Port,
		User:               target.User,
		AuthModeUsed:       target.AuthMode,
		HostKeyFP:          fp,
		HostKeyAlgo:        client.ObservedHostKeyAlgo(),
		Hostname:           probeInfo.Hostname,
		OSInfo:             probeInfo.OS,
		Arch:               probeInfo.Arch,
		CUDAVersion:        probeInfo.CUDAVersion,
		DriverVersion:      probeInfo.DriverVersion,
		PythonPath:         pythonPath,
		PythonVersion:      probeInfo.PythonVersion,
		HasJupyter:         probeInfo.HasJupyter,
		HasPyTorch:         probeInfo.HasPyTorch,
		HasUV:              probeInfo.HasUV,
		HasDocker:          probeInfo.HasDocker,
		HasOllama:          probeInfo.HasOllama,
		WorkDir:            target.WorkDir,
		RecommendedWorkDir: probeInfo.RecommendedWorkDir,
		DiskFreeGB:         probeInfo.FreeDiskGB,
		DiskUsedGB:         probeInfo.DiskUsedGB,
		DiskTotalGB:        probeInfo.DiskTotalGB,
		Disks:              disks,
		RAMTotalGB:         probeInfo.RAMTotalGB,
		RAMUsedGB:          probeInfo.RAMUsedGB,
		RAMFreeGB:          probeInfo.RAMFreeGB,
		CPUCores:           probeInfo.CPUCores,
		CPUModel:           probeInfo.CPUModel,
		LoadAvg1m:          probeInfo.LoadAvg1m,
		GPUCount:           len(slots),
		FreeGPUCount:       freeCount,
		GPUs:               slots,
		LatencyMs:          latencyMs,
		CheckedAt:          now,
	}, nil
}

// DiscoverLocalSSH returns metadata for local SSH private keys in ~/.ssh and Host entries in
// ~/.ssh/config on desktop/local workstations. Strictly blocked in `--mode cloud`.
func (s *Service) DiscoverLocalSSH(_ context.Context) (*sshtunnel.LocalSSHDiscovery, error) {
	if s.IsCloudMode() {
		return nil, fmt.Errorf("%w: local ~/.ssh discovery is disabled in cloud mode", sshtunnel.ErrHostAccessDenied)
	}
	return sshtunnel.DiscoverLocalSSH()
}

// ConnectSSHNode probes the SSH GPU host live (pinning its TOFU SHA256 host key fingerprint),
// encrypts credentials as an AES-256-GCM JSON blob inside EncryptedProviderSecret, and persists
// a managed ProviderSSH account in the pool.
func (s *Service) ConnectSSHNode(ctx context.Context, req models.SSHConnectRequest) (*models.Account, error) {
	target, err := s.resolveSSHConnectRequest(ctx, req)
	if err != nil {
		return nil, err
	}

	probe, probeErr := s.probeSSHNodeInternal(ctx, req)
	if probeErr != nil {
		return nil, fmt.Errorf("pool: ssh connect probe failed: %w", probeErr)
	}
	if probe == nil || !probe.Reachable {
		errMsg := "remote SSH host unreachable"
		if probe != nil && probe.Error != "" {
			errMsg = probe.Error
		}
		return nil, fmt.Errorf("pool: ssh connect failed: %s", errMsg)
	}

	secretBytes, err := json.Marshal(target.SecretObj)
	if err != nil {
		return nil, fmt.Errorf("pool: encode ssh secret: %w", err)
	}

	currency := strings.ToUpper(strings.TrimSpace(req.Currency))
	if currency == "" {
		currency = "USD"
	}
	if currency != "USD" && currency != "CNY" {
		return nil, fmt.Errorf("pool: invalid currency %q (expected USD or CNY)", req.Currency)
	}
	if req.PricePerHr < 0 || math.IsNaN(req.PricePerHr) || math.IsInf(req.PricePerHr, 0) {
		return nil, errors.New("pool: invalid price_per_hr (must be non-negative)")
	}

	vendor := strings.TrimSpace(req.RemoteVendor)
	if vendor == "" {
		vendor = inferSSHVendor(target.Host)
	}

	syntheticEmail := fmt.Sprintf("ssh://%s@%s:%d", target.User, target.Host, target.Port)
	now := s.now()

	s.emailUpsertMu.Lock()
	var existing *models.Account
	if target.AccountID != "" {
		existing, _ = s.st.GetAccount(ctx, target.AccountID)
	}
	if existing == nil {
		existing, _ = s.st.GetAccountByEmail(ctx, syntheticEmail)
	}
	targetID := models.NewPrefixedID("acc_")
	if existing != nil {
		targetID = existing.ID
	}

	// Seal SSH credentials with v2 AAD bound to (accountID, host, port, user) so ciphertexts
	// cannot be transplanted between account rows or redirected to attacker-controlled hosts.
	aad := sshSecretAAD(targetID, target.Host, target.Port, target.User)
	encSecret, err := s.cipher.EncryptStringWithAAD(string(secretBytes), aad)
	if err != nil {
		s.emailUpsertMu.Unlock()
		return nil, fmt.Errorf("pool: encrypt ssh secret: %w", err)
	}
	mu := s.accountMutex(targetID)
	mu.Lock()

	var acc *models.Account
	if existing != nil {
		if fresh, fErr := s.st.GetAccount(ctx, targetID); fErr == nil && fresh != nil {
			acc = fresh
		} else {
			acc = existing
		}
	} else {
		acc = &models.Account{
			ID:               targetID,
			Email:            syntheticEmail,
			Provider:         models.ProviderSSH,
			SubscriptionTier: models.TierFree,
			Health:           models.HealthHealthy,
			Enabled:          true,
			Priority:         10,
			CreatedAt:        now,
		}
	}

	label := strings.TrimSpace(req.Alias)
	if req.ClearAlias {
		label = ""
	} else if label == "" && existing != nil && strings.TrimSpace(existing.Alias) != "" {
		label = strings.TrimSpace(existing.Alias)
	}
	if label == "" {
		if probe.GPUCount > 0 && len(probe.GPUs) > 0 {
			label = fmt.Sprintf("%s %dx %s", vendor, probe.GPUCount, probe.GPUs[0].Tier)
		} else if probe.Hostname != "" {
			label = fmt.Sprintf("%s (%s)", vendor, probe.Hostname)
		} else {
			label = fmt.Sprintf("%s (%s:%d)", vendor, target.Host, target.Port)
		}
	}

	acc.Provider = models.ProviderSSH
	acc.Email = syntheticEmail
	acc.DisplayName = label
	if req.ClearAlias {
		acc.Alias = ""
	} else {
		acc.Alias = label
	}
	if req.ClearNotes {
		acc.Notes = ""
	} else if strings.TrimSpace(req.Notes) != "" {
		acc.Notes = strings.TrimSpace(req.Notes)
	} else if acc.Notes == "" && probe.GPUCount > 0 && len(probe.GPUs) > 0 {
		acc.Notes = fmt.Sprintf("%dx %s via SSH", probe.GPUCount, probe.GPUs[0].Name)
	}
	if len(req.Groups) > 0 {
		acc.Groups = uniqueStrings(req.Groups)
	}
	if len(req.Tags) > 0 {
		acc.Tags = uniqueStrings(req.Tags)
	}
	if req.ClearProxy {
		acc.ProxyID = ""
	} else if strings.TrimSpace(req.ProxyID) != "" {
		acc.ProxyID = strings.TrimSpace(req.ProxyID)
	} else if target.AccountID != "" && !req.KeepExistingSecret && !req.KeepExistingKey && !req.KeepExistingPassword {
		acc.ProxyID = ""
	}

	maxVMs := probe.GPUCount
	if maxVMs < 1 {
		maxVMs = 1
	}
	if !acc.CustomMaxConcurrentVMs || acc.MaxConcurrentVMs <= 0 {
		acc.MaxConcurrentVMs = maxVMs
	}
	acc.EncryptedProviderSecret = encSecret
	acc.EncryptedAccessToken = ""
	acc.EncryptedRefreshToken = ""
	acc.OAuthClientID = ""
	acc.OAuthClientSecret = ""
	acc.IsContributor = false

	defaultGPUName := ""
	if len(probe.GPUs) > 0 {
		defaultGPUName = probe.GPUs[0].Name
	}

	pinnedFP := probe.HostKeyFP
	if pinnedFP == "" {
		pinnedFP = target.ExpectedFP
	}
	pinnedAlgo := probe.HostKeyAlgo
	if pinnedAlgo == "" {
		pinnedAlgo = target.PinnedAlgo
	}
	effectiveWorkDir := target.WorkDir
	if strings.TrimSpace(req.WorkDir) == "" &&
		(effectiveWorkDir == "" || effectiveWorkDir == defaultSSHWorkDir) &&
		strings.TrimSpace(probe.RecommendedWorkDir) != "" &&
		sshtunnel.ValidateSafeWorkDir(strings.TrimSpace(probe.RecommendedWorkDir)) == nil {
		effectiveWorkDir = strings.TrimSpace(probe.RecommendedWorkDir)
	}

	effectiveRentalExpires := req.RentalExpiresAt
	if req.ClearRentalExpiresAt {
		effectiveRentalExpires = nil
	}
	effectiveAutoTerminate := req.AutoTerminateIdle
	if req.AutoTerminateIdleOpt != nil {
		effectiveAutoTerminate = *req.AutoTerminateIdleOpt
	} else if !req.AutoTerminateIdle && existing != nil && existing.ProviderMeta != nil {
		// Preserve existing API/MCP-configured auto_terminate_idle when editing via UI modal (D-4).
		effectiveAutoTerminate = existing.ProviderMeta.AutoTerminateIdle
	}

	acc.ProviderMeta = &models.ProviderAccountMeta{
		Username:           target.User,
		CostUSDPerHr:       req.PricePerHr,
		DefaultGPUName:     defaultGPUName,
		SSHHost:            target.Host,
		SSHPort:            target.Port,
		SSHUser:            target.User,
		SSHAuthMode:        target.AuthMode,
		SSHKeyName:         target.KeyName,
		SSHHostKeyFP:       pinnedFP,
		SSHHostKeyAlgo:     pinnedAlgo,
		SSHWorkDir:         effectiveWorkDir,
		GPUCount:           probe.GPUCount,
		FreeGPUCount:       probe.FreeGPUCount,
		GPUSlots:           probe.GPUs,
		RentalExpiresAt:    effectiveRentalExpires,
		Currency:           currency,
		AutoTerminateIdle:  effectiveAutoTerminate,
		RemoteVendor:       vendor,
		Hostname:           probe.Hostname,
		OSInfo:             probe.OSInfo,
		Arch:               probe.Arch,
		CUDAVersion:        probe.CUDAVersion,
		DriverVersion:      probe.DriverVersion,
		CPUCores:           probe.CPUCores,
		CPUModel:           probe.CPUModel,
		LoadAvg1m:          probe.LoadAvg1m,
		RAMTotalGB:         probe.RAMTotalGB,
		RAMUsedGB:          probe.RAMUsedGB,
		RAMFreeGB:          probe.RAMFreeGB,
		DiskTotalGB:        probe.DiskTotalGB,
		DiskUsedGB:         probe.DiskUsedGB,
		DiskFreeGB:         probe.DiskFreeGB,
		Disks:              probe.Disks,
		RecommendedWorkDir: probe.RecommendedWorkDir,
		PythonPath:         probe.PythonPath,
		PythonVersion:      probe.PythonVersion,
		HasJupyter:         probe.HasJupyter,
		HasPyTorch:         probe.HasPyTorch,
		HasUV:              probe.HasUV,
		HasDocker:          probe.HasDocker,
		HasOllama:          probe.HasOllama,
		LastLatencyMs:      probe.LatencyMs,
	}

	acc.GPUEntitlements = buildSSHGPUEntitlements(probe.GPUs, now)
	acc.Enabled = true
	acc.CooldownUntil = nil
	if req.RentalExpiresAt != nil && !now.Before(*req.RentalExpiresAt) {
		acc.Health = HealthExpired
		acc.HealthReason = "SSH rental period has expired"
	} else {
		acc.Health = models.HealthHealthy
		acc.HealthReason = ""
	}
	acc.LastPolledAt = &now
	acc.UpdatedAt = now
	s.recomputeAccountDerivedFields(ctx, acc)

	saveErr := s.st.SaveAccount(ctx, acc)
	mu.Unlock()
	s.emailUpsertMu.Unlock()
	if saveErr != nil {
		return nil, saveErr
	}

	if loaded, lErr := s.GetAccount(ctx, acc.ID); lErr == nil && loaded != nil {
		acc = loaded
	}
	s.publish(models.WSEventAccountUpdated, acc)
	if summary, sErr := s.GetQuotaSummary(ctx); sErr == nil {
		s.publish(models.WSEventQuotaUpdated, summary)
	}
	return acc, nil
}

// ErrWorkspaceDrainFailed reports that active sessions could not be drained before a workspace wipe,
// so the wipe was aborted without touching the remote host.
var ErrWorkspaceDrainFailed = errors.New("pool: failed to drain active sessions before workspace wipe")

// SetAccountMaintenanceGuard registers a callback (typically runtime.Engine.BeginAccountMaintenance)
// that fences an account against new session allocation / reuse while a destructive maintenance
// operation (drain + remote workspace wipe + post-wipe probe) is in progress. The returned func
// releases the fence and MUST be safe to call exactly once.
func (s *Service) SetAccountMaintenanceGuard(fn func(accountID string) func()) {
	s.drainerMu.Lock()
	s.maintenanceGuard = fn
	s.drainerMu.Unlock()
}

// EnsureAccountMaintenanceGuard registers fn only when no maintenance guard has been configured yet.
func (s *Service) EnsureAccountMaintenanceGuard(fn func(accountID string) func()) {
	s.drainerMu.Lock()
	if s.maintenanceGuard == nil {
		s.maintenanceGuard = fn
	}
	s.drainerMu.Unlock()
}

func (s *Service) getAccountMaintenanceGuard() func(accountID string) func() {
	s.drainerMu.RLock()
	fn := s.maintenanceGuard
	s.drainerMu.RUnlock()
	return fn
}

// WipeAccountWorkspace drains active sessions on accountID and performs provider-specific
// pre-checkout privacy cleanup:
//   - ProviderSSH: connects with pinned TOFU host key and wipes ONLY the dedicated `~/.colabhive_work`
//     directory via sshtunnel.WipeWorkspace (never `/`, `$HOME`, or protected directories).
//   - ProviderColab: ephemeral VMs; active sessions are drained and unassigned.
//
// Safety ordering (M-P0-08):
//  1. Provider support and SSH connection/work-dir metadata are validated BEFORE any session is drained,
//     so an unsupported or misconfigured account never loses its running workloads for nothing.
//  2. The account maintenance fence is held across drain + remote wipe + post-wipe probe so no new
//     session can be scheduled onto (or reuse) the account mid-wipe. s.accountMutex is NEVER held
//     across the drainer (that would deadlock with session rollup reconciliation).
//  3. A drain failure aborts the wipe immediately (nothing is deleted remotely).
func (s *Service) WipeAccountWorkspace(ctx context.Context, accountID string) (*models.ProviderWipeResult, error) {
	targetID := strings.TrimSpace(accountID)
	if targetID == "" {
		return nil, errors.New("pool: empty account id")
	}

	acc, err := s.st.GetAccount(ctx, targetID)
	if err != nil {
		return nil, err
	}
	if acc == nil {
		return nil, fmt.Errorf("pool: account %q not found", targetID)
	}

	start := time.Now()
	prov := acc.EffectiveProvider()
	res := &models.ProviderWipeResult{
		AccountID: targetID,
		Provider:  prov,
	}
	fail := func(err error) (*models.ProviderWipeResult, error) {
		res.Success = false
		res.Error = err.Error()
		res.DurationMs = maxInt64(1, time.Since(start).Milliseconds())
		res.CompletedAt = s.now()
		return res, err
	}

	// 1. Validate provider support BEFORE draining anything.
	if prov != models.ProviderSSH && prov != models.ProviderColab {
		return nil, fmt.Errorf("pool: %w %q for workspace wipe", models.ErrUnsupportedProvider, prov)
	}
	if prov == models.ProviderSSH {
		if err := s.prevalidateSSHWipe(acc); err != nil {
			return fail(err)
		}
	}

	// 2. Hold the account maintenance fence across drain + wipe + post-wipe probe.
	if guard := s.getAccountMaintenanceGuard(); guard != nil {
		if release := guard(targetID); release != nil {
			defer release()
		}
	}

	// 3. Drain active managed sessions; abort on failure (never wipe under a live workload).
	if drainer := s.getSessionDrainer(); drainer != nil {
		if dErr := drainer(ctx, targetID); dErr != nil {
			return fail(fmt.Errorf("%w %q: %w", ErrWorkspaceDrainFailed, targetID, dErr))
		}
	}
	if cErr := ctx.Err(); cErr != nil {
		return fail(cErr)
	}

	switch prov {
	case models.ProviderSSH:
		if err := s.wipeSSHAccountWorkspace(ctx, acc, res); err != nil {
			return fail(err)
		}
	case models.ProviderColab:
		res.Warnings = append(res.Warnings, "Colab VMs are ephemeral; active sessions were drained and unassigned")
	}

	res.Success = true
	res.DurationMs = maxInt64(1, time.Since(start).Milliseconds())
	res.CompletedAt = s.now()
	return res, nil
}

// prevalidateSSHWipe performs every offline safety check for an SSH workspace wipe (connection
// metadata, host egress policy, dedicated work-dir) without touching sessions or the network.
func (s *Service) prevalidateSSHWipe(acc *models.Account) error {
	if acc == nil || acc.ProviderMeta == nil || strings.TrimSpace(acc.ProviderMeta.SSHHost) == "" {
		return errors.New("pool: SSH account is missing connection metadata")
	}
	meta := acc.ProviderMeta
	if err := sshtunnel.ValidateHostAccess(meta.SSHHost, !s.IsCloudMode()); err != nil {
		return err
	}
	rawWorkDir := strings.TrimSpace(meta.SSHWorkDir)
	if rawWorkDir == "" {
		rawWorkDir = defaultSSHWorkDir
	}
	if _, err := expandAndValidateWorkDir(rawWorkDir, meta.SSHUser, ""); err != nil {
		return err
	}
	return nil
}

func (s *Service) wipeSSHAccountWorkspace(ctx context.Context, acc *models.Account, res *models.ProviderWipeResult) error {
	if acc.ProviderMeta == nil || strings.TrimSpace(acc.ProviderMeta.SSHHost) == "" {
		return errors.New("pool: SSH account is missing connection metadata")
	}
	meta := acc.ProviderMeta
	if err := sshtunnel.ValidateHostAccess(meta.SSHHost, !s.IsCloudMode()); err != nil {
		return err
	}

	rawSecret, proxyURL, err := s.AcquireProviderSecret(ctx, acc.ID)
	if err != nil {
		return err
	}
	cred, err := ParseSSHSecret(rawSecret)
	if err != nil {
		return err
	}

	rawWorkDir := strings.TrimSpace(meta.SSHWorkDir)
	if rawWorkDir == "" {
		rawWorkDir = defaultSSHWorkDir
	}
	// Pre-validate before even opening a network connection!
	if _, err := expandAndValidateWorkDir(rawWorkDir, meta.SSHUser, ""); err != nil {
		return err
	}

	cfg := sshtunnel.Config{
		Host:              meta.SSHHost,
		Port:              meta.SSHPort,
		User:              meta.SSHUser,
		Password:          cred.Password,
		PrivateKeyPEM:     cred.PrivateKey,
		KeyPassphrase:     cred.Passphrase,
		ExpectedHostKeyFP: strings.TrimSpace(meta.SSHHostKeyFP), // Strict TOFU host key pinning!
		PinnedHostKeyAlgo: strings.TrimSpace(meta.SSHHostKeyAlgo),
		Timeout:           externalProbeTimeout,
		KeepAliveInterval: -1,
		ProxyURL:          proxyURL,
		BlockPrivateLAN:   s.IsCloudMode(),
	}

	client, err := sshtunnel.Dial(ctx, cfg)
	if err != nil {
		return fmt.Errorf("pool: dial ssh node for wipe: %w", sanitizeSSHError(err, cred))
	}
	defer func() { _ = client.Close() }()

	// Resolve `~/` against remote $HOME when possible, with safe POSIX fallback (`/root` or `/home/<user>`).
	remoteHome := ""
	if strings.HasPrefix(rawWorkDir, "~/") {
		if homeRes, hErr := client.Exec(ctx, `printf '%s\n' "$HOME"`, nil); hErr == nil && homeRes != nil {
			cand := strings.TrimSpace(homeRes.Stdout)
			if strings.HasPrefix(cand, "/") && !strings.ContainsAny(cand, "\r\n \t$~`*?[\\;'\"|&<>(){}") {
				remoteHome = cand
			}
		}
	}

	resolvedWorkDir, err := expandAndValidateWorkDir(rawWorkDir, meta.SSHUser, remoteHome)
	if err != nil {
		return err
	}

	if err := client.WipeWorkspace(ctx, resolvedWorkDir); err != nil {
		return fmt.Errorf("pool: wipe remote workspace %q: %w", resolvedWorkDir, sanitizeSSHError(err, cred))
	}
	res.WipedPaths = []string{resolvedWorkDir}

	// Best-effort refresh of GPU slot & host telemetry state after cleanup.
	if info, pErr := sshtunnel.ProbeNode(ctx, client, rawWorkDir); pErr == nil && info != nil {
		slots, freeCount := mapProbeGPUSlots(info.GPUs)
		s.applySSHProbeToAccountLocked(ctx, acc.ID, slots, freeCount, info.HostKeyFP, info, 0, nil)
	}
	return nil
}

// VerifySSHAccount performs a live 4-step health & hardware diagnostic for an SSH GPU host:
// 1) Network & TOFU fingerprint handshake, 2) Credential auth check, 3) Full hardware probe
// (GPUs, CPU, RAM, Disks, CUDA, Python/PyTorch), 4) Optional Python/CUDA smoke execution.
func (s *Service) VerifySSHAccount(ctx context.Context, accountID string, runKernelSmoke bool) (*models.AccountVerifyResult, error) {
	totalStart := time.Now()
	acc, err := s.st.GetAccount(ctx, strings.TrimSpace(accountID))
	if err != nil {
		return nil, err
	}
	if acc == nil || acc.ProviderMeta == nil {
		return nil, fmt.Errorf("pool: SSH account %q not found or missing metadata", accountID)
	}
	meta := acc.ProviderMeta
	steps := make([]models.VerifyStepResult, 0, 4)

	hostAddr := fmt.Sprintf("%s@%s:%d", meta.SSHUser, meta.SSHHost, meta.SSHPort)
	authLabel := strings.ToUpper(meta.SSHAuthMode)
	if authLabel == "" {
		authLabel = "SSH"
	}

	// Step 1 & 2: Acquire secret + Dial SSH with pinned TOFU host key
	t1 := time.Now()
	if err := sshtunnel.ValidateHostAccess(meta.SSHHost, !s.IsCloudMode()); err != nil {
		steps = append(steps, models.VerifyStepResult{
			ID:         "egress",
			TitleZH:    "SSH 网络与安全策略校验",
			TitleEN:    "SSH Network & Access Policy",
			Status:     models.VerifyStepError,
			DurationMs: maxInt64(1, time.Since(t1).Milliseconds()),
			Summary:    fmt.Sprintf("目标主机 %s 被当前网络策略拦截", hostAddr),
			Detail:     err.Error(),
		})
		return &models.AccountVerifyResult{
			AccountID:       acc.ID,
			Email:           acc.Email,
			OverallOK:       false,
			CheckedAt:       s.now(),
			TotalDurationMs: maxInt64(1, time.Since(totalStart).Milliseconds()),
			Steps:           steps,
			Account:         acc,
		}, nil
	}

	rawSecret, proxyURL, secErr := s.AcquireProviderSecret(ctx, acc.ID)
	if secErr != nil {
		steps = append(steps, models.VerifyStepResult{
			ID:         "oauth",
			TitleZH:    "SSH 登录凭证解密",
			TitleEN:    "SSH Credential Vault Decryption",
			Status:     models.VerifyStepError,
			DurationMs: maxInt64(1, time.Since(t1).Milliseconds()),
			Summary:    "本机加密保险箱中缺少或无法解密 SSH 凭证",
			Detail:     secErr.Error(),
		})
		return &models.AccountVerifyResult{
			AccountID:       acc.ID,
			Email:           acc.Email,
			OverallOK:       false,
			CheckedAt:       s.now(),
			TotalDurationMs: maxInt64(1, time.Since(totalStart).Milliseconds()),
			Steps:           steps,
			Account:         acc,
		}, nil
	}
	cred, parseErr := ParseSSHSecret(rawSecret)
	if parseErr != nil {
		steps = append(steps, models.VerifyStepResult{
			ID:         "oauth",
			TitleZH:    "SSH 登录凭证格式校验",
			TitleEN:    "SSH Credential Validation",
			Status:     models.VerifyStepError,
			DurationMs: maxInt64(1, time.Since(t1).Milliseconds()),
			Summary:    "SSH 凭证不完整，请重新编辑该节点凭证",
			Detail:     parseErr.Error(),
		})
		return &models.AccountVerifyResult{
			AccountID:       acc.ID,
			Email:           acc.Email,
			OverallOK:       false,
			CheckedAt:       s.now(),
			TotalDurationMs: maxInt64(1, time.Since(totalStart).Milliseconds()),
			Steps:           steps,
			Account:         acc,
		}, nil
	}

	cfg := sshtunnel.Config{
		Host:              meta.SSHHost,
		Port:              meta.SSHPort,
		User:              meta.SSHUser,
		Password:          cred.Password,
		PrivateKeyPEM:     cred.PrivateKey,
		KeyPassphrase:     cred.Passphrase,
		ExpectedHostKeyFP: strings.TrimSpace(meta.SSHHostKeyFP),
		PinnedHostKeyAlgo: strings.TrimSpace(meta.SSHHostKeyAlgo),
		Timeout:           externalProbeTimeout,
		KeepAliveInterval: -1,
		ProxyURL:          proxyURL,
		BlockPrivateLAN:   s.IsCloudMode(),
	}

	client, dialErr := sshtunnel.Dial(ctx, cfg)
	dialMs := maxInt64(1, time.Since(t1).Milliseconds())
	if dialErr != nil {
		safeErr := sanitizeSSHError(dialErr, cred)
		updated, _ := s.applySSHProbeToAccountLocked(ctx, acc.ID, nil, 0, "", nil, dialMs, safeErr)
		if updated != nil {
			acc = updated
		}
		summary := fmt.Sprintf("SSH 握手或认证失败（%s · %s）", hostAddr, authLabel)
		if errors.Is(dialErr, sshtunnel.ErrHostKeyMismatch) {
			summary = "远端主机 SSH 指纹已变化（可能是系统重装或更换机器），请在节点编辑中确认信任新指纹"
		}
		steps = append(steps, models.VerifyStepResult{
			ID:         "egress",
			TitleZH:    "SSH 连通性与 TOFU 主机指纹",
			TitleEN:    "SSH Connectivity & TOFU Host Key",
			Status:     models.VerifyStepError,
			DurationMs: dialMs,
			Summary:    summary,
			Detail:     safeErr.Error(),
		})
		return &models.AccountVerifyResult{
			AccountID:       acc.ID,
			Email:           acc.Email,
			OverallOK:       false,
			CheckedAt:       s.now(),
			TotalDurationMs: maxInt64(1, time.Since(totalStart).Milliseconds()),
			Steps:           steps,
			Account:         acc,
		}, nil
	}
	defer func() { _ = client.Close() }()

	fp := client.ObservedHostKeyFP()
	steps = append(steps,
		models.VerifyStepResult{
			ID:         "egress",
			TitleZH:    "SSH 网络握手与 TOFU 指纹",
			TitleEN:    "SSH Handshake & TOFU Host Key",
			Status:     models.VerifyStepOK,
			DurationMs: dialMs,
			Summary:    fmt.Sprintf("已直连 %s · %d ms · TOFU 指纹校验通过", hostAddr, dialMs),
			Detail:     fp,
		},
		models.VerifyStepResult{
			ID:         "oauth",
			TitleZH:    "SSH 登录认证（密码 / 私钥）",
			TitleEN:    "SSH Authentication (Password / Key)",
			Status:     models.VerifyStepOK,
			DurationMs: 1,
			Summary:    fmt.Sprintf("%s 认证通过 · 凭证已通过 AES-256-GCM 加密保护", authLabel),
		},
	)

	// Step 3: Live Hardware Probe (GPU + CPU + RAM + Disk + CUDA)
	t3 := time.Now()
	info, probeErr := sshtunnel.ProbeNode(ctx, client, meta.SSHWorkDir)
	probeMs := maxInt64(1, time.Since(t3).Milliseconds())
	if probeErr != nil {
		safeErr := sanitizeSSHError(probeErr, cred)
		updated, _ := s.applySSHProbeToAccountLocked(ctx, acc.ID, nil, 0, "", nil, dialMs+probeMs, safeErr)
		if updated != nil {
			acc = updated
		}
		steps = append(steps, models.VerifyStepResult{
			ID:         "quota",
			TitleZH:    "显卡 / CPU / 内存 / 磁盘探测",
			TitleEN:    "GPU / CPU / RAM / Disk Telemetry Probe",
			Status:     models.VerifyStepError,
			DurationMs: probeMs,
			Summary:    "远端硬件探测失败",
			Detail:     safeErr.Error(),
		})
		return &models.AccountVerifyResult{
			AccountID:       acc.ID,
			Email:           acc.Email,
			OverallOK:       false,
			CheckedAt:       s.now(),
			TotalDurationMs: maxInt64(1, time.Since(totalStart).Milliseconds()),
			Steps:           steps,
			Account:         acc,
		}, nil
	}

	slots, freeCount := mapProbeGPUSlots(info.GPUs)
	if info.HostKeyFP != "" {
		fp = info.HostKeyFP
	}
	if updated, uErr := s.applySSHProbeToAccountLocked(ctx, acc.ID, slots, freeCount, fp, info, dialMs+probeMs, nil); uErr == nil && updated != nil {
		acc = updated
	}

	var specParts []string
	if len(slots) > 0 {
		specParts = append(specParts, fmt.Sprintf("%d/%d 张 %s 空闲", freeCount, len(slots), slots[0].Name))
	} else {
		specParts = append(specParts, "纯 CPU 节点 (0 GPU)")
	}
	if info.CPUCores > 0 {
		specParts = append(specParts, fmt.Sprintf("%d vCPU", info.CPUCores))
	}
	if info.RAMTotalGB > 0 {
		specParts = append(specParts, fmt.Sprintf("内存 %.1f/%.0f GB 可用", info.RAMFreeGB, info.RAMTotalGB))
	}
	if info.DiskTotalGB > 0 {
		specParts = append(specParts, fmt.Sprintf("硬盘 %.1f/%.0f GB 剩余", info.FreeDiskGB, info.DiskTotalGB))
	} else if info.FreeDiskGB > 0 {
		specParts = append(specParts, fmt.Sprintf("硬盘 %.1f GB 剩余", info.FreeDiskGB))
	}
	if info.CUDAVersion != "" {
		specParts = append(specParts, "CUDA "+info.CUDAVersion)
	}
	steps = append(steps, models.VerifyStepResult{
		ID:         "quota",
		TitleZH:    "硬件配置与资源余量实时探测",
		TitleEN:    "Live GPU / CPU / RAM / Disk Telemetry",
		Status:     models.VerifyStepOK,
		DurationMs: probeMs,
		Summary:    strings.Join(specParts, " · "),
		Detail:     fmt.Sprintf("host=%s os=%s python=%s", info.Hostname, info.OS, info.PythonPath),
	})

	// Step 4: Optional Python + CUDA Smoke Execution
	kernelStdout := ""
	if runKernelSmoke {
		t4 := time.Now()
		smokeCmd := `export PATH="$HOME/miniconda3/bin:$HOME/anaconda3/bin:/opt/conda/bin:$HOME/.local/bin:$PATH"
python3 - <<'CH_SMOKE_PY' 2>&1
import sys, platform
print('Python', sys.version.split()[0], platform.machine())
try:
    import torch
    avail = torch.cuda.is_available()
    print('PyTorch', torch.__version__, 'CUDA:', avail, 'Devices:', torch.cuda.device_count() if avail else 0)
except Exception:
    print('PyTorch: not installed')
CH_SMOKE_PY`
		smokeRes, smokeErr := client.Exec(ctx, smokeCmd, nil)
		smokeMs := maxInt64(1, time.Since(t4).Milliseconds())
		if smokeRes != nil {
			kernelStdout = smokeRes.Stdout
		}
		if smokeErr != nil {
			steps = append(steps, models.VerifyStepResult{
				ID:         "kernel_smoke",
				TitleZH:    "远端 Python / CUDA 试跑",
				TitleEN:    "Remote Python / CUDA Smoke Test",
				Status:     models.VerifyStepError,
				DurationMs: smokeMs,
				Summary:    "远端 Python 试跑失败",
				Detail:     sanitizeSSHError(smokeErr, cred).Error(),
			})
		} else {
			steps = append(steps, models.VerifyStepResult{
				ID:         "kernel_smoke",
				TitleZH:    "远端 Python / CUDA 试跑",
				TitleEN:    "Remote Python / CUDA Smoke Test",
				Status:     models.VerifyStepOK,
				DurationMs: smokeMs,
				Summary:    strings.TrimSpace(strings.ReplaceAll(kernelStdout, "\n", " | ")),
			})
		}
	} else {
		steps = append(steps, models.VerifyStepResult{
			ID:         "kernel_smoke",
			TitleZH:    "远端 Python / CUDA 试跑（按需勾选）",
			TitleEN:    "Remote Python / CUDA Smoke (Optional)",
			Status:     models.VerifyStepSkipped,
			DurationMs: 0,
			Summary:    "只读探测已完成；如需实测 PyTorch/CUDA 环境可勾选试跑",
		})
	}

	overallOK := true
	for _, st := range steps {
		if st.Status == models.VerifyStepError {
			overallOK = false
			break
		}
	}

	return &models.AccountVerifyResult{
		AccountID:       acc.ID,
		Email:           acc.Email,
		OverallOK:       overallOK,
		CheckedAt:       s.now(),
		TotalDurationMs: maxInt64(1, time.Since(totalStart).Milliseconds()),
		Steps:           steps,
		Account:         acc,
		KernelStdout:    kernelStdout,
	}, nil
}

// ============================================================================
// Quota / Telemetry Refresh for v1.2 SSH GPU Providers
// ============================================================================

func (s *Service) refreshSSHAccountQuota(ctx context.Context, id string) (*models.Account, error) {
	acc, err := s.st.GetAccount(ctx, id)
	if err != nil {
		return nil, err
	}
	if acc == nil || acc.ProviderMeta == nil {
		return nil, fmt.Errorf("pool: SSH account %q missing metadata", id)
	}

	now := s.now()
	meta := acc.ProviderMeta

	// Check rental expiration before dialing a potentially terminated/reclaimed rental host.
	if meta.RentalExpiresAt != nil && !now.Before(*meta.RentalExpiresAt) {
		return s.applySSHProbeToAccountLocked(ctx, id, meta.GPUSlots, 0, meta.SSHHostKeyFP, nil, 0, errSSHRentalExpired)
	}

	if err := sshtunnel.ValidateHostAccess(meta.SSHHost, !s.IsCloudMode()); err != nil {
		updated, _ := s.applySSHProbeToAccountLocked(ctx, id, nil, 0, "", nil, 0, err)
		return updated, err
	}

	rawSecret, proxyURL, err := s.AcquireProviderSecret(ctx, id)
	if err != nil {
		updated, _ := s.applySSHProbeToAccountLocked(ctx, id, nil, 0, "", nil, 0, err)
		return updated, err
	}
	cred, err := ParseSSHSecret(rawSecret)
	if err != nil {
		updated, _ := s.applySSHProbeToAccountLocked(ctx, id, nil, 0, "", nil, 0, err)
		return updated, err
	}

	cfg := sshtunnel.Config{
		Host:              meta.SSHHost,
		Port:              meta.SSHPort,
		User:              meta.SSHUser,
		Password:          cred.Password,
		PrivateKeyPEM:     cred.PrivateKey,
		KeyPassphrase:     cred.Passphrase,
		ExpectedHostKeyFP: strings.TrimSpace(meta.SSHHostKeyFP), // Strict TOFU host key pinning!
		PinnedHostKeyAlgo: strings.TrimSpace(meta.SSHHostKeyAlgo),
		Timeout:           externalProbeTimeout,
		KeepAliveInterval: -1,
		ProxyURL:          proxyURL,
		BlockPrivateLAN:   s.IsCloudMode(),
	}

	start := time.Now()
	client, dialErr := sshtunnel.Dial(ctx, cfg)
	if dialErr != nil {
		safeErr := sanitizeSSHError(dialErr, cred)
		updated, _ := s.applySSHProbeToAccountLocked(ctx, id, nil, 0, "", nil, maxInt64(1, time.Since(start).Milliseconds()), safeErr)
		if errors.Is(dialErr, sshtunnel.ErrHostKeyMismatch) {
			return updated, safeErr
		}
		return updated, nil
	}
	defer func() { _ = client.Close() }()

	info, probeErr := sshtunnel.ProbeNode(ctx, client, meta.SSHWorkDir)
	latencyMs := maxInt64(1, time.Since(start).Milliseconds())
	if probeErr != nil {
		safeErr := sanitizeSSHError(probeErr, cred)
		updated, _ := s.applySSHProbeToAccountLocked(ctx, id, nil, 0, "", nil, latencyMs, safeErr)
		return updated, nil
	}

	slots, freeCount := mapProbeGPUSlots(info.GPUs)
	fp := info.HostKeyFP
	if fp == "" {
		fp = client.ObservedHostKeyFP()
	}
	return s.applySSHProbeToAccountLocked(ctx, id, slots, freeCount, fp, info, latencyMs, nil)
}

var errSSHRentalExpired = errors.New("SSH rental period has expired")

func (s *Service) applySSHProbeToAccountLocked(
	ctx context.Context,
	accountID string,
	slots []models.RemoteGPUSlot,
	freeCount int,
	observedFP string,
	info *sshtunnel.NodeProbeInfo,
	latencyMs int64,
	probeErr error,
) (*models.Account, error) {
	mu := s.accountMutex(accountID)
	mu.Lock()
	defer mu.Unlock()

	acc, err := s.st.GetAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if acc.ProviderMeta == nil {
		acc.ProviderMeta = &models.ProviderAccountMeta{}
	}
	now := s.now()
	acc.LastPolledAt = &now
	acc.UpdatedAt = now

	switch {
	case errors.Is(probeErr, errSSHRentalExpired):
		acc.Health = HealthExpired
		acc.HealthReason = "SSH rental period has expired"
		acc.ProviderMeta.FreeGPUCount = 0
	case probeErr != nil:
		acc.Health = HealthUnreachable
		acc.HealthReason = probeErr.Error()
	default:
		acc.ProviderMeta.GPUSlots = slots
		acc.ProviderMeta.GPUCount = len(slots)
		acc.ProviderMeta.FreeGPUCount = freeCount
		if len(slots) > 0 {
			acc.ProviderMeta.DefaultGPUName = slots[0].Name
			if (!acc.CustomMaxConcurrentVMs && len(slots) > acc.MaxConcurrentVMs) || acc.MaxConcurrentVMs <= 0 {
				acc.MaxConcurrentVMs = len(slots)
			}
		} else if acc.MaxConcurrentVMs <= 0 {
			acc.MaxConcurrentVMs = 1
		}
		if acc.ProviderMeta.SSHHostKeyFP == "" && observedFP != "" {
			acc.ProviderMeta.SSHHostKeyFP = observedFP
		}
		if info != nil {
			applyNodeProbeInfoToMeta(acc.ProviderMeta, info, latencyMs)
		} else if latencyMs > 0 {
			acc.ProviderMeta.LastLatencyMs = latencyMs
		}
		acc.GPUEntitlements = buildSSHGPUEntitlements(slots, now)

		if acc.ProviderMeta.RentalExpiresAt != nil && !now.Before(*acc.ProviderMeta.RentalExpiresAt) {
			acc.Health = HealthExpired
			acc.HealthReason = "SSH rental period has expired"
		} else if !acc.Enabled {
			acc.Health = models.HealthPausedManual
			acc.HealthReason = "Manually disabled by administrator"
		} else if acc.ActiveAssignments > 0 {
			acc.Health = models.HealthActiveWorking
			acc.HealthReason = ""
		} else {
			acc.Health = models.HealthHealthy
			acc.HealthReason = ""
		}
	}

	s.recomputeAccountDerivedFields(ctx, acc)
	if err := s.st.SaveAccount(ctx, acc); err != nil {
		return nil, err
	}
	s.publish(models.WSEventAccountUpdated, acc)
	if summary, sErr := s.GetQuotaSummary(ctx); sErr == nil {
		s.publish(models.WSEventQuotaUpdated, summary)
	}
	return acc, nil
}

func applyNodeProbeInfoToMeta(meta *models.ProviderAccountMeta, info *sshtunnel.NodeProbeInfo, latencyMs int64) {
	if meta == nil || info == nil {
		return
	}
	if info.Hostname != "" {
		meta.Hostname = info.Hostname
	}
	if info.OS != "" {
		meta.OSInfo = info.OS
	}
	if info.Arch != "" {
		meta.Arch = info.Arch
	}
	if info.CUDAVersion != "" {
		meta.CUDAVersion = info.CUDAVersion
	}
	if info.DriverVersion != "" {
		meta.DriverVersion = info.DriverVersion
	}
	if info.CPUCores > 0 {
		meta.CPUCores = info.CPUCores
	}
	if info.CPUModel != "" {
		meta.CPUModel = info.CPUModel
	}
	if info.LoadAvg1m >= 0 {
		meta.LoadAvg1m = info.LoadAvg1m
	}
	if info.RAMTotalGB > 0 {
		meta.RAMTotalGB = info.RAMTotalGB
		meta.RAMUsedGB = info.RAMUsedGB
		meta.RAMFreeGB = info.RAMFreeGB
	}
	if info.DiskTotalGB > 0 {
		meta.DiskTotalGB = info.DiskTotalGB
		meta.DiskUsedGB = info.DiskUsedGB
	}
	if info.FreeDiskGB > 0 || info.DiskTotalGB > 0 {
		meta.DiskFreeGB = info.FreeDiskGB
	}
	if len(info.Disks) > 0 {
		meta.Disks = mapProbeDiskMounts(info.Disks)
	}
	if info.RecommendedWorkDir != "" {
		meta.RecommendedWorkDir = info.RecommendedWorkDir
	}
	if info.PythonPath != "" {
		meta.PythonPath = info.PythonPath
	}
	if info.PythonVersion != "" {
		meta.PythonVersion = info.PythonVersion
	}
	meta.HasJupyter = info.HasJupyter
	meta.HasPyTorch = info.HasPyTorch
	meta.HasUV = info.HasUV
	meta.HasDocker = info.HasDocker
	meta.HasOllama = info.HasOllama
	if latencyMs > 0 {
		meta.LastLatencyMs = latencyMs
	}
}

func mapProbeDiskMounts(raw []sshtunnel.DiskMount) []models.RemoteDiskMount {
	if len(raw) == 0 {
		return nil
	}
	out := make([]models.RemoteDiskMount, 0, len(raw))
	for _, d := range raw {
		out = append(out, models.RemoteDiskMount{
			MountPoint:  d.MountPoint,
			Filesystem:  d.Filesystem,
			TotalGB:     d.TotalGB,
			UsedGB:      d.UsedGB,
			FreeGB:      d.FreeGB,
			UsedPct:     d.UsedPct,
			Writable:    d.Writable,
			Recommended: d.Recommended,
		})
	}
	return out
}

// ============================================================================
// Admission Control for v1.2 SSH GPU Providers
// ============================================================================

func (s *Service) canScheduleExternalAccount(acc *models.Account, requested models.AcceleratorType) (bool, string) {
	now := s.now()
	prov := acc.EffectiveProvider()

	if !acc.Enabled {
		return false, "account is disabled"
	}
	if acc.Guardrails.Paused {
		return false, "account scheduling is paused by guardrails"
	}
	if acc.CooldownUntil != nil && now.Before(*acc.CooldownUntil) {
		return false, fmt.Sprintf("account in cooldown until %s", acc.CooldownUntil.Format(time.RFC3339))
	}

	// Only HEALTHY and ACTIVE_WORKING are schedulable for external providers.
	switch acc.Health {
	case models.HealthHealthy, models.HealthActiveWorking:
	default:
		return false, fmt.Sprintf("account health is %s", acc.Health)
	}

	if acc.Guardrails.ExpiresAt != nil && !now.Before(*acc.Guardrails.ExpiresAt) {
		return false, "account authorization has expired"
	}
	if acc.Guardrails.ScheduleWindow != nil && acc.Guardrails.ScheduleWindow.Enabled {
		if !isWithinScheduleWindow(acc.Guardrails.ScheduleWindow, now) {
			return false, "outside account active schedule window"
		}
	}
	if len(acc.Guardrails.AllowedGPUs) > 0 && !containsAccelerator(acc.Guardrails.AllowedGPUs, requested) {
		return false, fmt.Sprintf("accelerator %s is not permitted by account guardrails", requested)
	}

	spec, ok := models.GetHardwareSpec(requested)
	if !ok {
		return false, fmt.Sprintf("unknown accelerator %s", requested)
	}
	if spec.Variant == models.VariantTPU {
		return false, fmt.Sprintf("provider %s does not offer Cloud TPU %s", prov, requested)
	}

	maxVMs := acc.MaxConcurrentVMs
	if maxVMs <= 0 {
		if prov == models.ProviderSSH && acc.ProviderMeta != nil && acc.ProviderMeta.GPUCount > 0 {
			maxVMs = acc.ProviderMeta.GPUCount
		} else {
			maxVMs = 1
		}
	}
	if acc.ActiveAssignments >= maxVMs {
		return false, fmt.Sprintf("max concurrent VMs reached (%d/%d)", acc.ActiveAssignments, maxVMs)
	}

	switch prov {
	case models.ProviderSSH:
		meta := acc.ProviderMeta
		if meta == nil || strings.TrimSpace(meta.SSHHost) == "" {
			return false, "SSH account missing host configuration"
		}
		if meta.RentalExpiresAt != nil && !now.Before(*meta.RentalExpiresAt) {
			return false, "SSH rental period has expired"
		}
		if requested == models.AcceleratorCPU {
			return true, "ok"
		}
		if len(meta.GPUSlots) > 0 {
			if sshSlotsMatchAccelerator(meta.GPUSlots, requested, spec.VRAMGB) {
				return true, "ok"
			}
			return false, fmt.Sprintf("SSH node lacks GPU matching tier %s (>=%dGB VRAM)", requested, spec.VRAMGB)
		}
		if !isAccountEntitledToGPU(acc, requested, now) {
			return false, fmt.Sprintf("SSH account lacks entitlement for %s", requested)
		}
		return true, "ok"

	default:
		return false, fmt.Sprintf("provider %s is not supported", prov)
	}
}

func sshSlotsMatchAccelerator(slots []models.RemoteGPUSlot, requested models.AcceleratorType, reqVRAMGB int) bool {
	for _, slot := range slots {
		tier := slot.Tier
		slotVRAMGB := 0
		if slot.VRAMTotalMB > 0 {
			slotVRAMGB = (slot.VRAMTotalMB + 512) / 1024
		}
		if tier == "" || slotVRAMGB == 0 {
			normTier, normGB := models.NormalizeExternalGPUName(slot.Name, slot.VRAMTotalMB)
			if tier == "" {
				tier = normTier
			}
			if slotVRAMGB == 0 {
				slotVRAMGB = normGB
			}
		}
		if tier == requested {
			return true
		}
		if reqVRAMGB > 0 && slotVRAMGB >= reqVRAMGB {
			return true
		}
	}
	return false
}

// ============================================================================
// Helper Builders, Mappers & Safety Guards
// ============================================================================

func mapProbeGPUSlots(raw []sshtunnel.GPUSlot) ([]models.RemoteGPUSlot, int) {
	slots := make([]models.RemoteGPUSlot, 0, len(raw))
	freeCount := 0
	for _, g := range raw {
		tier, _ := models.NormalizeExternalGPUName(g.Name, g.VRAMTotalMB)
		idle := g.Idle
		if idle {
			freeCount++
		}
		slots = append(slots, models.RemoteGPUSlot{
			Index:          g.Index,
			Name:           g.Name,
			Tier:           tier,
			VRAMTotalMB:    g.VRAMTotalMB,
			VRAMUsedMB:     g.VRAMUsedMB,
			UtilizationPct: g.UtilizationPct,
			TempC:          g.TempC,
			PowerWatts:     g.PowerWatts,
			Idle:           idle,
		})
	}
	return slots, freeCount
}

func buildSSHGPUEntitlements(slots []models.RemoteGPUSlot, now time.Time) map[models.AcceleratorType]models.GPUEntitlement {
	m := make(map[models.AcceleratorType]models.GPUEntitlement, len(models.AllAccelerators))
	// CPU is always available on an SSH Linux host.
	m[models.AcceleratorCPU] = models.GPUEntitlement{
		Accelerator: models.AcceleratorCPU,
		Status:      models.EntitlementAvailable,
		VerifiedAt:  &now,
	}

	maxVRAMGB := 0
	detectedTiers := make(map[models.AcceleratorType]bool)
	for _, sl := range slots {
		tier := sl.Tier
		vramGB := 0
		if sl.VRAMTotalMB > 0 {
			vramGB = (sl.VRAMTotalMB + 512) / 1024
		}
		if tier == "" || vramGB == 0 {
			t, gb := models.NormalizeExternalGPUName(sl.Name, sl.VRAMTotalMB)
			if tier == "" {
				tier = t
			}
			if vramGB == 0 {
				vramGB = gb
			}
		}
		if tier != "" {
			detectedTiers[tier] = true
		}
		if vramGB > maxVRAMGB {
			maxVRAMGB = vramGB
		}
	}

	for _, spec := range models.HardwareCatalog {
		if spec.Accelerator == models.AcceleratorCPU {
			continue
		}
		if spec.Variant == models.VariantTPU {
			m[spec.Accelerator] = models.GPUEntitlement{
				Accelerator: spec.Accelerator,
				Status:      models.EntitlementIneligible,
				Reason:      "SSH host does not provide Cloud TPU",
				VerifiedAt:  &now,
			}
			continue
		}
		if detectedTiers[spec.Accelerator] || (spec.VRAMGB > 0 && maxVRAMGB >= spec.VRAMGB) {
			m[spec.Accelerator] = models.GPUEntitlement{
				Accelerator: spec.Accelerator,
				Status:      models.EntitlementAvailable,
				VerifiedAt:  &now,
			}
		} else {
			m[spec.Accelerator] = models.GPUEntitlement{
				Accelerator: spec.Accelerator,
				Status:      models.EntitlementIneligible,
				Reason:      "GPU tier not present on SSH host",
				VerifiedAt:  &now,
			}
		}
	}
	return m
}

// expandAndValidateWorkDir resolves safe `~/.colabhive_work*` paths to absolute POSIX paths
// and enforces sshtunnel.ValidateSafeWorkDir so `/`, `~`, `$HOME`, `/root`, `/etc`, and
// non-dedicated directories are ALWAYS refused.
func expandAndValidateWorkDir(workDir, sshUser, remoteHome string) (string, error) {
	trimmed := strings.TrimSpace(workDir)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty workspace path", sshtunnel.ErrUnsafeWorkDir)
	}
	expanded := trimmed
	if strings.HasPrefix(trimmed, "~/") {
		rest := strings.TrimPrefix(trimmed, "~/")
		if rest == "" {
			return "", fmt.Errorf("%w: cannot wipe home directory %q", sshtunnel.ErrUnsafeWorkDir, workDir)
		}
		base := strings.TrimRight(strings.TrimSpace(remoteHome), "/")
		if base == "" {
			u := strings.TrimSpace(sshUser)
			if u == "" || u == "root" {
				base = "/root"
			} else {
				base = "/home/" + u
			}
		}
		expanded = base + "/" + rest
	}
	if err := sshtunnel.ValidateSafeWorkDir(expanded); err != nil {
		return "", err
	}
	return path.Clean(expanded), nil
}

func inferSSHVendor(host string) string {
	low := strings.ToLower(strings.TrimSpace(host))
	switch {
	case strings.Contains(low, "seetacloud") || strings.Contains(low, "autodl"):
		return "AutoDL"
	case strings.Contains(low, "vast.ai"):
		return "Vast.ai"
	case strings.Contains(low, "runpod"):
		return "RunPod"
	default:
		return "SSH GPU"
	}
}

func sanitizeSSHError(err error, cred SSHSecretPayload) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	changed := false
	for _, secret := range []string{cred.Password, cred.PrivateKey, cred.Passphrase} {
		if secret != "" && strings.Contains(msg, secret) {
			msg = strings.ReplaceAll(msg, secret, "[REDACTED]")
			changed = true
		}
	}
	if !changed {
		return err
	}
	var matched []error
	for _, sentinel := range []error{
		sshtunnel.ErrHostKeyMismatch,
		sshtunnel.ErrHostAccessDenied,
		sshtunnel.ErrInvalidSSHCommand,
		sshtunnel.ErrUnsafeWorkDir,
		sshtunnel.ErrUnsafeRemotePath,
		sshtunnel.ErrClientClosed,
		context.Canceled,
		context.DeadlineExceeded,
	} {
		if errors.Is(err, sentinel) {
			matched = append(matched, sentinel)
		}
	}
	return &redactedWrappedError{msg: msg, sentinels: matched}
}

type redactedWrappedError struct {
	msg       string
	sentinels []error
}

func (e *redactedWrappedError) Error() string   { return e.msg }
func (e *redactedWrappedError) Unwrap() []error { return e.sentinels }

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
