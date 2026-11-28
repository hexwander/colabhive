package llmgw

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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/sshtunnel"
)

func startLLMTestSSHServer(t *testing.T, password string) (host string, port int, fp string) {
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

type sshLLMPortDialer struct {
	client *sshtunnel.Client
	target string
	closed atomic.Bool
}

func (d *sshLLMPortDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	if d.closed.Load() {
		return nil, net.ErrClosed
	}
	return d.client.DialContext(ctx, network, d.target)
}

func (d *sshLLMPortDialer) Close() error {
	d.closed.Store(true)
	return nil
}

type externalLLMRuntimeStub struct {
	models.RuntimeEngine
	mu          sync.Mutex
	allocReqs   []models.SessionAllocRequest
	sessions    map[string]*models.RuntimeSession
	stoppedIDs  []string
	createFn    func(ctx context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error)
	sshClient   *sshtunnel.Client
	tunnelOpens atomic.Int32
	execCalls   atomic.Int32
}

func newExternalLLMRuntimeStub() *externalLLMRuntimeStub {
	return &externalLLMRuntimeStub{
		sessions: make(map[string]*models.RuntimeSession),
	}
}

func (r *externalLLMRuntimeStub) CreateSession(ctx context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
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

func (r *externalLLMRuntimeStub) GetSession(_ context.Context, id string) (*models.RuntimeSession, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[id]
	if !ok {
		return nil, models.ErrSessionNotFound
	}
	cp := *s
	return &cp, nil
}

func (r *externalLLMRuntimeStub) ListSessions(_ context.Context, _ models.SessionFilter) ([]*models.RuntimeSession, error) {
	return nil, nil
}

func (r *externalLLMRuntimeStub) ExecuteCode(_ context.Context, req models.KernelExecRequest) (*models.KernelExecResult, error) {
	r.execCalls.Add(1)
	if req.CallerName == "llmgw-bootstrap" {
		return &models.KernelExecResult{Status: "ok", Stdout: "COLABHIVE_LLM_LIVE:ok\n"}, nil
	}
	return &models.KernelExecResult{Status: "ok"}, nil
}

func (r *externalLLMRuntimeStub) StopSession(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stoppedIDs = append(r.stoppedIDs, id)
	if s, ok := r.sessions[id]; ok {
		s.Status = models.SessionStopped
	}
	return nil
}

func (r *externalLLMRuntimeStub) OpenRemoteTunnel(_ context.Context, _ string, remotePort int) (models.RemoteTunnelDialer, error) {
	r.tunnelOpens.Add(1)
	if r.sshClient == nil {
		return nil, errors.New("ssh client not ready")
	}
	return &sshLLMPortDialer{
		client: r.sshClient,
		target: fmt.Sprintf("127.0.0.1:%d", remotePort),
	}, nil
}

func TestLLMGW_ExternalSSHTunnel_V1PassThrough_Chat_And_StatusFields(t *testing.T) {
	// 1. Local mock Ollama server serving BOTH /v1/chat/completions (SSE with reasoning) and /api/chat (NDJSON).
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w,
				"data: {\"model\":\"hf.co/example:Q4\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\",\"reasoning\":\"Thinking over SSH\"}}]}\n\n"+
					"data: {\"model\":\"hf.co/example:Q4\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello from SSH A100!\"}}]}\n\n"+
					"data: [DONE]\n\n",
			)
		case "/api/chat":
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w,
				`{"message":{"role":"assistant","thinking":"Step A"},"done":false}`+"\n"+
					`{"message":{"role":"assistant","content":"Answer over SSH"},"done":true,"prompt_eval_count":10,"eval_count":6}`+"\n",
			)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ollamaSrv.Close()
	ollamaPort := ollamaSrv.Listener.Addr().(*net.TCPAddr).Port

	// 2. Start in-process SSH server & client.
	sshHost, sshPort, hostFP := startLLMTestSSHServer(t, "pw-llmgw")
	sshClient, err := sshtunnel.Dial(context.Background(), sshtunnel.Config{
		Host:              sshHost,
		Port:              sshPort,
		User:              "root",
		Password:          "pw-llmgw",
		ExpectedHostKeyFP: hostFP,
	})
	if err != nil {
		t.Fatalf("dial mock ssh: %v", err)
	}
	t.Cleanup(func() { _ = sshClient.Close() })

	// 3. Configure runtime stub: note empty ProxyURL / ProxyToken / KernelID (so commtunnel.SupportsJupyterCommTunnel is FALSE!).
	rt := newExternalLLMRuntimeStub()
	rt.sshClient = sshClient
	rt.createFn = func(_ context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
		if req.Provider == "" || req.Provider == models.ProviderColab {
			return nil, errors.New("colab backend HTTP 503: temporary capacity shortage")
		}
		return &models.RuntimeSession{
			ID:            "sess_ssh_llm_1",
			Name:          req.Name,
			AccountID:     "acc_ssh_a100",
			Provider:      models.ProviderSSH,
			Accelerator:   models.AcceleratorA100,
			GPUIndices:    []int{6, 7},
			HourlyCostUSD: 1.40,
			RemoteGPUName: "NVIDIA A100-SXM4-80GB",
			Status:        models.SessionIdle,
		}, nil
	}

	svc := NewService(nil, rt, nil, nil, Config{DemoMode: false})
	svc.ollamaPort = ollamaPort
	t.Cleanup(func() { _ = svc.Close() })

	// 4. Start LLM with v1.2 allocation fields & AllowExternalFallback=true (Colab 503 -> SSH fallback!).
	status, err := svc.Start(context.Background(), models.LLMStartRequest{
		ModelID:               DefaultModelID,
		PreferredGPU:          models.AcceleratorA100,
		GPUCount:              2,
		GPUIndices:            []int{6, 7},
		MaxPriceUSDHr:         1.50,
		AllowExternalFallback: true,
	})
	if err != nil {
		t.Fatalf("Start(LLM external fallback) failed: %v", err)
	}

	// Verify v1.2 allocation controls propagated to SessionAllocRequest and status fields populated!
	rt.mu.Lock()
	reqs := append([]models.SessionAllocRequest(nil), rt.allocReqs...)
	rt.mu.Unlock()
	if len(reqs) != 2 || reqs[1].Provider != models.ProviderSSH || reqs[1].GPUCount != 2 || reqs[1].MaxPriceUSDHr != 1.50 {
		t.Fatalf("unexpected SessionAllocRequests: %+v", reqs)
	}
	if status.Provider != models.ProviderSSH || len(status.GPUIndices) != 2 || status.GPUIndices[0] != 6 || status.GPUIndices[1] != 7 {
		t.Fatalf("expected Provider=ssh and GPUIndices=[6 7] on LLMGatewayStatus, got %+v", status)
	}
	if status.HourlyCostUSD != 1.40 || status.RemoteGPUName != "NVIDIA A100-SXM4-80GB" || status.FreeTierActive {
		t.Fatalf("unexpected v1.2 status metadata: %+v", status)
	}

	// Reset execCalls counter after bootstrap so we prove /v1 and /api/chat go 100% over SSH direct-tcpip (0 ExecuteCode calls!).
	rt.execCalls.Store(0)

	// 5. ProxyNativeOllamaV1 `/v1/chat/completions` streaming SSE with reasoning -> reasoning_content over SSH tunnel!
	rec := httptest.NewRecorder()
	handled, err := svc.ProxyNativeOllamaV1(
		context.Background(),
		"/v1/chat/completions",
		status.ActiveModelID,
		[]byte(`{"model":"`+status.ActiveModelID+`","messages":[{"role":"user","content":"hi"}],"stream":true}`),
		http.Header{},
		rec,
	)
	if err != nil || !handled {
		t.Fatalf("ProxyNativeOllamaV1(SSH) failed: handled=%v err=%v", handled, err)
	}
	if rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"reasoning_content":"Thinking over SSH"`) ||
		!strings.Contains(rec.Body.String(), `"content":"Hello from SSH A100!"`) {
		t.Fatalf("unexpected /v1 SSE body over SSH tunnel: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Chat `/api/chat` NDJSON streaming over SSH tunnel!
	var streamedTokens strings.Builder
	chatResp, err := svc.Chat(context.Background(), ChatInferRequest{
		Model:    status.ActiveModelID,
		Messages: []ChatMessage{{Role: "user", Content: "ping"}},
	}, func(chunk string) error {
		streamedTokens.WriteString(chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("Chat(SSH) failed: %v", err)
	}
	if !strings.Contains(chatResp.Content, "<think>\nStep A\n</think>\n\nAnswer over SSH") {
		t.Fatalf("unexpected Chat content over SSH tunnel: %q", chatResp.Content)
	}
	if rt.tunnelOpens.Load() != 1 {
		t.Fatalf("expected 1 pooled OpenRemoteTunnel call reused across /v1 and /api/chat, got %d", rt.tunnelOpens.Load())
	}
	if rt.execCalls.Load() != 0 {
		t.Fatalf("expected 0 ExecuteCode fallback calls when SSH direct-tcpip tunnel is active, got %d", rt.execCalls.Load())
	}

	// 7. Stop() closes SSH tunnel and clears v1.2 metadata.
	stoppedStatus, err := svc.Stop(context.Background())
	if err != nil {
		t.Fatalf("Stop() failed: %v", err)
	}
	if len(stoppedStatus.GPUIndices) != 0 || stoppedStatus.HourlyCostUSD != 0 || stoppedStatus.RemoteGPUName != "" {
		t.Fatalf("expected v1.2 status fields cleared on Stop, got %+v", stoppedStatus)
	}
	svc.tunnelMu.Lock()
	remaining := len(svc.ollamaTunnels)
	svc.tunnelMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 remaining ollama tunnels after Stop, got %d", remaining)
	}

	// 8. Shared-SSH daemon PID tracking: bootstrap, infer, and proxy scripts record spawned PIDs under $COLABHIVE_WORK_DIR/managed.pids.
	bootPy := buildOllamaBootstrapPythonWithID("qwen3:8b", "boot_llm_1", 8192, 1)
	if !strings.Contains(bootPy, "COLABHIVE_WORK_DIR") || !strings.Contains(bootPy, "managed.pids") || !strings.Contains(bootPy, "__ch_srv.pid") {
		t.Fatalf("expected buildOllamaBootstrapPython to record worker and ollama serve PIDs to COLABHIVE_WORK_DIR/managed.pids")
	}
	inferPy := buildOllamaInferPython("e30=", 8192, 1)
	if !strings.Contains(inferPy, "COLABHIVE_WORK_DIR") || !strings.Contains(inferPy, "managed.pids") {
		t.Fatalf("expected buildOllamaInferPython to record respawned ollama serve PID to COLABHIVE_WORK_DIR/managed.pids")
	}
	proxyPy := buildOllamaHTTPProxyPython("/v1/chat/completions", "e30=", nil, 8192, 1)
	if !strings.Contains(proxyPy, "COLABHIVE_WORK_DIR") || !strings.Contains(proxyPy, "managed.pids") {
		t.Fatalf("expected buildOllamaHTTPProxyPython to record respawned ollama serve PID to COLABHIVE_WORK_DIR/managed.pids")
	}
}
