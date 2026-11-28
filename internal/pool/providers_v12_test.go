package pool_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/colabhive/colabhive/internal/events"
	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/pool"
	"github.com/colabhive/colabhive/internal/sshtunnel"
	"github.com/colabhive/colabhive/internal/store"
)

// --- Minimal in-process pure-Go mock SSH server for pool tests ---

type poolMockSSHServer struct {
	t          *testing.T
	ln         net.Listener
	password   string
	allowedPub ssh.PublicKey

	mu          sync.Mutex
	hostSigner  ssh.Signer
	hostFP      string
	gpuLines    string
	hostname    string
	remoteHome  string
	wipedCmds   []string
	activeConns map[net.Conn]struct{}
	closed      bool
}

func newPoolMockSSHServer(t *testing.T, password string, allowedPub ssh.PublicKey, gpuLines string) *poolMockSSHServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock ssh: %v", err)
	}
	s := &poolMockSSHServer{
		t:           t,
		ln:          ln,
		password:    password,
		allowedPub:  allowedPub,
		hostSigner:  signer,
		hostFP:      ssh.FingerprintSHA256(signer.PublicKey()),
		gpuLines:    gpuLines,
		hostname:    "autodl-8xa100-node",
		remoteHome:  "/root",
		activeConns: make(map[net.Conn]struct{}),
	}
	go s.serve()
	t.Cleanup(func() { s.Close() })
	return s
}

func (s *poolMockSSHServer) addr() (string, int) {
	ta := s.ln.Addr().(*net.TCPAddr)
	return ta.IP.String(), ta.Port
}

func (s *poolMockSSHServer) fingerprint() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hostFP
}

func (s *poolMockSSHServer) setGPULines(lines string) {
	s.mu.Lock()
	s.gpuLines = lines
	s.mu.Unlock()
}

func (s *poolMockSSHServer) rotateHostKey() string {
	s.t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		s.t.Fatalf("rotate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		s.t.Fatalf("new signer: %v", err)
	}
	s.mu.Lock()
	s.hostSigner = signer
	s.hostFP = ssh.FingerprintSHA256(signer.PublicKey())
	fp := s.hostFP
	s.mu.Unlock()
	return fp
}

func (s *poolMockSSHServer) wipedCommands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.wipedCmds...)
}

func (s *poolMockSSHServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	conns := make([]net.Conn, 0, len(s.activeConns))
	for c := range s.activeConns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	_ = s.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *poolMockSSHServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.activeConns[conn] = struct{}{}
		signer := s.hostSigner
		s.mu.Unlock()
		go s.handleConn(conn, signer)
	}
}

func (s *poolMockSSHServer) handleConn(raw net.Conn, signer ssh.Signer) {
	defer func() {
		s.mu.Lock()
		delete(s.activeConns, raw)
		s.mu.Unlock()
		_ = raw.Close()
	}()

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if s.password != "" && string(pass) == s.password {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("invalid password")
		},
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if s.allowedPub != nil && bytes.Equal(key.Marshal(), s.allowedPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("invalid key")
		},
	}
	cfg.AddHostKey(signer)

	sc, chans, reqs, err := ssh.NewServerConn(raw, cfg)
	if err != nil {
		return
	}
	defer func() { _ = sc.Close() }()
	go ssh.DiscardRequests(reqs)

	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		go s.handleSession(nc)
	}
}

func (s *poolMockSSHServer) handleSession(nc ssh.NewChannel) {
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	defer func() { _ = ch.Close() }()

	type execReq struct{ Command string }
	type exitStatus struct{ Status uint32 }

	for req := range reqs {
		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}
		var payload execReq
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return
		}
		if req.WantReply {
			_ = req.Reply(true, nil)
		}
		go func(cmd string) {
			_, _ = io.ReadAll(ch)
			var out string
			exitCode := uint32(0)
			s.mu.Lock()
			gpuLines := s.gpuLines
			host := s.hostname
			home := s.remoteHome
			switch {
			case strings.Contains(cmd, "===HOST==="):
				out = fmt.Sprintf("===HOST===\n%s\n===OS===\nUbuntu 22.04.4 LTS\n===DISK===\n524288000\n===TOOLS===\npython3=1\ndocker=1\nollama=1\nnvidia-smi=1\n===GPU===\n%s\n", host, gpuLines)
			case strings.Contains(cmd, `printf '%s\n' "$HOME"`):
				out = home + "\n"
			case strings.Contains(cmd, "rm -rf --"):
				s.wipedCmds = append(s.wipedCmds, cmd)
			default:
				out = "ok\n"
			}
			s.mu.Unlock()
			if out != "" {
				_, _ = io.WriteString(ch, out)
			}
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(&exitStatus{Status: exitCode}))
			_ = ch.Close()
		}(payload.Command)
	}
}

