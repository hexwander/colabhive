package browserhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/colabhive/colabhive/internal/browserbridge"
)

var errAgentClosed = errors.New("browserhost: page agent closed")

type connectorError struct {
	Code      string
	Message   string
	Permanent bool
}

func (e *connectorError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("browserhost: bridge %s: %s", e.Code, e.Message)
	}
	if e.Message != "" {
		return "browserhost: " + e.Message
	}
	return "browserhost: bridge error"
}

type wsConn struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (c *wsConn) writeJSON(v any) error {
	if c == nil || c.conn == nil {
		return errors.New("browserhost: nil websocket")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return c.conn.WriteJSON(v)
}

func deriveWSURL(serverURL string) string {
	base := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if base == "" {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return ""
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		u.Scheme = "ws"
	default:
		return ""
	}
	u.Path = "/api/v1/browser-bridge/ws"
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil
	return u.String()
}

func requestPairing(ctx context.Context, serverURL, adminToken, accountID, accountEmail string) (*browserbridge.PairingInfo, error) {
	return RequestPairing(ctx, serverURL, adminToken, accountID, accountEmail, browserbridge.ConnectorDesktopCDP)
}

// RequestPairing creates a one-time Browser Bridge pairing code through the control-plane REST API.
// connector may be "extension", "desktop_cdp", or "" (any).
func RequestPairing(ctx context.Context, serverURL, adminToken, accountID, accountEmail, connector string) (*browserbridge.PairingInfo, error) {
	base := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if base == "" {
		return nil, &connectorError{Code: "bad_request", Message: "server URL is required", Permanent: true}
	}
	payload := browserbridge.PairingRequest{
		AccountID:    strings.TrimSpace(accountID),
		AccountEmail: strings.TrimSpace(accountEmail),
		Connector:    browserbridge.NormalizeConnector(connector),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+"/api/v1/browser-bridge/pairing", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(adminToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, &connectorError{Code: "network", Message: err.Error(), Permanent: false}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		var errBody struct {
			Error   string `json:"error"`
			Message string `json:"message"`
			Code    string `json:"code"`
		}
		_ = json.Unmarshal(body, &errBody)
		msg := firstNonEmptyString(errBody.Message, errBody.Error, strings.TrimSpace(string(body)))
		permanent := resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound
		return nil, &connectorError{Code: firstNonEmptyString(errBody.Code, fmt.Sprintf("http_%d", resp.StatusCode)), Message: msg, Permanent: permanent}
	}
	var info browserbridge.PairingInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, &connectorError{Code: "protocol_error", Message: "invalid pairing response: " + err.Error(), Permanent: true}
	}
	if strings.TrimSpace(info.Code) == "" {
		return nil, &connectorError{Code: "protocol_error", Message: "pairing response missing code", Permanent: true}
	}
	return &info, nil
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func buildTokenWSURL(rawWSURL, token string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawWSURL))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("browserhost: invalid bridge ws url %q", rawWSURL)
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return "", fmt.Errorf("browserhost: unsupported bridge ws scheme %q", u.Scheme)
	}
	q := u.Query()
	q.Set("token", strings.TrimSpace(token))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func dialBridgeWS(ctx context.Context, rawWSURL, token string) (*wsConn, error) {
	fullURL, err := buildTokenWSURL(rawWSURL, token)
	if err != nil {
		return nil, err
	}
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	conn, resp, err := dialer.DialContext(ctx, fullURL, nil)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		permanent := status == http.StatusUnauthorized || status == http.StatusForbidden
		return nil, &connectorError{
			Code:      "dial_failed",
			Message:   fmt.Sprintf("dial bridge failed (status=%d): %v", status, err),
			Permanent: permanent,
		}
	}
	conn.SetReadLimit(browserbridge.MaxWireMessageBytes)
	return &wsConn{conn: conn}, nil
}

