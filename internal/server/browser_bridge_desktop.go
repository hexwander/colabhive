package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/browserhost"
	"github.com/colabhive/colabhive/internal/models"
)

// BrowserHostLauncher launches one local desktop browser-host instance. It is injectable for tests.
type BrowserHostLauncher func(ctx context.Context, cfg browserhost.Config) error

type browserHostRuntimeState struct {
	running      bool
	accountID    string
	accountEmail string
	startedAt    *time.Time
	lastError    string
	lastLog      string
	cancel       context.CancelFunc
	done         chan struct{}
}

// BrowserHostInstanceStatus describes a single per-account local Chrome/Edge host process.
type BrowserHostInstanceStatus struct {
	AccountID    string     `json:"account_id"`
	AccountEmail string     `json:"account_email,omitempty"`
	Running      bool       `json:"running"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	LastError    string     `json:"last_error,omitempty"`
	LastLog      string     `json:"last_log,omitempty"`
}

// BrowserHostStatus is returned by GET /api/v1/browser-bridge/desktop/status.
// Top-level running/account_* fields summarize the primary running (or most recent) instance
// for backward compatibility while Instances exposes all concurrent per-account hosts.
type BrowserHostStatus struct {
	Available        bool                        `json:"available"`
	BrowserInstalled bool                        `json:"browser_installed"`
	Running          bool                        `json:"running"`
	RunningCount     int                         `json:"running_count,omitempty"`
	AccountID        string                      `json:"account_id,omitempty"`
	AccountEmail     string                      `json:"account_email,omitempty"`
	StartedAt        *time.Time                  `json:"started_at,omitempty"`
	LastError        string                      `json:"last_error,omitempty"`
	LastLog          string                      `json:"last_log,omitempty"`
	Instances        []BrowserHostInstanceStatus `json:"instances,omitempty"`
}

// SetBrowserHostLauncher overrides the desktop browser-host launcher (tests/diagnostics).
func (s *Server) SetBrowserHostLauncher(fn BrowserHostLauncher) {
	if s == nil {
		return
	}
	s.browserHostMu.Lock()
	s.browserHostLauncher = fn
	s.browserHostMu.Unlock()
}

func (s *Server) browserHostAvailable() bool {
	if s == nil {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(s.cfg.Mode), "cloud")
}

func (s *Server) ensureBrowserHostsLocked() {
	if s.browserHosts == nil {
		s.browserHosts = make(map[string]*browserHostRuntimeState)
	}
}

func (s *Server) snapshotBrowserHostStatus() BrowserHostStatus {
	s.browserHostMu.Lock()
	instances := make([]BrowserHostInstanceStatus, 0, len(s.browserHosts))
	for _, st := range s.browserHosts {
		if st == nil {
			continue
		}
		var startedCopy *time.Time
		if st.startedAt != nil {
			t := *st.startedAt
			startedCopy = &t
		}
		instances = append(instances, BrowserHostInstanceStatus{
			AccountID:    st.accountID,
			AccountEmail: st.accountEmail,
			Running:      st.running,
			StartedAt:    startedCopy,
			LastError:    st.lastError,
			LastLog:      st.lastLog,
		})
	}
	s.browserHostMu.Unlock()

	sort.Slice(instances, func(i, j int) bool {
		if instances[i].Running != instances[j].Running {
			return instances[i].Running
		}
		if instances[i].StartedAt != nil && instances[j].StartedAt != nil && !instances[i].StartedAt.Equal(*instances[j].StartedAt) {
			return instances[i].StartedAt.After(*instances[j].StartedAt)
		}
		return instances[i].AccountEmail < instances[j].AccountEmail
	})

	out := BrowserHostStatus{
		Available:        s.browserHostAvailable(),
		BrowserInstalled: browserhost.BrowserInstalled(),
		Instances:        instances,
	}
	if !out.Available {
		out.BrowserInstalled = false
	}
	for _, inst := range instances {
		if inst.Running {
			out.RunningCount++
		}
	}
	if len(instances) > 0 {
		primary := instances[0]
		out.Running = out.RunningCount > 0
		out.AccountID = primary.AccountID
		out.AccountEmail = primary.AccountEmail
		out.StartedAt = primary.StartedAt
		out.LastError = primary.LastError
		out.LastLog = primary.LastLog
	}
	return out
}

func (s *Server) setBrowserHostLog(accountID string, msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	if len(msg) > 600 {
		msg = msg[:597] + "..."
	}
	s.browserHostMu.Lock()
	if st := s.browserHosts[accountID]; st != nil {
		st.lastLog = msg
	}
	s.browserHostMu.Unlock()
}

func (s *Server) handleGetBrowserBridgeDesktopStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.snapshotBrowserHostStatus())
}

func (s *Server) handleLaunchBrowserBridgeDesktop(w http.ResponseWriter, r *http.Request) {
	if !s.browserHostAvailable() {
		writeJSONError(w, http.StatusBadRequest, "desktop browser launch is only available in local mode; use the browser extension or `colabhive browser-host` CLI")
		return
	}
	if s.getBrowserBridge() == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "browser bridge is not enabled")
		return
	}
	var req struct {
		AccountID    string `json:"account_id,omitempty"`
		AccountEmail string `json:"account_email,omitempty"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	accountID := strings.TrimSpace(req.AccountID)
	accountEmail := strings.TrimSpace(req.AccountEmail)
	if accountID == "" && accountEmail == "" {
		writeJSONError(w, http.StatusBadRequest, "account_id or account_email is required")
		return
	}
	if accountID != "" && accountEmail != "" {
		writeJSONError(w, http.StatusBadRequest, "pass only one of account_id / account_email")
		return
	}
	if s.st == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "account store unavailable")
		return
	}
	var acc *models.Account
	var err error
	if accountID != "" {
		acc, err = s.st.GetAccount(r.Context(), accountID)
	} else {
		acc, err = s.st.GetAccountByEmail(r.Context(), accountEmail)
	}
	if err != nil || acc == nil || strings.TrimSpace(acc.ID) == "" {
		writeJSONError(w, http.StatusNotFound, "account not found")
		return
	}
	if acc.EffectiveProvider() != models.ProviderColab {
		writeJSONError(w, http.StatusBadRequest, "desktop browser host only supports Google Colab accounts")
		return
	}

	s.browserHostMu.Lock()
	s.ensureBrowserHostsLocked()
	if existing := s.browserHosts[acc.ID]; existing != nil && existing.running {
		s.browserHostMu.Unlock()
		writeJSONError(w, http.StatusConflict, "a desktop browser host is already running for this account")
		return
	}
	hostCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	started := time.Now().UTC()
	st := &browserHostRuntimeState{
		running:      true,
		accountID:    acc.ID,
		accountEmail: acc.Email,
		startedAt:    &started,
		lastLog:      "Launching local Chrome/Edge…",
		cancel:       cancel,
		done:         done,
	}
	s.browserHosts[acc.ID] = st
	launcher := s.browserHostLauncher
	s.browserHostMu.Unlock()

	serverURL := strings.TrimRight(strings.TrimSpace(s.cfg.PublicURL), "/")
	if serverURL == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		serverURL = scheme + "://" + r.Host
	}
	adminToken := strings.TrimSpace(s.cfg.AdminToken)
	version := strings.TrimSpace(s.cfg.Version)
	if launcher == nil {
		launcher = browserhost.Run
	}
	go func(accID, accEmail string, stateRef *browserHostRuntimeState) {
		defer close(done)
		cfg := browserhost.Config{
			ServerURL:    serverURL,
			AdminToken:   adminToken,
			AccountID:    accID,
			AccountEmail: accEmail,
			ProfileDir:   browserhost.DefaultProfileDir(accID),
			Version:      version,
			Logf: func(format string, args ...any) {
				s.setBrowserHostLog(accID, fmt.Sprintf(format, args...))
			},
		}
		runErr := launcher(hostCtx, cfg)
		s.browserHostMu.Lock()
		if s.browserHosts[accID] == stateRef {
			stateRef.running = false
			stateRef.cancel = nil
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				stateRef.lastError = runErr.Error()
				stateRef.lastLog = runErr.Error()
			} else if strings.TrimSpace(stateRef.lastLog) == "" {
				stateRef.lastLog = "Browser host stopped"
			}
		}
		s.browserHostMu.Unlock()
	}(acc.ID, acc.Email, st)

	writeJSON(w, http.StatusOK, map[string]any{
		"started":       true,
		"account_id":    acc.ID,
		"account_email": acc.Email,
	})
}