func generateTestEd25519KeyPEM(t *testing.T, passphrase string) (string, ssh.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519: %v", err)
	}
	var block *pem.Block
	if passphrase != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	} else {
		block, err = ssh.MarshalPrivateKey(priv, "")
	}
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("new ssh pubkey: %v", err)
	}
	return string(pem.EncodeToMemory(block)), sshPub
}

func TestSSHNodeProbeConnectRefreshWipeAndSSRFGuard(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)

	const sshPassword = "autodl-super-secret-pw-99"
	const keyPassphrase = "key-passphrase-secret-77"
	keyPEM, sshPub := generateTestEd25519KeyPEM(t, keyPassphrase)

	// 8x A100 80GB node: 6 idle, 2 busy (simulating multi-tenant Xianyu/AutoDL server)
	eightXA100CSV := strings.Join([]string{
		"0, NVIDIA A100-SXM4-80GB, 81920, 400, 0, 34",
		"1, NVIDIA A100-SXM4-80GB, 81920, 62000, 91, 68",
		"2, NVIDIA A100-SXM4-80GB, 81920, 320, 2, 33",
		"3, NVIDIA A100-SXM4-80GB, 81920, 320, 0, 32",
		"4, NVIDIA A100-SXM4-80GB, 81920, 48000, 74, 62",
		"5, NVIDIA A100-SXM4-80GB, 81920, 200, 1, 31",
		"6, NVIDIA A100-SXM4-80GB, 81920, 180, 0, 30",
		"7, NVIDIA A100-SXM4-80GB, 81920, 220, 0, 31",
	}, "\n")

	mockSSH := newPoolMockSSHServer(t, sshPassword, sshPub, eightXA100CSV)
	host, port := mockSSH.addr()

	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	svc := pool.NewConcreteService(st, events.NewHub(), pool.Config{
		MasterSecret: "v12-ssh-test-master-secret",
		NowFunc:      func() time.Time { return now },
	})

	// 1. Probe via 1-line `ssh -p <port> root@127.0.0.1` command (local mode allows loopback/LAN)
	sshCmd := fmt.Sprintf("ssh -p %d root@%s", port, host)
	probeRes, err := svc.ProbeSSHNode(ctx, models.SSHConnectRequest{
		SSHCommand: sshCmd,
		Password:   sshPassword,
	})
	if err != nil {
		t.Fatalf("ProbeSSHNode failed: %v", err)
	}
	if !probeRes.Reachable || probeRes.GPUCount != 8 || probeRes.FreeGPUCount != 6 {
		t.Fatalf("expected reachable 8 GPUs (6 free), got %+v", probeRes)
	}
	if probeRes.HostKeyFP != mockSSH.fingerprint() {
		t.Fatalf("expected TOFU fp %s, got %s", mockSSH.fingerprint(), probeRes.HostKeyFP)
	}
	if probeRes.GPUs[0].Tier != models.AcceleratorA100 {
		t.Fatalf("expected GPU[0].Tier=A100, got %s", probeRes.GPUs[0].Tier)
	}

	// 2. Cloud mode MUST block loopback/LAN SSRF (and local mode still blocks IMDS 169.254.169.254!)
	if _, imdsErr := svc.ProbeSSHNode(ctx, models.SSHConnectRequest{
		Host:     "169.254.169.254",
		Port:     22,
		User:     "root",
		Password: "pw",
	}); !errors.Is(imdsErr, sshtunnel.ErrHostAccessDenied) {
		t.Fatalf("expected ErrHostAccessDenied for IMDS in local mode, got %v", imdsErr)
	}
	svc.SetCloudMode(true)
	if _, ssrfErr := svc.ProbeSSHNode(ctx, models.SSHConnectRequest{
		SSHCommand: sshCmd,
		Password:   sshPassword,
	}); !errors.Is(ssrfErr, sshtunnel.ErrHostAccessDenied) {
		t.Fatalf("expected ErrHostAccessDenied for loopback in cloud mode, got %v", ssrfErr)
	}
	if _, lanErr := svc.ProbeSSHNode(ctx, models.SSHConnectRequest{
		Host:     "192.168.1.50",
		Port:     22,
		User:     "root",
		Password: "pw",
	}); !errors.Is(lanErr, sshtunnel.ErrHostAccessDenied) {
		t.Fatalf("expected ErrHostAccessDenied for RFC1918 LAN in cloud mode, got %v", lanErr)
	}
	svc.SetCloudMode(false)

	// 3. ConnectSSHNode with encrypted key + passphrase, pinned TOFU fingerprint & rental expiry
	expIn5d := now.Add(5 * 24 * time.Hour)
	acc, err := svc.ConnectSSHNode(ctx, models.SSHConnectRequest{
		SSHCommand:           sshCmd,
		AuthMode:             "key",
		PrivateKey:           keyPEM,
		PrivateKeyPassphrase: keyPassphrase,
		ExpectedHostKeyFP:    probeRes.HostKeyFP,
		Alias:                "Xianyu 8x A100 Node",
		RemoteVendor:         "Xianyu/BYO",
		RentalExpiresAt:      &expIn5d,
		PricePerHr:           14.40,
		Currency:             "CNY",
		AutoTerminateIdle:    true,
	})
	if err != nil {
		t.Fatalf("ConnectSSHNode failed: %v", err)
	}
	if acc.Provider != models.ProviderSSH || acc.MaxConcurrentVMs != 8 || acc.Health != models.HealthHealthy {
		t.Fatalf("unexpected SSH account: %+v", acc)
	}
	if acc.ProviderMeta == nil || acc.ProviderMeta.SSHHostKeyFP != mockSSH.fingerprint() || acc.ProviderMeta.SSHWorkDir != "~/.colabhive_work" {
		t.Fatalf("unexpected SSH ProviderMeta: %+v", acc.ProviderMeta)
	}
	if acc.GPUEntitlements[models.AcceleratorA100].Status != models.EntitlementAvailable ||
		acc.GPUEntitlements[models.AcceleratorH100].Status != models.EntitlementAvailable ||
		acc.GPUEntitlements[models.AcceleratorG4].Status != models.EntitlementIneligible ||
		acc.GPUEntitlements[models.AcceleratorV6E1].Status != models.EntitlementIneligible {
		t.Fatalf("unexpected SSH GPU entitlements: %+v", acc.GPUEntitlements)
	}

	// Verify encrypted secret at rest & ZERO leak in JSON serialization!
	stored, err := st.GetAccount(ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if (!strings.HasPrefix(stored.EncryptedProviderSecret, "v2:") && !strings.HasPrefix(stored.EncryptedProviderSecret, "v1:")) ||
		strings.Contains(stored.EncryptedProviderSecret, keyPassphrase) ||
		strings.Contains(stored.EncryptedProviderSecret, "PRIVATE KEY") {
		t.Fatalf("EncryptedProviderSecret was not AES-GCM encrypted: %q", stored.EncryptedProviderSecret)
	}
	rawJSON, _ := json.Marshal(acc)
	jsonStr := string(rawJSON)
	for _, forbidden := range []string{keyPassphrase, "PRIVATE KEY", "v1:", "v2:", sshPassword} {
		if strings.Contains(jsonStr, forbidden) {
			t.Fatalf("Account JSON leaked secret material %q: %s", forbidden, jsonStr)
		}
	}

	// Verify AcquireProviderSecret returns exact decrypted JSON credential payload
	secretJSON, _, err := svc.AcquireProviderSecret(ctx, acc.ID)
	if err != nil {
		t.Fatalf("AcquireProviderSecret failed: %v", err)
	}
	parsedCred, err := pool.ParseSSHSecret(secretJSON)
	if err != nil || parsedCred.PrivateKey != keyPEM || parsedCred.Passphrase != keyPassphrase {
		t.Fatalf("unexpected decrypted SSH credential: err=%v", err)
	}

	// Verify CanScheduleAccount for SSH
	if ok, reason := svc.CanScheduleAccount(acc, models.AcceleratorA100); !ok {
		t.Fatalf("expected A100 schedulable on 8x A100 SSH node, got false (%s)", reason)
	}
	if ok, _ := svc.CanScheduleAccount(acc, models.AcceleratorG4); ok {
		t.Fatal("expected G4 (96GB) rejected on 80GB A100 SSH node")
	}
	if ok, _ := svc.CanScheduleAccount(acc, models.AcceleratorV6E1); ok {
		t.Fatal("expected Cloud TPU rejected on SSH GPU node")
	}

	// 4. RefreshAccountQuota updates GPUSlots & FreeGPUCount (simulate 7/8 free now)
	mockSSH.setGPULines(strings.Join([]string{
		"0, NVIDIA A100-SXM4-80GB, 81920, 400, 0, 34",
		"1, NVIDIA A100-SXM4-80GB, 81920, 400, 0, 34",
		"2, NVIDIA A100-SXM4-80GB, 81920, 320, 2, 33",
		"3, NVIDIA A100-SXM4-80GB, 81920, 320, 0, 32",
		"4, NVIDIA A100-SXM4-80GB, 81920, 48000, 74, 62",
		"5, NVIDIA A100-SXM4-80GB, 81920, 200, 1, 31",
		"6, NVIDIA A100-SXM4-80GB, 81920, 180, 0, 30",
		"7, NVIDIA A100-SXM4-80GB, 81920, 220, 0, 31",
	}, "\n"))
	refreshed, err := svc.RefreshAccountQuota(ctx, acc.ID)
	if err != nil {
		t.Fatalf("RefreshAccountQuota(SSH) failed: %v", err)
	}
	if refreshed.ProviderMeta.FreeGPUCount != 7 || refreshed.Health != models.HealthHealthy {
		t.Fatalf("expected 7 free GPUs & HEALTHY after refresh, got free=%d health=%s",
			refreshed.ProviderMeta.FreeGPUCount, refreshed.Health)
	}

	// 5. WipeAccountWorkspace drains sessions and wipes ONLY `/root/.colabhive_work`
	var drained []string
	svc.SetSessionDrainer(func(_ context.Context, accountID string) error {
		drained = append(drained, accountID)
		return nil
	})
	wipeRes, err := svc.WipeAccountWorkspace(ctx, acc.ID)
	if err != nil {
		t.Fatalf("WipeAccountWorkspace(SSH) failed: %v", err)
	}
	if !wipeRes.Success || len(drained) != 1 || drained[0] != acc.ID {
		t.Fatalf("unexpected wipe result or drainer calls: res=%+v drained=%v", wipeRes, drained)
	}
	if len(wipeRes.WipedPaths) != 1 || wipeRes.WipedPaths[0] != "/root/.colabhive_work" {
		t.Fatalf("expected wiped path /root/.colabhive_work, got %v", wipeRes.WipedPaths)
	}
	cmds := mockSSH.wipedCommands()
	if len(cmds) != 1 || !strings.Contains(cmds[0], "'/root/.colabhive_work'") {
		t.Fatalf("expected remote rm -rf on '/root/.colabhive_work', got %v", cmds)
	}

	// Verify unsafe workdir (e.g. "/" or "$HOME") is strictly refused by WipeAccountWorkspace!
	for _, badDir := range []string{"/", "/root", "$HOME", "~"} {
		tampered, _ := st.GetAccount(ctx, acc.ID)
		tampered.ProviderMeta.SSHWorkDir = badDir
		_ = st.SaveAccount(ctx, tampered)
		if _, wErr := svc.WipeAccountWorkspace(ctx, acc.ID); !errors.Is(wErr, sshtunnel.ErrUnsafeWorkDir) {
			t.Fatalf("expected ErrUnsafeWorkDir for tampered work_dir %q, got %v", badDir, wErr)
		}
	}
	if len(mockSSH.wipedCommands()) != 1 {
		t.Fatalf("unsafe work_dir triggered remote wipe commands: %v", mockSSH.wipedCommands())
	}
	restoredAcc, _ := st.GetAccount(ctx, acc.ID)
	restoredAcc.ProviderMeta.SSHWorkDir = "~/.colabhive_work"
	_ = st.SaveAccount(ctx, restoredAcc)

	// 6. TOFU host key rotation during RefreshAccountQuota MUST fail with ErrHostKeyMismatch & mark UNREACHABLE!
	mockSSH.rotateHostKey()
	mitmAcc, mitmErr := svc.RefreshAccountQuota(ctx, acc.ID)
	if !errors.Is(mitmErr, sshtunnel.ErrHostKeyMismatch) {
		t.Fatalf("expected ErrHostKeyMismatch after host key rotation, got %v", mitmErr)
	}
	if mitmAcc == nil || mitmAcc.Health != pool.HealthUnreachable {
		t.Fatalf("expected HealthUnreachable on MITM mismatch, got %+v", mitmAcc)
	}

	// 7. Server down -> UNREACHABLE; rental expiry passed -> EXPIRED!
	mockSSH.Close()
	now = now.Add(6 * 24 * time.Hour) // Past 5-day RentalExpiresAt
	expAcc, err := svc.RefreshAccountQuota(ctx, acc.ID)
	if err != nil {
		t.Fatalf("RefreshAccountQuota(expired) unexpected error: %v", err)
	}
	if expAcc.Health != pool.HealthExpired {
		t.Fatalf("expected HealthExpired after rental expiry, got %s", expAcc.Health)
	}
	if ok, _ := svc.CanScheduleAccount(expAcc, models.AcceleratorA100); ok {
		t.Fatal("expected expired SSH node to be rejected by CanScheduleAccount")
	}
}

