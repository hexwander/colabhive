package browserbridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/colabhive/colabhive/internal/models"
)

type mockAccountLookup struct {
	mu      sync.RWMutex
	byID    map[string]*models.Account
	byEmail map[string]*models.Account
}

func newMockAccountLookup(accs ...*models.Account) *mockAccountLookup {
	m := &mockAccountLookup{
		byID:    make(map[string]*models.Account),
		byEmail: make(map[string]*models.Account),
	}
	for _, a := range accs {
		m.byID[a.ID] = a
		m.byEmail[strings.ToLower(strings.TrimSpace(a.Email))] = a
	}
	return m
}

func (m *mockAccountLookup) GetAccount(_ context.Context, id string) (*models.Account, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if a, ok := m.byID[id]; ok {
		cp := *a
		return &cp, nil
	}
	return nil, errors.New("not found")
}

func (m *mockAccountLookup) GetAccountByEmail(_ context.Context, email string) (*models.Account, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if a, ok := m.byEmail[strings.ToLower(strings.TrimSpace(email))]; ok {
		cp := *a
		return &cp, nil
	}
	return nil, errors.New("not found")
}

func testColabAccount(id, email string) *models.Account {
	return &models.Account{
		ID:       id,
		Email:    email,
		Provider: models.ProviderColab,
		Enabled:  true,
		Health:   models.HealthHealthy,
	}
}

type bridgeTestServer struct {
	t   *testing.T
	svc *Service
	ts  *httptest.Server
}

func newBridgeTestServer(t *testing.T, svc *Service) *bridgeTestServer {
	t.Helper()
	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/browser-bridge/ws", func(w http.ResponseWriter, r *http.Request) {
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
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		_ = svc.Close()
		ts.CloseClientConnections()
		ts.Close()
	})
	return &bridgeTestServer{t: t, svc: svc, ts: ts}
}

func (b *bridgeTestServer) dial(token string, hello HelloMessage) *websocket.Conn {
	b.t.Helper()
	wsURL := "ws" + strings.TrimPrefix(b.ts.URL, "http") + "/api/v1/browser-bridge/ws?token=" + token
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		b.t.Fatalf("dial failed (status=%d): %v", status, err)
	}
	b.t.Cleanup(func() { _ = conn.Close() })
	if hello.Type == "" {
		hello.Type = MsgHello
	}
	if hello.Protocol == 0 {
		hello.Protocol = ProtocolVersion
	}
	if hello.Connector == "" {
		hello.Connector = ConnectorExtension
	}
	if hello.Version == "" {
		hello.Version = "test-1.0"
	}
	if err := conn.WriteJSON(hello); err != nil {
		b.t.Fatalf("write hello: %v", err)
	}
	ack := readJSONFrame[HelloAckMessage](b.t, conn, MsgHelloAck, 3*time.Second)
	if ack.Protocol != ProtocolVersion || ack.ConnectionID == "" {
		b.t.Fatalf("unexpected hello_ack: %+v", ack)
	}
	return conn
}

func (b *bridgeTestServer) newPairing(accountID, connector string) *PairingInfo {
	b.t.Helper()
	info, err := b.svc.CreatePairingToken(context.Background(), PairingRequest{AccountID: accountID, Connector: connector})
	if err != nil {
		b.t.Fatalf("CreatePairingToken: %v", err)
	}
	return info
}

func readJSONFrame[T any](t *testing.T, conn *websocket.Conn, wantType string, timeout time.Duration) T {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read frame (want %s): %v", wantType, err)
		}
		hdr, err := DecodeHeader(raw)
		if err != nil {
			t.Fatalf("decode header: %v (raw=%s)", err, string(raw))
		}
		if hdr.Type == MsgPing {
			_ = conn.WriteJSON(map[string]any{"type": MsgPong})
			continue
		}
		if wantType != "" && hdr.Type != wantType {
			t.Fatalf("unexpected frame type %q, want %q (raw=%s)", hdr.Type, wantType, string(raw))
		}
		var out T
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode %s: %v", wantType, err)
		}
		return out
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}