func connectAndServe(
	ctx context.Context,
	rawWSURL string,
	token string,
	agent agentClient,
	status agentStatus,
	version string,
	logf func(string, ...any),
) error {
	if agent == nil {
		return errors.New("browserhost: nil agent client")
	}
	ws, err := dialBridgeWS(ctx, rawWSURL, token)
	if err != nil {
		return err
	}
	serveCtx, serveCancel := context.WithCancel(ctx)
	defer serveCancel()
	defer ws.conn.Close()

	hello := browserbridge.HelloMessage{
		Type:      browserbridge.MsgHello,
		Protocol:  browserbridge.ProtocolVersion,
		Connector: browserbridge.ConnectorDesktopCDP,
		Version:   firstNonEmptyString(version, "1.0.0"),
		Email:     strings.TrimSpace(status.Email),
		PageURL:   strings.TrimSpace(status.URL),
		Capabilities: browserbridge.Capabilities{
			Accelerators: []string{"G4", "H100", "A100"},
			A100Shapes:   []string{"standard", "high_ram"},
		},
	}
	if err := ws.writeJSON(hello); err != nil {
		return err
	}
	ack, err := readBridgeHandshake(ws)
	if err != nil {
		return err
	}
	if logf != nil {
		logf("browserhost: connected to ColabHive bridge as %s (%s)", ack.AccountEmail, ack.ConnectionID)
	}

	readTimeout := 3 * time.Duration(ack.HeartbeatSec) * time.Second
	if readTimeout < 45*time.Second {
		readTimeout = 45 * time.Second
	}
	rawCh := make(chan []byte, 32)
	readErrCh := make(chan error, 1)
	go func() {
		for {
			_ = ws.conn.SetReadDeadline(time.Now().Add(readTimeout))
			mt, raw, rErr := ws.conn.ReadMessage()
			if rErr != nil {
				readErrCh <- rErr
				return
			}
			if mt != websocket.TextMessage && mt != websocket.BinaryMessage {
				continue
			}
			select {
			case rawCh <- raw:
			case <-serveCtx.Done():
				return
			}
		}
	}()

	var activeMu sync.Mutex
	activeJobID := ""
	setActive := func(id string) bool {
		activeMu.Lock()
		defer activeMu.Unlock()
		if activeJobID != "" {
			return false
		}
		activeJobID = id
		return true
	}
	clearActive := func(id string) {
		activeMu.Lock()
		if activeJobID == id {
			activeJobID = ""
		}
		activeMu.Unlock()
	}
	currentActive := func() string {
		activeMu.Lock()
		defer activeMu.Unlock()
		return activeJobID
	}

	runGrab := func(req browserbridge.GrabRequest) {
		defer clearActive(req.JobID)
		timeout := time.Duration(req.TimeoutSec) * time.Second
		if timeout <= 0 {
			timeout = browserbridge.DefaultJobTimeout
		}
		timeout += 30 * time.Second
		jobCtx, cancel := context.WithTimeout(serveCtx, timeout)
		defer cancel()
		agentCmd := map[string]any{
			"cmd":           "grab",
			"job_id":        req.JobID,
			"accelerator":   req.Accelerator,
			"machine_shape": req.MachineShape,
			"min_vram_gb":   req.MinVRAMGB,
			"timeout_sec":   req.TimeoutSec,
		}
		if len(req.AllowedAccelerators) > 0 {
			agentCmd["allowed_accelerators"] = req.AllowedAccelerators
		}
		resp, callErr := agent.Call(jobCtx, agentCmd)
		result := browserbridge.GrabResult{Type: browserbridge.MsgGrabResult, JobID: req.JobID}
		switch {
		case callErr != nil:
			if ctx.Err() != nil {
				result.Status = "cancelled"
				result.ErrorCode = browserbridge.CodeCancelled
				result.ErrorMessage = "browser host shutting down"
			} else if errors.Is(callErr, context.DeadlineExceeded) {
				result.Status = "failed"
				result.ErrorCode = browserbridge.CodeTimeout
				result.ErrorMessage = "browser host timed out waiting for page agent"
			} else {
				result.Status = "failed"
				result.ErrorCode = browserbridge.CodePageError
				result.ErrorMessage = callErr.Error()
			}
		case !resp.OK:
			result.Status = "failed"
			result.ErrorCode = browserbridge.CodePageError
			result.ErrorMessage = "page agent command failed"
			if resp.Error != nil {
				if resp.Error.Code != "" {
					result.ErrorCode = resp.Error.Code
				}
				if resp.Error.Message != "" {
					result.ErrorMessage = resp.Error.Message
				}
			}
		default:
			var data agentGrabResult
			if uErr := json.Unmarshal(resp.Data, &data); uErr != nil {
				result.Status = "failed"
				result.ErrorCode = browserbridge.CodePageError
				result.ErrorMessage = "invalid page agent grab response: " + uErr.Error()
			} else {
				result.Status = strings.ToLower(strings.TrimSpace(data.Status))
				if result.Status == "" {
					result.Status = "failed"
					result.ErrorCode = browserbridge.CodePageError
					result.ErrorMessage = "page agent returned empty status"
				}
				result.Endpoint = firstNonEmptyString(data.Endpoint, data.ManagedID)
				result.ManagedID = firstNonEmptyString(data.ManagedID, data.Endpoint)
				result.Accelerator = data.Accelerator
				result.Shape = data.Shape
				result.VRAMGB = data.VRAMGB
				result.RuntimeProxy = data.RuntimeProxy
				result.ErrorCode = data.ErrorCode
				result.ErrorMessage = data.ErrorMessage
				result.RetryAfterSec = data.RetryAfterSec
			}
		}
		if err := ws.writeJSON(result); err != nil && logf != nil {
			logf("browserhost: failed to send grab_result: %v", err)
		}
	}

	handleRelease := func(req browserbridge.ReleaseRequest) {
		relCtx, cancel := context.WithTimeout(serveCtx, 15*time.Second)
		defer cancel()
		var relErr error
		if agentImpl, ok := agent.(interface {
			Release(context.Context, string) error
		}); ok {
			relErr = agentImpl.Release(relCtx, req.Endpoint)
		} else {
			resp, callErr := agent.Call(relCtx, map[string]any{"cmd": "release", "endpoint": req.Endpoint})
			if callErr != nil {
				relErr = callErr
			} else if !resp.OK {
				relErr = errors.New("page agent release failed")
				if resp.Error != nil {
					relErr = resp.Error
				}
			}
		}
		res := browserbridge.ReleaseResult{
			Type:      browserbridge.MsgReleaseResult,
			RequestID: req.RequestID,
			OK:        relErr == nil,
		}
		if relErr != nil {
			res.Error = relErr.Error()
		}
		if err := ws.writeJSON(res); err != nil && logf != nil {
			logf("browserhost: failed to send release_result: %v", err)
		}
	}

	handleCancel := func(req browserbridge.CancelGrab) {
		if req.JobID == "" || currentActive() != req.JobID {
			return
		}
		go func() {
			cancelCtx, cancel := context.WithTimeout(serveCtx, 5*time.Second)
			defer cancel()
			if impl, ok := agent.(interface {
				Cancel(context.Context, string) error
			}); ok {
				_ = impl.Cancel(cancelCtx, req.JobID)
			} else {
				_, _ = agent.Call(cancelCtx, map[string]any{"cmd": "cancel", "job_id": req.JobID})
			}
		}()
	}

	for {
		select {
		case <-serveCtx.Done():
			return nil
		case <-agent.Done():
			if serveCtx.Err() != nil {
				return nil
			}
			return errAgentClosed
		case readErr := <-readErrCh:
			if serveCtx.Err() != nil {
				return nil
			}
			return fmt.Errorf("browserhost: bridge read failed: %w", readErr)
		case raw := <-rawCh:
			hdr, dErr := browserbridge.DecodeHeader(raw)
			if dErr != nil {
				continue
			}
			switch hdr.Type {
			case browserbridge.MsgPing:
				_ = ws.writeJSON(map[string]any{"type": browserbridge.MsgPong})
			case browserbridge.MsgGrabRequest:
				var req browserbridge.GrabRequest
				if uErr := json.Unmarshal(raw, &req); uErr != nil || req.JobID == "" {
					continue
				}
				if !setActive(req.JobID) {
					_ = ws.writeJSON(browserbridge.GrabResult{
						Type: browserbridge.MsgGrabResult, JobID: req.JobID, Status: "failed",
						ErrorCode: browserbridge.CodeConnectorBusy, ErrorMessage: "browser host already running a grab job",
					})
					continue
				}
				go runGrab(req)
			case browserbridge.MsgCancelGrab:
				var req browserbridge.CancelGrab
				if json.Unmarshal(raw, &req) == nil {
					handleCancel(req)
				}
			case browserbridge.MsgReleaseRequest:
				var req browserbridge.ReleaseRequest
				if json.Unmarshal(raw, &req) == nil && req.RequestID != "" {
					go handleRelease(req)
				}
			case browserbridge.MsgError:
				if logf != nil {
					logf("browserhost: server error frame: %s", strings.TrimSpace(string(raw)))
				}
			}
		case ev := <-agent.Events():
			if ev.Event == "progress" && ev.JobID != "" {
				_ = ws.writeJSON(browserbridge.GrabProgress{
					Type:    browserbridge.MsgGrabProgress,
					JobID:   ev.JobID,
					Phase:   ev.Phase,
					Message: ev.Message,
					Target:  ev.Target,
				})
			}
		}
	}
}

