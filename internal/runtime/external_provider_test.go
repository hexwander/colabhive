package runtime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/sshtunnel"
	"github.com/colabhive/colabhive/internal/store"
)

// ============================================================================
// In-Process Pure-Go Mock SSH Server + Secret-Providing Mock Pool
// ============================================================================

type runtimeMockSSHServer struct {
	t          *testing.T
	ln         net.Listener
	hostSigner ssh.Signer
	hostFP     string

	mu            sync.Mutex
	password      string
	allowedPubKey ssh.PublicKey
	gpuCSV        string
	files         map[string][]byte
	execLog       []string
	killedPIDs    []string
	cleanupExit   int
	closed        bool
}

func newRuntimeMockSSHServer(t *testing.T, password string, gpuCSV string) *runtimeMockSSHServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new host signer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock ssh: %v", err)
	}
	s := &runtimeMockSSHServer{
		t:          t,
		ln:         ln,
		hostSigner: signer,
		hostFP:     ssh.FingerprintSHA256(signer.PublicKey()),
		password:   password,
		gpuCSV:     gpuCSV,
		files:      make(map[string][]byte),
	}
	go s.serve()
	t.Cleanup(func() { s.Close() })
	return s
}

func TestSSHDrainKeepsLedgerUntilVerifiedAndReusesInstalledClient(t *testing.T) {
	ctx := context.Background()
	node := newRuntimeMockSSHServer(t, "pw-cleanup", "0, NVIDIA A100-SXM4-80GB, 81920, 0, 0, 30")
	host, port := node.addr()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ledger := st.(*store.SQLiteStore)
	acc := &models.Account{ID: "ssh_verified", Email: "ssh://root@verified", Provider: models.ProviderSSH, Enabled: true, Health: models.HealthHealthy,
		ProviderMeta: &models.ProviderAccountMeta{SSHHost: host, SSHPort: port, SSHUser: "root", SSHHostKeyFP: node.hostFP}}
	if err := st.SaveAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	poolMock := newMockExternalPool()
	poolMock.add(acc, `{"password":"pw-cleanup"}`)
	eng := NewConcreteEngine(st, poolMock, nil, nil, Options{DisableBackgroundLoops: true})
	defer eng.Close()
	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{Accelerator: models.AcceleratorA100, Provider: models.ProviderSSH, AccountSelector: "id:" + acc.ID, CallerName: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	eng.closeAndDeleteSSHClient(sess.ID)
	const concurrent = 5
	clients := make(chan *sshtunnel.Client, concurrent)
	clientErrors := make(chan error, concurrent)
	for index := 0; index < concurrent; index++ {
		go func() {
			client, dialErr := eng.getOrReconnectSSHClient(ctx, acc, sess)
			clients <- client
			clientErrors <- dialErr
		}()
	}
	var shared *sshtunnel.Client
	for index := 0; index < concurrent; index++ {
		client := <-clients
		if err := <-clientErrors; err != nil || client == nil || (shared != nil && client != shared) || !client.IsConnected() {
			t.Fatalf("concurrent dial replaced a live client: %p vs %p (%v)", client, shared, err)
		}
		shared = client
	}
	node.mu.Lock()
	node.cleanupExit = 5
	node.mu.Unlock()
	if err := eng.StopSessionIfLease(ctx, sess.ID, sess.LeaseID); err == nil {
		t.Fatal("SSH cleanup accepted a success marker with a failing exit code")
	}
	if reserved, err := ledger.ListReservedSSHGPUs(ctx, acc.ID); err != nil || reserved[0] != sess.ID {
		t.Fatalf("failed cleanup released GPU slot: %v, %v", reserved, err)
	}
	if current, _ := eng.GetSession(ctx, sess.ID); current.Status != models.SessionDraining {
		t.Fatalf("failed cleanup discarded retry state: %s", current.Status)
	}
	if err := eng.ForceDestroyIfDraining(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	node.mu.Lock()
	attempts := len(node.killedPIDs)
	node.cleanupExit = 0
	node.mu.Unlock()
	if attempts != 1 {
		t.Fatalf("watchdog bypassed retry backoff: %d attempts", attempts)
	}
	released, err := eng.ReleaseSessionLease(ctx, sess.ID, "worker", false, 0)
	if err != nil || !released.VRAMCleaned {
		t.Fatalf("verified retry failed: %+v, %v", released, err)
	}
	node.mu.Lock()
	attempts = len(node.killedPIDs)
	node.mu.Unlock()
	if attempts != 2 {
		t.Fatalf("lease release duplicated remote cleanup: %d total attempts", attempts)
	}
	if reserved, err := ledger.ListReservedSSHGPUs(ctx, acc.ID); err != nil || len(reserved) != 0 {
		t.Fatalf("verified teardown did not free ledger: %v, %v", reserved, err)
	}
}

func (s *runtimeMockSSHServer) addr() (string, int) {
	a := s.ln.Addr().(*net.TCPAddr)
	return a.IP.String(), a.Port
}

func (s *runtimeMockSSHServer) setAllowedPublicKeyLine(pubLine string) error {
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pubLine))
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.allowedPubKey = pub
	s.mu.Unlock()
	return nil
}