func TestPairingTokenSingleUseExpiryAndValidation(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	acc := testColabAccount("acc_1", "one@example.com")
	svc := NewService(Config{
		Version:    "test",
		BaseURL:    "http://127.0.0.1:7860",
		Store:      newMockAccountLookup(acc),
		PairingTTL: time.Minute,
		Now:        func() time.Time { return now },
	})
	defer func() { _ = svc.Close() }()

	info, err := svc.CreatePairingToken(context.Background(), PairingRequest{AccountID: acc.ID, Connector: ConnectorExtension})
	if err != nil {
		t.Fatalf("CreatePairingToken: %v", err)
	}
	if !strings.HasPrefix(info.Code, pairingCodePrefix) || info.AccountID != acc.ID || info.Connector != ConnectorExtension {
		t.Fatalf("unexpected pairing info: %+v", info)
	}
	if info.WSURL != "ws://127.0.0.1:7860/api/v1/browser-bridge/ws" {
		t.Fatalf("unexpected ws_url %q", info.WSURL)
	}
	if info.PairingURL != "http://127.0.0.1:7860/connect/browser?code="+info.Code {
		t.Fatalf("unexpected pairing_url %q", info.PairingURL)
	}
	if info.ExpiresInSec != 60 {
		t.Fatalf("expected 60s expiry, got %d", info.ExpiresInSec)
	}
	grant, ok := svc.ConsumePairingToken(info.Code)
	if !ok || grant.AccountID != acc.ID || grant.ExpectedEmail != acc.Email || grant.Connector != ConnectorExtension {
		t.Fatalf("unexpected consumed grant ok=%v grant=%+v", ok, grant)
	}
	if _, ok := svc.ConsumePairingToken(info.Code); ok {
		t.Fatal("pairing code must be single-use")
	}
	if _, ok := svc.ConsumePairingToken(""); ok {
		t.Fatal("empty pairing code must be rejected")
	}

	// Expired code is rejected.
	expired, err := svc.CreatePairingToken(context.Background(), PairingRequest{AccountID: acc.ID})
	if err != nil {
		t.Fatalf("CreatePairingToken(expired): %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, ok := svc.ConsumePairingToken(expired.Code); ok {
		t.Fatal("expired pairing code must be rejected")
	}

	// Unknown account and unsupported connector are rejected.
	if _, err := svc.CreatePairingToken(context.Background(), PairingRequest{AccountID: "acc_missing"}); ErrorCode(err) != CodeAccountNotFound {
		t.Fatalf("expected account_not_found, got %v", err)
	}
	if _, err := svc.CreatePairingToken(context.Background(), PairingRequest{AccountID: acc.ID, Connector: "weird"}); ErrorCode(err) != CodeBadRequest {
		t.Fatalf("expected bad_request for connector, got %v", err)
	}
	// Account-specific pairing by email resolves the account as well.
	byEmail, err := svc.CreatePairingToken(context.Background(), PairingRequest{AccountEmail: "ONE@example.com", Connector: ConnectorDesktopCDP})
	if err != nil || byEmail.AccountID != acc.ID {
		t.Fatalf("expected pairing by account_email to resolve %s, got %+v err=%v", acc.ID, byEmail, err)
	}
	if _, err := svc.CreatePairingToken(context.Background(), PairingRequest{AccountEmail: "missing@example.com"}); ErrorCode(err) != CodeAccountNotFound {
		t.Fatalf("expected account_not_found for unknown email, got %v", err)
	}
}

func TestServeConnHelloBindsAccountHeartbeatAndReplacement(t *testing.T) {
	acc := testColabAccount("acc_1", "one@example.com")
	lookup := newMockAccountLookup(acc)
	svc := NewService(Config{
		Version:           "test",
		BaseURL:           "http://127.0.0.1:7860",
		Store:             lookup,
		HeartbeatInterval: 60 * time.Millisecond,
	})
	srv := newBridgeTestServer(t, svc)
	pair1 := srv.newPairing(acc.ID, ConnectorExtension)
	conn1 := srv.dial(pair1.Code, HelloMessage{
		Email:        acc.Email,
		PageURL:      "https://colab.research.google.com/drive/x",
		Capabilities: Capabilities{Accelerators: []string{"A100", "G4", "h100"}, A100Shapes: []string{"hm", "s"}},
	})
	status := svc.Status()
	if len(status.Connections) != 1 {
		t.Fatalf("expected 1 connection, got %+v", status)
	}
	c1 := status.Connections[0]
	if c1.AccountID != acc.ID || c1.AccountEmail != acc.Email || c1.Connector != ConnectorExtension || c1.Busy {
		t.Fatalf("unexpected connection info: %+v", c1)
	}
	if len(c1.Capabilities.Accelerators) != 3 || len(c1.Capabilities.A100Shapes) != 2 {
		t.Fatalf("unexpected capabilities: %+v", c1.Capabilities)
	}

	// Heartbeat: server should send ping frames; reply pong and remain connected.
	_ = conn1.SetReadDeadline(time.Now().Add(time.Second))
	sawPing := false
	for !sawPing {
		_, raw, err := conn1.ReadMessage()
		if err != nil {
			t.Fatalf("read ping frame: %v", err)
		}
		hdr, hErr := DecodeHeader(raw)
		if hErr != nil {
			t.Fatalf("decode ping header: %v", hErr)
		}
		if hdr.Type == MsgPing {
			sawPing = true
			if err := conn1.WriteJSON(map[string]any{"type": MsgPong}); err != nil {
				t.Fatalf("write pong: %v", err)
			}
		}
	}
	time.Sleep(30 * time.Millisecond)
	if !svc.Connected(acc.ID) {
		t.Fatal("expected account to remain connected after pong")
	}

	// A second pairing for the same account replaces the old connection cleanly.
	pair2 := srv.newPairing(acc.ID, ConnectorDesktopCDP)
	conn2 := srv.dial(pair2.Code, HelloMessage{
		Connector: ConnectorDesktopCDP,
		Email:     acc.Email,
	})
	status = svc.Status()
	if len(status.Connections) != 1 || status.Connections[0].Connector != ConnectorDesktopCDP {
		t.Fatalf("expected replacement connection, got %+v", status)
	}
	// Old connection must be closed.
	_ = conn1.SetReadDeadline(time.Now().Add(time.Second))
	for {
		if _, _, err := conn1.ReadMessage(); err != nil {
			break
		}
	}
	if svc.Connected(acc.ID) != true {
		t.Fatal("replacement connection should stay connected")
	}
	if !svc.Disconnect(acc.ID) {
		t.Fatal("Disconnect(accountID) should succeed")
	}
	waitFor(t, time.Second, func() bool { return !svc.Connected(acc.ID) })
	_ = conn2.Close()
}

func TestExpectedEmailMismatchAndGenericPairing(t *testing.T) {
	acc := testColabAccount("acc_1", "one@example.com")
	lookup := newMockAccountLookup(acc)
	svc := NewService(Config{Store: lookup, HeartbeatInterval: time.Second})
	srv := newBridgeTestServer(t, svc)

	// Account-specific pairing rejects a browser signed in as a different email.
	pair := srv.newPairing(acc.ID, "")
	wsURL := "ws" + strings.TrimPrefix(srv.ts.URL, "http") + "/api/v1/browser-bridge/ws?token=" + pair.Code
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if err := conn.WriteJSON(HelloMessage{
		Type: MsgHello, Protocol: ProtocolVersion, Connector: ConnectorExtension,
		Version: "test", Email: "other@example.com",
	}); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	errFrame := readJSONFrame[map[string]any](t, conn, MsgError, time.Second)
	if errFrame["code"] != CodeAccountMismatch {
		t.Fatalf("expected account_mismatch error frame, got %+v", errFrame)
	}
	_ = conn.Close()
	if svc.Connected(acc.ID) {
		t.Fatal("mismatched hello must not bind the account")
	}

	// Generic pairing requires hello.email and resolves the account by email.
	generic, err := svc.CreatePairingToken(context.Background(), PairingRequest{})
	if err != nil {
		t.Fatalf("generic pairing: %v", err)
	}
	conn2 := srv.dial(generic.Code, HelloMessage{Email: "ONE@example.com"})
	if !svc.Connected(acc.ID) {
		t.Fatal("generic pairing with matching email should bind account")
	}
	_ = conn2.Close()

	// Unknown email on generic pairing is rejected.
	generic2, err := svc.CreatePairingToken(context.Background(), PairingRequest{})
	if err != nil {
		t.Fatalf("generic pairing 2: %v", err)
	}
	wsURL2 := "ws" + strings.TrimPrefix(srv.ts.URL, "http") + "/api/v1/browser-bridge/ws?token=" + generic2.Code
	conn3, _, err := websocket.DefaultDialer.Dial(wsURL2, nil)
	if err != nil {
		t.Fatalf("dial generic 2: %v", err)
	}
	_ = conn3.WriteJSON(HelloMessage{Type: MsgHello, Protocol: ProtocolVersion, Connector: ConnectorExtension, Version: "t", Email: "missing@example.com"})
	errFrame = readJSONFrame[map[string]any](t, conn3, MsgError, time.Second)
	if errFrame["code"] != CodeAccountNotFound {
		t.Fatalf("expected account_not_found, got %+v", errFrame)
	}
	_ = conn3.Close()
}

func TestAllocateJobRoundTripFailureAndRelease(t *testing.T) {
	acc := testColabAccount("acc_1", "one@example.com")
	lookup := newMockAccountLookup(acc)
	svc := NewService(Config{Store: lookup, HeartbeatInterval: time.Second})
	srv := newBridgeTestServer(t, svc)

	// Not connected -> structured error.
	_, err := svc.Allocate(context.Background(), GrabRequest{AccountID: acc.ID, Accelerator: "A100", MachineShape: "high_ram"})
	if ErrorCode(err) != CodeNotConnected {
		t.Fatalf("expected not_connected, got %v", err)
	}

	pair := srv.newPairing(acc.ID, ConnectorExtension)
	conn := srv.dial(pair.Code, HelloMessage{Email: acc.Email})

	// Ready round trip with progress.
	done := make(chan struct{})
	var allocRes *GrabResult
	var allocErr error
	go func() {
		allocRes, allocErr = svc.Allocate(context.Background(), GrabRequest{
			AccountID:    acc.ID,
			Accelerator:  "a100",
			MachineShape: "hm",
			MinVRAMGB:    80,
			NotebookHash: "nbh_test",
		})
		close(done)
	}()
	req := readJSONFrame[GrabRequest](t, conn, MsgGrabRequest, 2*time.Second)
	if req.JobID == "" || req.Accelerator != "A100" || req.MachineShape != "high_ram" || req.MinVRAMGB != 80 || req.NotebookHash != "nbh_test" {
		t.Fatalf("unexpected grab_request: %+v", req)
	}
	if err := conn.WriteJSON(GrabProgress{Type: MsgGrabProgress, JobID: req.JobID, Phase: "connecting", Target: "A100"}); err != nil {
		t.Fatalf("write progress: %v", err)
	}
	if err := conn.WriteJSON(GrabResult{
		Type: MsgGrabResult, JobID: req.JobID, Status: "ready",
		Endpoint: "gpu-a100-hm-test1", ManagedID: "gpu-a100-hm-test1",
		Accelerator: "A100", Shape: "high_ram", VRAMGB: 80,
		RuntimeProxy: &RuntimeProxyInfo{URL: "https://8080-gpu-a100-hm-test1.prod.r.colab.dev", Token: "tok_1", TokenExpiresInSec: 3600},
	}); err != nil {
		t.Fatalf("write ready result: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Allocate did not return")
	}
	if allocErr != nil || allocRes == nil || allocRes.Endpoint != "gpu-a100-hm-test1" || allocRes.RuntimeProxy.Token != "tok_1" {
		t.Fatalf("unexpected Allocate result res=%+v err=%v", allocRes, allocErr)
	}
	waitFor(t, time.Second, func() bool {
		for _, c := range svc.Status().Connections {
			if c.Busy {
				return false
			}
		}
		return true
	})

	// Failed result maps to structured error with retry_after_sec.
	done2 := make(chan struct{})
	var failedRes *GrabResult
	var failedErr error
	go func() {
		failedRes, failedErr = svc.Allocate(context.Background(), GrabRequest{AccountID: acc.ID, Accelerator: "G4", MachineShape: "high_ram"})
		close(done2)
	}()
	req2 := readJSONFrame[GrabRequest](t, conn, MsgGrabRequest, 2*time.Second)
	if req2.Accelerator != "G4" || req2.MachineShape != "high_ram" {
		t.Fatalf("unexpected G4 grab_request: %+v", req2)
	}
	if err := conn.WriteJSON(GrabResult{
		Type: MsgGrabResult, JobID: req2.JobID, Status: "failed",
		ErrorCode: CodeNoBackends, ErrorMessage: "AssignFailure[4]", RetryAfterSec: 7,
	}); err != nil {
		t.Fatalf("write failed result: %v", err)
	}
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("Allocate failed job did not return")
	}
	if failedRes != nil {
		t.Fatalf("expected nil result on failure, got %+v", failedRes)
	}
	var be *Error
	if !errors.As(failedErr, &be) || be.Code != CodeNoBackends || be.RetryAfter() != 7*time.Second {
		t.Fatalf("expected no_backends retry 7s, got %v", failedErr)
	}

	// Mismatched ready result is rejected and the connector receives a release_request.
	done3 := make(chan struct{})
	var mismatchErr error
	go func() {
		_, mismatchErr = svc.Allocate(context.Background(), GrabRequest{AccountID: acc.ID, Accelerator: "A100", MachineShape: "high_ram"})
		close(done3)
	}()
	req3 := readJSONFrame[GrabRequest](t, conn, MsgGrabRequest, 2*time.Second)
	if err := conn.WriteJSON(GrabResult{
		Type: MsgGrabResult, JobID: req3.JobID, Status: "ready",
		Endpoint: "gpu-g4-wrong", ManagedID: "gpu-g4-wrong", Accelerator: "G4", Shape: "high_ram",
		RuntimeProxy: &RuntimeProxyInfo{URL: "https://8080-gpu-g4-wrong.prod.r.colab.dev", Token: "tok_wrong"},
	}); err != nil {
		t.Fatalf("write mismatch result: %v", err)
	}
	relReq := readJSONFrame[ReleaseRequest](t, conn, MsgReleaseRequest, 3*time.Second)
	if relReq.Endpoint != "gpu-g4-wrong" || relReq.RequestID == "" {
		t.Fatalf("unexpected release_request: %+v", relReq)
	}
	if err := conn.WriteJSON(ReleaseResult{Type: MsgReleaseResult, RequestID: relReq.RequestID, OK: true}); err != nil {
		t.Fatalf("write release_result: %v", err)
	}
	select {
	case <-done3:
	case <-time.After(3 * time.Second):
		t.Fatal("mismatched Allocate did not return")
	}
	if ErrorCode(mismatchErr) != CodePageError {
		t.Fatalf("expected page_error for mismatched accelerator, got %v", mismatchErr)
	}

	// Explicit Release round trip.
	relDone := make(chan error, 1)
	go func() {
		relDone <- svc.Release(context.Background(), acc.ID, "gpu-a100-hm-test1")
	}()
	relReq2 := readJSONFrame[ReleaseRequest](t, conn, MsgReleaseRequest, 2*time.Second)
	if relReq2.Endpoint != "gpu-a100-hm-test1" {
		t.Fatalf("unexpected release endpoint %q", relReq2.Endpoint)
	}
	_ = conn.WriteJSON(ReleaseResult{Type: MsgReleaseResult, RequestID: relReq2.RequestID, OK: true})
	if err := <-relDone; err != nil {
		t.Fatalf("Release failed: %v", err)
	}

	// Release failure propagates.
	go func() {
		relDone <- svc.Release(context.Background(), acc.ID, "gpu-a100-hm-test1")
	}()
	relReq3 := readJSONFrame[ReleaseRequest](t, conn, MsgReleaseRequest, 2*time.Second)
	_ = conn.WriteJSON(ReleaseResult{Type: MsgReleaseResult, RequestID: relReq3.RequestID, OK: false, Error: "boom"})
	if err := <-relDone; ErrorCode(err) != CodeReleaseFailed {
		t.Fatalf("expected release_failed, got %v", err)
	}
}

