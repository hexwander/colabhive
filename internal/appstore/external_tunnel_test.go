package appstore

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/sshtunnel"
)

// startAppTestSSHServer launches a minimal pure-Go SSH server supporting password auth and direct-tcpip forwarding.
func startAppTestSSHServer(t *testing.T, password string) (host string, port int, fp string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ssh host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new host signer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ssh: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(raw net.Conn) {
				defer raw.Close()
				cfg := &ssh.ServerConfig{
					PasswordCallback: func(_ ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
						if string(pass) == password {
							return &ssh.Permissions{}, nil
						}
						return nil, errors.New("denied")
					},
				}
				cfg.AddHostKey(signer)
				sc, chans, reqs, err := ssh.NewServerConn(raw, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "direct-tcpip" {
						_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					go func(chReq ssh.NewChannel) {
						var p struct {
							DestAddr   string
							DestPort   uint32
							OriginAddr string
							OriginPort uint32
						}
						if err := ssh.Unmarshal(chReq.ExtraData(), &p); err != nil {
							_ = chReq.Reject(ssh.ConnectionFailed, "bad payload")
							return
						}
						up, err := net.DialTimeout("tcp", net.JoinHostPort(p.DestAddr, strconv.Itoa(int(p.DestPort))), 3*time.Second)
						if err != nil {
							_ = chReq.Reject(ssh.ConnectionFailed, err.Error())
							return
						}
						ch, rqs, err := chReq.Accept()
						if err != nil {
							_ = up.Close()
							return
						}
						go ssh.DiscardRequests(rqs)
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
					}(nc)
				}
			}(c)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port, ssh.FingerprintSHA256(signer.PublicKey())
}

type sshFixedPortDialer struct {
	client *sshtunnel.Client
	target string
	closed atomic.Bool
}

func (d *sshFixedPortDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	if d.closed.Load() {
		return nil, net.ErrClosed
	}
	return d.client.DialContext(ctx, network, d.target)
}

func (d *sshFixedPortDialer) Close() error {
	d.closed.Store(true)
	return nil
}

type externalAppRuntimeStub struct {
	models.RuntimeEngine
	mu          sync.Mutex
	allocReqs   []models.SessionAllocRequest
	sessions    map[string]*models.RuntimeSession
	stoppedIDs  []string
	createFn    func(ctx context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error)
	sshClient   *sshtunnel.Client
	tunnelOpens atomic.Int32
}

func newExternalAppRuntimeStub() *externalAppRuntimeStub {
	return &externalAppRuntimeStub{
		sessions: make(map[string]*models.RuntimeSession),
	}
}

func (r *externalAppRuntimeStub) CreateSession(ctx context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
	r.mu.Lock()
	r.allocReqs = append(r.allocReqs, req)
	fn := r.createFn
	r.mu.Unlock()
	sess, err := fn(ctx, req)
	if err == nil && sess != nil {
		r.mu.Lock()
		r.sessions[sess.ID] = sess
		r.mu.Unlock()
	}
	return sess, err
}

func (r *externalAppRuntimeStub) GetSession(_ context.Context, id string) (*models.RuntimeSession, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[id]
	if !ok {
		return nil, models.ErrSessionNotFound
	}
	cp := *s
	return &cp, nil
}

func (r *externalAppRuntimeStub) ListSessions(_ context.Context, _ models.SessionFilter) ([]*models.RuntimeSession, error) {
	return nil, nil
}

func (r *externalAppRuntimeStub) ExecuteCode(_ context.Context, _ models.KernelExecRequest) (*models.KernelExecResult, error) {
	return &models.KernelExecResult{Status: "ok", Stdout: "ready"}, nil
}

func (r *externalAppRuntimeStub) StopSession(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stoppedIDs = append(r.stoppedIDs, id)
	if s, ok := r.sessions[id]; ok {
		s.Status = models.SessionStopped
	}
	return nil
}

func (r *externalAppRuntimeStub) OpenRemoteTunnel(_ context.Context, sessionID string, remotePort int) (models.RemoteTunnelDialer, error) {
	r.tunnelOpens.Add(1)
	if r.sshClient == nil {
		return nil, errors.New("no ssh client configured")
	}
	return &sshFixedPortDialer{
		client: r.sshClient,
		target: fmt.Sprintf("127.0.0.1:%d", remotePort),
	}, nil
}

type externalAppPoolStub struct {
	models.AccountPoolService
	accounts []*models.Account
}

func (p *externalAppPoolStub) ListAccounts(_ context.Context) ([]*models.Account, error) {
	return p.accounts, nil
}

func (p *externalAppPoolStub) GetAccount(_ context.Context, id string) (*models.Account, error) {
	for _, a := range p.accounts {
		if a.ID == id {
			return a, nil
		}
	}
	return nil, errors.New("not found")
}

func TestAppStore_HybridFallback_And_SSHLoopbackBridgeProxy(t *testing.T) {
	// 1. Start mock remote ComfyUI HTTP + SSE + WebSocket /ws server.
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	remoteComfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/system_stats":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"comfyui":"live-over-ssh","gpu":"RTX PRO 6000 96GB"}`))
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			mt, data, err := conn.ReadMessage()
			if err == nil {
				_ = conn.WriteMessage(mt, append([]byte("comfy-ws:"), data...))
			}
		case "/colabhive/v1/health":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"transport":"ssh-direct-tcpip"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remoteComfy.Close()
	remotePort := remoteComfy.Listener.Addr().(*net.TCPAddr).Port

	// 2. Start in-process SSH server and dial persistent client.
	sshHost, sshPort, hostFP := startAppTestSSHServer(t, "pw-appstore")
	sshClient, err := sshtunnel.Dial(context.Background(), sshtunnel.Config{
		Host:              sshHost,
		Port:              sshPort,
		User:              "root",
		Password:          "pw-appstore",
		ExpectedHostKeyFP: hostFP,
	})
	if err != nil {
		t.Fatalf("dial mock ssh: %v", err)
	}
	t.Cleanup(func() { _ = sshClient.Close() })

	// 3. Configure runtime stub: primary Colab returns HTTP 503 shortage -> hybrid fallback picks ssh -> boots cleanly!
	rt := newExternalAppRuntimeStub()
	rt.sshClient = sshClient
	rt.createFn = func(_ context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
		if req.Provider == "" || req.Provider == models.ProviderColab {
			return nil, errors.New("colab backend HTTP 503: temporary GPU shortage")
		}
		if req.Provider == models.ProviderSSH {
			return &models.RuntimeSession{
				ID:            "sess_ssh_fallback_1",
				Name:          req.Name,
				AccountID:     "acc_ssh_1",
				Provider:      models.ProviderSSH,
				Accelerator:   models.AcceleratorG4,
				GPUIndices:    []int{6},
				HourlyCostUSD: 0.95,
				RemoteGPUName: "NVIDIA RTX PRO 6000 Blackwell",
				Status:        models.SessionIdle,
			}, nil
		}
		return nil, fmt.Errorf("unexpected provider %s", req.Provider)
	}

	poolStub := &externalAppPoolStub{
		accounts: []*models.Account{
			{ID: "acc_colab_1", Provider: models.ProviderColab, Enabled: true, Health: models.HealthHealthy},
			{ID: "acc_ssh_1", Alias: "Xianyu G4", Provider: models.ProviderSSH, Enabled: true, Health: models.HealthHealthy},
		},
	}

	mgr := NewManager(poolStub, rt, nil, nil, Config{
		DataDir:                t.TempDir(),
		DisableUserHomePlugins: true,
		DemoMode:               false,
		CloudMode:              false,
		WatchdogInterval:       50 * time.Millisecond,
		IdleTimeoutOverride:    120 * time.Millisecond,
	})
	t.Cleanup(func() { _ = mgr.Close() })

	autoResume := false
	inst, err := mgr.Launch(context.Background(), models.AppLaunchRequest{
		TemplateID:            "comfyui",
		PreferredGPU:          models.AcceleratorG4,
		CustomRemotePort:      remotePort,
		AutoResumeEnabled:     &autoResume,
		GPUCount:              1,
		GPUIndices:            []int{6},
		MaxPriceUSDHr:         1.50,
		AllowExternalFallback: true,
	})
	if err != nil {
		t.Fatalf("Launch with hybrid fallback failed: %v", err)
	}

	// Verify hybrid fallback tried Colab first, then fell back to SSH with MaxPriceUSDHr preserved.
	rt.mu.Lock()
	reqs := append([]models.SessionAllocRequest(nil), rt.allocReqs...)
	rt.mu.Unlock()
	if len(reqs) != 2 || reqs[0].Provider != "" || reqs[1].Provider != models.ProviderSSH {
		t.Fatalf("expected [Colab -> SSH] hybrid fallback sequence, got %+v", reqs)
	}
	if reqs[1].MaxPriceUSDHr != 1.50 || reqs[1].GPUCount != 1 || len(reqs[1].GPUIndices) != 1 || reqs[1].GPUIndices[0] != 6 {
		t.Fatalf("expected v1.2 allocation controls propagated on fallback: %+v", reqs[1])
	}
	if inst.Provider != models.ProviderSSH || inst.HourlyCostUSD != 0.95 || inst.RemoteGPUName != "NVIDIA RTX PRO 6000 Blackwell" || len(inst.GPUIndices) != 1 || inst.GPUIndices[0] != 6 {
		t.Fatalf("expected v1.2 metadata populated on AppInstance: %+v", inst)
	}
	if inst.FreeTierActive {
		t.Fatalf("expected FreeTierActive=false on SSH provider")
	}
	if !inst.LocalBridgeActive || inst.LocalURL == "" {
		t.Fatalf("expected isolated local loopback bridge active, got %+v", inst)
	}

	// 4. Hit the isolated loopback bridge over HTTP -> must proxy through SSH direct-tcpip (OpenRemoteTunnel)!
	httpResp, err := http.Get(inst.LocalURL + "/system_stats")
	if err != nil {
		t.Fatalf("GET local bridge failed: %v", err)
	}
	rawBody, _ := io.ReadAll(httpResp.Body)
	_ = httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK || !strings.Contains(string(rawBody), `"live-over-ssh"`) {
		t.Fatalf("unexpected local bridge HTTP response: %d %q", httpResp.StatusCode, string(rawBody))
	}

	// 5. Hit the isolated loopback bridge over WebSocket /ws (ComfyUI Desktop!) -> must upgrade cleanly!
	u, err := url.Parse(inst.LocalURL)
	if err != nil {
		t.Fatalf("parse LocalURL: %v", err)
	}
	wsURL := "ws://" + u.Host + "/ws"
	wsHdr := http.Header{"Origin": {"http://" + u.Host}}
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, wsHdr)
	if err != nil {
		t.Fatalf("WebSocket /ws over SSH loopback bridge failed: %v", err)
	}
	_ = wsConn.WriteMessage(websocket.TextMessage, []byte("workflow-run"))
	_, wsMsg, err := wsConn.ReadMessage()
	_ = wsConn.Close()
	if err != nil || string(wsMsg) != "comfy-ws:workflow-run" {
		t.Fatalf("unexpected WebSocket reply over SSH bridge: err=%v msg=%q", err, string(wsMsg))
	}
	if rt.tunnelOpens.Load() == 0 {
		t.Fatalf("expected runtime.OpenRemoteTunnel to be called for SSH app bridge")
	}

	// 6. Verify idle auto-stop reaper terminates the external session via rt.StopSession!
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur, gErr := mgr.GetInstance(inst.ID)
		if gErr == nil && cur.State == models.AppStateStopped {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	cur, err := mgr.GetInstance(inst.ID)
	if err != nil || cur.State != models.AppStateStopped {
		t.Fatalf("expected idle reaper to stop external app instance, got state=%v err=%v", cur, err)
	}
	rt.mu.Lock()
	stopped := append([]string(nil), rt.stoppedIDs...)
	rt.mu.Unlock()
	if len(stopped) == 0 || stopped[0] != "sess_ssh_fallback_1" {
		t.Fatalf("expected idle reaper to call rt.StopSession(sess_ssh_fallback_1), got %v", stopped)
	}
}

func TestAppStore_GetInstanceMediaClient_OverSSHTunnel(t *testing.T) {
	remoteWanGP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/colabhive/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"engine":"wangp-ssh"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer remoteWanGP.Close()
	remotePort := remoteWanGP.Listener.Addr().(*net.TCPAddr).Port

	sshHost, sshPort, hostFP := startAppTestSSHServer(t, "pw-wangp")
	sshClient, err := sshtunnel.Dial(context.Background(), sshtunnel.Config{
		Host:              sshHost,
		Port:              sshPort,
		User:              "root",
		Password:          "pw-wangp",
		ExpectedHostKeyFP: hostFP,
	})
	if err != nil {
		t.Fatalf("dial ssh: %v", err)
	}
	t.Cleanup(func() { _ = sshClient.Close() })

	rt := newExternalAppRuntimeStub()
	rt.sshClient = sshClient
	rt.createFn = func(_ context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
		return &models.RuntimeSession{
			ID:          "sess_ssh_wangp",
			Name:        req.Name,
			AccountID:   "acc_ssh_1",
			Provider:    models.ProviderSSH,
			Accelerator: models.AcceleratorG4,
			Status:      models.SessionIdle,
		}, nil
	}
	mgr := NewManager(nil, rt, nil, nil, Config{
		DataDir:                t.TempDir(),
		DisableUserHomePlugins: true,
		DemoMode:               false,
		CloudMode:              false,
	})
	t.Cleanup(func() { _ = mgr.Close() })

	autoResume := false
	inst, err := mgr.Launch(context.Background(), models.AppLaunchRequest{
		TemplateID:        "wangp",
		Provider:          models.ProviderSSH,
		CustomRemotePort:  remotePort,
		AutoResumeEnabled: &autoResume,
	})
	if err != nil {
		t.Fatalf("Launch wangp on SSH failed: %v", err)
	}

	hc, baseURL, _, err := mgr.GetInstanceMediaClient(context.Background(), inst.ID)
	if err != nil {
		t.Fatalf("GetInstanceMediaClient(SSH) failed: %v", err)
	}
	resp, err := hc.Get(baseURL + "/health")
	if err != nil {
		t.Fatalf("GET media.v1 /health over SSH tunnel failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"wangp-ssh"`) {
		t.Fatalf("unexpected media.v1 health response: %d %q", resp.StatusCode, string(body))
	}

	if _, err := mgr.Stop(context.Background(), inst.ID); err != nil {
		t.Fatalf("Stop(wangp SSH) failed: %v", err)
	}
	rt.mu.Lock()
	stopped := append([]string(nil), rt.stoppedIDs...)
	rt.mu.Unlock()
	if len(stopped) != 1 || stopped[0] != "sess_ssh_wangp" {
		t.Fatalf("expected Stop to terminate SSH session via StopSession, got %v", stopped)
	}
}

func TestAppStore_SharedSSHPIDTracking_And_RehydratePreservesExternalProvider(t *testing.T) {
	// 1. Detached bootstrap script registers both runner PID and app daemon PID into $COLABHIVE_WORK_DIR/managed.pids.
	bootPy := buildDetachedAppBootstrapPython("comfyui", "print('boot')", "boot_123")
	if !strings.Contains(bootPy, "COLABHIVE_WORK_DIR") || !strings.Contains(bootPy, "managed.pids") || !strings.Contains(bootPy, "/content/comfyui.pid") {
		t.Fatalf("expected buildDetachedAppBootstrapPython to track COLABHIVE_WORK_DIR/managed.pids and /content/comfyui.pid")
	}

	// 2. Rehydration preserves external Provider and GPUIndices on managedInstance for Restart/TriggerFailover.
	rt := newExternalAppRuntimeStub()
	rt.sessions["sess_rehyd_ssh"] = &models.RuntimeSession{
		ID:            "sess_rehyd_ssh",
		Name:          "app-comfyui-rehyd1",
		AccountID:     "acc_ssh_1",
		Provider:      models.ProviderSSH,
		Accelerator:   models.AcceleratorA100,
		GPUIndices:    []int{6, 7},
		HourlyCostUSD: 1.25,
		RemoteGPUName: "NVIDIA A100-SXM4-80GB",
		Status:        models.SessionIdle,
	}
	rt.createFn = func(_ context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
		return rt.sessions["sess_rehyd_ssh"], nil
	}

	// Override ListSessions via wrapper so NewManager rehydrates the live SSH session.
	listRT := &rehydratingExternalRuntimeStub{externalAppRuntimeStub: rt}
	poolStub := &externalAppPoolStub{
		accounts: []*models.Account{
			{ID: "acc_ssh_1", Alias: "AutoDL 8x A100", Provider: models.ProviderSSH, Enabled: true, Health: models.HealthHealthy},
		},
	}

	mgr := NewManager(poolStub, listRT, nil, nil, Config{
		DataDir:                t.TempDir(),
		DisableUserHomePlugins: true,
		DemoMode:               false,
		CloudMode:              false,
	})
	t.Cleanup(func() { _ = mgr.Close() })

	mgr.mu.RLock()
	var found *managedInstance
	for _, mi := range mgr.instances {
		if mi.inst.SessionID == "sess_rehyd_ssh" {
			found = mi
			break
		}
	}
	mgr.mu.RUnlock()
	if found == nil {
		t.Fatalf("expected rehydrateActiveInstances to restore live SSH app instance")
	}
	if found.provider != models.ProviderSSH || len(found.gpuIndices) != 2 || found.gpuIndices[0] != 6 || found.gpuIndices[1] != 7 {
		t.Fatalf("expected rehydrated managedInstance to preserve provider=ssh and gpuIndices=[6 7], got provider=%q gpuIndices=%v", found.provider, found.gpuIndices)
	}
}

type rehydratingExternalRuntimeStub struct {
	*externalAppRuntimeStub
}

func (r *rehydratingExternalRuntimeStub) ListSessions(_ context.Context, _ models.SessionFilter) ([]*models.RuntimeSession, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*models.RuntimeSession, 0, len(r.sessions))
	for _, s := range r.sessions {
		cp := *s
		out = append(out, &cp)
	}
	return out, nil
}