func (s *runtimeMockSSHServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	_ = s.ln.Close()
}

func (s *runtimeMockSSHServer) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(c)
	}
}

func (s *runtimeMockSSHServer) handleConn(raw net.Conn) {
	defer raw.Close()
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			s.mu.Lock()
			want := s.password
			s.mu.Unlock()
			if want != "" && string(pass) == want {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("invalid password")
		},
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.mu.Lock()
			allowed := s.allowedPubKey
			s.mu.Unlock()
			if allowed != nil && bytes.Equal(key.Marshal(), allowed.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized key")
		},
	}
	cfg.AddHostKey(s.hostSigner)

	sc, chans, reqs, err := ssh.NewServerConn(raw, cfg)
	if err != nil {
		return
	}
	defer sc.Close()
	go func() {
		for req := range reqs {
			if req.Type == "keepalive@openssh.com" {
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
				continue
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()

	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			go s.handleSession(nc)
		case "direct-tcpip":
			go s.handleDirectTCPIP(nc)
		default:
			_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
		}
	}
}

type testDirectTCPIPPayload struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

func (s *runtimeMockSSHServer) handleDirectTCPIP(nc ssh.NewChannel) {
	var p testDirectTCPIPPayload
	if err := ssh.Unmarshal(nc.ExtraData(), &p); err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "bad payload")
		return
	}
	up, err := net.DialTimeout("tcp", net.JoinHostPort(p.DestAddr, strconv.Itoa(int(p.DestPort))), 3*time.Second)
	if err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		_ = up.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(up, ch)
		if tcp, ok := up.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(ch, up)
		_ = ch.CloseWrite()
	}()
	wg.Wait()
	_ = up.Close()
	_ = ch.Close()
}

var (
	reQuotedPath    = regexp.MustCompile(`'([^']+)'`)
	reBase64Payload = regexp.MustCompile(`b64decode\("([^"]+)"\)`)
)

func (s *runtimeMockSSHServer) handleSession(nc ssh.NewChannel) {
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	defer ch.Close()

	for req := range reqs {
		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}
		var payload struct{ Cmd string }
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return
		}
		if req.WantReply {
			_ = req.Reply(true, nil)
		}
		stdinData, _ := io.ReadAll(ch)
		stdout, stderr, exitCode := s.dispatchCmd(payload.Cmd, stdinData)
		if len(stdout) > 0 {
			_, _ = ch.Write(stdout)
		}
		if len(stderr) > 0 {
			_, _ = ch.Stderr().Write(stderr)
		}
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(exitCode)}))
		return
	}
}

func unwrapMockPOSIXSh(cmd string) string {
	const prefix = "/bin/sh -c "
	if !strings.HasPrefix(cmd, prefix) {
		return cmd
	}
	inner := strings.TrimSpace(cmd[len(prefix):])
	if len(inner) >= 2 && inner[0] == '\'' && inner[len(inner)-1] == '\'' {
		inner = inner[1 : len(inner)-1]
		inner = strings.ReplaceAll(inner, `'\''`, `'`)
	}
	return inner
}