func TestAllocateCancelAndLateResultRelease(t *testing.T) {
	acc := testColabAccount("acc_1", "one@example.com")
	svc := NewService(Config{Store: newMockAccountLookup(acc), HeartbeatInterval: time.Second})
	srv := newBridgeTestServer(t, svc)
	pair := srv.newPairing(acc.ID, ConnectorExtension)
	conn := srv.dial(pair.Code, HelloMessage{Email: acc.Email})

	// Parent context cancellation -> cancel_grab; connector replies cancelled.
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := svc.Allocate(ctx, GrabRequest{AccountID: acc.ID, Accelerator: "G4", MachineShape: "high_ram"})
		errCh <- err
	}()
	req := readJSONFrame[GrabRequest](t, conn, MsgGrabRequest, 2*time.Second)
	cancelMsg := readJSONFrame[CancelGrab](t, conn, MsgCancelGrab, 2*time.Second)
	if cancelMsg.JobID != req.JobID {
		t.Fatalf("cancel job mismatch: %+v vs %+v", cancelMsg, req)
	}
	_ = conn.WriteJSON(GrabResult{Type: MsgGrabResult, JobID: req.JobID, Status: "cancelled"})
	select {
	case err := <-errCh:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context deadline exceeded, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Allocate did not return after cancel")
	}

	// Parent cancellation + late ready result -> server sends release_request for orphan cleanup.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel2()
	errCh2 := make(chan error, 1)
	go func() {
		_, err := svc.Allocate(ctx2, GrabRequest{AccountID: acc.ID, Accelerator: "A100", MachineShape: "standard"})
		errCh2 <- err
	}()
	req2 := readJSONFrame[GrabRequest](t, conn, MsgGrabRequest, 2*time.Second)
	_ = readJSONFrame[CancelGrab](t, conn, MsgCancelGrab, 2*time.Second)
	_ = conn.WriteJSON(GrabResult{
		Type: MsgGrabResult, JobID: req2.JobID, Status: "ready",
		Endpoint: "gpu-a100-s-late1", ManagedID: "gpu-a100-s-late1", Accelerator: "A100", Shape: "standard",
		RuntimeProxy: &RuntimeProxyInfo{URL: "https://8080-gpu-a100-s-late1.prod.r.colab.dev", Token: "tok_late"},
	})
	relReq := readJSONFrame[ReleaseRequest](t, conn, MsgReleaseRequest, 3*time.Second)
	if relReq.Endpoint != "gpu-a100-s-late1" {
		t.Fatalf("expected late result release for gpu-a100-s-late1, got %+v", relReq)
	}
	_ = conn.WriteJSON(ReleaseResult{Type: MsgReleaseResult, RequestID: relReq.RequestID, OK: true})
	select {
	case err := <-errCh2:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context deadline exceeded, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Allocate late result did not return")
	}
}

