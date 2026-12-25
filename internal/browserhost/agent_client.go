package browserhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/colabhive/colabhive/internal/browserbridge"
)

type agentError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *agentError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Code + ": " + e.Message
	}
	return e.Code
}

type agentResponse struct {
	OK    bool
	Data  json.RawMessage
	Error *agentError
}

type agentEvent struct {
	Event   string
	JobID   string
	Phase   string
	Message string
	Target  string
	Data    json.RawMessage
}

type agentStatus struct {
	URL                 string `json:"url"`
	Ready               bool   `json:"ready"`
	LoggedIn            *bool  `json:"loggedIn"`
	Email               string `json:"email"`
	ConnectState        string `json:"connectState"`
	CurrentModel        string `json:"currentModel"`
	CurrentManagedID    string `json:"currentManagedId"`
	ActiveHighTierCount int    `json:"activeHighTierCount"`
	Version             string `json:"version"`
}

// UnmarshalJSON accepts both agent.js's camelCase fields (`loggedIn`, `connectState`, ...)
// and legacy snake_case keys (`logged_in`, `connect_state`, ...).
func (s *agentStatus) UnmarshalJSON(data []byte) error {
	var raw struct {
		URL                      string `json:"url"`
		Ready                    bool   `json:"ready"`
		LoggedIn                 *bool  `json:"loggedIn"`
		LoggedInSnake            *bool  `json:"logged_in"`
		Email                    string `json:"email"`
		ConnectState             string `json:"connectState"`
		ConnectStateSnake        string `json:"connect_state"`
		CurrentModel             string `json:"currentModel"`
		CurrentModelSnake        string `json:"current_model"`
		CurrentManagedID         string `json:"currentManagedId"`
		CurrentManagedIDSnake    string `json:"current_managed_id"`
		ActiveHighTierCount      *int   `json:"activeHighTierCount"`
		ActiveHighTierCountSnake *int   `json:"active_high_tier_count"`
		Version                  string `json:"version"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	s.URL = raw.URL
	s.Ready = raw.Ready
	if raw.LoggedIn != nil {
		s.LoggedIn = raw.LoggedIn
	} else {
		s.LoggedIn = raw.LoggedInSnake
	}
	s.Email = raw.Email
	if raw.ConnectState != "" {
		s.ConnectState = raw.ConnectState
	} else {
		s.ConnectState = raw.ConnectStateSnake
	}
	if raw.CurrentModel != "" {
		s.CurrentModel = raw.CurrentModel
	} else {
		s.CurrentModel = raw.CurrentModelSnake
	}
	if raw.CurrentManagedID != "" {
		s.CurrentManagedID = raw.CurrentManagedID
	} else {
		s.CurrentManagedID = raw.CurrentManagedIDSnake
	}
	if raw.ActiveHighTierCount != nil {
		s.ActiveHighTierCount = *raw.ActiveHighTierCount
	} else if raw.ActiveHighTierCountSnake != nil {
		s.ActiveHighTierCount = *raw.ActiveHighTierCountSnake
	}
	s.Version = raw.Version
	return nil
}

type agentGrabResult struct {
	Status        string                          `json:"status"`
	Endpoint      string                          `json:"endpoint"`
	ManagedID     string                          `json:"managed_id"`
	Accelerator   string                          `json:"accelerator"`
	Shape         string                          `json:"shape"`
	VRAMGB        int                             `json:"vram_gb"`
	RuntimeProxy  *browserbridge.RuntimeProxyInfo `json:"runtime_proxy"`
	ErrorCode     string                          `json:"error_code"`
	ErrorMessage  string                          `json:"error_message"`
	RetryAfterSec int                             `json:"retry_after_sec"`
}

// UnmarshalJSON accepts fractional VRAM values (e.g. 79.6 / 95.6 GiB) from Colab telemetry.
func (r *agentGrabResult) UnmarshalJSON(data []byte) error {
	type alias agentGrabResult
	var wire struct {
		alias
		VRAMGB float64 `json:"vram_gb"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*r = agentGrabResult(wire.alias)
	if wire.VRAMGB > 0 {
		r.VRAMGB = int(wire.VRAMGB + 0.5)
	}
	return nil
}

type agentClient interface {
	Call(ctx context.Context, cmd map[string]any) (agentResponse, error)
	Status(ctx context.Context) (agentStatus, error)
	Events() <-chan agentEvent
	Done() <-chan struct{}
	Close() error
}

type cdpAgentClient struct {
	page   *cdpPage
	client *cdpClient

	mu        sync.Mutex
	nextID    atomic.Int64
	pending   map[string]chan agentResponse
	events    chan agentEvent
	closed    chan struct{}
	closeOnce sync.Once
}

func newCDPAgentClient(page *cdpPage) (*cdpAgentClient, error) {
	if page == nil || page.client == nil {
		return nil, errors.New("browserhost: nil CDP page")
	}
	a := &cdpAgentClient{
		page:    page,
		client:  page.client,
		pending: make(map[string]chan agentResponse),
		events:  make(chan agentEvent, 128),
		closed:  make(chan struct{}),
	}
	go a.loop()
	return a, nil
}

func (a *cdpAgentClient) Events() <-chan agentEvent {
	return a.events
}

func (a *cdpAgentClient) Done() <-chan struct{} {
	return a.closed
}

func (a *cdpAgentClient) Close() error {
	a.closeOnce.Do(func() {
		close(a.closed)
		a.mu.Lock()
		pending := a.pending
		a.pending = make(map[string]chan agentResponse)
		a.mu.Unlock()
		for _, ch := range pending {
			select {
			case ch <- agentResponse{OK: false, Error: &agentError{Code: "disconnected", Message: "agent client closed"}}:
			default:
			}
		}
	})
	return nil
}

func (a *cdpAgentClient) loop() {
	pageLoaded := false
	for {
		select {
		case <-a.closed:
			return
		case <-a.client.Done():
			a.failAll(&agentError{Code: "disconnected", Message: "CDP connection closed"})
			return
		case ev := <-a.client.Events():
			if ev.SessionID != a.page.sessionID {
				continue
			}
			switch ev.Method {
			case "Runtime.bindingCalled":
				var params struct {
					Name    string `json:"name"`
					Payload string `json:"payload"`
				}
				if err := json.Unmarshal(ev.Params, &params); err != nil {
					continue
				}
				if params.Name != "__colabhiveSend" || strings.TrimSpace(params.Payload) == "" {
					continue
				}
				a.handleAgentPayload([]byte(params.Payload))
			case "Page.loadEventFired":
				pageLoaded = true
			case "Page.frameNavigated":
				// Only fail pending commands when a real navigation replaces an already-loaded page;
				// the initial document load may legitimately overlap the first status/ping command.
				var params struct {
					Frame struct {
						ParentID string `json:"parentId"`
					} `json:"frame"`
				}
				if pageLoaded && json.Unmarshal(ev.Params, &params) == nil && params.Frame.ParentID == "" {
					a.failPending(&agentError{Code: "page_error", Message: "Colab page navigated or reloaded during command"})
				}
			}
		}
	}
}

func (a *cdpAgentClient) failPending(err *agentError) {
	a.mu.Lock()
	pending := a.pending
	a.pending = make(map[string]chan agentResponse)
	a.mu.Unlock()
	for _, ch := range pending {
		select {
		case ch <- agentResponse{OK: false, Error: err}:
		default:
		}
	}
}

func (a *cdpAgentClient) failAll(err *agentError) {
	a.failPending(err)
	select {
	case <-a.closed:
	default:
		a.closeOnce.Do(func() { close(a.closed) })
	}
}

func (a *cdpAgentClient) handleAgentPayload(raw []byte) {
	var msg struct {
		Kind    string          `json:"kind"`
		ID      string          `json:"id"`
		OK      bool            `json:"ok"`
		Data    json.RawMessage `json:"data"`
		Error   *agentError     `json:"error"`
		Event   string          `json:"event"`
		JobID   string          `json:"job_id"`
		Phase   string          `json:"phase"`
		Message string          `json:"message"`
		Target  string          `json:"target"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return
	}
	switch msg.Kind {
	case "colabhive_agent_res":
		a.mu.Lock()
		ch := a.pending[msg.ID]
		delete(a.pending, msg.ID)
		a.mu.Unlock()
		if ch != nil {
			select {
			case ch <- agentResponse{OK: msg.OK, Data: msg.Data, Error: msg.Error}:
			default:
			}
		}
	case "colabhive_agent_event":
		ev := agentEvent{
			Event:   msg.Event,
			JobID:   msg.JobID,
			Phase:   msg.Phase,
			Message: msg.Message,
			Target:  msg.Target,
			Data:    msg.Data,
		}
		select {
		case a.events <- ev:
		default:
		}
	}
}

func (a *cdpAgentClient) Call(ctx context.Context, cmd map[string]any) (agentResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return agentResponse{}, err
	}
	id := fmt.Sprintf("cmd_%d", a.nextID.Add(1))
	payload := make(map[string]any, len(cmd)+2)
	for k, v := range cmd {
		payload[k] = v
	}
	payload["kind"] = "colabhive_host_cmd"
	payload["id"] = id

	ch := make(chan agentResponse, 1)
	a.mu.Lock()
	select {
	case <-a.closed:
		a.mu.Unlock()
		return agentResponse{}, errors.New("browserhost: agent client closed")
	default:
	}
	a.pending[id] = ch
	a.mu.Unlock()

	if err := a.page.sendAgentCommand(ctx, payload); err != nil {
		a.mu.Lock()
		delete(a.pending, id)
		a.mu.Unlock()
		return agentResponse{}, err
	}
	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		a.mu.Lock()
		delete(a.pending, id)
		a.mu.Unlock()
		return agentResponse{}, ctx.Err()
	case <-a.closed:
		return agentResponse{}, errors.New("browserhost: agent client closed")
	}
}

func (a *cdpAgentClient) Status(ctx context.Context) (agentStatus, error) {
	resp, err := a.Call(ctx, map[string]any{"cmd": "status"})
	if err != nil {
		return agentStatus{}, err
	}
	if !resp.OK {
		msg := "unknown error"
		if resp.Error != nil {
			msg = resp.Error.Error()
		}
		return agentStatus{}, errors.New("browserhost: agent status failed: " + msg)
	}
	var st agentStatus
	if err := json.Unmarshal(resp.Data, &st); err != nil {
		return agentStatus{}, fmt.Errorf("browserhost: decode agent status: %w", err)
	}
	return st, nil
}

func (a *cdpAgentClient) Cancel(ctx context.Context, jobID string) error {
	_, err := a.Call(ctx, map[string]any{"cmd": "cancel", "job_id": jobID})
	return err
}

func (a *cdpAgentClient) Release(ctx context.Context, endpoint string) error {
	resp, err := a.Call(ctx, map[string]any{"cmd": "release", "endpoint": endpoint})
	if err != nil {
		return err
	}
	if !resp.OK {
		if resp.Error != nil {
			return errors.New(resp.Error.Message)
		}
		return errors.New("browserhost: page agent release failed")
	}
	return nil
}

// waitForPageReady polls the page agent until Colab is loaded and signed in.
func waitForPageReady(ctx context.Context, agent agentClient, logf func(string, ...any), timeout time.Duration) (agentStatus, error) {
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	var lastLog time.Time
	lastReason := ""
	for {
		if err := ctx.Err(); err != nil {
			return agentStatus{}, err
		}
		pollCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		st, err := agent.Status(pollCtx)
		cancel()
		if err == nil {
			if st.Ready && st.LoggedIn != nil && *st.LoggedIn {
				return st, nil
			}
			switch {
			case !st.Ready:
				lastReason = "waiting for a Colab notebook page"
			case st.LoggedIn == nil:
				lastReason = "waiting for Colab page authentication"
			case !*st.LoggedIn:
				lastReason = "waiting for Google sign-in in the browser"
			}
		} else if !errors.Is(err, errPageAgentNotReady) {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				// Parent ctx may still be alive if only pollCtx timed out; continue polling.
			} else if strings.Contains(err.Error(), "CDP connection closed") || strings.Contains(err.Error(), "CDP read failed") {
				return agentStatus{}, err
			}
		}
		if time.Now().After(deadline) {
			if lastReason == "" {
				lastReason = "Colab page did not become ready"
			}
			return agentStatus{}, fmt.Errorf("browserhost: %s (timeout %s)", lastReason, timeout)
		}
		if logf != nil && (lastLog.IsZero() || time.Since(lastLog) >= 10*time.Second) {
			lastLog = time.Now()
			logf("browserhost: %s (sign in to Google Colab in the opened browser window)", lastReason)
		}
		select {
		case <-ctx.Done():
			return agentStatus{}, ctx.Err()
		case <-time.After(700 * time.Millisecond):
		}
	}
}