func (s *runtimeMockSSHServer) dispatchCmd(cmd string, stdin []byte) ([]byte, []byte, int) {
	cmd = unwrapMockPOSIXSh(cmd)
	s.mu.Lock()
	s.execLog = append(s.execLog, cmd)
	gpuCSV := s.gpuCSV
	s.mu.Unlock()

	switch {
	case strings.Contains(cmd, "===HOST===") && strings.Contains(cmd, "===GPU==="):
		out := fmt.Sprintf("===HOST===\nautodl-8xa100\n===OS===\nUbuntu 22.04 LTS\n===DISK===\n104857600\n===TOOLS===\npython3=1\ndocker=1\nollama=1\nnvidia-smi=1\n===GPU===\n%s\n", gpuCSV)
		return []byte(out), nil, 0

	case strings.Contains(cmd, "===GPU==="):
		out := fmt.Sprintf("===MEM===\nMemTotal: 65536000 kB\nMemAvailable: 60000000 kB\n===LOAD===\n0.10 0.10 0.10 1/100 1\n===GPU===\n%s\n", gpuCSV)
		return []byte(out), nil, 0

	case strings.Contains(cmd, `printf '%s' "$HOME"`):
		return []byte("/root"), nil, 0

	case strings.Contains(cmd, "cat > "):
		target := ""
		if mvIdx := strings.Index(cmd, "mv -f -- "); mvIdx != -1 {
			mvPart := cmd[mvIdx+len("mv -f -- "):]
			if orIdx := strings.Index(mvPart, " || "); orIdx != -1 {
				mvPart = mvPart[:orIdx]
			}
			mvMatches := reQuotedPath.FindAllStringSubmatch(mvPart, -1)
			if len(mvMatches) >= 2 {
				target = mvMatches[1][1]
			}
		}
		if target == "" {
			matches := reQuotedPath.FindAllStringSubmatch(cmd, -1)
			if len(matches) == 0 {
				return nil, []byte("missing upload path"), 1
			}
			target = matches[len(matches)-1][1]
		}
		s.mu.Lock()
		s.files[target] = append([]byte(nil), stdin...)
		s.mu.Unlock()
		return nil, nil, 0

	case strings.HasPrefix(cmd, "cat -- "):
		m := reQuotedPath.FindStringSubmatch(cmd)
		if len(m) < 2 {
			return nil, []byte("missing download path"), 1
		}
		s.mu.Lock()
		data, ok := s.files[m[1]]
		s.mu.Unlock()
		if !ok {
			return nil, []byte("No such file or directory"), 1
		}
		return data, nil, 0

	case strings.Contains(cmd, "find ") && strings.Contains(cmd, "-maxdepth 1"):
		m := reQuotedPath.FindStringSubmatch(cmd)
		if len(m) < 2 {
			return nil, []byte("missing dir"), 1
		}
		dir := strings.TrimRight(path.Clean(m[1]), "/")
		var lines []string
		s.mu.Lock()
		for p, b := range s.files {
			if strings.TrimRight(path.Dir(p), "/") == dir {
				lines = append(lines, fmt.Sprintf("f\t%d\t1700000000\t%s", len(b), path.Base(p)))
			}
		}
		s.mu.Unlock()
		return []byte(strings.Join(lines, "\n") + "\n"), nil, 0

	case strings.HasPrefix(cmd, "rm -rf -- ") || (strings.Contains(cmd, "rm -rf -- ") && strings.Contains(cmd, "realpath")):
		matches := reQuotedPath.FindAllStringSubmatch(cmd, -1)
		if len(matches) >= 1 {
			target := matches[0][1]
			if strings.Contains(cmd, "TGT=") && len(matches) >= 2 {
				target = matches[1][1]
			}
			s.mu.Lock()
			delete(s.files, target)
			s.mu.Unlock()
		}
		return nil, nil, 0

	case strings.Contains(cmd, "managed.pids") || strings.Contains(cmd, "kill -TERM"):
		s.mu.Lock()
		s.killedPIDs = append(s.killedPIDs, cmd)
		cleanupExit := s.cleanupExit
		s.mu.Unlock()
		return []byte("CH_CLEAN_OK=0\n"), nil, cleanupExit

	case strings.Contains(cmd, "uv pip install") || strings.Contains(cmd, "pip install"):
		return []byte("Installation Complete (via uv)!\n"), nil, 0

	case strings.Contains(cmd, "python3 -u -c"):
		// Decode embedded base64 python snippet and inspect env exports.
		code := ""
		if m := reBase64Payload.FindStringSubmatch(cmd); len(m) >= 2 {
			if raw, err := base64.StdEncoding.DecodeString(m[1]); err == nil {
				code = string(raw)
			}
		}
		if strings.Contains(code, "raise RuntimeError") {
			return nil, []byte("RuntimeError: boom\n"), 2
		}
		cuda := ""
		if idx := strings.Index(cmd, "CUDA_VISIBLE_DEVICES='"); idx >= 0 {
			rest := cmd[idx+len("CUDA_VISIBLE_DEVICES='"):]
			if end := strings.IndexByte(rest, '\''); end >= 0 {
				cuda = rest[:end]
			}
		}
		pyUnbuf := ""
		if idx := strings.Index(cmd, "PYTHONUNBUFFERED='"); idx >= 0 {
			rest := cmd[idx+len("PYTHONUNBUFFERED='"):]
			if end := strings.IndexByte(rest, '\''); end >= 0 {
				pyUnbuf = rest[:end]
			}
		}
		out := fmt.Sprintf("CUDA=%s PYTHONUNBUFFERED=%s CODE_LEN=%d\n", cuda, pyUnbuf, len(code))
		return []byte(out), nil, 0

	default:
		return nil, nil, 0
	}
}