func TestDisconnectFailsPendingJobAndBusyGuard(t *testing.T) {
	acc := testColabAccount("acc_1", "one@example.com")
	svc := NewService(Config{Store: newMockAccountLookup(acc), HeartbeatInterval: time.Second})
	srv := newBridgeTestServer(t, svc)
	pair := srv.newPairing(acc.ID, ConnectorExtension)
	conn := srv.dial(pair.Code, HelloMessage{Email: acc.Email})

	errCh := make(chan error, 1)
	go func() {
		_, err := svc.Allocate(context.Background(), GrabRequest{AccountID: acc.ID, Accelerator: "G4", MachineShape: "high_ram"})
		errCh <- err
	}()
	_ = readJSONFrame[GrabRequest](t, conn, MsgGrabRequest, 2*time.Second)

	// Second concurrent job on the same connector is rejected as busy.
	if _, err := svc.Allocate(context.Background(), GrabRequest{AccountID: acc.ID, Accelerator: "A100", MachineShape: "standard"}); ErrorCode(err) != CodeConnectorBusy {
		t.Fatalf("expected connector_busy, got %v", err)
	}

	// Closing the connector fails the pending job promptly.
	_ = conn.Close()
	select {
	case err := <-errCh:
		if ErrorCode(err) != CodeDisconnected {
			t.Fatalf("expected disconnected, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending Allocate did not fail on disconnect")
	}
	waitFor(t, time.Second, func() bool { return len(svc.Status().Connections) == 0 })
}

func TestP0SecurityAndFallbackAllowlist(t *testing.T) {
	acc := testColabAccount("acc_p0", "p0@example.com")
	svc := NewService(Config{Store: newMockAccountLookup(acc), HeartbeatInterval: time.Second})
	srv := newBridgeTestServer(t, svc)

	// P0-4: Account-bound pairing MUST reject empty hello.email (prevents silent cross-account billing).
	pairEmpty := srv.newPairing(acc.ID, ConnectorExtension)
	wsEmpty := "ws" + strings.TrimPrefix(srv.ts.URL, "http") + "/api/v1/browser-bridge/ws?token=" + pairEmpty.Code
	connEmpty, _, err := websocket.DefaultDialer.Dial(wsEmpty, nil)
	if err != nil {
		t.Fatalf("dial empty email test: %v", err)
	}
	if err := connEmpty.WriteJSON(HelloMessage{
		Type: MsgHello, Protocol: ProtocolVersion, Connector: ConnectorExtension, Version: "test", Email: "",
	}); err != nil {
		t.Fatalf("write empty email hello: %v", err)
	}
	errFrame := readJSONFrame[map[string]any](t, connEmpty, MsgError, time.Second)
	if errFrame["code"] != CodeAccountMismatch {
		t.Fatalf("expected account_mismatch for empty hello.email, got %+v", errFrame)
	}
	_ = connEmpty.Close()
	if svc.Connected(acc.ID) {
		t.Fatal("empty hello.email must not bind account")
	}

	// Connect with verified email for fallback & proxy URL tests.
	pair := srv.newPairing(acc.ID, ConnectorExtension)
	conn := srv.dial(pair.Code, HelloMessage{Email: acc.Email})

	// P0-1: G4 request with allowed fallback ["G4", "A100"] MUST accept A100 80GB High-RAM without releasing it.
	doneFB := make(chan struct{})
	var fbRes *GrabResult
	var fbErr error
	go func() {
		fbRes, fbErr = svc.Allocate(context.Background(), GrabRequest{
			AccountID:           acc.ID,
			Accelerator:         "G4",
			AllowedAccelerators: []string{"G4", "A100"},
			MachineShape:        "high_ram",
			MinVRAMGB:           80,
		})
		close(doneFB)
	}()
	reqFB := readJSONFrame[GrabRequest](t, conn, MsgGrabRequest, 2*time.Second)
	if len(reqFB.AllowedAccelerators) != 2 || reqFB.AllowedAccelerators[0] != "G4" || reqFB.AllowedAccelerators[1] != "A100" {
		t.Fatalf("expected allowed_accelerators [G4 A100], got %+v", reqFB.AllowedAccelerators)
	}
	if err := conn.WriteJSON(GrabResult{
		Type: MsgGrabResult, JobID: reqFB.JobID, Status: "ready",
		Endpoint: "gpu-a100-hm-fb1", ManagedID: "gpu-a100-hm-fb1",
		Accelerator: "A100", Shape: "high_ram", VRAMGB: 80,
		RuntimeProxy: &RuntimeProxyInfo{URL: "https://8080-gpu-a100-hm-fb1.prod.r.colab.dev", Token: "tok_fb1", TokenExpiresInSec: 3600},
	}); err != nil {
		t.Fatalf("write fallback ready: %v", err)
	}
	<-doneFB
	if fbErr != nil || fbRes == nil || fbRes.Accelerator != "A100" || fbRes.Shape != "high_ram" {
		t.Fatalf("expected G4->A100 80GB fallback to succeed, got res=%+v err=%v", fbRes, fbErr)
	}

	// P0-1: G4 request with MinVRAMGB=80 MUST still reject fallback A100 40GB (standard) and release it.
	doneSmall := make(chan struct{})
	var smallErr error
	go func() {
		_, smallErr = svc.Allocate(context.Background(), GrabRequest{
			AccountID:           acc.ID,
			Accelerator:         "G4",
			AllowedAccelerators: []string{"G4", "A100"},
			MachineShape:        "high_ram",
			MinVRAMGB:           80,
		})
		close(doneSmall)
	}()
	reqSmall := readJSONFrame[GrabRequest](t, conn, MsgGrabRequest, 2*time.Second)
	_ = conn.WriteJSON(GrabResult{
		Type: MsgGrabResult, JobID: reqSmall.JobID, Status: "ready",
		Endpoint: "gpu-a100-s-small1", ManagedID: "gpu-a100-s-small1",
		Accelerator: "A100", Shape: "standard", VRAMGB: 40,
		RuntimeProxy: &RuntimeProxyInfo{URL: "https://8080-gpu-a100-s-small1.prod.r.colab.dev", Token: "tok_s1"},
	})
	relSmall := readJSONFrame[ReleaseRequest](t, conn, MsgReleaseRequest, 2*time.Second)
	if relSmall.Endpoint != "gpu-a100-s-small1" {
		t.Fatalf("expected release for rejected 40GB A100, got %+v", relSmall)
	}
	_ = conn.WriteJSON(ReleaseResult{Type: MsgReleaseResult, RequestID: relSmall.RequestID, OK: true})
	<-doneSmall
	if ErrorCode(smallErr) != CodePageError {
		t.Fatalf("expected page_error for 40GB A100 when MinVRAMGB=80, got %v", smallErr)
	}

	// P0-2: Non-Colab / HTTP / loopback RuntimeProxy.URL MUST be rejected (SSRF & exfil defense).
	for _, badURL := range []string{
		"http://127.0.0.1:8080",
		"https://attacker.example/jupyter",
		"https://colab.dev@attacker.example",
		"http://8080-gpu-a100-hm-x.prod.r.colab.dev",
		"https://colab.dev",
		"https://127.0.0.1",
	} {
		if IsAllowedRuntimeProxyURL(badURL) {
			t.Fatalf("IsAllowedRuntimeProxyURL unexpectedly allowed %q", badURL)
		}
	}
	for _, goodURL := range []string{
		"https://8080-gpu-a100-hm-x.prod.r.colab.dev",
		"https://m-s-abc.us-central1.prod.colab.dev",
		"https://x-dot-y.colab.googleusercontent.com",
	} {
		if !IsAllowedRuntimeProxyURL(goodURL) {
			t.Fatalf("IsAllowedRuntimeProxyURL rejected valid Colab proxy URL %q", goodURL)
		}
	}

	doneSSRF := make(chan struct{})
	var ssrfErr error
	go func() {
		_, ssrfErr = svc.Allocate(context.Background(), GrabRequest{
			AccountID: acc.ID, Accelerator: "A100", MachineShape: "high_ram",
		})
		close(doneSSRF)
	}()
	reqSSRF := readJSONFrame[GrabRequest](t, conn, MsgGrabRequest, 2*time.Second)
	_ = conn.WriteJSON(GrabResult{
		Type: MsgGrabResult, JobID: reqSSRF.JobID, Status: "ready",
		Endpoint: "gpu-a100-hm-ssrf", ManagedID: "gpu-a100-hm-ssrf",
		Accelerator: "A100", Shape: "high_ram", VRAMGB: 80,
		RuntimeProxy: &RuntimeProxyInfo{URL: "http://127.0.0.1:9999", Token: "tok_ssrf"},
	})
	relSSRF := readJSONFrame[ReleaseRequest](t, conn, MsgReleaseRequest, 2*time.Second)
	_ = conn.WriteJSON(ReleaseResult{Type: MsgReleaseResult, RequestID: relSSRF.RequestID, OK: true})
	<-doneSSRF
	if ErrorCode(ssrfErr) != CodePageError || !strings.Contains(ssrfErr.Error(), "Colab runtime proxy") {
		t.Fatalf("expected page_error rejecting SSRF proxy URL, got %v", ssrfErr)
	}
}
