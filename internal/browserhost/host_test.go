package browserhost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/colabhive/colabhive/internal/browserbridge"
	"github.com/colabhive/colabhive/internal/models"
)

func TestParseDevToolsActivePortDeriveURLAndExecutable(t *testing.T) {
	dir := t.TempDir()
	portFile := filepath.Join(dir, "DevToolsActivePort")
	if err := os.WriteFile(portFile, []byte("9222\n/devtools/browser/abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	port, path, err := parseDevToolsActivePort(portFile)
	if err != nil || port != 9222 || path != "/devtools/browser/abc" {
		t.Fatalf("unexpected parse result port=%d path=%q err=%v", port, path, err)
	}
	_ = os.WriteFile(portFile, []byte("9222\ndevtools/browser/xyz\n"), 0o600)
	if _, path, err := parseDevToolsActivePort(portFile); err != nil || path != "/devtools/browser/xyz" {
		t.Fatalf("expected leading slash normalization, got path=%q err=%v", path, err)
	}
	_ = os.WriteFile(portFile, []byte("notaport\n/devtools/browser/abc\n"), 0o600)
	if _, _, err := parseDevToolsActivePort(portFile); err == nil {
		t.Fatal("expected invalid port error")
	}
	_ = os.WriteFile(portFile, []byte("9222\n"), 0o600)
	if _, _, err := parseDevToolsActivePort(portFile); err == nil {
		t.Fatal("expected missing websocket path error")
	}

	if got := deriveWSURL("http://127.0.0.1:7860/"); got != "ws://127.0.0.1:7860/api/v1/browser-bridge/ws" {
		t.Fatalf("unexpected ws url %q", got)
	}
	if got := deriveWSURL("https://hive.example.com"); got != "wss://hive.example.com/api/v1/browser-bridge/ws" {
		t.Fatalf("unexpected wss url %q", got)
	}
	if got := deriveWSURL("ftp://bad"); got != "" {
		t.Fatalf("expected empty ws url for unsupported scheme, got %q", got)
	}

	exe := filepath.Join(dir, "fake-chrome")
	if err := os.WriteFile(exe, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := findBrowserExecutable(exe); err != nil || got != exe {
		t.Fatalf("override executable lookup failed got=%q err=%v", got, err)
	}
	if _, err := findBrowserExecutable(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("expected missing override error")
	}
}

func TestDefaultProfileDirIsPerAccountAndSafe(t *testing.T) {
	def := DefaultProfileDir("")
	if filepath.Base(def) != "default" {
		t.Fatalf("empty account key should use default profile, got %q", def)
	}
	a := DefaultProfileDir("acc_alpha")
	b := DefaultProfileDir("acc_beta")
	if a == b {
		t.Fatalf("different accounts must not share a profile dir: %q", a)
	}
	if filepath.Base(a) == "acc_alpha" || !strings.Contains(filepath.Base(a), "acc_alpha-") {
		t.Fatalf("expected readable sanitized account profile name, got %q", a)
	}
	for _, raw := range []string{"../../escape", `acc\..\x`, "a/b@example.com"} {
		dir := DefaultProfileDir(raw)
		base := filepath.Base(dir)
		if strings.Contains(base, "..") || strings.ContainsAny(base, `/\`) {
			t.Fatalf("unsafe profile dir for %q: %q", raw, dir)
		}
		if filepath.Clean(dir) == filepath.Clean(filepath.Join(filepath.Dir(dir), "..", "escape")) {
			t.Fatalf("profile dir escaped base for %q: %q", raw, dir)
		}
	}
	if DefaultProfileDir("A+B@example.com") == DefaultProfileDir("A_B@example.com") {
		t.Fatal("sanitized profile names must retain a collision-resistant hash suffix")
	}
}

func TestRequestPairing(t *testing.T) {
	var sawAuth, sawBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/browser-bridge/pairing" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		sawAuth = r.Header.Get("Authorization")
		buf := make([]byte, 1024)
		n, _ := r.Body.Read(buf)
		sawBody = string(buf[:n])
		_ = json.NewEncoder(w).Encode(browserbridge.PairingInfo{
			Code: "bbp_test_code", WSURL: "ws://127.0.0.1:7860/api/v1/browser-bridge/ws",
			ExpiresInSec: 300, AccountID: "acc_1", Connector: browserbridge.ConnectorDesktopCDP,
		})
	}))
	defer ts.Close()

	info, err := requestPairing(context.Background(), ts.URL, "adm_tok", "acc_1", "")
	if err != nil || info == nil || info.Code != "bbp_test_code" {
		t.Fatalf("requestPairing failed info=%+v err=%v", info, err)
	}
	if sawAuth != "Bearer adm_tok" || !strings.Contains(sawBody, `"account_id":"acc_1"`) || !strings.Contains(sawBody, `"connector":"desktop_cdp"`) {
		t.Fatalf("unexpected request auth=%q body=%q", sawAuth, sawBody)
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"bad admin token","code":"unauthorized"}`))
	}))
	defer errServer.Close()
	_, err = requestPairing(context.Background(), errServer.URL, "bad", "", "")
	var ce *connectorError
	if !errors.As(err, &ce) || !ce.Permanent {
		t.Fatalf("expected permanent unauthorized error, got %v", err)
	}

	transientServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"temporary"}`))
	}))
	defer transientServer.Close()
	_, err = requestPairing(context.Background(), transientServer.URL, "", "", "")
	if !errors.As(err, &ce) || ce.Permanent {
		t.Fatalf("expected transient server error, got %v", err)
	}
}

type testAccountLookup struct {
	mu      sync.RWMutex
	byID    map[string]*models.Account
	byEmail map[string]*models.Account
}

func newTestAccountLookup(accs ...*models.Account) *testAccountLookup {
	m := &testAccountLookup{byID: map[string]*models.Account{}, byEmail: map[string]*models.Account{}}
	for _, a := range accs {
		m.byID[a.ID] = a
		m.byEmail[strings.ToLower(a.Email)] = a
	}
	return m
}

func (m *testAccountLookup) GetAccount(_ context.Context, id string) (*models.Account, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if a, ok := m.byID[id]; ok {
		cp := *a
		return &cp, nil
	}
	return nil, errors.New("not found")
}

func (m *testAccountLookup) GetAccountByEmail(_ context.Context, email string) (*models.Account, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if a, ok := m.byEmail[strings.ToLower(strings.TrimSpace(email))]; ok {
		cp := *a
		return &cp, nil
	}
	return nil, errors.New("not found")
}

type fakeAgent struct {
	mu        sync.Mutex
	status    agentStatus
	events    chan agentEvent
	done      chan struct{}
	once      sync.Once
	calls     []map[string]any
	callFn    func(ctx context.Context, cmd map[string]any) (agentResponse, error)
	cancelC   chan string
	blockGrab bool
	started   chan struct{}
	startOnce sync.Once
}

func newFakeAgent(st agentStatus) *fakeAgent {
	return &fakeAgent{
		status:  st,
		events:  make(chan agentEvent, 16),
		done:    make(chan struct{}),
		cancelC: make(chan string, 4),
		started: make(chan struct{}),
	}
}

func (f *fakeAgent) setBlockGrab(v bool) {
	f.mu.Lock()
	f.blockGrab = v
	f.mu.Unlock()
}

func (f *fakeAgent) Call(ctx context.Context, cmd map[string]any) (agentResponse, error) {
	f.mu.Lock()
	cp := make(map[string]any, len(cmd))
	for k, v := range cmd {
		cp[k] = v
	}
	f.calls = append(f.calls, cp)
	fn := f.callFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, cmd)
	}
	switch cmd["cmd"] {
	case "status":
		raw, _ := json.Marshal(f.status)
		return agentResponse{OK: true, Data: raw}, nil
	case "release":
		return agentResponse{OK: true, Data: []byte(`{"released":true}`)}, nil
	case "cancel":
		return agentResponse{OK: true, Data: []byte(`{"cancelled":true}`)}, nil
	default:
		return agentResponse{OK: false, Error: &agentError{Code: "bad_request", Message: "unexpected command"}}, nil
	}
}

func (f *fakeAgent) Status(ctx context.Context) (agentStatus, error) {
	resp, err := f.Call(ctx, map[string]any{"cmd": "status"})
	if err != nil {
		return agentStatus{}, err
	}
	if !resp.OK {
		return agentStatus{}, errors.New("status failed")
	}
	var st agentStatus
	if err := json.Unmarshal(resp.Data, &st); err != nil {
		return agentStatus{}, err
	}
	return st, nil
}

func (f *fakeAgent) Cancel(_ context.Context, jobID string) error {
	f.mu.Lock()
	f.calls = append(f.calls, map[string]any{"cmd": "cancel", "job_id": jobID})
	f.mu.Unlock()
	select {
	case f.cancelC <- jobID:
	default:
	}
	return nil
}

func (f *fakeAgent) Events() <-chan agentEvent { return f.events }
func (f *fakeAgent) Done() <-chan struct{}     { return f.done }
func (f *fakeAgent) Close() error {
	f.once.Do(func() { close(f.done) })
	return nil
}

func (f *fakeAgent) sawCommand(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c["cmd"] == name {
			return true
		}
	}
	return false
}

func TestConnectAndServeGrabReleaseCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	acc := &models.Account{ID: "acc_host_1", Email: "host1@example.com", Provider: models.ProviderColab, Enabled: true, Health: models.HealthHealthy}
	svc := browserbridge.NewService(browserbridge.Config{
		Version:           "test",
		BaseURL:           "http://127.0.0.1:7860",
		Store:             newTestAccountLookup(acc),
		HeartbeatInterval: 60 * time.Millisecond,
	})
	defer func() { _ = svc.Close() }()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grant, ok := svc.ConsumePairingToken(r.URL.Query().Get("token"))
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		svc.ServeConn(r.Context(), conn, grant, r.RemoteAddr)
	}))
	defer func() {
		ts.CloseClientConnections()
		ts.Close()
	}()
	pair, err := svc.CreatePairingToken(context.Background(), browserbridge.PairingRequest{AccountID: acc.ID, Connector: browserbridge.ConnectorDesktopCDP})
	if err != nil {
		t.Fatalf("CreatePairingToken: %v", err)
	}
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/browser-bridge/ws"

	agent := newFakeAgent(agentStatus{URL: "https://colab.research.google.com/notebooks/empty.ipynb", Ready: true, Email: acc.Email, Version: "1.0.0"})
	agent.callFn = func(callCtx context.Context, cmd map[string]any) (agentResponse, error) {
		switch cmd["cmd"] {
		case "status":
			raw, _ := json.Marshal(agent.status)
			return agentResponse{OK: true, Data: raw}, nil
		case "grab":
			jobID, _ := cmd["job_id"].(string)
			select {
			case agent.events <- agentEvent{Event: "progress", JobID: jobID, Phase: "connecting", Target: "A100"}:
			default:
			}
			agent.mu.Lock()
			block := agent.blockGrab
			agent.mu.Unlock()
			if block {
				agent.startOnce.Do(func() { close(agent.started) })
				select {
				case <-agent.cancelC:
					return agentResponse{OK: true, Data: []byte(`{"status":"cancelled","error_code":"cancelled","error_message":"cancelled by test"}`)}, nil
				case <-callCtx.Done():
					return agentResponse{}, callCtx.Err()
				}
			}
			return agentResponse{OK: true, Data: []byte(`{
				"status":"ready","endpoint":"gpu-a100-hm-host1","managed_id":"gpu-a100-hm-host1",
				"accelerator":"A100","shape":"high_ram","vram_gb":80,
				"runtime_proxy":{"url":"https://8080-gpu-a100-hm-host1.prod.r.colab.dev","token":"tok_host","token_expires_in_sec":3600}
			}`)}, nil
		case "release":
			if cmd["endpoint"] == "gpu-bad-release" {
				return agentResponse{OK: false, Error: &agentError{Code: "release_failed", Message: "not created by agent"}}, nil
			}
			return agentResponse{OK: true, Data: []byte(`{"released":true}`)}, nil
		case "cancel":
			return agentResponse{OK: true, Data: []byte(`{"cancelled":true}`)}, nil
		default:
			return agentResponse{OK: false, Error: &agentError{Code: "bad_request", Message: "unknown"}}, nil
		}
	}

	connErr := make(chan error, 1)
	go func() {
		connErr <- connectAndServe(ctx, wsURL, pair.Code, agent, agentStatus{
			URL: "https://colab.research.google.com/notebooks/empty.ipynb", Ready: true, Email: acc.Email, Version: "1.0.0",
		}, "test-host", nil)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for !svc.Connected(acc.ID) {
		if time.Now().After(deadline) {
			t.Fatal("host did not connect to browser bridge")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Grab round trip.
	res, err := svc.Allocate(context.Background(), browserbridge.GrabRequest{
		AccountID: acc.ID, Accelerator: "A100", MachineShape: "high_ram", MinVRAMGB: 80, TimeoutSec: 30,
	})
	if err != nil {
		t.Fatalf("Allocate failed: %v", err)
	}
	if res == nil || res.Endpoint != "gpu-a100-hm-host1" || res.RuntimeProxy == nil || res.RuntimeProxy.Token != "tok_host" || res.Shape != "high_ram" {
		t.Fatalf("unexpected Allocate result: %+v", res)
	}

	// Release success + failure mapping.
	if err := svc.Release(context.Background(), acc.ID, "gpu-a100-hm-host1"); err != nil {
		t.Fatalf("Release success failed: %v", err)
	}
	if err := svc.Release(context.Background(), acc.ID, "gpu-bad-release"); browserbridge.ErrorCode(err) != browserbridge.CodeReleaseFailed {
		t.Fatalf("expected release_failed, got %v", err)
	}

	// Cancel path: host must forward cancel to page agent and deliver cancelled result.
	// Use a short deadline so the service sends cancel_grab promptly.
	agent.setBlockGrab(true)
	cancelCtx, cancelFn := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelFn()
	_, cancelErr := svc.Allocate(cancelCtx, browserbridge.GrabRequest{
		AccountID: acc.ID, Accelerator: "G4", MachineShape: "high_ram", TimeoutSec: 30,
	})
	if !errors.Is(cancelErr, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded on canceled allocate, got %v", cancelErr)
	}
	select {
	case <-agent.started:
	default:
		t.Fatal("grab command did not reach fake page agent")
	}
	agent.setBlockGrab(false)
	// Wait for the service to clear its busy state.
	deadline = time.Now().Add(2 * time.Second)
	for {
		busy := false
		for _, c := range svc.Status().Connections {
			if c.Busy {
				busy = true
			}
		}
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("connector stayed busy after cancel")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Stop host and ensure it exits cleanly.
	cancel()
	select {
	case err := <-connErr:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("connectAndServe returned error on shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("connectAndServe did not exit on shutdown")
	}
	_ = agent.Close()
	if !agent.sawCommand("grab") || !agent.sawCommand("release") || !agent.sawCommand("cancel") {
		t.Fatalf("expected grab/release/cancel commands, calls=%+v", agent.calls)
	}
}