type mockExternalPool struct {
	models.AccountPoolService
	mu        sync.RWMutex
	accounts  map[string]*models.Account
	secrets   map[string]string
	cloudMode bool
}

func (p *mockExternalPool) IsCloudMode() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cloudMode
}

func newMockExternalPool() *mockExternalPool {
	return &mockExternalPool{
		accounts: make(map[string]*models.Account),
		secrets:  make(map[string]string),
	}
}

func (p *mockExternalPool) add(acc *models.Account, secret string) {
	p.mu.Lock()
	cp := *acc
	p.accounts[acc.ID] = &cp
	p.secrets[acc.ID] = secret
	p.mu.Unlock()
}

func (p *mockExternalPool) ListAccounts(_ context.Context) ([]*models.Account, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*models.Account, 0, len(p.accounts))
	for _, a := range p.accounts {
		cp := *a
		out = append(out, &cp)
	}
	return out, nil
}

func (p *mockExternalPool) GetAccount(_ context.Context, idOrEmail string) (*models.Account, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if a, ok := p.accounts[idOrEmail]; ok {
		cp := *a
		return &cp, nil
	}
	return nil, errors.New("account not found")
}

func (p *mockExternalPool) AcquireProviderSecret(_ context.Context, accountID string) (string, string, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	sec, ok := p.secrets[accountID]
	if !ok {
		return "", "", fmt.Errorf("missing secret for %s", accountID)
	}
	return sec, "", nil
}

func (p *mockExternalPool) AcquireAccessToken(_ context.Context, _ string) (string, string, error) {
	return "", "", errors.New("not a colab account")
}
func (p *mockExternalPool) MarkGPUEntitlement(_ context.Context, _ string, _ models.AcceleratorType, _ models.GPUEntitlementStatus, _ string, _ time.Duration) error {
	return nil
}
func (p *mockExternalPool) MarkAccountHealth(_ context.Context, _ string, _ models.AccountHealth, _ string, _ time.Duration) error {
	return nil
}
func (p *mockExternalPool) RecordAccountCUBurn(_ context.Context, _ string, _ float64) error {
	return nil
}
func (p *mockExternalPool) GetQuotaSummary(_ context.Context) (*models.QuotaSummary, error) {
	return &models.QuotaSummary{}, nil
}

// ============================================================================
// End-to-End SSH GPU Node Test (8x A100 Idle GPU Picking, Exec, Files, Tunnel, Stop)
// ============================================================================