func (s *Server) handleStopBrowserBridgeDesktop(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID string `json:"account_id,omitempty"`
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	targetID := strings.TrimSpace(req.AccountID)

	type stopItem struct {
		cancel context.CancelFunc
		done   chan struct{}
	}
	var toStop []stopItem
	s.browserHostMu.Lock()
	if targetID != "" {
		if st := s.browserHosts[targetID]; st != nil && st.running {
			if st.cancel != nil {
				toStop = append(toStop, stopItem{cancel: st.cancel, done: st.done})
				st.cancel = nil
			}
		}
	} else {
		for _, st := range s.browserHosts {
			if st != nil && st.running && st.cancel != nil {
				toStop = append(toStop, stopItem{cancel: st.cancel, done: st.done})
				st.cancel = nil
			}
		}
	}
	s.browserHostMu.Unlock()

	if len(toStop) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"stopped": false, "stopped_count": 0})
		return
	}
	for _, item := range toStop {
		item.cancel()
	}
	deadline := time.NewTimer(1500 * time.Millisecond)
	defer deadline.Stop()
	for _, item := range toStop {
		if item.done == nil {
			continue
		}
		select {
		case <-item.done:
		case <-deadline.C:
			writeJSON(w, http.StatusOK, map[string]any{"stopped": true, "stopped_count": len(toStop)})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"stopped": true, "stopped_count": len(toStop)})
}

func (s *Server) stopBrowserHost() {
	type stopItem struct {
		cancel context.CancelFunc
		done   chan struct{}
	}
	var toStop []stopItem
	s.browserHostMu.Lock()
	for _, st := range s.browserHosts {
		if st != nil && st.cancel != nil {
			toStop = append(toStop, stopItem{cancel: st.cancel, done: st.done})
			st.cancel = nil
		}
	}
	s.browserHostMu.Unlock()
	for _, item := range toStop {
		item.cancel()
	}
	if len(toStop) == 0 {
		return
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for _, item := range toStop {
		if item.done == nil {
			continue
		}
		select {
		case <-item.done:
		case <-timer.C:
			return
		}
	}
}