func TestUpdateAccountPartialProviderMetaPreservesCostAndAutoTerminate(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	svc := pool.NewConcreteService(st, events.NewHub(), pool.Config{MasterSecret: "patch-meta-master"})

	sshAcc := &models.Account{
		ID:               "acc_ssh_patch_1",
		Email:            "ssh://root@rig.local:22",
		Provider:         models.ProviderSSH,
		Health:           models.HealthHealthy,
		Enabled:          true,
		MaxConcurrentVMs: 2,
		ProviderMeta: &models.ProviderAccountMeta{
			SSHHost:           "rig.local",
			SSHPort:           22,
			SSHUser:           "root",
			SSHWorkDir:        "~/.colabhive_work",
			CostUSDPerHr:      1.25,
			Currency:          "USD",
			AutoTerminateIdle: true,
			RemoteVendor:      "AutoDL",
		},
	}
	if err := st.SaveAccount(ctx, sshAcc); err != nil {
		t.Fatal(err)
	}

	// Partial SSH patch updating only RemoteVendor must NOT zero CostUSDPerHr or AutoTerminateIdle!
	updatedSSH, err := svc.UpdateAccount(ctx, sshAcc.ID, models.AccountPatch{
		ProviderMeta: &models.ProviderAccountMeta{RemoteVendor: "AutoDL-BJ"},
	})
	if err != nil {
		t.Fatalf("UpdateAccount(SSH partial): %v", err)
	}
	if updatedSSH.ProviderMeta.CostUSDPerHr != 1.25 || !updatedSSH.ProviderMeta.AutoTerminateIdle || updatedSSH.ProviderMeta.RemoteVendor != "AutoDL-BJ" {
		t.Fatalf("partial SSH patch corrupted ProviderMeta: %+v", updatedSSH.ProviderMeta)
	}

	// Non-finite +Inf / NaN / negative values must be rejected!
	for _, bad := range []float64{math.Inf(1), math.NaN(), -0.50} {
		if _, err := svc.UpdateAccount(ctx, sshAcc.ID, models.AccountPatch{
			ProviderMeta: &models.ProviderAccountMeta{CostUSDPerHr: bad},
		}); err == nil {
			t.Fatalf("expected invalid cost_usd_per_hr=%v to be rejected", bad)
		}
	}
}