func TestExternalSSH_FullLifecycle_8xA100_Tunnel_Cleanup(t *testing.T) {
	// 8x A100 node: GPUs 0..5 busy (other tenants!), GPUs 6 & 7 idle.
	gpuCSV := strings.Join([]string{
		"0, NVIDIA A100-SXM4-80GB, 81920, 74000, 95, 72",
		"1, NVIDIA A100-SXM4-80GB, 81920, 70000, 88, 70",
		"2, NVIDIA A100-SXM4-80GB, 81920, 68000, 91, 69",
		"3, NVIDIA A100-SXM4-80GB, 81920, 76000, 99, 75",
		"4, NVIDIA A100-SXM4-80GB, 81920, 64000, 80, 68",
		"5, NVIDIA A100-SXM4-80GB, 81920, 71000, 92, 71",
		"6, NVIDIA A100-SXM4-80GB, 81920, 120, 0, 34",
		"7, NVIDIA A100-SXM4-80GB, 81920, 240, 2, 35",
	}, "\n")

	mockSSH := newRuntimeMockSSHServer(t, "secret-autodl-pw", gpuCSV)
	sshHost, sshPort := mockSSH.addr()

	// Local HTTP + WebSocket backend reachable via SSH direct-tcpip.
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			c, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			mt, msg, err := c.ReadMessage()
			if err == nil {
				_ = c.WriteMessage(mt, append([]byte("echo:"), msg...))
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","app":"comfyui"}`))
	}))
	defer backend.Close()
	backendPort := backend.Listener.Addr().(*net.TCPAddr).Port

	st := newTestStore()
	poolMock := newMockExternalPool()
	sshAcc := &models.Account{
		ID:       "acc_ssh_8xa100",
		Email:    "ssh://root@autodl-8xa100",
		Alias:    "AutoDL 8xA100",
		Provider: models.ProviderSSH,
		Enabled:  true,
		Health:   models.HealthHealthy,
		ProviderMeta: &models.ProviderAccountMeta{
			SSHHost:      sshHost,
			SSHPort:      sshPort,
			SSHUser:      "root",
			SSHAuthMode:  "password",
			SSHHostKeyFP: mockSSH.hostFP,
			SSHWorkDir:   "~/.colabhive_work",
			CostUSDPerHr: 1.25,
			RemoteVendor: "AutoDL",
		},
	}
	_ = st.SaveAccount(context.Background(), sshAcc)
	poolMock.add(sshAcc, `{"password":"secret-autodl-pw"}`)

	eng := NewConcreteEngine(st, poolMock, nil, &testHub{}, Options{DisableBackgroundLoops: true})
	t.Cleanup(func() { _ = eng.Close() })

	ctx := context.Background()
	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Name:        "a100-worker",
		Accelerator: models.AcceleratorA100,
		Provider:    models.ProviderSSH,
		GPUCount:    2,
	})
	if err != nil {
		t.Fatalf("CreateSession(SSH) failed: %v", err)
	}
	if sess.Provider != models.ProviderSSH {
		t.Fatalf("expected Provider=ssh, got %q", sess.Provider)
	}
	if len(sess.GPUIndices) != 2 || sess.GPUIndices[0] != 6 || sess.GPUIndices[1] != 7 {
		t.Fatalf("expected idle GPUs [6 7] picked on 8x A100, got %v", sess.GPUIndices)
	}
	if !strings.Contains(sess.RemoteWorkDir, "/root/.colabhive_work/"+sess.ID) {
		t.Fatalf("unexpected RemoteWorkDir: %q", sess.RemoteWorkDir)
	}
	if sess.RemoteGPUName != "NVIDIA A100-SXM4-80GB" || sess.HourlyCostUSD != 1.25 {
		t.Fatalf("unexpected metadata: gpu=%q cost=%.2f", sess.RemoteGPUName, sess.HourlyCostUSD)
	}
	if sess.SSHHost != sshHost || sess.SSHPort != sshPort {
		t.Fatalf("unexpected SSH host/port: %s:%d", sess.SSHHost, sess.SSHPort)
	}

	// 1. ExecuteCode verifies CUDA_VISIBLE_DEVICES=6,7 and PYTHONUNBUFFERED=1.
	var streamed strings.Builder
	execRes, err := eng.ExecuteCode(ctx, models.KernelExecRequest{
		SessionID: sess.ID,
		Code:      "print('hello 8xA100')",
		OnStdout:  func(chunk string) { streamed.WriteString(chunk) },
	})
	if err != nil {
		t.Fatalf("ExecuteCode(SSH) failed: %v", err)
	}
	if execRes.Status != "ok" || !strings.Contains(execRes.Stdout, "CUDA=6,7") || !strings.Contains(execRes.Stdout, "PYTHONUNBUFFERED=1") {
		t.Fatalf("expected CUDA=6,7 and PYTHONUNBUFFERED=1 in exec stdout, got status=%s stdout=%q", execRes.Status, execRes.Stdout)
	}
	if !strings.Contains(streamed.String(), "CUDA=6,7") {
		t.Fatalf("expected OnStdout callback to receive stdout, got %q", streamed.String())
	}

	// Non-zero Python exit code returns KernelExecResult{Status: "error"}, nil without losing session.
	errRes, err := eng.ExecuteCode(ctx, models.KernelExecRequest{
		SessionID: sess.ID,
		Code:      "raise RuntimeError('boom')",
	})
	if err != nil {
		t.Fatalf("expected nil transport error on python RuntimeError, got: %v", err)
	}
	if errRes.Status != "error" || errRes.ExecutionError == nil || errRes.ExecutionError.ExitCode == nil || *errRes.ExecutionError.ExitCode != 2 {
		t.Fatalf("unexpected python error result: %+v", errRes)
	}

	// 2. File operations (Upload, Download, List, Delete) + InstallPackages.
	testData := []byte("weights-checkpoint-v12-binary-\x00\x01\xff")
	if err := eng.UploadFile(ctx, sess.ID, "model.bin", testData); err != nil {
		t.Fatalf("UploadFile failed: %v", err)
	}
	gotData, err := eng.DownloadFile(ctx, sess.ID, "model.bin")
	if err != nil || !bytes.Equal(gotData, testData) {
		t.Fatalf("DownloadFile mismatch: err=%v got=%q", err, gotData)
	}
	entries, err := eng.ListFiles(ctx, sess.ID, "")
	if err != nil || len(entries) != 1 || entries[0].Name != "model.bin" {
		t.Fatalf("ListFiles unexpected: err=%v entries=%+v", err, entries)
	}
	if err := eng.DeleteFile(ctx, sess.ID, "model.bin"); err != nil {
		t.Fatalf("DeleteFile failed: %v", err)
	}
	pkgRes, err := eng.InstallPackages(ctx, sess.ID, []string{"torch", "diffusers"}, "")
	if err != nil || pkgRes.Status != "ok" || !strings.Contains(pkgRes.Stdout, "Installation Complete") {
		t.Fatalf("InstallPackages failed: err=%v res=%+v", err, pkgRes)
	}

	// 3. OpenRemoteTunnel HTTP + WebSocket over SSH direct-tcpip!
	dialer, err := eng.OpenRemoteTunnel(ctx, sess.ID, backendPort)
	if err != nil {
		t.Fatalf("OpenRemoteTunnel failed: %v", err)
	}
	defer dialer.Close()

	hc := &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext}}
	resp, err := hc.Get(fmt.Sprintf("http://127.0.0.1:%d/system_stats", backendPort))
	if err != nil {
		t.Fatalf("HTTP over OpenRemoteTunnel failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"comfyui"`) {
		t.Fatalf("unexpected tunneled HTTP response: %d %q", resp.StatusCode, string(body))
	}

	wsDialer := &websocket.Dialer{NetDialContext: dialer.DialContext}
	wsConn, _, err := wsDialer.Dial(fmt.Sprintf("ws://127.0.0.1:%d/ws", backendPort), nil)
	if err != nil {
		t.Fatalf("WebSocket over OpenRemoteTunnel failed: %v", err)
	}
	_ = wsConn.WriteMessage(websocket.TextMessage, []byte("comfy-prompt"))
	_, wsReply, err := wsConn.ReadMessage()
	_ = wsConn.Close()
	if err != nil || string(wsReply) != "echo:comfy-prompt" {
		t.Fatalf("unexpected WS reply over SSH tunnel: err=%v msg=%q", err, string(wsReply))
	}

	// 4. SyncRemoteAssignments refreshes SSH session without touching Colab APIs.
	syncRes, err := eng.SyncRemoteAssignments(ctx)
	if err != nil || syncRes.ActiveCount != 1 {
		t.Fatalf("SyncRemoteAssignments unexpected: err=%v res=%+v", err, syncRes)
	}

	// 5. StopSession kills managed PIDs under RemoteWorkDir and closes SSH client cleanly.
	if err := eng.StopSession(ctx, sess.ID); err != nil {
		t.Fatalf("StopSession(SSH) failed: %v", err)
	}
	if eng.getSSHClient(sess.ID) != nil {
		t.Fatalf("expected SSH client removed from pool after StopSession")
	}
	mockSSH.mu.Lock()
	killed := len(mockSSH.killedPIDs)
	mockSSH.mu.Unlock()
	if killed == 0 {
		t.Fatalf("expected StopSession to run managed PID cleanup command under RemoteWorkDir")
	}

	// 6. TOFU host key mismatch MUST fail closed!
	badAcc := *sshAcc
	badAcc.ID = "acc_ssh_badfp"
	badMeta := *sshAcc.ProviderMeta
	badMeta.SSHHostKeyFP = "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	badAcc.ProviderMeta = &badMeta
	_ = st.SaveAccount(ctx, &badAcc)
	poolMock.add(&badAcc, `{"password":"secret-autodl-pw"}`)

	_, err = eng.CreateSession(ctx, models.SessionAllocRequest{
		Accelerator:     models.AcceleratorA100,
		Provider:        models.ProviderSSH,
		AccountSelector: "id:acc_ssh_badfp",
	})
	if !errors.Is(err, sshtunnel.ErrHostKeyMismatch) {
		t.Fatalf("expected ErrHostKeyMismatch on pinned fingerprint mismatch, got: %v", err)
	}
}