func readBridgeHandshake(ws *wsConn) (browserbridge.HelloAckMessage, error) {
	deadline := time.Now().Add(15 * time.Second)
	for {
		_ = ws.conn.SetReadDeadline(deadline)
		mt, raw, err := ws.conn.ReadMessage()
		if err != nil {
			return browserbridge.HelloAckMessage{}, &connectorError{Code: "handshake_failed", Message: err.Error(), Permanent: false}
		}
		if mt != websocket.TextMessage && mt != websocket.BinaryMessage {
			continue
		}
		hdr, dErr := browserbridge.DecodeHeader(raw)
		if dErr != nil {
			return browserbridge.HelloAckMessage{}, &connectorError{Code: "protocol_error", Message: "malformed handshake frame", Permanent: true}
		}
		switch hdr.Type {
		case browserbridge.MsgHelloAck:
			var ack browserbridge.HelloAckMessage
			if uErr := json.Unmarshal(raw, &ack); uErr != nil || ack.ConnectionID == "" {
				return browserbridge.HelloAckMessage{}, &connectorError{Code: "protocol_error", Message: "invalid hello_ack", Permanent: true}
			}
			if ack.Protocol != browserbridge.ProtocolVersion {
				return browserbridge.HelloAckMessage{}, &connectorError{Code: browserbridge.CodeUnsupportedProto, Message: fmt.Sprintf("server protocol %d", ack.Protocol), Permanent: true}
			}
			return ack, nil
		case browserbridge.MsgPing:
			_ = ws.writeJSON(map[string]any{"type": browserbridge.MsgPong})
		case browserbridge.MsgError:
			var errFrame struct {
				Code    string `json:"code"`
				Message string `json:"message"`
				Error   string `json:"error"`
			}
			_ = json.Unmarshal(raw, &errFrame)
			msg := firstNonEmptyString(errFrame.Message, errFrame.Error, string(raw))
			code := firstNonEmptyString(errFrame.Code, browserbridge.CodeProtocolError)
			permanent := code == browserbridge.CodeAccountMismatch || code == browserbridge.CodeAccountNotFound ||
				code == browserbridge.CodeUnsupportedProto || code == browserbridge.CodeProtocolError ||
				code == browserbridge.CodeInvalidToken
			return browserbridge.HelloAckMessage{}, &connectorError{Code: code, Message: msg, Permanent: permanent}
		}
		if time.Now().After(deadline) {
			return browserbridge.HelloAckMessage{}, &connectorError{Code: "handshake_failed", Message: "timed out waiting for hello_ack", Permanent: false}
		}
	}
}