func TestExternalSSH_UnsafeWorkDirFallback_ExpiredRental_And_CNYRate(t *testing.T) {
	mockSSH := newRuntimeMockSSHServer(t, "pw-audit", "0, NVIDIA RTX 4090, 24564, 100, 0, 35")
	sshHost, sshPort := mockSSH.addr()

	st := newTestStore()
	poolMock := newMockExternalPool()
	ctx := context.Background()

	// 1. Expired rental MUST fail closed before SSH dial (even when e.rtr == nil).
	expiredAt := time.Now().UTC().Add(-10 * time.Minute)
	expAcc := &models.Account{
		ID:       "acc_ssh_expired",
		Email:    "ssh://root@expired",
		Provider: models.ProviderSSH,
		Enabled:  true,
		Health:   models.HealthHealthy,
		ProviderMeta: &models.ProviderAccountMeta{
			SSHHost:         sshHost,
			SSHPort:         sshPort,
			SSHUser:         "root",
			SSHHostKeyFP:    mockSSH.hostFP,
			RentalExpiresAt: &expiredAt,
		},
	}
	_ = st.SaveAccount(ctx, expAcc)
	poolMock.add(expAcc, `{"password":"pw-audit"}`)

	eng := NewConcreteEngine(st, poolMock, nil, &testHub{}, Options{DisableBackgroundLoops: true})
	t.Cleanup(func() { _ = eng.Close() })

	if _, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Accelerator:     models.AcceleratorL4,
		Provider:        models.ProviderSSH,
		AccountSelector: "id:acc_ssh_expired",
	}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "expired") {
		t.Fatalf("expected expired SSH rental to fail closed, got: %v", err)
	}

	// 2. Unsafe SSHWorkDir ("/etc") falls back to safe dedicated workspace & CNY rate normalizes to USD (/7.20).
	futureAt := time.Now().UTC().Add(24 * time.Hour)
	cnyAcc := &models.Account{
		ID:       "acc_ssh_cny",
		Email:    "ssh://root@cny",
		Provider: models.ProviderSSH,
		Enabled:  true,
		Health:   models.HealthHealthy,
		ProviderMeta: &models.ProviderAccountMeta{
			SSHHost:         sshHost,
			SSHPort:         sshPort,
			SSHUser:         "root",
			SSHHostKeyFP:    mockSSH.hostFP,
			SSHWorkDir:      "/etc",
			CostUSDPerHr:    7.20,
			Currency:        "CNY",
			RentalExpiresAt: &futureAt,
		},
	}
	_ = st.SaveAccount(ctx, cnyAcc)
	poolMock.add(cnyAcc, `{"password":"pw-audit"}`)

	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Accelerator:     models.AcceleratorL4,
		Provider:        models.ProviderSSH,
		AccountSelector: "id:acc_ssh_cny",
	})
	if err != nil {
		t.Fatalf("CreateSession(CNY SSH) failed: %v", err)
	}
	if err := sshtunnel.ValidateSafeWorkDir(sess.RemoteWorkDir); err != nil {
		t.Fatalf("expected RemoteWorkDir %q to pass ValidateSafeWorkDir after unsafe /etc fallback: %v", sess.RemoteWorkDir, err)
	}
	if strings.HasPrefix(sess.RemoteWorkDir, "/etc") {
		t.Fatalf("unsafe /etc workdir leaked into RemoteWorkDir: %q", sess.RemoteWorkDir)
	}
	if sess.HourlyCostUSD != 1.0 {
		t.Fatalf("expected CNY 7.20/hr normalized to $1.00/hr USD, got %.4f", sess.HourlyCostUSD)
	}

	// 3. Even if a corrupted session row has unsafe RemoteWorkDir="/etc", stopExternalSession refuses to rm -f or read PIDs from /etc!
	sess.RemoteWorkDir = "/etc"
	_ = st.SaveSession(ctx, sess)
	mockSSH.mu.Lock()
	mockSSH.killedPIDs = nil
	mockSSH.mu.Unlock()
	if err := eng.StopSession(ctx, sess.ID); err != nil {
		t.Fatalf("StopSession failed: %v", err)
	}
	mockSSH.mu.Lock()
	for _, kCmd := range mockSSH.killedPIDs {
		if strings.Contains(kCmd, "/etc") || strings.Contains(kCmd, "rm -f") {
			mockSSH.mu.Unlock()
			t.Fatalf("expected stopExternalSession to refuse PID rm -f on unsafe /etc RemoteWorkDir, got cmd: %q", kCmd)
		}
	}
	mockSSH.mu.Unlock()
}

func TestExternalSSH_CloudModeBlocksPrivateLAN_And_TunnelReconnect(t *testing.T) {
	mockSSH := newRuntimeMockSSHServer(t, "pw-cloud-check", "0, NVIDIA RTX 4090, 24564, 100, 0, 36")
	sshHost, sshPort := mockSSH.addr()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("tunnel-alive"))
	}))
	defer backend.Close()
	backendPort := backend.Listener.Addr().(*net.TCPAddr).Port

	st := newTestStore()
	poolMock := newMockExternalPool()
	sshAcc := &models.Account{
		ID:       "acc_ssh_cloud_ssrf",
		Email:    "ssh://root@127.0.0.1",
		Alias:    "Local LAN Node",
		Provider: models.ProviderSSH,
		Enabled:  true,
		Health:   models.HealthHealthy,
		ProviderMeta: &models.ProviderAccountMeta{
			SSHHost:      sshHost,
			SSHPort:      sshPort,
			SSHUser:      "root",
			SSHHostKeyFP: mockSSH.hostFP,
		},
	}
	ctx := context.Background()
	_ = st.SaveAccount(ctx, sshAcc)
	poolMock.add(sshAcc, `{"password":"pw-cloud-check"}`)

	eng := NewConcreteEngine(st, poolMock, nil, &testHub{}, Options{
		DisableBackgroundLoops: true,
	})
	t.Cleanup(func() { _ = eng.Close() })

	// 1. In --mode cloud (propagated via pool.IsCloudMode()), dialing 127.0.0.1 MUST fail closed!
	poolMock.mu.Lock()
	poolMock.cloudMode = true
	poolMock.mu.Unlock()

	_, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Accelerator:     models.AcceleratorL4,
		Provider:        models.ProviderSSH,
		AccountSelector: "id:acc_ssh_cloud_ssrf",
	})
	if !errors.Is(err, sshtunnel.ErrHostAccessDenied) {
		t.Fatalf("expected ErrHostAccessDenied when pool.IsCloudMode()==true on loopback SSH, got: %v", err)
	}

	// 2. In local mode, create session, open tunnel, forcibly close pooled SSH client, and verify transparent reconnect!
	poolMock.mu.Lock()
	poolMock.cloudMode = false
	poolMock.mu.Unlock()

	sess, err := eng.CreateSession(ctx, models.SessionAllocRequest{
		Accelerator:     models.AcceleratorL4,
		Provider:        models.ProviderSSH,
		AccountSelector: "id:acc_ssh_cloud_ssrf",
	})
	if err != nil {
		t.Fatalf("CreateSession(SSH local) failed: %v", err)
	}

	dialer, err := eng.OpenRemoteTunnel(ctx, sess.ID, backendPort)
	if err != nil {
		t.Fatalf("OpenRemoteTunnel failed: %v", err)
	}
	defer dialer.Close()

	// Forcibly close the pooled SSH client to simulate a hard drop.
	if c := eng.getSSHClient(sess.ID); c != nil {
		_ = c.Close()
	}

	hc := &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext}}
	resp, err := hc.Get(fmt.Sprintf("http://127.0.0.1:%d/", backendPort))
	if err != nil {
		t.Fatalf("expected transparent SSH tunnel reconnect after client drop, got: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "tunnel-alive" {
		t.Fatalf("unexpected reconnected tunnel response: %d %q", resp.StatusCode, string(body))
	}
}
