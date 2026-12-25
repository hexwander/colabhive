// Package runtime implements ColabHive's Google Colab VM lifecycle manager,
// 2-step XSRF /tun/m/{assign,unassign} client with HTTP 400/412/503 pool failover,
// Jupyter REST + ZMQ-over-WebSocket v5.3 execution engine, contributor Drive firewall,
// 8s 15m-reaper keepalive + /proc/{pid}/stat anti-zombie watchdog, 10s /api/colab/resources
// GPU telemetry poller, parallel sharded experiment runner, and built-in Demo simulation driver.
package runtime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	xproxy "golang.org/x/net/proxy"

	"github.com/colabhive/colabhive/internal/browserbridge"
	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/sshtunnel"
)

var (
	// ErrSessionNotFound indicates the requested session ID or name does not exist.
	ErrSessionNotFound = models.ErrSessionNotFound
	// ErrExperimentNotFound indicates the requested experiment ID does not exist.
	ErrExperimentNotFound = errors.New("experiment not found")
	// ErrExperimentAlreadyExists indicates an experiment with the requested ID already exists.
	ErrExperimentAlreadyExists = errors.New("experiment already exists")
)

var _ models.RuntimeEngine = (*Engine)(nil)

// Options configures the RuntimeEngine. Zero values fall back to production defaults.
type Options struct {
	DemoMode                bool
	TunnelBaseURL               string
	PublicAPIBaseURL            string
	CloudResourceManagerBaseURL string
	ServiceUsageBaseURL         string
	KeepaliveInterval           time.Duration
	TunnelPingInterval      time.Duration
	KernelKeepaliveInterval time.Duration
	ResourcePollInterval    time.Duration
	RemoteSyncInterval      time.Duration
	PostAssignWarmup        time.Duration
	AssignTimeout           time.Duration
	FallbackAssignTimeout   time.Duration
	GrabAssignTimeout       time.Duration
	BrowserAssignTimeout    time.Duration
	BrowserAllocator        browserbridge.Allocator
	WSPreAcceptRetryDelay   time.Duration
	WSProbeTimeout          time.Duration
	DataDir                 string
	ArtifactsDir            string
	DisableBackgroundLoops  bool
	StartupReapGrace        time.Duration
	HTTPClientFactory       func(proxyURL string) (*http.Client, *websocket.Dialer, error)
	BlockPrivateLANSSH      bool
	ForceStrictOAuthSafety  bool // forces full anti-ban OAuth backoff/budget/post-release cooldown even on loopback test URLs
}

type sessionMemState struct {
	mu                      sync.Mutex
	proxyToken              string
	execCount               int
	preludeDone             bool
	virtualFiles            map[string][]byte
	installedPkgs           []string
	workerCmd               string
	workerLog               strings.Builder
	lastLogFile             string
	lastLogByteLen          int
	activeExecs             int
	lastKernelKeepaliveAt   time.Time
	kernelKeepaliveInFlight bool
}

// Engine implements models.RuntimeEngine depending solely on models interfaces.
type pendingUnassignEntry struct {
	accountID   string
	endpoint    string
	runtimeName string
	backend     models.BackendAPIType
	addedAt     time.Time
	attempts    int
}

type stockoutStreakEntry struct {
	hits []time.Time
}

type pendingAssignNBHEntry struct {
	nbh      string
	uses     int
	created  time.Time
	lastUsed time.Time
}

type Engine struct {
	st   models.Store
	pool models.AccountPoolService
	rtr  models.RouterService
	hub  models.EventHub
	opts Options

	mu               sync.RWMutex
	memState         map[string]*sessionMemState
	sshMu            sync.RWMutex
	sshClients       map[string]*sshtunnel.Client
	sshHostKeyFPs    map[string]string
	sshHostPool      *sshtunnel.HostConnManager
	sshAccProvMu     sync.Mutex
	sshAccLocks      map[string]*sync.Mutex
	sessMu           sync.Mutex
	sessLocks        map[string]*sync.Mutex
	drainMu          sync.Mutex
	drainOwners      map[string]drainOwner
	inFlightMu       sync.Mutex
	inFlightEps      map[string]map[string]bool
	pendingUnassign  map[string]pendingUnassignEntry
	inFlightProv     map[string]int
	deferredSyncAccs map[string]bool
	drainingAccs     map[string]int
	expMu            sync.Mutex
	syncMu           sync.Mutex
	syncCursor       int
	syncAsyncMu      sync.Mutex
	syncAsyncRunning bool
	syncAsyncPending bool
	localAcctMu      sync.Mutex
	warmPoolMu       sync.Mutex
	warmClaiming     map[string]bool
	warmQuarantine   map[string]time.Time
	grabMu           sync.Mutex
	grabPersistMu    sync.Mutex
	grabQueue        *gpuGrabQueue
	rateLimitHits       int
	rateLimitUntil      time.Time
	stockoutStreaks     map[string]stockoutStreakEntry
	pendingAssignNBH    map[string]pendingAssignNBHEntry
	publicAPICap         map[string]publicAPICapEntry
	publicAPIAccLocksMu  sync.Mutex
	publicAPIAccLocks    map[string]*sync.Mutex
	publicAPIAutoMu      sync.Mutex
	publicAPIAutoStateMu sync.Mutex
	publicAPIAutoStatus  PublicAPIAutoInitStatus
	oauthFast503Streaks  map[string]int
	oauthSlow503Streaks map[string]int
	oauthHighTierProbes map[string][]time.Time

	bgMu             sync.Mutex
	bgClosed         bool
	bgCtx            context.Context
	bgCancel         context.CancelFunc
	bgWg             sync.WaitGroup
	bootedAt         time.Time
	startupReapGrace time.Duration
}

// NewEngine constructs a RuntimeEngine and starts background keepalive/telemetry watchdogs unless disabled.
func NewEngine(
	st models.Store,
	pool models.AccountPoolService,
	rtr models.RouterService,
	hub models.EventHub,
	opts Options,
) models.RuntimeEngine {
	return NewConcreteEngine(st, pool, rtr, hub, opts)
}

// NewConcreteEngine returns the concrete *Engine (useful when callers need Close() or ArtifactPath()).
func NewConcreteEngine(
	st models.Store,
	pool models.AccountPoolService,
	rtr models.RouterService,
	hub models.EventHub,
	opts Options,
) *Engine {
	if strings.TrimSpace(opts.TunnelBaseURL) == "" {
		opts.TunnelBaseURL = models.ColabTunnelDomain
	}
	opts.TunnelBaseURL = strings.TrimRight(opts.TunnelBaseURL, "/")
	if strings.TrimSpace(opts.PublicAPIBaseURL) == "" {
		opts.PublicAPIBaseURL = models.ColabPublicAPIDomain
	}
	opts.PublicAPIBaseURL = strings.TrimRight(opts.PublicAPIBaseURL, "/")
	if strings.TrimSpace(opts.CloudResourceManagerBaseURL) == "" {
		opts.CloudResourceManagerBaseURL = "https://cloudresourcemanager.googleapis.com"
	}
	opts.CloudResourceManagerBaseURL = strings.TrimRight(opts.CloudResourceManagerBaseURL, "/")
	if strings.TrimSpace(opts.ServiceUsageBaseURL) == "" {
		opts.ServiceUsageBaseURL = "https://serviceusage.googleapis.com"
	}
	opts.ServiceUsageBaseURL = strings.TrimRight(opts.ServiceUsageBaseURL, "/")
	if opts.KeepaliveInterval <= 0 {
		opts.KeepaliveInterval = 8 * time.Second
	}
	if opts.TunnelPingInterval <= 0 {
		opts.TunnelPingInterval = 60 * time.Second
	}
	if opts.KernelKeepaliveInterval <= 0 {
		opts.KernelKeepaliveInterval = 3 * time.Minute
	}
	if opts.ResourcePollInterval <= 0 {
		opts.ResourcePollInterval = 10 * time.Second
	}
	if opts.RemoteSyncInterval <= 0 {
		opts.RemoteSyncInterval = 20 * time.Second
	}
	if opts.AssignTimeout <= 0 {
		opts.AssignTimeout = 90 * time.Second
	}
	if opts.FallbackAssignTimeout <= 0 {
		opts.FallbackAssignTimeout = 20 * time.Second
	}
	if opts.GrabAssignTimeout <= 0 {
		opts.GrabAssignTimeout = 45 * time.Second
	}
	if opts.BrowserAssignTimeout <= 0 {
		opts.BrowserAssignTimeout = browserbridge.DefaultJobTimeout
	}
	if opts.BrowserAssignTimeout < 10*time.Second {
		opts.BrowserAssignTimeout = 10 * time.Second
	}
	if opts.BrowserAssignTimeout > 5*time.Minute {
		opts.BrowserAssignTimeout = 5 * time.Minute
	}
	if opts.WSPreAcceptRetryDelay <= 0 {
		opts.WSPreAcceptRetryDelay = 1200 * time.Millisecond
	}
	if opts.WSProbeTimeout <= 0 {
		opts.WSProbeTimeout = 4 * time.Second
	}
	if opts.ArtifactsDir == "" {
		opts.ArtifactsDir = filepath.Join(os.TempDir(), "colabhive-artifacts")
	}
	_ = os.MkdirAll(opts.ArtifactsDir, 0o755)

	startupGrace := opts.StartupReapGrace
	if startupGrace == 0 && !opts.DisableBackgroundLoops {
		startupGrace = 2 * time.Minute
	}

	ctx, cancel := context.WithCancel(context.Background())
	eng := &Engine{
		st:               st,
		pool:             pool,
		rtr:              rtr,
		hub:              hub,
		opts:             opts,
		memState:         make(map[string]*sessionMemState),
		sshClients:       make(map[string]*sshtunnel.Client),
		sshHostKeyFPs:    make(map[string]string),
		sshHostPool:      sshtunnel.NewHostConnManager(),
		sshAccLocks:       make(map[string]*sync.Mutex),
		publicAPIAccLocks: make(map[string]*sync.Mutex),
		sessLocks:         make(map[string]*sync.Mutex),
		inFlightEps:      make(map[string]map[string]bool),
		inFlightProv:     make(map[string]int),
		deferredSyncAccs: make(map[string]bool),
		drainingAccs:     make(map[string]int),
		stockoutStreaks:  make(map[string]stockoutStreakEntry),
		pendingAssignNBH: make(map[string]pendingAssignNBHEntry),
		bgCtx:            ctx,
		bgCancel:         cancel,
		bootedAt:         warmPoolNow(),
		startupReapGrace: startupGrace,
	}

	if drainerSetter, ok := pool.(interface {
		SetSessionDrainer(func(context.Context, string) error)
	}); ok {
		drainerSetter.SetSessionDrainer(eng.StopManagedSessionsForAccount)
	}

	eng.loadPersistedGrabQueue()

	if !opts.DisableBackgroundLoops {
		eng.startBackgroundLoops()
	}
	return eng
}

func (e *Engine) isShuttingDown() bool {
	e.bgMu.Lock()
	closed := e.bgClosed
	e.bgMu.Unlock()
	return closed
}

func (e *Engine) inStartupReapGrace(now time.Time) bool {
	if e.startupReapGrace <= 0 || e.bootedAt.IsZero() {
		return false
	}
	return now.Before(e.bootedAt.Add(e.startupReapGrace))
}

// Close gracefully terminates background keepalive and resource-polling goroutines.
func (e *Engine) Close() error {
	// Freeze and persist the grab queue BEFORE cancelling bgCtx so in-flight workers know
	// shutdown is underway (never marking interrupted probes as failed or discarding a just-won GPU).
	e.freezeGrabQueueForShutdown()

	e.bgMu.Lock()
	e.bgClosed = true
	if e.bgCancel != nil {
		e.bgCancel()
	}
	e.bgMu.Unlock()

	e.bgWg.Wait()
	// Final durable flush after all grab workers exit so any just-won READY ticket is saved.
	e.flushGrabQueueOnShutdown()
	e.closeAllSSHClients()
	if e.sshHostPool != nil {
		e.sshHostPool.CloseAll()
	}
	return nil
}

// TriggerSyncAsync schedules a coalesced non-blocking SyncRemoteAssignments pass tracked by Engine's
// lifecycle WaitGroup so bursts of events collapse into at most one in-flight + one pending follow-up sync.
func (e *Engine) TriggerSyncAsync() {
	if e.opts.DemoMode {
		return
	}
	e.syncAsyncMu.Lock()
	if e.syncAsyncRunning {
		e.syncAsyncPending = true
		e.syncAsyncMu.Unlock()
		return
	}
	e.bgMu.Lock()
	if e.bgClosed || e.bgCtx == nil || e.bgCtx.Err() != nil {
		e.bgMu.Unlock()
		e.syncAsyncMu.Unlock()
		return
	}
	e.syncAsyncRunning = true
	e.syncAsyncPending = false
	e.bgWg.Add(1)
	e.bgMu.Unlock()
	e.syncAsyncMu.Unlock()

	go func() {
		defer e.bgWg.Done()
		for {
			syncCtx, cancel := context.WithTimeout(e.bgCtx, 15*time.Second)
			_, _ = e.SyncRemoteAssignments(syncCtx)
			cancel()

			e.syncAsyncMu.Lock()
			if !e.syncAsyncPending || e.bgCtx.Err() != nil {
				e.syncAsyncRunning = false
				e.syncAsyncPending = false
				e.syncAsyncMu.Unlock()
				return
			}
			e.syncAsyncPending = false
			e.syncAsyncMu.Unlock()
		}
	}()
}

// isValidASCIIExperimentID enforces 1..128 ASCII `[A-Za-z0-9._-]` bytes (excluding leading/trailing
// dots and Windows reserved DOS device stems) so SQLite `LOWER(id)` and NTFS/APFS paths match 1:1.
func isValidASCIIExperimentID(id string) bool {
	if len(id) == 0 || len(id) > 128 || id[0] == '.' || id[len(id)-1] == '.' {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '-' && c != '.' {
			return false
		}
	}
	return !isWindowsReservedDeviceStem(id)
}

func isWindowsReservedDeviceStem(id string) bool {
	stem := id
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	}
	return false
}

// isSafePathComponent rejects empty strings, ".", "..", and path/volume separators or NUL bytes.
func isSafePathComponent(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	if strings.ContainsAny(seg, `/\:`+"\x00") {
		return false
	}
	return filepath.Base(seg) == seg
}

func sanitizeFileComponent(raw string, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	for _, ch := range []string{"/", "\\", ":", "\x00"} {
		trimmed = strings.ReplaceAll(trimmed, ch, "_")
	}
	base := filepath.Base(trimmed)
	if !isSafePathComponent(base) {
		if isSafePathComponent(fallback) {
			return fallback
		}
		return "session"
	}
	return base
}

// ArtifactPath resolves a local file path inside ArtifactsDir safely (preventing path traversal).
func (e *Engine) ArtifactPath(sessionID string, filename string) (string, error) {
	rawSess := strings.TrimSpace(sessionID)
	rawFile := strings.TrimSpace(filename)
	if !isSafePathComponent(rawSess) || !isSafePathComponent(rawFile) {
		return "", errors.New("invalid artifact path")
	}
	full := filepath.Join(e.opts.ArtifactsDir, rawSess, rawFile)
	return full, nil
}

func (e *Engine) getOrCreateMemState(sessionID string, initialToken string) *sessionMemState {
	e.mu.Lock()
	st, ok := e.memState[sessionID]
	if !ok {
		st = &sessionMemState{
			proxyToken:   initialToken,
			virtualFiles: defaultDemoFiles(),
		}
		e.memState[sessionID] = st
		e.mu.Unlock()
		return st
	}
	e.mu.Unlock()

	// Synchronize proxyToken reads/writes exclusively under st.mu so concurrent sync/refresh
	// writers never race with getOrCreateMemState (R17).
	if initialToken != "" {
		st.mu.Lock()
		if st.proxyToken == "" {
			st.proxyToken = initialToken
		}
		st.mu.Unlock()
	}
	return st
}

func (e *Engine) deleteMemState(sessionID string) {
	if sessionID == "" {
		return
	}
	e.mu.Lock()
	delete(e.memState, sessionID)
	e.mu.Unlock()
}

func (e *Engine) sessionHasActiveExecutions(sessionID string) bool {
	e.mu.RLock()
	mem := e.memState[sessionID]
	e.mu.RUnlock()
	if mem == nil {
		return false
	}
	mem.mu.Lock()
	defer mem.mu.Unlock()
	return mem.activeExecs > 0
}

func (e *Engine) sessionMutex(sessionID string) *sync.Mutex {
	e.sessMu.Lock()
	defer e.sessMu.Unlock()
	if e.sessLocks == nil {
		e.sessLocks = make(map[string]*sync.Mutex)
	}
	m, ok := e.sessLocks[sessionID]
	if !ok {
		m = &sync.Mutex{}
		e.sessLocks[sessionID] = m
	}
	return m
}

func (e *Engine) deleteSessionMutex(sessionID string) {
	if sessionID == "" {
		return
	}
	e.sessMu.Lock()
	delete(e.sessLocks, sessionID)
	e.sessMu.Unlock()
}

type sessionCASStore interface {
	SaveSessionCAS(ctx context.Context, sess *models.RuntimeSession, prevUpdatedAt time.Time, allowTerminalOverwrite bool) error
}

// mutateSessionState serializes mutations per sessionID, reloads the latest persisted RuntimeSession
// from SQLite before applying mutate, fails closed on store read errors, enforces cross-process
// optimistic CAS via SaveSessionCAS (retrying up to 4 times on concurrent version conflicts), and
// refuses to resurrect terminal STOPPED/LOST sessions when allowTerminalOverwrite is false.
func (e *Engine) mutateSessionState(
	ctx context.Context,
	fallback *models.RuntimeSession,
	allowTerminalOverwrite bool,
	mutate func(cur *models.RuntimeSession) bool,
) (*models.RuntimeSession, error) {
	if fallback == nil || fallback.ID == "" {
		return fallback, nil
	}
	mu := e.sessionMutex(fallback.ID)
	mu.Lock()
	defer mu.Unlock()

	casStore, hasCAS := e.st.(sessionCASStore)

	const maxCASRetries = 4
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		cur := fallback
		var prevUpdatedAt time.Time
		if e.st != nil {
			fresh, err := e.st.GetSession(ctx, fallback.ID)
			if err != nil {
				return fallback, err
			}
			if fresh == nil {
				return fallback, sql.ErrNoRows
			}
			cur = fresh
			prevUpdatedAt = fresh.UpdatedAt
		}

		if !allowTerminalOverwrite && (cur.Status == models.SessionStopped || cur.Status == models.SessionLost) {
			*fallback = *cur
			return cur, nil
		}

		changed := mutate(cur)
		if !changed || e.st == nil {
			*fallback = *cur
			return cur, nil
		}

		var saveErr error
		if hasCAS && !prevUpdatedAt.IsZero() {
			saveErr = casStore.SaveSessionCAS(ctx, cur, prevUpdatedAt, allowTerminalOverwrite)
			if saveErr != nil && strings.Contains(strings.ToLower(saveErr.Error()), "version conflict") && attempt+1 < maxCASRetries {
				continue
			}
		} else {
			saveErr = e.st.SaveSession(ctx, cur)
		}
		if saveErr != nil {
			return cur, saveErr
		}
		*fallback = *cur
		return cur, nil
	}
	return fallback, errors.New("runtime: session state update conflicted after retries")
}

func (e *Engine) beginAccountProvision(accountID string) error {
	if accountID == "" {
		return nil
	}
	e.inFlightMu.Lock()
	defer e.inFlightMu.Unlock()
	if e.drainingAccs != nil && e.drainingAccs[accountID] > 0 {
		return errors.New("runtime: account is currently draining or revoking")
	}
	if e.inFlightProv == nil {
		e.inFlightProv = make(map[string]int)
	}
	e.inFlightProv[accountID]++
	return nil
}

func (e *Engine) markSyncDeferredForInFlight(accountID string) {
	if accountID == "" {
		return
	}
	e.inFlightMu.Lock()
	if e.deferredSyncAccs == nil {
		e.deferredSyncAccs = make(map[string]bool)
	}
	e.deferredSyncAccs[accountID] = true
	e.inFlightMu.Unlock()
}

func (e *Engine) endAccountProvision(accountID string) {
	if accountID == "" {
		return
	}
	triggerDeferredSync := false
	e.inFlightMu.Lock()
	if e.inFlightProv != nil {
		e.inFlightProv[accountID]--
		if e.inFlightProv[accountID] <= 0 {
			delete(e.inFlightProv, accountID)
			if e.deferredSyncAccs != nil && e.deferredSyncAccs[accountID] {
				delete(e.deferredSyncAccs, accountID)
				triggerDeferredSync = true
			}
		}
	}
	e.inFlightMu.Unlock()
	if triggerDeferredSync && !e.opts.DisableBackgroundLoops {
		e.TriggerSyncAsync()
	}
}

func (e *Engine) markEndpointInFlight(accountID string, endpoint string) {
	if accountID == "" || endpoint == "" {
		return
	}
	e.inFlightMu.Lock()
	if e.inFlightEps == nil {
		e.inFlightEps = make(map[string]map[string]bool)
	}
	if e.inFlightEps[accountID] == nil {
		e.inFlightEps[accountID] = make(map[string]bool)
	}
	e.inFlightEps[accountID][endpoint] = true
	e.inFlightMu.Unlock()
}

func (e *Engine) clearEndpointInFlight(accountID string, endpoint string) {
	if accountID == "" || endpoint == "" {
		return
	}
	e.inFlightMu.Lock()
	if m := e.inFlightEps[accountID]; m != nil {
		delete(m, endpoint)
		if len(m) == 0 {
			delete(e.inFlightEps, accountID)
		}
	}
	e.inFlightMu.Unlock()
}

func (e *Engine) hasInFlightProvision(accountID string) bool {
	if accountID == "" {
		return false
	}
	e.inFlightMu.Lock()
	defer e.inFlightMu.Unlock()
	return e.inFlightProv != nil && e.inFlightProv[accountID] > 0
}

func (e *Engine) isEndpointInFlight(accountID string, endpoint string) bool {
	if endpoint == "" {
		return false
	}
	e.inFlightMu.Lock()
	defer e.inFlightMu.Unlock()
	if accountID != "" && e.inFlightEps[accountID] != nil && e.inFlightEps[accountID][endpoint] {
		return true
	}
	for _, m := range e.inFlightEps {
		if m[endpoint] {
			return true
		}
	}
	return false
}

func (e *Engine) isDemoSession(acc *models.Account, sess *models.RuntimeSession) bool {
	if e.opts.DemoMode {
		return true
	}
	if sess != nil && (strings.HasPrefix(sess.ProxyURL, "demo://") || strings.HasPrefix(sess.Endpoint, "demo-")) {
		return true
	}
	if acc != nil {
		if strings.HasPrefix(acc.ID, "acc_demo") || strings.HasSuffix(strings.ToLower(acc.Email), ".demo") {
			return true
		}
		for _, t := range acc.Tags {
			if strings.EqualFold(strings.TrimSpace(t), "demo") {
				return true
			}
		}
	}
	return false
}

// IsProxyGrabOnly reports whether the active RouterPolicy routes ONLY control-plane / GPU-grab
// traffic (`OAuth`, `/tun/m/assign`, `assignments`, `unassign`) through per-account proxies while
// connecting directly to `*.prod.r.colab.dev` for fast, zero-proxy-bandwidth runtime data traffic.
func (e *Engine) IsProxyGrabOnly(ctx context.Context) bool {
	if e == nil || e.rtr == nil {
		return false
	}
	pol, err := e.rtr.GetPolicy(ctx)
	if err != nil || pol == nil {
		return false
	}
	return pol.ProxyGrabOnly
}

func (e *Engine) resolveDataPlaneProxyURL(ctx context.Context, controlProxyURL string) string {
	if strings.TrimSpace(controlProxyURL) == "" {
		return ""
	}
	if e.IsProxyGrabOnly(ctx) {
		return ""
	}
	return controlProxyURL
}

const defaultColabRuntimeUserAgent = "colab-cli/0.10.0"

type runtimeUserAgentRoundTripper struct {
	base      http.RoundTripper
	userAgent string
}

func (rt *runtimeUserAgentRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("User-Agent") == "" {
		cloned := req.Clone(req.Context())
		cloned.Header.Set("User-Agent", rt.userAgent)
		req = cloned
	}
	return rt.base.RoundTrip(req)
}

// buildClientAndDialer creates an HTTP client and WebSocket dialer strictly pinned to proxyURL.
func (e *Engine) buildClientAndDialer(proxyURL string) (*http.Client, *websocket.Dialer, error) {
	if e.opts.HTTPClientFactory != nil {
		return e.opts.HTTPClientFactory(proxyURL)
	}

	transport := &http.Transport{
		Proxy:                 nil, // Overridden below: pinned account proxy when set, ProxyFromEnvironment when direct.
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	wsDialer := &websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	trimmed := strings.TrimSpace(proxyURL)
	if trimmed == "" || strings.EqualFold(trimmed, "direct") {
		transport.Proxy = http.ProxyFromEnvironment
		wsDialer.Proxy = http.ProxyFromEnvironment
	} else if !strings.HasPrefix(trimmed, "demo://") {
		parsed, err := url.Parse(trimmed)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid proxy URL %q: %w", trimmed, err)
		}
		scheme := strings.ToLower(parsed.Scheme)
		switch scheme {
		case "socks5", "socks5h":
			dialer, dErr := xproxy.FromURL(parsed, &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second})
			if dErr != nil {
				return nil, nil, fmt.Errorf("failed to create SOCKS5 dialer: %w", dErr)
			}
			if ctxDialer, ok := dialer.(xproxy.ContextDialer); ok {
				transport.DialContext = ctxDialer.DialContext
				wsDialer.NetDialContext = ctxDialer.DialContext
			} else {
				dialFn := func(_ context.Context, network, addr string) (net.Conn, error) {
					return dialer.Dial(network, addr)
				}
				transport.DialContext = dialFn
				wsDialer.NetDialContext = dialFn
			}
		case "http":
			transport.Proxy = http.ProxyURL(parsed)
			wsDialer.Proxy = http.ProxyURL(parsed)
		case "https":
			transport.Proxy = http.ProxyURL(parsed)
			wsDialer.NetDialContext = dialHTTPSProxyConnect(parsed)
		default:
			return nil, nil, fmt.Errorf("unsupported proxy scheme %q", scheme)
		}
	}

	httpClient := &http.Client{
		Transport: &runtimeUserAgentRoundTripper{
			base:      transport,
			userAgent: defaultColabRuntimeUserAgent,
		},
		Timeout: 60 * time.Second,
	}
	return httpClient, wsDialer, nil
}

type bufferedTLSProxyConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedTLSProxyConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func dialHTTPSProxyConnect(u *url.URL) func(ctx context.Context, network, addr string) (net.Conn, error) {
	proxyAddr := u.Host
	if u.Port() == "" {
		proxyAddr = net.JoinHostPort(u.Hostname(), "443")
	}
	var authHeader string
	if u.User != nil {
		pw, _ := u.User.Password()
		authHeader = "Basic " + base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+pw))
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		rawConn, err := (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, network, proxyAddr)
		if err != nil {
			return nil, err
		}
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if net.ParseIP(u.Hostname()) == nil {
			tlsCfg.ServerName = u.Hostname()
		}
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
		deadline := time.Now().Add(15 * time.Second)
		if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
			deadline = dl
		}
		_ = tlsConn.SetDeadline(deadline)
		var reqBuf strings.Builder
		fmt.Fprintf(&reqBuf, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", addr, addr)
		if authHeader != "" {
			fmt.Fprintf(&reqBuf, "Proxy-Authorization: %s\r\n", authHeader)
		}
		reqBuf.WriteString("\r\n")
		if _, err := io.WriteString(tlsConn, reqBuf.String()); err != nil {
			_ = tlsConn.Close()
			return nil, err
		}
		br := bufio.NewReader(tlsConn)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil {
			_ = tlsConn.Close()
			return nil, err
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = tlsConn.Close()
			return nil, fmt.Errorf("https proxy CONNECT HTTP %d", resp.StatusCode)
		}
		_ = tlsConn.SetDeadline(time.Time{})
		if br.Buffered() > 0 {
			return &bufferedTLSProxyConn{Conn: tlsConn, r: br}, nil
		}
		return tlsConn, nil
	}
}

func stripXSSIPrefix(raw []byte) []byte {
	prefix := []byte(models.ColabXSSIPrefix)
	if len(raw) >= len(prefix) && string(raw[:len(prefix)]) == models.ColabXSSIPrefix {
		return raw[len(prefix):]
	}
	// Also tolerate CRLF variant `)]}'\r\n`
	const crlfPrefix = ")]}'\r\n"
	if len(raw) >= len(crlfPrefix) && string(raw[:len(crlfPrefix)]) == crlfPrefix {
		return raw[len(crlfPrefix):]
	}
	return raw
}

// ============================================================================
// Session Provisioning (`GET + POST /tun/m/assign`) & Pool Failover
// ============================================================================

type runtimeProxyInfoWire struct {
	Token                 string `json:"token"`
	TokenExpiresInSeconds int    `json:"tokenExpiresInSeconds"`
	URL                   string `json:"url"`
}

type assignResponseWire struct {
	// Step 1 XSRF response fields
	Acc     string `json:"acc,omitempty"`
	NBH     string `json:"nbh,omitempty"`
	Token   string `json:"token,omitempty"`
	Variant any    `json:"variant,omitempty"`
	P       bool   `json:"p,omitempty"` // recaptcha v2 required flag from legacy GET prereq

	// Anti-abuse / denial outcome fields (Google returns HTTP 503 + {"outcome":5,...} on DENYLISTED)
	Outcome int `json:"outcome,omitempty"`
	Sub     int `json:"sub,omitempty"`
	SubTier int `json:"subTier,omitempty"`

	// Step 2 / Already-assigned response fields
	Accelerator      string                `json:"accelerator,omitempty"`
	Endpoint         string                `json:"endpoint,omitempty"`
	MachineShape     any                   `json:"machineShape,omitempty"`
	RuntimeProxyInfo *runtimeProxyInfoWire `json:"runtimeProxyInfo,omitempty"`

	// Internal channel & v2 runtime metadata populated by provisionOnAccount
	Channel     string `json:"-"`
	RuntimeName string `json:"-"`
}

// gpuDowngradeMismatchError signals that Google silently allocated a lower/different GPU tier
// (or smaller VRAM variant) than the caller's strictly locked target GPU (`AutoFallback: false`
// or `MinVRAMGB` floor). ColabHive immediately releases the unwanted VM and retries automatically.
type gpuDowngradeMismatchError struct {
	Requested models.AcceleratorType
	Assigned  models.AcceleratorType
	Detail    string
	Channel   string
}

func (e *gpuDowngradeMismatchError) Error() string {
	if strings.TrimSpace(e.Detail) != "" {
		return e.Detail
	}
	return fmt.Sprintf("Google silently downgraded locked %s to %s (%s); auto-released to retry", e.Requested, e.Assigned, firstNonEmpty(e.Channel, "colab"))
}

func inferAcceleratorFromGPUName(name string) models.AcceleratorType {
	low := strings.ToLower(strings.TrimSpace(name))
	if low == "" {
		return ""
	}
	switch {
	case strings.Contains(low, "rtx pro 6000") || strings.Contains(low, "blackwell") || strings.Contains(low, " g4"):
		return models.AcceleratorG4
	case strings.Contains(low, "h100"):
		return models.AcceleratorH100
	case strings.Contains(low, "a100"):
		return models.AcceleratorA100
	case strings.Contains(low, "l4"):
		return models.AcceleratorL4
	case strings.Contains(low, "t4"):
		return models.AcceleratorT4
	default:
		return ""
	}
}

func gpuTierRankForDowngrade(acc models.AcceleratorType) int {
	switch acc {
	case models.AcceleratorG4:
		return 60
	case models.AcceleratorH100:
		return 55
	case models.AcceleratorA100:
		return 50
	case models.AcceleratorV6E1:
		return 40
	case models.AcceleratorL4:
		return 30
	case models.AcceleratorV5E1:
		return 25
	case models.AcceleratorT4:
		return 20
	case models.AcceleratorCPU:
		return 10
	default:
		return 0
	}
}

func isStrictGPUDowngrade(actual, requested models.AcceleratorType) bool {
	if actual == "" || requested == "" || actual == requested {
		return false
	}
	ra := gpuTierRankForDowngrade(actual)
	rr := gpuTierRankForDowngrade(requested)
	return ra > 0 && rr > 0 && ra < rr
}

func isAssignedAcceleratorAcceptable(actual, requested models.AcceleratorType, req models.SessionAllocRequest) bool {
	if actual == "" || actual == requested {
		return true
	}
	// Strictly locked GPU (`AutoFallback == false` / `StrictGPU == true`): NEVER accept a silent downgrade!
	if !req.AutoFallback {
		return false
	}
	// Even with fallback enabled, enforce Large-VRAM and MinVRAMGB floors so a 96GB/80GB job never silently gets L4/T4.
	if req.RequireLargeVRAM && !isHighTierGPUAccelerator(actual) {
		return false
	}
	if req.MinVRAMGB > 0 {
		if sp, ok := models.GetHardwareSpec(actual); ok {
			maxVRAM := sp.VRAMGB
			if actual == models.AcceleratorA100 && req.HighMem {
				maxVRAM = 80
			}
			if maxVRAM > 0 && maxVRAM < req.MinVRAMGB {
				return false
			}
		}
	}
	if len(req.FallbackChain) > 0 {
		for _, allowed := range req.FallbackChain {
			if allowed == actual {
				return true
			}
		}
		return false
	}
	return true
}

// assignOutcomeDenylistedError indicates Google's anti-abuse system rejected runtime allocation
// with `outcome: 5` (`/tun/m/assign`) or `reason: "DENYLISTED"` (v2 Public API). The account MUST
// be quarantined permanently in SQLite until manually cleared — retrying deepens the block.
type assignOutcomeDenylistedError struct {
	StatusCode int
	Outcome    int
	Reason     string
	Body       string
}

func (e *assignOutcomeDenylistedError) Error() string {
	reason := strings.TrimSpace(e.Reason)
	if reason == "" {
		reason = fmt.Sprintf("outcome=%d (DENYLISTED)", e.Outcome)
	}
	if b := sanitizeHTTPStatusBody(e.StatusCode, e.Body); b != "" {
		return fmt.Sprintf("colab account denylisted (%s): %s", reason, b)
	}
	return fmt.Sprintf("colab account denylisted (%s)", reason)
}

// assignCaptchaRequiredError indicates Google Colab required interactive reCAPTCHA (`p=true`).
type assignCaptchaRequiredError struct {
	StatusCode int
	Body       string
}

func (e *assignCaptchaRequiredError) Error() string {
	if strings.TrimSpace(e.Body) != "" {
		return e.Body
	}
	return "colab /tun/m/assign required interactive reCAPTCHA verification (p=true)"
}

// oauthProbeBudgetExceededError indicates an account reached its safe per-hour/per-day OAuth
// high-tier probe budget and must wait without sending another POST to Google.
type oauthProbeBudgetExceededError struct {
	AccountID string
	Tier      models.AcceleratorType
	WaitFor   time.Duration
	Reason    string
}

func (e *oauthProbeBudgetExceededError) Error() string {
	if strings.TrimSpace(e.Reason) != "" {
		return e.Reason
	}
	return fmt.Sprintf("oauth high-tier anti-ban probe budget reached for %s (cooling %s)", e.Tier, e.WaitFor.Round(time.Second))
}

type httpStatusError struct {
	StatusCode    int
	Body          string
	Elapsed       time.Duration
	FromPublicAPI bool
}

func sanitizeHTTPStatusBody(statusCode int, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	looksHTML := strings.Contains(lower, "<!doctype html") ||
		strings.Contains(lower, "<html") ||
		strings.Contains(lower, "<style>") ||
		strings.Contains(lower, "</style>") ||
		strings.Contains(lower, "www.google.com/images/errors/robot.png") ||
		strings.Contains(lower, "<ins>that’s an error.") ||
		strings.Contains(lower, "<ins>that's an error.")
	if looksHTML {
		title := ""
		if start := strings.Index(lower, "<title>"); start >= 0 {
			rest := trimmed[start+len("<title>"):]
			if end := strings.Index(strings.ToLower(rest), "</title>"); end > 0 {
				title = strings.TrimSpace(rest[:end])
			}
		}
		if title != "" {
			return fmt.Sprintf("%s (HTML error page omitted, %d bytes)", title, len(trimmed))
		}
		return fmt.Sprintf("HTTP %d upstream HTML error page omitted (%d bytes)", statusCode, len(trimmed))
	}
	collapsed := strings.Join(strings.Fields(trimmed), " ")
	if len(collapsed) > 360 {
		return collapsed[:357] + "..."
	}
	return collapsed
}

func (e *httpStatusError) Error() string {
	body := sanitizeHTTPStatusBody(e.StatusCode, e.Body)
	if body == "" {
		return fmt.Sprintf("colab backend HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("colab backend HTTP %d: %s", e.StatusCode, body)
}

type kernelBootstrapError struct {
	Endpoint string
	Err      error
}

func (e *kernelBootstrapError) Error() string {
	return fmt.Sprintf("failed to bootstrap Jupyter kernel on %s: %v", e.Endpoint, e.Err)
}

func (e *kernelBootstrapError) Unwrap() error {
	return e.Err
}

// assignCapacityTimeoutError indicates that POST /tun/m/assign timed out after Step 1 XSRF GET
// already proved the account's OAuth and proxy path healthy (e.g. out-of-stock GPU tier).
// Failing over on this error cools down ONLY the specific account:tier pair instead of marking
// the healthy account as HealthProxyError.
type assignCapacityTimeoutError struct {
	Tier    models.AcceleratorType
	Timeout time.Duration
	Err     error
}

func (e *assignCapacityTimeoutError) Error() string {
	return fmt.Sprintf("colab /tun/m/assign %s probe timed out after %s (capacity unavailable): %v", e.Tier, e.Timeout.Round(time.Millisecond), e.Err)
}

func (e *assignCapacityTimeoutError) Unwrap() error {
	return e.Err
}

func containsAcceleratorRuntime(list []models.AcceleratorType, target models.AcceleratorType) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func hasRemainingFallbackTierAfter(current models.AcceleratorType, candidateTiers []models.AcceleratorType) bool {
	for idx, tier := range candidateTiers {
		if tier == current {
			return idx < len(candidateTiers)-1
		}
	}
	return false
}

type accountSlotAcquirer interface {
	AcquireAccountSlot(ctx context.Context, req models.SessionAllocRequest) (*models.Account, models.AcceleratorType, func(), error)
}

type stickyKeyScopedResolver interface {
	ResolveStickySessionForKey(ctx context.Context, stickyKey string, callerAPIKeyID string) (*models.RuntimeSession, bool)
}

type stickyKeyScopedUnbinder interface {
	UnbindStickySessionForKey(ctx context.Context, stickyKey string, apiKeyID string) error
}

type poolAccountRollupSyncer interface {
	ReconcileAccountSessionRollup(ctx context.Context, accountID string, reconciledUpstreamCount *int, now time.Time) (*models.Account, error)
}

// CreateSession provisions a Google Colab CPU/GPU/TPU runtime via the smart pool router,
// holding atomic in-flight slot reservations and failing over across healthy pooled accounts
// on proxy/network errors, OAuth invalid_grant/401/403, HTTP 429, HTTP 412, HTTP 400, HTTP 5xx,
// and Jupyter kernel bootstrap failures.
func (e *Engine) CreateSession(ctx context.Context, req models.SessionAllocRequest) (*models.RuntimeSession, error) {
	requestedAcc := req.Accelerator
	if strings.TrimSpace(string(requestedAcc)) == "" {
		requestedAcc = models.AcceleratorCPU
	} else {
		norm, err := models.NormalizeAccelerator(string(requestedAcc))
		if err != nil {
			return nil, err
		}
		requestedAcc = norm
	}
	req.Accelerator = requestedAcc
	if req.MinVRAMGB < 0 || req.MinVRAMGB > 1024 {
		return nil, fmt.Errorf("invalid min_vram_gb %d: must be between 0 and 1024", req.MinVRAMGB)
	}
	if req.MinVRAMGB > 40 && requestedAcc == models.AcceleratorA100 {
		// On Google Colab, A100-80GB requires shape=hm (HIGH_RAM); STANDARD only assigns A100-40GB.
		req.HighMem = true
	}
	if req.MinVRAMGB >= 40 {
		req.RequireLargeVRAM = true
	}

	sessName := strings.TrimSpace(req.Name)
	if sessName != "" {
		sessName = sanitizeFileComponent(sessName, "")
	}
	if sessName == "" || sessName == "session" && strings.TrimSpace(req.Name) != "session" {
		sessName = "ch-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:6]
	}
	if e.st != nil {
		if existing, _ := e.st.GetSessionByName(ctx, sessName); existing != nil &&
			existing.Status != models.SessionStopped && existing.Status != models.SessionLost {
			sessName = sessName + "-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:4]
		}
	}

	// Zero-wait Scarce Flagship GPU Warm Pool handoff: claim an active warm Colab G4/H100/A100
	// matching exact tier, account/contributor constraints, and tenant APIKeyID/limits BEFORE calling Google AssignRuntime.
	if claimed, ok, claimErr := e.tryClaimWarmPoolSession(ctx, req, requestedAcc, sessName); claimErr != nil {
		return nil, claimErr
	} else if ok {
		return claimed, nil
	}

	numAccounts := e.countEnabledAccounts(ctx)
	if numAccounts < 1 {
		numAccounts = 1
	}
	candidateChain := req.FallbackChain
	autoFallback := req.AutoFallback
	var largeChain []models.AcceleratorType
	if e.rtr != nil {
		if pol, pErr := e.rtr.GetPolicy(ctx); pErr == nil && pol != nil {
			largeChain = pol.LargeVRAMFallbackChain
			if len(req.FallbackChain) == 0 {
				autoFallback = req.AutoFallback && pol.AutoFallbackEnabled
				if req.RequireLargeVRAM {
					candidateChain = pol.LargeVRAMFallbackChain
				} else {
					candidateChain = pol.FallbackChain
				}
			}
		}
	}
	candidateTiers := models.FallbackCandidatesFrom(requestedAcc, autoFallback, candidateChain)
	if autoFallback && len(req.FallbackChain) == 0 && !req.RequireLargeVRAM &&
		len(candidateTiers) == 1 && len(largeChain) > 0 &&
		!containsAcceleratorRuntime(candidateChain, requestedAcc) &&
		containsAcceleratorRuntime(largeChain, requestedAcc) {
		candidateTiers = models.FallbackCandidatesFrom(requestedAcc, autoFallback, largeChain)
	}
	// Never ask Google for a second high-tier GPU on an account that already holds a live
	// G4/H100/A100 session (peak-hour cap is 1 per account and a second probe returns HTTP 412).
	// Warm-pool reuse above already ran, so an existing warm VM on such an account can still be claimed.
	if len(req.HighTierOccupiedAccountIDs) > 0 {
		for _, tier := range candidateTiers {
			if !isHighTierGPUAccelerator(tier) {
				continue
			}
			for _, accID := range req.HighTierOccupiedAccountIDs {
				if id := strings.TrimSpace(accID); id != "" {
					req.ExcludedAccountTiers = appendUniqueStr(req.ExcludedAccountTiers, id+":"+string(tier))
				}
			}
		}
	}
	if len(req.BrowserConnectedAccountIDs) == 0 && e.opts.BrowserAllocator != nil {
		hasBrowserTier := false
		for _, tier := range candidateTiers {
			if isBrowserBridgeTier(tier) {
				hasBrowserTier = true
				break
			}
		}
		if hasBrowserTier {
			req.BrowserConnectedAccountIDs = e.connectedBrowserAccountIDs(ctx)
		}
	}
	maxAttempts := numAccounts * len(candidateTiers)
	if maxAttempts < 16 {
		maxAttempts = 16
	}

	var lastErr error
	triedPairs := make(map[string]bool)
	retriedProxySwitch := make(map[string]bool)
	nbhByAccount := make(map[string]string)
	callerNBH := strings.TrimSpace(req.NotebookHash)
	callerNBHOwner := ""
	slowAttempts := 0
	slowMissesByTier := make(map[models.AcceleratorType]int)

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		var stopLoop bool
		var retSess *models.RuntimeSession
		var retErr error

		func() {
			acc, assignedTier, releaseSlot, selErr := e.acquireCandidateSlot(ctx, req)
			if selErr != nil {
				if lastErr != nil {
					retErr = fmt.Errorf("%w (prior attempt: %w)", selErr, lastErr)
				} else {
					retErr = selErr
				}
				stopLoop = true
				return
			}
			defer releaseSlot()

			pairKey := acc.ID + ":" + string(assignedTier)
			if triedPairs[pairKey] && !e.isDemoSession(acc, nil) {
				stopLoop = true
				return
			}
			triedPairs[pairKey] = true

			fastFallbackProbe := autoFallback && !req.FromGrabQueue && hasRemainingFallbackTierAfter(assignedTier, candidateTiers)
			if req.OnProgress != nil {
				acctTag := strings.TrimSpace(acc.Alias)
				if acctTag == "" {
					acctTag = acc.ID
				}
				prov := acc.EffectiveProvider()
				if isExternalProvider(prov) {
					req.OnProgress(
						fmt.Sprintf("Provisioning %s GPU on %s (%s)...", assignedTier, prov, acctTag),
						fmt.Sprintf("正在向 %s 申请 %s 显卡（节点 %s）...", prov, assignedTier, acctTag),
					)
				} else {
					probeHintZh := ""
					if fastFallbackProbe {
						probeHintZh = "，若无库存将自动换档"
					}
					req.OnProgress(
						fmt.Sprintf("Requesting %s GPU on %s (attempt %d)...", assignedTier, acctTag, attempt+1),
						fmt.Sprintf("正在向 Google Colab 申请 %s 显卡（账号 %s · 第 %d 次探测%s）...", assignedTier, acctTag, attempt+1, probeHintZh),
					)
				}
			}
			provReq := req
			if accNBH, okNBH := nbhByAccount[acc.ID]; okNBH && accNBH != "" {
				provReq.NotebookHash = accNBH
			} else if callerNBH != "" && (callerNBHOwner == "" || callerNBHOwner == acc.ID) {
				callerNBHOwner = acc.ID
				nbhByAccount[acc.ID] = callerNBH
				provReq.NotebookHash = callerNBH
			} else {
				// Mint a distinct per-account notebook hash so failover / multi-account sweeps
				// never send the exact same nbh across two different Google accounts, while still
				// reusing the same nbh within one account across same-turn G4 -> A100 fallback.
				freshNBH := models.NewNotebookHash()
				nbhByAccount[acc.ID] = freshNBH
				provReq.NotebookHash = freshNBH
			}
			provStart := time.Now()
			sess, provErr := e.provisionOnAccount(ctx, acc, assignedTier, requestedAcc, sessName, provReq, fastFallbackProbe)
			provDur := time.Since(provStart)
			if provErr == nil {
				retSess = sess
				stopLoop = true
				return
			}
			if req.OnProgress != nil && ctx.Err() == nil {
				reasonZh := "暂不可用"
				reasonEn := "unavailable"
				lowerErr := strings.ToLower(provErr.Error())
				switch {
				case strings.Contains(lowerErr, "capacity unavailable"), strings.Contains(lowerErr, "timed out"), strings.Contains(lowerErr, "deadline exceeded"):
					reasonZh = "探测超时/暂无库存"
					reasonEn = "capacity probe timed out"
				case strings.Contains(lowerErr, "412"), strings.Contains(lowerErr, "concurrent"), strings.Contains(lowerErr, "too many"):
					reasonZh = "并发槽位已满"
					reasonEn = "concurrency limit reached"
				case strings.Contains(lowerErr, "503"):
					reasonZh = "Google 后端 503 繁忙"
					reasonEn = "Google backend 503 busy"
				}
				req.OnProgress(
					fmt.Sprintf("%s unavailable (%s), trying next candidate...", assignedTier, reasonEn),
					fmt.Sprintf("%s %s，正在自动切换下一档显卡或账号...", assignedTier, reasonZh),
				)
			}
			if ctx.Err() != nil {
				retErr = ctx.Err()
				stopLoop = true
				return
			}
			lastErr = provErr
			proxySwitched := e.classifyAndRecordProvisionFailure(ctx, acc, assignedTier, pairKey, provErr, &req)
			if proxySwitched && !retriedProxySwitch[pairKey] {
				retriedProxySwitch[pairKey] = true
				delete(triedPairs, pairKey)
				return
			}
			if isSlowCapacityProbeFailure(provErr, provDur) {
				slowMissesByTier[assignedTier]++
				if autoFallback {
					if remTiers := remainingFallbackTiersAfter(assignedTier, candidateTiers); len(remTiers) > 0 {
						shouldAdvanceTier := false
						if req.MaxSlowAttempts > 0 && (req.MaxSlowAttempts-(slowAttempts+1)) > 0 && (req.MaxSlowAttempts-(slowAttempts+1)) <= len(remTiers) {
							// Prevent multi-account fallback starvation: when only enough slow budget remains
							// to test fallback tiers (e.g. MaxSlowAttempts=2 across 10 idle accounts), advance
							// directly from G4 -> A100 on the next attempt instead of burning the budget on a
							// 2nd account's G4 probe while A100 is never tried!
							shouldAdvanceTier = true
						} else if req.MaxSlowAttempts == 0 && slowMissesByTier[assignedTier] >= 2 && provDur >= 15*time.Second {
							// Interactive auto_fallback across large pools: after 2 real slow capacity misses
							// on G4 (~90s), advance to A100 instead of blocking for 10 × 45s.
							shouldAdvanceTier = true
						}
						if shouldAdvanceTier {
							req.Accelerator = remTiers[0]
							req.FallbackChain = remTiers
							candidateTiers = remTiers
						}
					}
				}
				if req.MaxSlowAttempts > 0 {
					slowAttempts++
					if slowAttempts >= req.MaxSlowAttempts {
						stopLoop = true
						return
					}
				}
			}
		}()

		if retSess != nil {
			return retSess, nil
		}
		if retErr != nil {
			return nil, retErr
		}
		if stopLoop {
			break
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("failed to allocate Colab runtime across pool")
}

func (e *Engine) classifyAndRecordProvisionFailure(
	ctx context.Context,
	acc *models.Account,
	assignedTier models.AcceleratorType,
	pairKey string,
	provErr error,
	req *models.SessionAllocRequest,
) (proxySwitched bool) {
	if acc == nil || req == nil || provErr == nil {
		return false
	}
	if acc.EffectiveProvider() != models.ProviderColab {
		// Legacy non-Colab account rows cannot run Colab tunnel `/tun/m/assign`:
		// gracefully skip to the next Colab candidate WITHOUT poisoning the row.
		req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
		return false
	}
	if be, ok := asBrowserBridgeError(provErr); ok {
		now := time.Now().UTC()
		reason := "browser bridge: " + firstNonEmpty(be.Message, be.Code)
		switch be.Code {
		case browserbridge.CodeNoBackends, browserbridge.CodeTimeout:
			e.markGPUEntitlementSafe(ctx, acc.ID, assignedTier, models.EntitlementCooldown,
				reason, e.recordAndComputeStockoutCooldown(acc, assignedTier, now))
			req.ExcludedAccountTiers = appendUniqueStr(req.ExcludedAccountTiers, pairKey)
			return false
		case browserbridge.CodeRateLimited:
			e.recordGrabRateLimitHit(now)
			e.markAccountHealthSafe(ctx, acc.ID, models.HealthCooldownRateLimit, reason, 5*time.Minute)
			req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
			return false
		case browserbridge.CodeCaptchaRequired:
			e.recordGrabRateLimitHit(now)
			e.markAccountHealthSafe(ctx, acc.ID, models.HealthCooldownRateLimit, reason, 60*time.Minute)
			req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
			return false
		case browserbridge.CodeTooManySessions, browserbridge.CodeAccountBusy:
			e.markAccountHealthSafe(ctx, acc.ID, models.HealthMaxConcurrency, reason, 10*time.Minute)
			req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
			return false
		case browserbridge.CodeConnectorBusy:
			// Transient local browser tab contention is NOT a Google account concurrency cap;
			// skip this pair for the current turn without poisoning the account for 10 minutes.
			req.ExcludedAccountTiers = appendUniqueStr(req.ExcludedAccountTiers, pairKey)
			return false
		case browserbridge.CodeNotEligible, browserbridge.CodeBadRequest:
			e.markGPUEntitlementSafe(ctx, acc.ID, assignedTier, models.EntitlementTierRestricted, reason, 30*time.Minute)
			req.ExcludedAccountTiers = appendUniqueStr(req.ExcludedAccountTiers, pairKey)
			return false
		case browserbridge.CodeNotLoggedIn:
			e.markAccountHealthSafe(ctx, acc.ID, models.HealthCooldownRateLimit, reason, 5*time.Minute)
			req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
			return false
		case browserbridge.CodeDisconnected, browserbridge.CodeNotConnected:
			e.markAccountHealthSafe(ctx, acc.ID, models.HealthCooldownRateLimit, reason, 30*time.Second)
			req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
			return false
		default:
			e.markGPUEntitlementSafe(ctx, acc.ID, assignedTier, models.EntitlementCooldown, reason, 25*time.Second)
			req.ExcludedAccountTiers = appendUniqueStr(req.ExcludedAccountTiers, pairKey)
			return false
		}
	}

	// 0. Permanent anti-abuse denylist (`outcome: 5` on HTTP 503 or v2 `DENYLISTED`) ->
	// IMMEDIATELY quarantine account in SQLite across ALL channels (OAuth & Browser Bridge)
	// with zero expiry until the user manually resolves/re-enables it. NEVER retry into a ban!
	var denyErr *assignOutcomeDenylistedError
	if errors.As(provErr, &denyErr) {
		e.markAccountHealthSafe(ctx, acc.ID, models.HealthQuarantinedDenylist, denyErr.Error(), 0)
		req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
		return false
	}

	// 0b. Interactive reCAPTCHA challenge (`p: true`) -> pause account for 60m across all channels.
	var capReqErr *assignCaptchaRequiredError
	if errors.As(provErr, &capReqErr) {
		e.recordGrabRateLimitHit(time.Now().UTC())
		e.markAccountHealthSafe(ctx, acc.ID, models.HealthCooldownRateLimit, capReqErr.Error(), 60*time.Minute)
		req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
		return false
	}

	// 0c. Local OAuth/v2 anti-ban hourly/daily probe budget guard -> cool all high-tier GPUs
	// for the real wait window (without spinning 0ms sibling-tier attempts) and exclude acc for this turn.
	var budgetErr *oauthProbeBudgetExceededError
	if errors.As(provErr, &budgetErr) {
		waitDur := budgetErr.WaitFor
		if waitDur < 5*time.Minute {
			waitDur = 5 * time.Minute
		}
		if waitDur > 60*time.Minute {
			waitDur = 60 * time.Minute
		}
		for _, ht := range []models.AcceleratorType{models.AcceleratorG4, models.AcceleratorH100, models.AcceleratorA100} {
			e.markGPUEntitlementSafe(ctx, acc.ID, ht, models.EntitlementCooldown, budgetErr.Error(), waitDur)
		}
		req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
		return false
	}

	// 1. Jupyter kernel bootstrap failure after /tun/m/assign succeeded -> 2m tier cooldown + exclude acc:tier.
	var kbErr *kernelBootstrapError
	if errors.As(provErr, &kbErr) {
		e.markGPUEntitlementSafe(ctx, acc.ID, assignedTier, models.EntitlementCooldown, provErr.Error(), 2*time.Minute)
		req.ExcludedAccountTiers = appendUniqueStr(req.ExcludedAccountTiers, pairKey)
		return false
	}

	// 1b. Google silently downgraded a strictly locked GPU (or VRAM floor violated): VM was already
	// released in finishProvisionedSession's defer rollback; apply a brief tier cooldown and let
	// CreateSession / GrabQueue automatically keep re-grabbing the locked GPU without failing!
	var mismatchErr *gpuDowngradeMismatchError
	if errors.As(provErr, &mismatchErr) {
		coolDur := e.recordAndComputeStockoutCooldown(acc, assignedTier, time.Now().UTC())
		e.markGPUEntitlementSafe(ctx, acc.ID, assignedTier, models.EntitlementCooldown, mismatchErr.Error(), coolDur)
		req.ExcludedAccountTiers = appendUniqueStr(req.ExcludedAccountTiers, pairKey)
		return false
	}

	// 1c. Out-of-stock / capacity probe timeout on POST /tun/m/assign or v2 waitOperation ->
	// use safe OAuth anti-ban backoff (3m -> 6m -> 12m -> 20m) on production high-tier GPUs.
	var capTimeoutErr *assignCapacityTimeoutError
	if errors.As(provErr, &capTimeoutErr) {
		coolDur := e.computeOAuth503Cooldown(acc, assignedTier, nil, time.Now().UTC())
		e.markGPUEntitlementSafe(ctx, acc.ID, assignedTier, models.EntitlementCooldown, provErr.Error(), coolDur)
		req.ExcludedAccountTiers = appendUniqueStr(req.ExcludedAccountTiers, pairKey)
		return false
	}

	// 2. Explicit HTTP status errors from Colab backend.
	var stErr *httpStatusError
	if errors.As(provErr, &stErr) {
		switch {
		case stErr.StatusCode == http.StatusUnauthorized || stErr.StatusCode == http.StatusForbidden:
			e.markAccountHealthSafe(ctx, acc.ID, models.HealthAuthExpired, fmt.Sprintf("HTTP %d auth rejected", stErr.StatusCode), 30*time.Minute)
			req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
			return false

		case stErr.StatusCode == http.StatusPaymentRequired:
			e.markAccountHealthSafe(ctx, acc.ID, models.HealthQuotaLowFreeOnly, fmt.Sprintf("HTTP 402 quota exhausted: %s", sanitizeHTTPStatusBody(stErr.StatusCode, stErr.Body)), 30*time.Minute)
			req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
			return false

		case stErr.StatusCode == http.StatusTooManyRequests:
			e.recordGrabRateLimitHit(time.Now().UTC())
			e.markAccountHealthSafe(ctx, acc.ID, models.HealthCooldownRateLimit, fmt.Sprintf("HTTP 429 rate limited: %s", sanitizeHTTPStatusBody(stErr.StatusCode, stErr.Body)), 15*time.Minute)
			req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
			return false

		case stErr.StatusCode == http.StatusPreconditionFailed:
			cool412 := 10 * time.Minute
			if e.strictOAuthSafetyEnabled() && isHighTierGPUAccelerator(assignedTier) {
				cool412 = 20 * time.Minute
			}
			e.markAccountHealthSafe(ctx, acc.ID, models.HealthMaxConcurrency, "HTTP 412 TooManyAssignments", cool412)
			req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
			return false

		case stErr.StatusCode == http.StatusBadRequest:
			e.markGPUEntitlementSafe(ctx, acc.ID, assignedTier, models.EntitlementTierRestricted, "HTTP 400 accelerator entitlement rejected", 30*time.Minute)
			req.ExcludedAccountTiers = appendUniqueStr(req.ExcludedAccountTiers, pairKey)
			return false

		case stErr.StatusCode == http.StatusServiceUnavailable:
			coolDur := e.computeOAuth503Cooldown(acc, assignedTier, stErr, time.Now().UTC())
			reason := fmt.Sprintf("HTTP %d transient capacity/backend error", stErr.StatusCode)
			if e.strictOAuthSafetyEnabled() && isHighTierGPUAccelerator(assignedTier) && stErr.Elapsed > 0 && stErr.Elapsed < 5*time.Second && !stErr.FromPublicAPI {
				reason = fmt.Sprintf("HTTP 503 fast reject (%dms) — anti-ban safety cooldown %s", stErr.Elapsed.Milliseconds(), coolDur.Round(time.Second))
			}
			e.markGPUEntitlementSafe(ctx, acc.ID, assignedTier, models.EntitlementCooldown, reason, coolDur)
			req.ExcludedAccountTiers = appendUniqueStr(req.ExcludedAccountTiers, pairKey)
			return false

		default: // 500, 502, 504, 404, 409, etc.
			transientCool := 25 * time.Second
			if e.isRateLimitThrottled(time.Now().UTC()) {
				transientCool = 45 * time.Second
			}
			e.markGPUEntitlementSafe(ctx, acc.ID, assignedTier, models.EntitlementCooldown, fmt.Sprintf("HTTP %d transient capacity/backend error", stErr.StatusCode), transientCool)
			req.ExcludedAccountTiers = appendUniqueStr(req.ExcludedAccountTiers, pairKey)
			return false
		}
	}

	// 3. OAuth invalid_grant / missing refresh token / HTTP 429 on token endpoint.
	lower := strings.ToLower(provErr.Error())
	if strings.Contains(lower, "token refresh http 429") {
		e.recordGrabRateLimitHit(time.Now().UTC())
		e.markAccountHealthSafe(ctx, acc.ID, models.HealthCooldownRateLimit, provErr.Error(), 5*time.Minute)
		req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
		return false
	}
	if isAuthFailureErr(provErr) {
		fresh := e.lookupAccountBestEffort(ctx, acc.ID)
		if fresh == nil || fresh.Health != models.HealthRevokedByUser {
			e.markAccountHealthSafe(ctx, acc.ID, models.HealthAuthExpired, provErr.Error(), 30*time.Minute)
		}
		req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
		return false
	}

	// 4. Proxy / SOCKS5 / TLS / net.Error transport failures.
	if isProxyOrNetworkFailure(provErr) {
		if strings.TrimSpace(acc.ProxyID) != "" {
			var alreadyRep interface{ ProxyFailureAlreadyReported() bool }
			if errors.As(provErr, &alreadyRep) && alreadyRep.ProxyFailureAlreadyReported() {
				// AcquireAccessToken already incremented the proxy's failure streak — NEVER double-count
				// a single OAuth transport blip into an instant 2-strike disable!
				e.markAccountHealthSafe(ctx, acc.ID, models.HealthProxyError, provErr.Error(), 20*time.Second)
				req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
				return false
			}
			if ev := e.reportProxyFailure(ctx, acc, provErr.Error()); ev != nil {
				// Auto-failover already switched account to a healthy backup proxy (or marked
				// HealthProxyError + alerted UI if no healthy backup proxy remained).
				if ev.Switched {
					return true
				}
				req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
				return false
			}
			// First transient proxy blip: short 20s cooldown so the next probe confirms quickly
			// whether the proxy is truly dead and triggers automatic backup switch.
			e.markAccountHealthSafe(ctx, acc.ID, models.HealthProxyError, provErr.Error(), 20*time.Second)
			req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
			return false
		}
		e.markAccountHealthSafe(ctx, acc.ID, models.HealthProxyError, provErr.Error(), 5*time.Minute)
		req.ExcludedAccountIDs = appendUniqueStr(req.ExcludedAccountIDs, acc.ID)
		return false
	}

	// 5. Fallback for malformed wire payloads / missing XSRF token -> 2m tier cooldown + exclude acc:tier.
	e.markGPUEntitlementSafe(ctx, acc.ID, assignedTier, models.EntitlementCooldown, provErr.Error(), 2*time.Minute)
	req.ExcludedAccountTiers = appendUniqueStr(req.ExcludedAccountTiers, pairKey)
	return false
}

type proxyFailoverReporter interface {
	ReportProxySuccess(proxyID string)
	ReportProxyFailure(ctx context.Context, accountID string, failedProxyID string, reason string) *models.ProxyFailoverEvent
}

func (e *Engine) reportProxySuccess(proxyID string) {
	if strings.TrimSpace(proxyID) == "" || e.pool == nil {
		return
	}
	if rep, ok := e.pool.(proxyFailoverReporter); ok && rep != nil {
		rep.ReportProxySuccess(proxyID)
	}
}

func (e *Engine) reportProxyFailure(ctx context.Context, acc *models.Account, reason string) *models.ProxyFailoverEvent {
	if acc == nil || strings.TrimSpace(acc.ProxyID) == "" || e.pool == nil {
		return nil
	}
	if rep, ok := e.pool.(proxyFailoverReporter); ok && rep != nil {
		return rep.ReportProxyFailure(ctx, acc.ID, acc.ProxyID, reason)
	}
	return nil
}

func (e *Engine) recordGrabRateLimitHit(now time.Time) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	e.grabMu.Lock()
	if !e.rateLimitUntil.IsZero() && now.Before(e.rateLimitUntil) {
		e.rateLimitHits++
	} else {
		e.rateLimitHits = 1
	}
	e.rateLimitUntil = now.Add(10 * time.Minute)
	e.grabMu.Unlock()
}

func (e *Engine) isRateLimitThrottled(now time.Time) bool {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	e.grabMu.Lock()
	throttled := !e.rateLimitUntil.IsZero() && now.Before(e.rateLimitUntil)
	e.grabMu.Unlock()
	return throttled
}

func (e *Engine) effectiveStockoutCooldown(now time.Time) time.Duration {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	e.grabMu.Lock()
	hits := 0
	if !e.rateLimitUntil.IsZero() && now.Before(e.rateLimitUntil) {
		hits = e.rateLimitHits
	}
	e.grabMu.Unlock()
	switch {
	case hits >= 2:
		return 45 * time.Second
	case hits == 1:
		return 30 * time.Second
	default:
		return 12 * time.Second
	}
}

const stockoutStreakDecayWindow = 5 * time.Minute

func stockoutEgressKey(acc *models.Account, tier models.AcceleratorType) string {
	egress := "direct"
	if acc != nil {
		if pid := strings.TrimSpace(acc.ProxyID); pid != "" {
			egress = "proxy:" + pid
		}
	}
	return egress + "|" + string(tier)
}

// recordAndComputeStockoutCooldown tracks HTTP 503 / capacity-timeout failures per (egress, GPU tier)
// over a true sliding 5-minute timestamp window so bursty stockouts moderate gently without EVER
// permanently ratcheting up to 75s+ during long queues:
//   - 1..9  hits in last 5m -> 12s (fast catch of brief GPU openings, matching v1.3.0)
//   - 10..24 hits in last 5m -> 20s
//   - >= 25 hits in last 5m -> 30s (bounded; genuine HTTP 429 still enforces 30s/45s via effectiveStockoutCooldown)
//
// Resets immediately on any successful VM assignment for that (egress, tier) or as timestamps age past 5m.
func (e *Engine) recordAndComputeStockoutCooldown(acc *models.Account, tier models.AcceleratorType, now time.Time) time.Duration {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-stockoutStreakDecayWindow)
	key := stockoutEgressKey(acc, tier)
	e.grabMu.Lock()
	if e.stockoutStreaks == nil {
		e.stockoutStreaks = make(map[string]stockoutStreakEntry)
	}
	entry := e.stockoutStreaks[key]
	kept := entry.hits[:0]
	for _, ts := range entry.hits {
		if ts.After(cutoff) && !ts.After(now) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	// Cap slice length so sustained traffic never grows memory unboundedly.
	if len(kept) > 64 {
		kept = append([]time.Time(nil), kept[len(kept)-64:]...)
	}
	entry.hits = kept
	recentCount := len(kept)
	e.stockoutStreaks[key] = entry
	if len(e.stockoutStreaks) > 64 {
		for k, v := range e.stockoutStreaks {
			if len(v.hits) == 0 || !v.hits[len(v.hits)-1].After(cutoff) {
				delete(e.stockoutStreaks, k)
			}
		}
	}
	e.grabMu.Unlock()

	streakCool := 12 * time.Second
	switch {
	case recentCount >= 25:
		streakCool = 30 * time.Second
	case recentCount >= 10:
		streakCool = 20 * time.Second
	}
	baseCool := e.effectiveStockoutCooldown(now)
	if streakCool > baseCool {
		return streakCool
	}
	return baseCool
}

func (e *Engine) resetStockoutStreak(acc *models.Account, tier models.AcceleratorType) {
	key := stockoutEgressKey(acc, tier)
	e.grabMu.Lock()
	if e.stockoutStreaks != nil {
		delete(e.stockoutStreaks, key)
	}
	if acc != nil && acc.ID != "" {
		accTierKey := acc.ID + "|" + string(tier)
		if e.oauthFast503Streaks != nil {
			delete(e.oauthFast503Streaks, accTierKey)
		}
		if e.oauthSlow503Streaks != nil {
			delete(e.oauthSlow503Streaks, accTierKey)
		}
	}
	e.grabMu.Unlock()
}

const (
	oauthHighTierMaxPerHour     = 12  // balanced anti-ban cap for legacy /tun/m/assign
	oauthHighTierMaxPerDay      = 60  // balanced anti-ban cap for legacy /tun/m/assign
	publicAPIHighTierMaxPerHour = 30  // polite cap for official v2 Public API (each LRO ~45s)
	publicAPIHighTierMaxPerDay  = 240 // polite cap for official v2 Public API
	oauthFast503Threshold       = 5 * time.Second
	highTierPostReleaseCool     = 15 * time.Minute
)

func isPublicAPIAccount(acc *models.Account) bool {
	return acc != nil && acc.PublicAPISupported
}

func (e *Engine) isVerifiedPublicAPIAccount(acc *models.Account, now time.Time) bool {
	if acc == nil {
		return false
	}
	if acc.PublicAPISupported {
		return true
	}
	if e != nil {
		if sup, known := e.getCachedPublicAPICap(acc.ID, effectiveQuotaProject(acc), now); known && sup {
			return true
		}
	}
	return false
}

func (e *Engine) strictOAuthSafetyEnabled() bool {
	if e == nil {
		return false
	}
	if e.opts.ForceStrictOAuthSafety {
		return true
	}
	if e.opts.DemoMode || e.opts.DisableBackgroundLoops {
		return false
	}
	raw := strings.TrimSpace(e.opts.TunnelBaseURL)
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil {
		return true
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	return host != "127.0.0.1" && host != "localhost" && host != "::1"
}

// computeOAuth503Cooldown protects production Google Colab accounts against Google's
// anti-abuse denylist (`outcome: 5`) triggered by short-interval (12-30s) `/tun/m/assign` retries:
//   - Fast 503 (<5s on `/tun/m/assign`): 30m cooldown on hit #1, 6h on hit #2+.
//   - Slow 503 (~30s HTML timeout / v2 FAILED_PRECONDITION / capacity timeout) on high-tier GPUs:
//     escalates 3m -> 6m -> 12m -> 20m (with positive-only jitter), while still allowing pure OAuth
//     accounts to stay active in background queues and catch off-peak openings safely.
func (e *Engine) computeOAuth503Cooldown(acc *models.Account, tier models.AcceleratorType, stErr *httpStatusError, now time.Time) time.Duration {
	if !e.strictOAuthSafetyEnabled() || !isHighTierGPUAccelerator(tier) || acc == nil || acc.ID == "" {
		return e.recordAndComputeStockoutCooldown(acc, tier, now)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	accTierKey := acc.ID + "|" + string(tier)
	isFast := stErr != nil && stErr.StatusCode == http.StatusServiceUnavailable &&
		stErr.Elapsed > 0 && stErr.Elapsed < oauthFast503Threshold && !stErr.FromPublicAPI

	e.grabMu.Lock()
	if isFast {
		if e.oauthFast503Streaks == nil {
			e.oauthFast503Streaks = make(map[string]int)
		}
		e.oauthFast503Streaks[accTierKey]++
		hits := e.oauthFast503Streaks[accTierKey]
		e.grabMu.Unlock()
		if hits >= 2 {
			return 6 * time.Hour
		}
		return 30 * time.Minute
	}

	if e.oauthSlow503Streaks == nil {
		e.oauthSlow503Streaks = make(map[string]int)
	}
	e.oauthSlow503Streaks[accTierKey]++
	slowHits := e.oauthSlow503Streaks[accTierKey]
	if e.oauthFast503Streaks != nil {
		delete(e.oauthFast503Streaks, accTierKey)
	}
	e.grabMu.Unlock()

	var base time.Duration
	isV2Public := (stErr != nil && stErr.FromPublicAPI) || (stErr == nil && e.isVerifiedPublicAPIAccount(acc, now))
	if isV2Public {
		// Official VS Code v2 Public API (`colaboratory.googleapis.com` + per-account GCP quota
		// project): each `waitOperation` already takes ~45s server-side, so polite 45s -> 90s ->
		// 2m -> 3m backoff avoids starving idle Ultra accounts while staying well within quotas.
		switch {
		case slowHits >= 4:
			base = 3 * time.Minute
		case slowHits == 3:
			base = 2 * time.Minute
		case slowHits == 2:
			base = 90 * time.Second
		default:
			base = 45 * time.Second
		}
	} else {
		switch {
		case slowHits >= 4:
			base = 12 * time.Minute
		case slowHits == 3:
			base = 8 * time.Minute
		case slowHits == 2:
			base = 4 * time.Minute
		default:
			base = 2 * time.Minute
		}
	}
	// Positive-only deterministic jitter (+0..20%) so multi-account probes never synchronize.
	jitterFrac := float64((now.UnixNano()>>4)%21) / 100.0
	return base + time.Duration(float64(base)*jitterFrac)
}

// checkAndRecordOAuthHighTierBudget enforces a rolling per-account hourly and daily cap on
// legacy `/tun/m/assign` high-tier probes (6/h, 24/d). Official VS Code v2 Public API accounts
// use checkAndRecordOAuthHighTierBudgetForAccount with a calibrated v2 cap (30/h, 240/d).
func (e *Engine) checkAndRecordOAuthHighTierBudget(accountID string, tier models.AcceleratorType, now time.Time) error {
	return e.checkAndRecordOAuthHighTierBudgetForAccount(&models.Account{ID: accountID}, tier, now)
}

func (e *Engine) checkAndRecordOAuthHighTierBudgetForAccount(acc *models.Account, tier models.AcceleratorType, now time.Time) error {
	if !e.strictOAuthSafetyEnabled() || !isHighTierGPUAccelerator(tier) || acc == nil || strings.TrimSpace(acc.ID) == "" {
		return nil
	}
	accountID := acc.ID
	maxPerHour := oauthHighTierMaxPerHour
	maxPerDay := oauthHighTierMaxPerDay
	label := "OAuth"
	if e.isVerifiedPublicAPIAccount(acc, now) {
		maxPerHour = publicAPIHighTierMaxPerHour
		maxPerDay = publicAPIHighTierMaxPerDay
		label = "v2 Public API"
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	dayCutoff := now.Add(-24 * time.Hour)
	hourCutoff := now.Add(-1 * time.Hour)

	e.grabMu.Lock()
	defer e.grabMu.Unlock()
	if e.oauthHighTierProbes == nil {
		e.oauthHighTierProbes = make(map[string][]time.Time)
	}
	prev := e.oauthHighTierProbes[accountID]
	kept := prev[:0]
	hourCount := 0
	var oldestInHour time.Time
	var oldestInDay time.Time
	for _, ts := range prev {
		if ts.After(dayCutoff) && !ts.After(now) {
			kept = append(kept, ts)
			if oldestInDay.IsZero() || ts.Before(oldestInDay) {
				oldestInDay = ts
			}
			if ts.After(hourCutoff) {
				hourCount++
				if oldestInHour.IsZero() || ts.Before(oldestInHour) {
					oldestInHour = ts
				}
			}
		}
	}
	if len(kept) >= maxPerDay {
		wait := oldestInDay.Add(24 * time.Hour).Sub(now)
		if wait < 15*time.Minute {
			wait = 15 * time.Minute
		}
		e.oauthHighTierProbes[accountID] = kept
		return &oauthProbeBudgetExceededError{
			AccountID: accountID,
			Tier:      tier,
			WaitFor:   wait,
			Reason:    fmt.Sprintf("%s high-tier daily safety cap (%d/24h) reached; pausing %s", label, maxPerDay, wait.Round(time.Minute)),
		}
	}
	if hourCount >= maxPerHour {
		wait := oldestInHour.Add(1 * time.Hour).Sub(now)
		if wait < 5*time.Minute {
			wait = 5 * time.Minute
		}
		e.oauthHighTierProbes[accountID] = kept
		return &oauthProbeBudgetExceededError{
			AccountID: accountID,
			Tier:      tier,
			WaitFor:   wait,
			Reason:    fmt.Sprintf("%s high-tier hourly safety cap (%d/h) reached; pausing %s", label, maxPerHour, wait.Round(time.Second)),
		}
	}
	kept = append(kept, now)
	e.oauthHighTierProbes[accountID] = kept
	return nil
}

const (
	assignNBHReuseTTL     = 4 * time.Minute
	assignNBHMaxReuseUses = 4
)

// slow503ReconcileThreshold distinguishes fast explicit HTTP 503 stockout rejections (which skip
// an extra reconciliation GET to save RTT) from slow ~30s Google GFE gateway-timeout 503s (where
// the backend may have committed the VM right at the boundary and a same-nbh GET can reclaim it).
var slow503ReconcileThreshold = 10 * time.Second

func assignNBHCacheKey(accountID string, tier models.AcceleratorType, highMem bool) string {
	return strings.TrimSpace(accountID) + "|" + string(tier) + "|" + models.ResolveAssignShapeParam(tier, highMem)
}

// acquireAssignNBH reuses the same notebook hash across consecutive 503 retries on the same
// (account, tier, shape) within a short window (up to 4m / 4 attempts), mirroring Colab Web UI
// and google-colab-cli so a backend VM committed right after Google's ~30s GFE 503 cutoff is
// reclaimed on the next Step 1 GET instead of being abandoned or leaking a 412 slot.
func (e *Engine) acquireAssignNBH(accountID string, tier models.AcceleratorType, highMem bool, now time.Time) string {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	key := assignNBHCacheKey(accountID, tier, highMem)
	e.grabMu.Lock()
	defer e.grabMu.Unlock()
	if e.pendingAssignNBH == nil {
		e.pendingAssignNBH = make(map[string]pendingAssignNBHEntry)
	}
	if entry, ok := e.pendingAssignNBH[key]; ok && entry.nbh != "" &&
		now.Sub(entry.created) <= assignNBHReuseTTL &&
		entry.uses < assignNBHMaxReuseUses {
		entry.uses++
		entry.lastUsed = now
		e.pendingAssignNBH[key] = entry
		return entry.nbh
	}
	nbh := models.NewNotebookHash()
	e.pendingAssignNBH[key] = pendingAssignNBHEntry{
		nbh:      nbh,
		uses:     1,
		created:  now,
		lastUsed: now,
	}
	if len(e.pendingAssignNBH) > 128 {
		for k, v := range e.pendingAssignNBH {
			if now.Sub(v.created) > assignNBHReuseTTL {
				delete(e.pendingAssignNBH, k)
			}
		}
	}
	return nbh
}

func (e *Engine) clearAssignNBH(accountID string, tier models.AcceleratorType, highMem bool) {
	key := assignNBHCacheKey(accountID, tier, highMem)
	e.grabMu.Lock()
	if e.pendingAssignNBH != nil {
		delete(e.pendingAssignNBH, key)
	}
	e.grabMu.Unlock()
}

func (e *Engine) recordPendingUnassign(accountID, endpoint string) {
	e.recordPendingUnassignWithMeta(accountID, endpoint, "", "")
}

func (e *Engine) recordPendingUnassignWithMeta(accountID, endpoint, runtimeName string, backend models.BackendAPIType) {
	accID := strings.TrimSpace(accountID)
	ep := strings.TrimSpace(endpoint)
	rtName := strings.TrimSpace(runtimeName)
	if ep == "" && rtName != "" {
		ep = strings.TrimPrefix(rtName, "runtimes/")
	}
	if accID == "" || ep == "" {
		return
	}
	e.markEndpointInFlight(accID, ep)
	key := accID + "|" + ep
	e.inFlightMu.Lock()
	if e.pendingUnassign == nil {
		e.pendingUnassign = make(map[string]pendingUnassignEntry)
	}
	if existing, exists := e.pendingUnassign[key]; !exists {
		e.pendingUnassign[key] = pendingUnassignEntry{
			accountID:   accID,
			endpoint:    ep,
			runtimeName: rtName,
			backend:     backend,
			addedAt:     time.Now().UTC(),
		}
	} else {
		if existing.runtimeName == "" && rtName != "" {
			existing.runtimeName = rtName
		}
		if existing.backend == "" && backend != "" {
			existing.backend = backend
		}
		e.pendingUnassign[key] = existing
	}
	e.inFlightMu.Unlock()
}

// sweepPendingUnassignEndpoints retries remote teardown (v2 DELETE /v1beta/runtimes/{id} or
// legacy /tun/m/unassign) for any endpoints whose initial rollback or timed-out grab boundary
// cleanup failed transiently, preventing immortal orphan VMs.
func (e *Engine) sweepPendingUnassignEndpoints(ctx context.Context) {
	e.inFlightMu.Lock()
	if len(e.pendingUnassign) == 0 {
		e.inFlightMu.Unlock()
		return
	}
	items := make([]pendingUnassignEntry, 0, len(e.pendingUnassign))
	for _, it := range e.pendingUnassign {
		items = append(items, it)
	}
	e.inFlightMu.Unlock()

	for _, it := range items {
		if ctx.Err() != nil {
			return
		}
		key := it.accountID + "|" + it.endpoint
		// Never unassign an endpoint if a committed live managed session now owns it.
		if e.st != nil {
			if sessions, lErr := e.st.ListSessions(ctx); lErr == nil {
				owned := false
				for _, s := range sessions {
					if s != nil && s.AccountID == it.accountID &&
						(s.Endpoint == it.endpoint || (it.runtimeName != "" && s.RuntimeName == it.runtimeName)) &&
						!s.AdoptedExternal && s.Status != models.SessionStopped && s.Status != models.SessionLost {
						owned = true
						break
					}
				}
				if owned {
					e.inFlightMu.Lock()
					delete(e.pendingUnassign, key)
					e.inFlightMu.Unlock()
					e.clearEndpointInFlight(it.accountID, it.endpoint)
					continue
				}
			}
		}
		acc := e.lookupAccountBestEffort(ctx, it.accountID)
		if acc == nil {
			acc = &models.Account{ID: it.accountID}
		}
		uCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		tok, proxyURL, tErr := e.acquireCredentialsForTeardown(uCtx, acc)
		if tErr == nil && tok != "" {
			if hc, _, cErr := e.buildClientAndDialer(proxyURL); cErr == nil && hc != nil {
				if uErr := e.unassignProvisionedEndpointWithMeta(uCtx, acc, it.endpoint, it.runtimeName, it.backend, hc, tok); uErr == nil {
					cancel()
					e.inFlightMu.Lock()
					delete(e.pendingUnassign, key)
					e.inFlightMu.Unlock()
					e.clearEndpointInFlight(it.accountID, it.endpoint)
					continue
				}
			}
		}
		cancel()
		e.inFlightMu.Lock()
		if cur, ok := e.pendingUnassign[key]; ok {
			cur.attempts++
			if cur.attempts >= 30 || time.Since(cur.addedAt) > 2*time.Hour {
				delete(e.pendingUnassign, key)
				e.inFlightMu.Unlock()
				e.clearEndpointInFlight(it.accountID, it.endpoint)
				continue
			}
			e.pendingUnassign[key] = cur
		}
		e.inFlightMu.Unlock()
	}
}

func (e *Engine) snapshotAccountKnownRuntimes(ctx context.Context, accountID string) (knownEndpoints map[string]bool, knownProxyURLs map[string]bool, ok bool) {
	knownEndpoints = make(map[string]bool)
	knownProxyURLs = make(map[string]bool)
	accID := strings.TrimSpace(accountID)
	if e == nil || accID == "" {
		return knownEndpoints, knownProxyURLs, false
	}
	if e.st != nil {
		sessions, err := e.st.ListSessions(ctx)
		if err != nil {
			// Returning an empty set on DB error would make findOrphanMatchingAssignment treat
			// every active GPU session on this account as an orphan and hijack it!
			return nil, nil, false
		}
		for _, s := range sessions {
			if s == nil || s.AccountID != accID || s.Status == models.SessionStopped || s.Status == models.SessionLost {
				continue
			}
			if ep := strings.TrimSpace(s.Endpoint); ep != "" {
				knownEndpoints[ep] = true
			}
			if rt := strings.TrimSpace(s.RuntimeName); rt != "" {
				knownEndpoints[rt] = true
				knownEndpoints[strings.TrimPrefix(rt, "runtimes/")] = true
			}
			if pu := normalizeRuntimeProxyURL(s.ProxyURL); pu != "" {
				knownProxyURLs[pu] = true
			}
		}
	}
	e.inFlightMu.Lock()
	for ep := range e.inFlightEps[accID] {
		if trimmed := strings.TrimSpace(ep); trimmed != "" {
			knownEndpoints[trimmed] = true
			knownEndpoints[strings.TrimPrefix(trimmed, "runtimes/")] = true
		}
	}
	e.inFlightMu.Unlock()
	return knownEndpoints, knownProxyURLs, true
}

func (e *Engine) snapshotAccountKnownEndpoints(ctx context.Context, accountID string) map[string]bool {
	eps, _, ok := e.snapshotAccountKnownRuntimes(ctx, accountID)
	if !ok {
		return make(map[string]bool)
	}
	return eps
}

// findOrphanMatchingAssignment mirrors google-colab-cli PR #386's orphan-VM guard: after an
// ambiguous POST timeout or 502/503/504, inspect active remote assignments (via v2 /v1beta/runtimes
// or /tun/m/assignments) and immediately reclaim any brand-new matching runtime instead of leaking
// an orphan VM or issuing a duplicate POST.
func (e *Engine) findOrphanMatchingAssignment(
	ctx context.Context,
	acc *models.Account,
	tier models.AcceleratorType,
	highMem bool,
	minVRAMGB int,
	knownEndpoints map[string]bool,
	knownProxyURLs map[string]bool,
	knownOK bool,
	hc *http.Client,
	accessToken string,
) *assignResponseWire {
	if e == nil || acc == nil || !knownOK || hc == nil || strings.TrimSpace(accessToken) == "" {
		return nil
	}
	var list []parsedRemoteAssignment
	var err error
	if sup, known := e.getCachedPublicAPICap(acc.ID, effectiveQuotaProject(acc), time.Now().UTC()); known && sup {
		list, err = e.listRuntimesViaPublicAPI(ctx, acc, hc, accessToken)
	}
	if err != nil || len(list) == 0 {
		if tunList, tErr := e.fetchAccountAssignments(ctx, hc, accessToken); tErr == nil {
			list = tunList
		}
	}
	for _, item := range list {
		ep := strings.TrimSpace(item.Endpoint)
		rtShort := strings.TrimPrefix(strings.TrimSpace(item.RuntimeName), "runtimes/")
		normProxy := normalizeRuntimeProxyURL(item.ProxyURL)
		if ep == "" || item.ProxyURL == "" || item.ProxyToken == "" {
			continue
		}
		if knownEndpoints[ep] || (rtShort != "" && knownEndpoints[rtShort]) || (normProxy != "" && knownProxyURLs[normProxy]) {
			continue
		}
		if item.Accelerator != tier {
			continue
		}
		if tier == models.AcceleratorA100 && minVRAMGB > 40 && item.Shape != models.ShapeHighRAM {
			continue
		}
		expSec := item.TokenTTLSecs
		if expSec <= 0 {
			expSec = 3600
		}
		wireShape := 0
		if item.Shape == models.ShapeHighRAM {
			wireShape = 1
		}
		return &assignResponseWire{
			Accelerator:  string(item.Accelerator),
			Endpoint:     ep,
			RuntimeName:  strings.TrimSpace(item.RuntimeName),
			MachineShape: wireShape,
			RuntimeProxyInfo: &runtimeProxyInfoWire{
				Token:                 item.ProxyToken,
				TokenExpiresInSeconds: expSec,
				URL:                   item.ProxyURL,
			},
			Channel: "oauth-orphan-reclaim",
		}
	}
	return nil
}

func (e *Engine) reconcileTimedOutGrabAsync(accountID string, tier models.AcceleratorType, assignURL, accessToken string, hc *http.Client, knownEndpoints map[string]bool, knownProxyURLs map[string]bool, knownOK bool) {
	e.bgMu.Lock()
	if e.bgClosed || e.bgCtx == nil || e.bgCtx.Err() != nil {
		e.bgMu.Unlock()
		return
	}
	baseCtx := e.bgCtx
	e.bgWg.Add(1)
	e.bgMu.Unlock()

	go func() {
		defer e.bgWg.Done()
		checkDelays := []time.Duration{0}
		if e.strictOAuthSafetyEnabled() && isScarceWarmPoolGPU(tier) && !e.opts.DisableBackgroundLoops {
			// Multi-point delayed orphan reconciliation (T+0s, T+15s, T+45s) so VMs allocated right
			// after GFE's ~30s cutoff are adopted into the queue/warm pool instead of leaked.
			checkDelays = []time.Duration{0, 15 * time.Second, 30 * time.Second}
		}
		acc := e.lookupAccountBestEffort(baseCtx, accountID)
		for _, delay := range checkDelays {
			if delay > 0 {
				select {
				case <-baseCtx.Done():
					return
				case <-time.After(delay):
				}
			}
			recCtx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
			var ep string
			if recon, rErr := e.doColabAssignStep(recCtx, hc, http.MethodGet, assignURL, accessToken, ""); rErr == nil && recon != nil {
				ep = strings.TrimSpace(recon.Endpoint)
			}
			if ep == "" && acc != nil {
				if orphan := e.findOrphanMatchingAssignment(recCtx, acc, tier, false, 0, knownEndpoints, knownProxyURLs, knownOK, hc, accessToken); orphan != nil {
					ep = strings.TrimSpace(orphan.Endpoint)
				}
			}
			cancel()
			if ep == "" {
				continue
			}
			if isScarceWarmPoolGPU(tier) && !e.opts.DisableBackgroundLoops {
				if e.hasCompatibleActiveGrabTicketForSessionWithOptions(&models.RuntimeSession{
					AccountID:   accountID,
					Accelerator: tier,
					Endpoint:    ep,
				}, acc, true) {
					// A scarce GPU committed right past the probe deadline while tickets are still waiting:
					// adopt it immediately via sync instead of destroying a hard-won card!
					e.TriggerSyncAsync()
					return
				}
			}
			unCtx, unCancel := context.WithTimeout(baseCtx, 12*time.Second)
			uErr := e.unassignProvisionedEndpoint(unCtx, acc, ep, hc, accessToken)
			unCancel()
			if uErr != nil {
				e.recordPendingUnassign(accountID, ep)
			}
			return
		}
	}()
}

func remainingFallbackTiersAfter(cur models.AcceleratorType, chain []models.AcceleratorType) []models.AcceleratorType {
	for i, t := range chain {
		if t == cur && i+1 < len(chain) {
			return append([]models.AcceleratorType(nil), chain[i+1:]...)
		}
	}
	return nil
}

func isSlowCapacityProbeFailure(err error, dur time.Duration) bool {
	if err == nil {
		return false
	}
	if be, ok := asBrowserBridgeError(err); ok {
		switch be.Code {
		case browserbridge.CodeNoBackends, browserbridge.CodeTimeout:
			return true
		default:
			return false
		}
	}
	var capTimeoutErr *assignCapacityTimeoutError
	if errors.As(err, &capTimeoutErr) {
		return true
	}
	var stErr *httpStatusError
	if errors.As(err, &stErr) {
		if stErr.StatusCode == http.StatusServiceUnavailable {
			return true
		}
		// Fast deterministic rejections (400/401/403/412/429) should immediately skip to the next account.
		if stErr.StatusCode < 500 {
			return false
		}
	}
	return dur >= 5*time.Second
}

func asBrowserBridgeError(err error) (*browserbridge.Error, bool) {
	var be *browserbridge.Error
	if errors.As(err, &be) && be != nil {
		return be, true
	}
	return nil, false
}

func isAuthFailureErr(err error) bool {
	if err == nil {
		return false
	}
	var stErr *httpStatusError
	if errors.As(err, &stErr) && (stErr.StatusCode == http.StatusUnauthorized || stErr.StatusCode == http.StatusForbidden) {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, pat := range []string{
		"invalid_grant",
		"no refresh token",
		"re-authentication required",
		"auth_expired",
		"revoked",
		"decrypt refresh token",
		"token refresh http 400",
		"token refresh http 401",
		"token refresh http 403",
		"assignments http 401",
		"assignments http 403",
	} {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

func isProxyOrNetworkFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	lower := strings.ToLower(err.Error())
	if strings.HasSuffix(strings.TrimSpace(lower), ": eof") {
		return true
	}
	for _, pat := range []string{
		"invalid proxy url",
		"socks5",
		"unsupported proxy scheme",
		"proxyconnect",
		"tls:",
		"handshake",
		"connection refused",
		"connection reset",
		"no such host",
		"i/o timeout",
		"unexpected eof",
	} {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

func appendUniqueStr(list []string, item string) []string {
	trimmed := strings.TrimSpace(item)
	if trimmed == "" {
		return list
	}
	for _, existing := range list {
		if existing == trimmed {
			return list
		}
	}
	return append(list, trimmed)
}

func (e *Engine) countEnabledAccounts(ctx context.Context) int {
	var accs []*models.Account
	if e.pool != nil {
		accs, _ = e.pool.ListAccounts(ctx)
	} else if e.st != nil {
		accs, _ = e.st.ListAccounts(ctx)
	}
	count := 0
	for _, a := range accs {
		if a != nil && a.Enabled {
			count++
		}
	}
	return count
}

func (e *Engine) acquireCandidateSlot(
	ctx context.Context,
	req models.SessionAllocRequest,
) (*models.Account, models.AcceleratorType, func(), error) {
	if e.rtr != nil {
		if acq, ok := e.rtr.(accountSlotAcquirer); ok {
			acc, tier, rawRelease, err := acq.AcquireAccountSlot(ctx, req)
			if rawRelease == nil {
				return acc, tier, func() {}, err
			}
			var once sync.Once
			return acc, tier, func() { once.Do(rawRelease) }, err
		}
		acc, tier, err := e.rtr.SelectAccountAndTier(ctx, req)
		return acc, tier, func() {}, err
	}
	acc, tier, err := e.selectCandidate(ctx, req)
	return acc, tier, func() {}, err
}

func (e *Engine) selectCandidate(ctx context.Context, req models.SessionAllocRequest) (*models.Account, models.AcceleratorType, error) {
	if e.rtr != nil {
		return e.rtr.SelectAccountAndTier(ctx, req)
	}
	excluded := make(map[string]bool, len(req.ExcludedAccountIDs))
	for _, id := range req.ExcludedAccountIDs {
		excluded[strings.TrimSpace(id)] = true
	}
	excludedPairs := make(map[string]bool, len(req.ExcludedAccountTiers))
	for _, p := range req.ExcludedAccountTiers {
		excludedPairs[strings.TrimSpace(p)] = true
	}
	matchAccount := func(accs []*models.Account) (*models.Account, bool) {
		wantProv := models.ProviderType("")
		if strings.TrimSpace(string(req.Provider)) != "" {
			wantProv = models.NormalizeProviderType(string(req.Provider))
		}
		sel := strings.TrimSpace(req.AccountSelector)
		matchesSelector := func(a *models.Account) bool {
			if sel == "" {
				return true
			}
			lowSel := strings.ToLower(sel)
			if strings.HasPrefix(lowSel, "id:") {
				return a.ID == strings.TrimSpace(sel[3:])
			}
			if strings.HasPrefix(lowSel, "tag:") {
				wantTag := strings.TrimSpace(sel[4:])
				for _, t := range a.Tags {
					if strings.EqualFold(strings.TrimSpace(t), wantTag) {
						return true
					}
				}
				return false
			}
			return a.ID == sel || strings.EqualFold(a.Email, sel) || strings.EqualFold(a.Alias, sel)
		}
		eligible := func(a *models.Account) bool {
			if a == nil || !a.Enabled || !a.Health.IsSchedulable() {
				return false
			}
			if excluded[a.ID] || excludedPairs[a.ID+":"+string(req.Accelerator)] {
				return false
			}
			if !matchesSelector(a) {
				return false
			}
			if wantProv != "" && a.EffectiveProvider() != wantProv {
				return false
			}
			return true
		}
		// Prefer Colab first unless caller explicitly requested a provider, pinned an account, or fell back.
		if wantProv == "" && sel == "" {
			for _, a := range accs {
				if eligible(a) && a.EffectiveProvider() == models.ProviderColab {
					return a, true
				}
			}
			if req.AllowExternalFallback {
				for _, p := range []models.ProviderType{models.ProviderSSH} {
					for _, a := range accs {
						if eligible(a) && a.EffectiveProvider() == p {
							return a, true
						}
					}
				}
			}
			return nil, false
		}
		for _, a := range accs {
			if eligible(a) {
				return a, true
			}
		}
		return nil, false
	}

	if e.pool != nil {
		accs, err := e.pool.ListAccounts(ctx)
		if err != nil {
			return nil, "", err
		}
		if a, ok := matchAccount(accs); ok {
			return a, req.Accelerator, nil
		}
	}
	if e.st != nil {
		accs, err := e.st.ListAccounts(ctx)
		if err != nil {
			return nil, "", err
		}
		if a, ok := matchAccount(accs); ok {
			return a, req.Accelerator, nil
		}
	}
	if e.opts.DemoMode {
		return &models.Account{
			ID:               "acc_demo_default",
			Email:            "demo-ultra@colabhive.dev",
			SubscriptionTier: models.TierAIUltra,
			Health:           models.HealthHealthy,
			Enabled:          true,
			PaidCUBalance:    500.0,
			SchedulableCU:    500.0,
			Tags:             []string{"demo"},
		}, req.Accelerator, nil
	}
	return nil, "", errors.New("no accounts available in pool")
}

func effectiveGrabStepTimeouts(fromGrabQueue bool, hasProxy bool, baseAssignTimeout, baseGrabTimeout time.Duration) (step1Timeout, postTimeout time.Duration) {
	step1Timeout = 20 * time.Second
	if fromGrabQueue {
		if hasProxy {
			step1Timeout = 15 * time.Second
		} else {
			step1Timeout = 8 * time.Second
		}
	}
	postTimeout = baseAssignTimeout
	if postTimeout <= 0 {
		postTimeout = 90 * time.Second
	}
	if fromGrabQueue {
		grabTimeout := baseGrabTimeout
		if grabTimeout <= 0 {
			grabTimeout = 45 * time.Second
		}
		if hasProxy && grabTimeout >= 5*time.Second && grabTimeout < 50*time.Second {
			// High-RTT overseas SOCKS5/HTTP proxies add 2-5s round-trip overhead; give real GPU
			// commits enough headroom so winning G4/A100 allocations aren't cut off and unassigned.
			grabTimeout += 5 * time.Second
			if grabTimeout > 50*time.Second {
				grabTimeout = 50 * time.Second
			}
		}
		if grabTimeout < postTimeout {
			postTimeout = grabTimeout
		}
	}
	return step1Timeout, postTimeout
}

func (e *Engine) provisionOnAccount(
	ctx context.Context,
	acc *models.Account,
	tier models.AcceleratorType,
	requestedTier models.AcceleratorType,
	sessName string,
	req models.SessionAllocRequest,
	fastFallbackProbe bool,
) (*models.RuntimeSession, error) {
	now := time.Now().UTC()
	spec, ok := models.GetHardwareSpec(tier)
	if !ok {
		return nil, fmt.Errorf("unknown hardware tier %q", tier)
	}
	shape := models.EffectiveMachineShape(tier, req.HighMem)
	nbh := strings.TrimSpace(req.NotebookHash)
	if nbh == "" {
		nbh = models.NewNotebookHash()
	}
	stepStart := now

	if e.isDemoSession(acc, nil) {
		return e.provisionDemoSession(ctx, acc, tier, requestedTier, shape, spec, sessName, nbh, req)
	}

	if prov := acc.EffectiveProvider(); isExternalProvider(prov) {
		return e.provisionExternalSession(ctx, acc, prov, tier, requestedTier, shape, spec, sessName, req)
	}

	if err := e.beginAccountProvision(acc.ID); err != nil {
		return nil, err
	}
	defer e.endAccountProvision(acc.ID)

	var (
		accessToken string
		proxyURL    string
		httpClient  *http.Client
		wsDialer    *websocket.Dialer
		finalWire   *assignResponseWire
		err         error
	)
	if e.shouldUseBrowserAllocator(acc, tier, req) {
		browserWire, bErr := e.provisionViaBrowserAllocator(ctx, acc, tier, req, nbh)
		if bErr == nil && browserWire != nil {
			browserWire.Channel = "browser-bridge"
			finalWire = browserWire
			if browserWire.MachineShape == 1 {
				shape = models.ShapeHighRAM
			} else if tier == models.AcceleratorA100 {
				shape = models.ShapeStandard
			}
			resolvedProxyURL, pErr := e.resolveAccountProxyURL(ctx, acc)
			if pErr != nil {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				_ = e.unassignProvisionedEndpoint(cleanupCtx, acc, finalWire.Endpoint, nil, "")
				cancel()
				return nil, pErr
			}
			proxyURL = resolvedProxyURL
			hc, wd, cErr := e.buildClientAndDialer(proxyURL)
			if cErr != nil {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				_ = e.unassignProvisionedEndpoint(cleanupCtx, acc, finalWire.Endpoint, nil, "")
				cancel()
				return nil, cErr
			}
			httpClient, wsDialer = hc, wd
		} else if bErr != nil {
			if strings.Contains(strings.ToLower(bErr.Error()), "preserved for sync") && !e.opts.DisableBackgroundLoops {
				// Browser allocated a valid target GPU and preserved it; trigger immediate cloud sync
				// so ColabHive adopts the VM instead of falling back to another allocation.
				e.TriggerSyncAsync()
				return nil, bErr
			}
			if !isBrowserBridgeFallbackError(bErr) {
				return nil, bErr
			}
			// Page/login/unsupported errors fall back to the legacy OAuth channel below.
		}
	}
	if finalWire == nil {
		// Enforce safe high-tier hourly/daily probe budget BEFORE touching Google endpoints
		// (strict 6/h, 24/d for legacy /tun/m/assign; calibrated 30/h, 240/d for official v2 Public API).
		if bErr := e.checkAndRecordOAuthHighTierBudgetForAccount(acc, tier, time.Now().UTC()); bErr != nil {
			return nil, bErr
		}

		accessToken, proxyURL, err = e.acquireCredentials(ctx, acc)
		if err != nil {
			return nil, err
		}
		httpClient, wsDialer, err = e.buildClientAndDialer(proxyURL)
		if err != nil {
			return nil, err
		}

		knownEndpoints, knownProxyURLs, knownOK := e.snapshotAccountKnownRuntimes(ctx, acc.ID)

		// Official VS Code v2 Public API fast-path (`https://colaboratory.googleapis.com/v1beta/runtimes`
		// + `waitOperation` up to 200s): avoids `/tun/m/assign`'s ~30s GFE synchronous timeout whenever
		// this account's OAuth client is allowlisted for `colaboratory.googleapis.com`.
		if e.probePublicAPISupport(ctx, acc, httpClient, accessToken) {
			v2Wait := time.Duration(publicAPIMaxWaitSec) * time.Second
			if fastFallbackProbe && e.opts.FallbackAssignTimeout > 0 && e.opts.FallbackAssignTimeout < v2Wait {
				v2Wait = e.opts.FallbackAssignTimeout
				// Real Google Colab v2 G4/A100 allocations routinely take 35-55s inside waitOperation;
				// never cut production v2 waits below 65s just because auto_fallback is enabled.
				if !strings.Contains(e.opts.PublicAPIBaseURL, "127.0.0.1") && !strings.Contains(e.opts.PublicAPIBaseURL, "localhost") && v2Wait < 65*time.Second {
					v2Wait = 65 * time.Second
				}
			}
			v2Wire, v2Err := e.createRuntimeViaPublicAPI(ctx, acc, tier, spec, req.HighMem, httpClient, accessToken, v2Wait)
			if v2Err == nil && v2Wire != nil {
				v2Wire.Channel = "v2-public-api"
				finalWire = v2Wire
			} else if v2Err != nil && !errors.Is(v2Err, errPublicAPIUnsupported) {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				// Only attempt orphan reclaim on ambiguous outcomes (timeout, network error, or 5xx);
				// NEVER hijack an existing active VM on deterministic 4xx rejections (400/401/402/403/412/429)
				// or DENYLISTED responses.
				var denyErr *assignOutcomeDenylistedError
				var stErr *httpStatusError
				isDeterministic4xx := errors.As(v2Err, &denyErr) ||
					(errors.As(v2Err, &stErr) && stErr.StatusCode >= 400 && stErr.StatusCode < 500)
				if knownOK && !isDeterministic4xx {
					recCtx, cancelRec := context.WithTimeout(ctx, 8*time.Second)
					orphan := e.findOrphanMatchingAssignment(recCtx, acc, tier, req.HighMem, req.MinVRAMGB, knownEndpoints, knownProxyURLs, knownOK, httpClient, accessToken)
					cancelRec()
					if orphan != nil {
						finalWire = orphan
					} else {
						return nil, v2Err
					}
				} else {
					return nil, v2Err
				}
			}
		}

		if finalWire == nil {
			hasProxy := strings.TrimSpace(proxyURL) != ""
			step1Timeout, basePostTimeout := effectiveGrabStepTimeouts(req.FromGrabQueue, hasProxy, e.opts.AssignTimeout, e.opts.GrabAssignTimeout)

			effectiveHighMem := req.HighMem
			for shapeAttempt := 0; shapeAttempt < 2; shapeAttempt++ {
				assignURL := e.buildAssignURL(nbh, tier, spec, effectiveHighMem)
				sentHighMem := models.ResolveAssignShapeParam(tier, effectiveHighMem) == "hm"
				canDropHighMemOn400 := sentHighMem && shapeAttempt == 0 && !(tier == models.AcceleratorA100 && req.MinVRAMGB > 40)

				// Step 1: Pre-Flight XSRF GET /tun/m/assign (metadata call; fast 8s cap for direct grab probes,
				// 15s for proxied grab probes whose multi-hop SOCKS5/HTTP RTT can be 1.5-3.0s, 20s otherwise).
				step1Ctx, cancelStep1 := context.WithTimeout(ctx, step1Timeout)
				step1Wire, err := e.doColabAssignStep(step1Ctx, httpClient, http.MethodGet, assignURL, accessToken, "")
				cancelStep1()
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					var st1Err *httpStatusError
					if canDropHighMemOn400 && errors.As(err, &st1Err) && st1Err.StatusCode == http.StatusBadRequest {
						effectiveHighMem = false
						shape = models.EffectiveMachineShape(tier, false)
						continue
					}
					return nil, err
				}
				if acc.ProxyID != "" {
					e.reportProxySuccess(acc.ProxyID)
				}
				if acc.Health == models.HealthProxyError {
					nextHealth := models.HealthHealthy
					if acc.ActiveAssignments > 0 {
						nextHealth = models.HealthActiveWorking
					}
					e.markAccountHealthSafe(ctx, acc.ID, nextHealth, "", 0)
				}

				if step1Wire.Outcome == 5 {
					return nil, &assignOutcomeDenylistedError{
						StatusCode: http.StatusOK,
						Outcome:    5,
						Reason:     "DENYLISTED",
						Body:       "colab /tun/m/assign GET returned outcome=5 (DENYLISTED)",
					}
				}
				if step1Wire.Endpoint != "" && step1Wire.RuntimeProxyInfo != nil {
					// Already assigned (reconciliation hit).
					finalWire = step1Wire
					break
				}

				// Guard against Colab's silent A100 fallback when an unrecognized accelerator enum is sent.
				if step1Wire.Acc != "" && spec.WireAccelerator != "" &&
					!strings.EqualFold(step1Wire.Acc, spec.WireAccelerator) &&
					!(tier == models.AcceleratorCPU && strings.EqualFold(step1Wire.Acc, "NONE")) {
					return nil, &httpStatusError{
						StatusCode: http.StatusBadRequest,
						Body:       fmt.Sprintf("backend normalized requested %s to %s", spec.WireAccelerator, step1Wire.Acc),
					}
				}
				if step1Wire.P {
					return nil, &assignCaptchaRequiredError{
						StatusCode: http.StatusTooManyRequests,
						Body:       "colab /tun/m/assign GET required interactive reCAPTCHA verification (p=true)",
					}
				}
				if step1Wire.Token == "" {
					return nil, errors.New("colab /tun/m/assign GET omitted XSRF token")
				}

				// Step 2: Commit Allocation POST /tun/m/assign with X-Goog-Colab-Token.
				postTimeout := basePostTimeout
				if fastFallbackProbe {
					fbTimeout := e.opts.FallbackAssignTimeout
					if fbTimeout <= 0 {
						fbTimeout = 20 * time.Second
					}
					if fbTimeout < postTimeout {
						postTimeout = fbTimeout
					}
				}

				postStart := time.Now()
				postCtx, cancelPost := context.WithTimeout(ctx, postTimeout)
				step2Wire, postErr := e.doColabAssignStep(postCtx, httpClient, http.MethodPost, assignURL, accessToken, step1Wire.Token)
				postElapsed := time.Since(postStart)
				postTimedOut := errors.Is(postCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
				cancelPost()

				if postErr != nil {
					var denyErr *assignOutcomeDenylistedError
					if errors.As(postErr, &denyErr) {
						return nil, postErr
					}
					var capErr *assignCaptchaRequiredError
					if errors.As(postErr, &capErr) {
						return nil, postErr
					}
					if ctx.Err() != nil {
						// Parent context was cancelled/timed out AFTER POST /tun/m/assign was dispatched!
						// Reconcile once on the same `nbh` using a short detached context; if Google actually
						// committed an endpoint right at the cancel boundary, immediately unassign it so no
						// orphan billing VM leaks (R07).
						go func(accID, aURL, aTok string, hc *http.Client) {
							recCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
							defer cancel()
							recon, rErr := e.doColabAssignStep(recCtx, hc, http.MethodGet, aURL, aTok, "")
							if rErr == nil && recon != nil && strings.TrimSpace(recon.Endpoint) != "" {
								ep := strings.TrimSpace(recon.Endpoint)
								unCtx, unCancel := context.WithTimeout(context.Background(), 12*time.Second)
								uErr := e.unassignEndpoint(unCtx, hc, aTok, ep)
								unCancel()
								if uErr != nil {
									e.recordPendingUnassign(accID, ep)
								}
							}
						}(acc.ID, assignURL, accessToken, httpClient)
						return nil, ctx.Err()
					}
					var st2Err *httpStatusError
					if canDropHighMemOn400 && errors.As(postErr, &st2Err) && st2Err.StatusCode == http.StatusBadRequest {
						effectiveHighMem = false
						shape = models.EffectiveMachineShape(tier, false)
						continue
					}
					// On network/timeout errors or 502/503/504 gateway ambiguity, reconcile ONCE with a
					// fast GET on `nbh` plus orphan-VM check on `GET /tun/m/assignments` (PR #386).
					var stErr *httpStatusError
					hasStatus := errors.As(postErr, &stErr)
					isSlow503 := hasStatus && stErr.StatusCode == http.StatusServiceUnavailable && postElapsed >= slow503ReconcileThreshold
					isGateway5xx := hasStatus && (stErr.StatusCode == http.StatusBadGateway || stErr.StatusCode == http.StatusGatewayTimeout || isSlow503)
					if req.FromGrabQueue && postTimedOut {
						e.reconcileTimedOutGrabAsync(acc.ID, tier, assignURL, accessToken, httpClient, knownEndpoints, knownProxyURLs, knownOK)
					} else if !hasStatus || isGateway5xx {
						reconTimeout := 6 * time.Second
						if req.FromGrabQueue {
							reconTimeout = 4 * time.Second
						} else if !fastFallbackProbe {
							reconTimeout = 10 * time.Second
						}
						reconCtx, cancelRecon := context.WithTimeout(ctx, reconTimeout)
						recon, rErr := e.doColabAssignStep(reconCtx, httpClient, http.MethodGet, assignURL, accessToken, "")
						if rErr == nil && recon != nil && recon.Endpoint != "" {
							if recon.RuntimeProxyInfo != nil {
								step2Wire = recon
								postErr = nil
							} else {
								// Endpoint committed without runtimeProxyInfo: clean up so no orphan VM leaks!
								e.recordPendingUnassign(acc.ID, strings.TrimSpace(recon.Endpoint))
							}
						}
						if postErr != nil {
							// Orphan-VM guard: check GET /tun/m/assignments in case backend allocated under
							// a fresh endpoint right at the ~30s GFE 503 boundary!
							if orphan := e.findOrphanMatchingAssignment(reconCtx, acc, tier, effectiveHighMem, req.MinVRAMGB, knownEndpoints, knownProxyURLs, knownOK, httpClient, accessToken); orphan != nil {
								step2Wire = orphan
								postErr = nil
							}
						}
						cancelRecon()
					}
					if postErr != nil {
						if postTimedOut {
							return nil, &assignCapacityTimeoutError{
								Tier:    tier,
								Timeout: postTimeout,
								Err:     postErr,
							}
						}
						return nil, postErr
					}
				}
				finalWire = step2Wire
				break
			}
		}

		if finalWire == nil || finalWire.Endpoint == "" || finalWire.RuntimeProxyInfo == nil {
			if finalWire != nil && strings.TrimSpace(finalWire.Endpoint) != "" {
				ep := strings.TrimSpace(finalWire.Endpoint)
				cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				if uErr := e.unassignProvisionedEndpoint(cleanCtx, acc, ep, httpClient, accessToken); uErr != nil {
					e.recordPendingUnassign(acc.ID, ep)
				}
				cleanCancel()
			}
			return nil, errors.New("colab /tun/m/assign returned incomplete runtimeProxyInfo")
		}
	}
	return e.finishProvisionedSession(ctx, acc, tier, requestedTier, sessName, req, nbh, shape, spec, finalWire, stepStart, accessToken, proxyURL, httpClient, wsDialer)
}

func (e *Engine) finishProvisionedSession(
	ctx context.Context,
	acc *models.Account,
	tier models.AcceleratorType,
	requestedTier models.AcceleratorType,
	sessName string,
	req models.SessionAllocRequest,
	nbh string,
	shape models.MachineShape,
	spec models.HardwareSpec,
	finalWire *assignResponseWire,
	stepStart time.Time,
	accessToken, proxyURL string,
	httpClient *http.Client,
	wsDialer *websocket.Dialer,
) (*models.RuntimeSession, error) {
	now := stepStart
	e.markEndpointInFlight(acc.ID, finalWire.Endpoint)
	committed := false
	var createdSessID string
	rollbackBackend := models.BackendTunnelAPI
	if strings.TrimSpace(finalWire.RuntimeName) != "" || isPublicRuntimeEndpoint(finalWire.Endpoint) || strings.EqualFold(strings.TrimSpace(finalWire.Channel), "v2-public-api") {
		rollbackBackend = models.BackendPublicAPI
	}
	defer func() {
		if committed {
			e.clearEndpointInFlight(acc.ID, finalWire.Endpoint)
			return
		}
		if createdSessID != "" {
			e.deleteMemState(createdSessID)
			e.deleteSessionMutex(createdSessID)
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		// If rollback unassign fails transiently, enqueue in `pendingUnassign` with runtime metadata
		// so the watchdog retries the exact right teardown channel (v2 DELETE vs legacy /tun/m/unassign).
		uErr := e.unassignProvisionedEndpointWithMeta(cleanupCtx, acc, finalWire.Endpoint, finalWire.RuntimeName, rollbackBackend, httpClient, accessToken)
		if uErr == nil {
			e.clearEndpointInFlight(acc.ID, finalWire.Endpoint)
		} else {
			e.recordPendingUnassignWithMeta(acc.ID, finalWire.Endpoint, finalWire.RuntimeName, rollbackBackend)
		}
	}()

	// Strict GPU lock & silent-downgrade guard (wire level — applies across Browser Bridge,
	// v2 Public API, and legacy tunnel!): if Google silently downgraded a locked GPU (e.g., asked
	// for locked G4 and got A100/L4/T4), immediately abort so the defer rollback releases the
	// unwanted VM and GrabQueue automatically continues re-grabbing the locked target GPU!
	if rawWireAcc := strings.TrimSpace(finalWire.Accelerator); rawWireAcc != "" && !strings.EqualFold(rawWireAcc, "NONE") {
		if normAcc, nErr := models.NormalizeAccelerator(rawWireAcc); nErr == nil && normAcc != "" && normAcc != tier {
			if !isAssignedAcceleratorAcceptable(normAcc, requestedTier, req) {
				return nil, &gpuDowngradeMismatchError{
					Requested: requestedTier,
					Assigned:  normAcc,
					Channel:   finalWire.Channel,
					Detail:    fmt.Sprintf("Google 降级分配了 %s（当前锁定 %s），已自动释放并继续重抢 %s", normAcc, requestedTier, requestedTier),
				}
			}
			if actualSpec, okSpec := models.GetHardwareSpec(normAcc); okSpec {
				tier = normAcc
				spec = actualSpec
			}
		}
	}

	warmup := e.opts.PostAssignWarmup
	if warmup <= 0 && strings.Contains(strings.ToLower(e.opts.TunnelBaseURL), "colab.research.google.com") {
		// Google Colab's *.prod.r.colab.dev reverse proxy needs ~2.5s after /tun/m/assign
		// to propagate routes across Edge POPs; waiting prevents immediate WS handshake 404s.
		warmup = 2500 * time.Millisecond
	}
	if warmup > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(warmup):
		}
	}

	expSec := finalWire.RuntimeProxyInfo.TokenExpiresInSeconds
	if expSec <= 0 {
		expSec = 3600
	}
	tokExp := time.Now().UTC().Add(time.Duration(expSec) * time.Second)
	proxyBaseURL := strings.TrimRight(finalWire.RuntimeProxyInfo.URL, "/")
	proxyTok := finalWire.RuntimeProxyInfo.Token

	dataHTTPClient, dataWSDialer := httpClient, wsDialer
	dataProxyURL := e.resolveDataPlaneProxyURL(ctx, proxyURL)
	if dataProxyURL != proxyURL {
		if dh, dw, dErr := e.buildClientAndDialer(dataProxyURL); dErr == nil {
			dataHTTPClient, dataWSDialer = dh, dw
		}
	}

	// Bootstrap persistent Jupyter notebook session & kernel on the VM proxy with a bounded 30s
	// timeout so a stalled proxy/kernel startup can never pin a grab worker for 15 minutes.
	bootCtx, bootCancel := context.WithTimeout(ctx, 30*time.Second)
	kernelID, jupSessID, kErr := e.bootstrapJupyterKernel(bootCtx, dataHTTPClient, proxyBaseURL, proxyTok)
	bootCancel()
	if kErr != nil {
		return nil, &kernelBootstrapError{Endpoint: finalWire.Endpoint, Err: kErr}
	}
	// Only credit proxy health after traffic actually succeeded over the configured proxy.
	if dataProxyURL != "" && acc.ProxyID != "" {
		e.reportProxySuccess(acc.ProxyID)
		if acc.Health == models.HealthProxyError {
			nextHealth := models.HealthHealthy
			if acc.ActiveAssignments > 0 {
				nextHealth = models.HealthActiveWorking
			}
			e.markAccountHealthSafe(ctx, acc.ID, nextHealth, "", 0)
		}
	}

	burnRate := spec.DefaultBurnRateCUHr
	if e.st != nil {
		if cal, okCal, _ := e.st.GetCalibratedBurnRate(ctx, tier, shape); okCal && cal > 0 {
			burnRate = cal
		}
	}

	doneAt := time.Now().UTC()
	channel := strings.TrimSpace(finalWire.Channel)
	if channel == "" {
		channel = "oauth-tunnel"
	}
	sessBackend := models.BackendTunnelAPI
	runtimeName := ""
	if channel == "v2-public-api" || strings.HasPrefix(finalWire.Endpoint, "r-") {
		sessBackend = models.BackendPublicAPI
		runtimeName = "runtimes/" + finalWire.Endpoint
	}
	sess := &models.RuntimeSession{
		ID:                   models.NewPrefixedID("sess_"),
		Name:                 sessName,
		AccountID:            acc.ID,
		AccountEmail:         acc.Email,
		Backend:              sessBackend,
		RuntimeName:          runtimeName,
		Endpoint:             finalWire.Endpoint,
		NotebookHash:         nbh,
		ProxyURL:             proxyBaseURL,
		ProxyToken:           proxyTok,
		ProxyTokenExpiresAt:  &tokExp,
		Variant:              spec.Variant,
		RequestedAccelerator: requestedTier,
		Accelerator:          tier,
		FallbackApplied:      tier != requestedTier,
		Shape:                shape,
		Status:               models.SessionIdle,
		StatusMessage:        fmt.Sprintf("Assigned %s via %s", tier, channel),
		KernelID:             kernelID,
		JupyterSessionID:     jupSessID,
		BurnRateCUHr:         burnRate,
		ColabWebURL:          models.BuildColabWebAttachURL(finalWire.Endpoint),
		ExperimentID:         req.ExperimentID,
		ShardIndex:           req.ShardIndex,
		StickyKey:            req.StickyKey,
		APIKeyID:             req.APIKeyID,
		KeepaliveHealthy:     true,
		LastKeepaliveAt:      &doneAt,
		Timeline: []models.ExecutionStep{
			{
				ID:          "step_assign",
				Label:       fmt.Sprintf("Assign %s VM (%s)", tier, acc.Email),
				Status:      "completed",
				DurationMs:  doneAt.Sub(stepStart).Milliseconds(),
				StartedAt:   stepStart,
				CompletedAt: &doneAt,
				Detail:      fmt.Sprintf("%s (via %s)", finalWire.Endpoint, channel),
			},
		},
		Cells:     []models.NotebookCell{},
		CreatedAt: now,
		UpdatedAt: doneAt,
	}

	createdSessID = sess.ID
	mem := e.getOrCreateMemState(sess.ID, proxyTok)
	// Run idempotent /content working-directory prelude silently.
	_ = e.runSilentPrelude(ctx, dataWSDialer, acc, sess, mem)

	// Sample initial out-of-band /api/colab/resources telemetry best-effort.
	if res, rErr := e.fetchVMResources(ctx, dataHTTPClient, proxyBaseURL, proxyTok); rErr == nil && res != nil {
		sess.Resources = res
		// Hardware-verified silent-downgrade & VRAM floor guard (catches cases where wire metadata
		// omitted the real GPU model or returned A100-40GB when MinVRAMGB=80 was required).
		if len(res.GPUs) > 0 {
			g0 := res.GPUs[0]
			if hwAcc := inferAcceleratorFromGPUName(g0.Name); hwAcc != "" && hwAcc != tier {
				if isStrictGPUDowngrade(hwAcc, requestedTier) && !isAssignedAcceleratorAcceptable(hwAcc, requestedTier, req) {
					if kernelID != "" && proxyBaseURL != "" && proxyTok != "" {
						_ = e.deleteJupyterKernel(context.WithoutCancel(ctx), dataHTTPClient, proxyBaseURL, proxyTok, kernelID)
					}
					return nil, &gpuDowngradeMismatchError{
						Requested: requestedTier,
						Assigned:  hwAcc,
						Channel:   channel,
						Detail:    fmt.Sprintf("真机检测为 %s（%s，当前锁定 %s），已自动释放并继续重抢 %s", hwAcc, g0.Name, requestedTier, requestedTier),
					}
				}
				if isStrictGPUDowngrade(hwAcc, tier) {
					if actualSpec, okSpec := models.GetHardwareSpec(hwAcc); okSpec {
						sess.Accelerator = hwAcc
						sess.FallbackApplied = hwAcc != requestedTier
						sess.BurnRateCUHr = actualSpec.DefaultBurnRateCUHr
					}
				}
			}
			if req.MinVRAMGB > 0 && g0.MemoryTotalBytes > 0 {
				vramGiB := int(g0.MemoryTotalBytes / (1024 * 1024 * 1024))
				if vramGiB > 0 && vramGiB < req.MinVRAMGB-4 {
					if kernelID != "" && proxyBaseURL != "" && proxyTok != "" {
						_ = e.deleteJupyterKernel(context.WithoutCancel(ctx), dataHTTPClient, proxyBaseURL, proxyTok, kernelID)
					}
					return nil, &gpuDowngradeMismatchError{
						Requested: requestedTier,
						Assigned:  sess.Accelerator,
						Channel:   channel,
						Detail:    fmt.Sprintf("真机显存仅 %dGB（低于最低要求 %dGB），已自动释放并继续重抢", vramGiB, req.MinVRAMGB),
					}
				}
			}
		}
	}

	// Only reset stockout streak AFTER wire + hardware downgrade/VRAM checks succeed, so repeated
	// silent downgrades still escalate backoff instead of resetting the streak on every rejected VM.
	e.resetStockoutStreak(acc, tier)

	if err := e.persistNewSessionAndBind(ctx, acc, sess, req); err != nil {
		return nil, err
	}
	committed = true
	return sess, nil
}

func isBrowserBridgeTier(tier models.AcceleratorType) bool {
	switch tier {
	case models.AcceleratorG4, models.AcceleratorH100, models.AcceleratorA100:
		return true
	default:
		return false
	}
}

func (e *Engine) connectedBrowserAccountIDs(ctx context.Context) []string {
	if e == nil || e.opts.BrowserAllocator == nil {
		return nil
	}
	var accs []*models.Account
	if e.pool != nil {
		accs, _ = e.pool.ListAccounts(ctx)
	} else if e.st != nil {
		accs, _ = e.st.ListAccounts(ctx)
	}
	var ids []string
	for _, acc := range accs {
		if acc == nil || !acc.Enabled || acc.ID == "" || acc.EffectiveProvider() != models.ProviderColab {
			continue
		}
		if e.opts.BrowserAllocator.Connected(acc.ID) {
			ids = append(ids, acc.ID)
		}
	}
	return ids
}

func (e *Engine) shouldUseBrowserAllocator(acc *models.Account, tier models.AcceleratorType, req models.SessionAllocRequest) bool {
	if e == nil || e.opts.BrowserAllocator == nil || acc == nil {
		return false
	}
	if acc.EffectiveProvider() != models.ProviderColab {
		return false
	}
	if !isBrowserBridgeTier(tier) {
		return false
	}
	if req.Provider != "" && req.Provider != models.ProviderColab {
		return false
	}
	return e.opts.BrowserAllocator.Connected(acc.ID)
}

func browserTierMaxVRAMGB(tier models.AcceleratorType) int {
	switch tier {
	case models.AcceleratorG4:
		return 96
	case models.AcceleratorH100, models.AcceleratorA100:
		return 80
	default:
		if spec, ok := models.GetHardwareSpec(tier); ok {
			return spec.VRAMGB
		}
		return 0
	}
}

func (e *Engine) browserAllowedAccelerators(ctx context.Context, tier models.AcceleratorType, req models.SessionAllocRequest) []string {
	out := []string{string(tier)}
	if !req.AutoFallback {
		return out
	}
	chain := req.FallbackChain
	if len(chain) == 0 && e != nil && e.rtr != nil {
		if pol, err := e.rtr.GetPolicy(ctx); err == nil && pol != nil {
			if !pol.AutoFallbackEnabled {
				return out
			}
			if req.RequireLargeVRAM || req.MinVRAMGB >= 40 {
				chain = pol.LargeVRAMFallbackChain
			} else {
				chain = pol.FallbackChain
			}
			if (len(chain) == 0 || !containsAcceleratorRuntime(chain, tier)) && containsAcceleratorRuntime(pol.LargeVRAMFallbackChain, tier) {
				chain = pol.LargeVRAMFallbackChain
			}
		}
	}
	if len(chain) == 0 {
		chain = models.LargeVRAMFallbackChain
	}
	seen := map[models.AcceleratorType]bool{tier: true}
	for _, cand := range models.FallbackCandidatesFrom(tier, true, chain) {
		if seen[cand] || !isBrowserBridgeTier(cand) {
			continue
		}
		if req.MinVRAMGB > 0 && browserTierMaxVRAMGB(cand) < req.MinVRAMGB {
			continue
		}
		seen[cand] = true
		out = append(out, string(cand))
	}
	return out
}

// resolveAccountProxyURL returns the unmasked proxy URL for acc. SQLiteStore.hydrateAccountProxy
// intentionally scrubs acc.Proxy.URL to "" before returning Account objects, so Browser Bridge
// sessions (which skip OAuth acquireCredentials) must load the unmasked proxy record from store.
func (e *Engine) resolveAccountProxyURL(ctx context.Context, acc *models.Account) (string, error) {
	if acc == nil {
		return "", nil
	}
	proxyID := strings.TrimSpace(acc.ProxyID)
	if proxyID != "" {
		if e != nil && e.st != nil {
			p, err := e.st.GetProxy(ctx, proxyID)
			if err == nil && p != nil && strings.TrimSpace(p.URL) != "" {
				return strings.TrimSpace(p.URL), nil
			}
		}
		if acc.Proxy != nil && strings.TrimSpace(acc.Proxy.URL) != "" {
			return strings.TrimSpace(acc.Proxy.URL), nil
		}
		return "", fmt.Errorf("runtime: failed to resolve configured proxy %q for account %s", proxyID, acc.ID)
	}
	if acc.Proxy != nil {
		return strings.TrimSpace(acc.Proxy.URL), nil
	}
	return "", nil
}

func (e *Engine) provisionViaBrowserAllocator(
	ctx context.Context,
	acc *models.Account,
	tier models.AcceleratorType,
	req models.SessionAllocRequest,
	nbh string,
) (*assignResponseWire, error) {
	if e == nil || e.opts.BrowserAllocator == nil || acc == nil {
		return nil, &browserbridge.Error{Code: browserbridge.CodeNotConnected, Message: "browser allocator unavailable"}
	}
	shape := models.EffectiveMachineShape(tier, req.HighMem)
	shapeName := "standard"
	if shape == models.ShapeHighRAM {
		shapeName = "high_ram"
	}
	timeout := e.opts.BrowserAssignTimeout
	if timeout <= 0 {
		timeout = browserbridge.DefaultJobTimeout
	}
	allowed := e.browserAllowedAccelerators(ctx, tier, req)
	res, err := e.opts.BrowserAllocator.Allocate(ctx, browserbridge.GrabRequest{
		AccountID:           acc.ID,
		Accelerator:         string(tier),
		AllowedAccelerators: allowed,
		MachineShape:        shapeName,
		MinVRAMGB:           req.MinVRAMGB,
		TimeoutSec:          int(timeout / time.Second),
		NotebookHash:        nbh,
	})
	if err != nil {
		return nil, err
	}
	if res == nil || res.RuntimeProxy == nil {
		return nil, &browserbridge.Error{Code: browserbridge.CodePageError, Message: "browser allocator returned an empty result"}
	}
	actualAcc := strings.ToUpper(strings.TrimSpace(res.Accelerator))
	if actualAcc == "" {
		actualAcc = string(tier)
	}
	wireShape := 0
	if strings.EqualFold(strings.TrimSpace(res.Shape), "high_ram") ||
		(strings.TrimSpace(res.Shape) == "" && actualAcc != string(models.AcceleratorA100)) {
		wireShape = 1
	}
	return &assignResponseWire{
		Accelerator:  actualAcc,
		Endpoint:     res.Endpoint,
		MachineShape: wireShape,
		RuntimeProxyInfo: &runtimeProxyInfoWire{
			Token:                 res.RuntimeProxy.Token,
			TokenExpiresInSeconds: res.RuntimeProxy.TokenExpiresInSec,
			URL:                   res.RuntimeProxy.URL,
		},
	}, nil
}

func isPublicRuntimeEndpoint(endpoint string) bool {
	ep := strings.TrimSpace(endpoint)
	return strings.HasPrefix(ep, "r-") || strings.HasPrefix(ep, "runtimes/")
}

func (e *Engine) unassignProvisionedEndpoint(ctx context.Context, acc *models.Account, endpoint string, httpClient *http.Client, accessToken string) error {
	return e.unassignProvisionedEndpointWithMeta(ctx, acc, endpoint, "", "", httpClient, accessToken)
}

func (e *Engine) unassignProvisionedEndpointWithMeta(
	ctx context.Context,
	acc *models.Account,
	endpoint string,
	runtimeName string,
	backend models.BackendAPIType,
	httpClient *http.Client,
	accessToken string,
) error {
	endpoint = strings.TrimSpace(endpoint)
	runtimeName = strings.TrimSpace(runtimeName)
	if endpoint == "" && runtimeName != "" {
		endpoint = strings.TrimPrefix(runtimeName, "runtimes/")
	}
	if endpoint == "" {
		return errors.New("runtime: empty endpoint for unassign")
	}

	if strings.TrimSpace(accessToken) != "" && httpClient != nil {
		isPureV2 := backend == models.BackendPublicAPI || isPublicRuntimeEndpoint(endpoint)
		hasV2Target := isPureV2 || runtimeName != ""

		if hasV2Target && acc != nil {
			v2Target := runtimeName
			if v2Target == "" {
				v2Target = endpoint
			}
			v2Err := e.deleteRuntimeViaPublicAPI(ctx, acc, httpClient, accessToken, v2Target)
			if v2Err == nil {
				return nil
			}
			// Never fall back from a pure v2 runtime (`r-...` or BackendPublicAPI) to legacy
			// `/tun/m/unassign`, because `/tun/m/unassign` returns HTTP 404 -> nil (false success!)
			// while the live v2 VM continues burning Compute Units.
			if !isPureV2 {
				if legErr := e.unassignEndpoint(ctx, httpClient, accessToken, endpoint); legErr == nil {
					return nil
				}
			}
			if e.opts.BrowserAllocator == nil || !e.opts.BrowserAllocator.Connected(acc.ID) {
				return v2Err
			}
		} else {
			// Legacy tunnel endpoint (`gpu-...` / `m-s-...` / `tpu-...`): never send to v2
			// `DELETE /v1beta/runtimes/{id}?allowMissing=true`, which returns 200/404 -> nil
			// (false success!) without terminating the legacy tunnel VM.
			err := e.unassignEndpoint(ctx, httpClient, accessToken, endpoint)
			if err == nil {
				return nil
			}
			if e.opts.BrowserAllocator == nil || acc == nil || !e.opts.BrowserAllocator.Connected(acc.ID) {
				return err
			}
		}
		// Fall through to the browser connector when both channels are available.
	}
	if e.opts.BrowserAllocator != nil && acc != nil && e.opts.BrowserAllocator.Connected(acc.ID) {
		return e.opts.BrowserAllocator.Release(ctx, acc.ID, endpoint)
	}
	return errors.New("runtime: no credential or browser connector available to unassign endpoint")
}

func isBrowserBridgeFallbackError(err error) bool {
	var be *browserbridge.Error
	if !errors.As(err, &be) || be == nil {
		return false
	}
	// NEVER fall back to OAuth `/tun/m/assign` after interactive reCAPTCHA (`CodeCaptchaRequired`):
	// hammering OAuth right after Google challenges the browser risks immediate account denylisting.
	switch be.Code {
	case browserbridge.CodeUnsupported,
		browserbridge.CodePageError,
		browserbridge.CodeNotLoggedIn,
		browserbridge.CodeDisconnected,
		browserbridge.CodeNotConnected,
		browserbridge.CodeConnectorBusy,
		browserbridge.CodeProtocolError,
		browserbridge.CodeServiceClosed:
		return true
	default:
		return false
	}
}

func (e *Engine) persistNewSessionAndBind(
	ctx context.Context,
	acc *models.Account,
	sess *models.RuntimeSession,
	req models.SessionAllocRequest,
) error {
	if holder := DeriveLeaseHolder(req.LeaseHolder, req.CallerName, req.StickyKey); holder != "" {
		now := warmPoolNow()
		setNewSessionLease(sess, holder, req.LeaseTask, serviceAwareLeaseTTL(holder, time.Duration(req.LeaseTTLMin)*time.Minute), now)
	}
	if e.st != nil {
		if acc != nil && acc.ID != "" {
			if freshAcc := e.lookupAccountBestEffort(ctx, acc.ID); freshAcc == nil ||
				freshAcc.Health == models.HealthRevokedByUser ||
				(freshAcc.IsContributor && (!freshAcc.Enabled || freshAcc.Guardrails.Paused)) {
				return errors.New("runtime: account was revoked, paused, or deleted during VM provisioning")
			}
		}
		if sess.Endpoint != "" {
			if existingList, lErr := e.st.ListSessions(ctx); lErr == nil {
				for _, other := range existingList {
					if other != nil && other.ID != sess.ID && other.AccountID == acc.ID &&
						other.Endpoint == sess.Endpoint && other.AdoptedExternal &&
						other.Status != models.SessionStopped && other.Status != models.SessionLost {
						_ = e.st.DeleteSession(ctx, other.ID)
						e.deleteMemState(other.ID)
						e.deleteSessionMutex(other.ID)
					}
				}
			}
		}
		var saveErr error
		if ledger, ok := e.st.(atomicSSHSessionStore); ok && sess.Provider == models.ProviderSSH {
			saveErr = ledger.SaveSSHSessionWithReservations(ctx, sess)
		} else {
			saveErr = e.st.SaveSession(ctx, sess)
		}
		if saveErr != nil {
			return saveErr
		}
		e.syncAccountSessionRollup(ctx, acc.ID, time.Now().UTC())
	}

	if req.StickyKey != "" && e.rtr != nil {
		shouldBind := true
		stratRaw := strings.ToLower(strings.TrimSpace(string(req.Strategy)))
		if stratRaw != "" && stratRaw != string(models.StrategyStickySession) && stratRaw != "sticky" && stratRaw != "sticky_session" {
			if existingSticky, ok := e.resolveStickyForCaller(ctx, req.StickyKey, req.APIKeyID); ok && existingSticky != nil && existingSticky.ID != sess.ID {
				shouldBind = false
			}
		}
		if shouldBind {
			proxySummary := "Direct"
			if acc.Proxy != nil && acc.Proxy.MaskedURL != "" {
				proxySummary = acc.Proxy.MaskedURL
			}
			_ = e.rtr.BindStickySession(ctx, models.RouteBinding{
				StickyKey:    req.StickyKey,
				ClientName:   firstNonEmpty(req.CallerName, "agent"),
				APIKeyID:     req.APIKeyID,
				Strategy:     req.Strategy,
				SessionID:    sess.ID,
				SessionName:  sess.Name,
				KernelID:     sess.KernelID,
				AccountID:    acc.ID,
				AccountEmail: acc.Email,
				ProxySummary: proxySummary,
				Accelerator:  sess.Accelerator,
			})
		}
	}

	e.publishEvent(models.WSEventSessionUpdated, sess)
	return nil
}

func (e *Engine) buildAssignURL(nbh string, tier models.AcceleratorType, spec models.HardwareSpec, highMem bool) string {
	q := url.Values{}
	q.Set("nbh", nbh)
	q.Set("authuser", "0")
	if tier != models.AcceleratorCPU {
		q.Set("variant", string(spec.Variant))
		q.Set("accelerator", spec.WireAccelerator)
	}
	if shapeParam := models.ResolveAssignShapeParam(tier, highMem); shapeParam != "" {
		q.Set("shape", shapeParam)
	}
	return fmt.Sprintf("%s/tun/m/assign?%s", e.opts.TunnelBaseURL, q.Encode())
}

func (e *Engine) doColabAssignStep(
	ctx context.Context,
	client *http.Client,
	method string,
	targetURL string,
	accessToken string,
	xsrfToken string,
) (*assignResponseWire, error) {
	var body io.Reader
	if method == http.MethodPost {
		// Mirror official google-colab-cli PR #316: send minimal JSON body `{}` (Content-Length: 2)
		// instead of an empty POST (Content-Length: 0) which Google Frontend / proxies may reject with 411.
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Colab-Client-Agent", "colab-cli")
	if method == http.MethodPost {
		// Mirror official google-colab-cli PR #316: send minimal body `{}` without forcing an
		// unofficial Content-Type header (prevents HTTP 411 on strict proxies).
		req.Header.Set("X-Goog-Colab-Token", xsrfToken)
	}

	reqStart := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	elapsed := time.Since(reqStart)
	clean := stripXSSIPrefix(raw)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// CRITICAL anti-ban check: Google Colab returns HTTP 503 with JSON `{"outcome":5,...}`
		// when an account is DENYLISTED for suspected abusive activity. Parse structured outcomes
		// even on non-2xx responses so ColabHive immediately quarantines instead of retrying!
		var errWire assignResponseWire
		if len(bytes.TrimSpace(clean)) > 0 && json.Unmarshal(clean, &errWire) == nil {
			if errWire.Outcome == 5 {
				return nil, &assignOutcomeDenylistedError{
					StatusCode: resp.StatusCode,
					Outcome:    5,
					Reason:     "DENYLISTED",
					Body:       strings.TrimSpace(string(clean)),
				}
			}
			if errWire.P {
				return nil, &assignCaptchaRequiredError{
					StatusCode: resp.StatusCode,
					Body:       "colab /tun/m/assign required interactive reCAPTCHA verification (p=true)",
				}
			}
		}
		return nil, &httpStatusError{
			StatusCode: resp.StatusCode,
			Body:       strings.TrimSpace(string(clean)),
			Elapsed:    elapsed,
		}
	}

	var parsed assignResponseWire
	if len(bytes.TrimSpace(clean)) > 0 {
		if err := json.Unmarshal(clean, &parsed); err != nil {
			return nil, fmt.Errorf("failed to decode /tun/m/assign JSON: %w", err)
		}
	}
	if parsed.Outcome == 5 {
		return nil, &assignOutcomeDenylistedError{
			StatusCode: resp.StatusCode,
			Outcome:    5,
			Reason:     "DENYLISTED",
			Body:       strings.TrimSpace(string(clean)),
		}
	}
	return &parsed, nil
}

type teardownTokenAcquirer interface {
	AcquireAccessTokenForTeardown(ctx context.Context, accountID string) (accessToken string, proxyURL string, err error)
}

func (e *Engine) acquireCredentials(ctx context.Context, acc *models.Account) (string, string, error) {
	return e.acquireCredentialsInternal(ctx, acc, false)
}

func (e *Engine) acquireCredentialsForTeardown(ctx context.Context, acc *models.Account) (string, string, error) {
	return e.acquireCredentialsInternal(ctx, acc, true)
}

func (e *Engine) acquireCredentialsInternal(ctx context.Context, acc *models.Account, forTeardown bool) (string, string, error) {
	if acc == nil {
		if e.pool != nil {
			return "", "", errors.New("runtime: account not found or deleted")
		}
		return "mock-oauth-token-default", "", nil
	}
	if e.pool != nil {
		var (
			tok  string
			pURL string
			err  error
		)
		if forTeardown {
			if td, ok := e.pool.(teardownTokenAcquirer); ok {
				tok, pURL, err = td.AcquireAccessTokenForTeardown(ctx, acc.ID)
			} else {
				tok, pURL, err = e.pool.AcquireAccessToken(ctx, acc.ID)
			}
		} else {
			tok, pURL, err = e.pool.AcquireAccessToken(ctx, acc.ID)
		}
		if err == nil && tok != "" {
			return tok, pURL, nil
		}
		if err != nil {
			return "", "", err
		}
	}
	proxyURL := ""
	if acc.Proxy != nil {
		proxyURL = acc.Proxy.URL
	}
	return "mock-oauth-token-" + firstNonEmpty(acc.ID, "default"), proxyURL, nil
}

// ============================================================================
// Session Lookup, Lifecycle & Virtual Notebook Cells
// ============================================================================

func isStoreRowNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "not found")
}

// GetSession resolves a RuntimeSession by either ID (`sess_...`), Name (`eval_g4_0`), or Endpoint.
// Database/storage read errors (distinct from sql.ErrNoRows / not-found) are propagated intact so
// callers such as StopSession NEVER misclassify a DB outage as ErrSessionNotFound!
func (e *Engine) GetSession(ctx context.Context, idOrName string) (*models.RuntimeSession, error) {
	key := strings.TrimSpace(idOrName)
	if key == "" {
		return nil, ErrSessionNotFound
	}
	if e.st == nil {
		return nil, ErrSessionNotFound
	}
	sess, err := e.st.GetSession(ctx, key)
	if err == nil && sess != nil {
		e.enrichSessionLifetime(ctx, sess)
		return sess, nil
	}
	if err != nil && !isStoreRowNotFound(err) {
		return nil, fmt.Errorf("load session %s from store: %w", key, err)
	}

	sess, err = e.st.GetSessionByName(ctx, key)
	if err == nil && sess != nil {
		e.enrichSessionLifetime(ctx, sess)
		return sess, nil
	}
	if err != nil && !isStoreRowNotFound(err) {
		return nil, fmt.Errorf("lookup session %s by name from store: %w", key, err)
	}

	all, err := e.st.ListSessions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list sessions from store for %s: %w", key, err)
	}
	for _, item := range all {
		if item != nil && (item.Endpoint == key || strings.EqualFold(item.Name, key)) {
			e.enrichSessionLifetime(ctx, item)
			return item, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, key)
}

type filteredSessionLister interface {
	ListSessionsFiltered(ctx context.Context, filter models.SessionFilter) ([]*models.RuntimeSession, error)
}

func (e *Engine) listAccountsByIDBestEffort(ctx context.Context) map[string]*models.Account {
	var accs []*models.Account
	if e.pool != nil {
		accs, _ = e.pool.ListAccounts(ctx)
	}
	if len(accs) == 0 && e.st != nil {
		accs, _ = e.st.ListAccounts(ctx)
	}
	if len(accs) == 0 {
		return nil
	}
	byID := make(map[string]*models.Account, len(accs))
	for _, a := range accs {
		if a != nil && a.ID != "" {
			byID[a.ID] = a
		}
	}
	return byID
}

// ListSessions lists runtime sessions matching filter, optionally reconciling against `/tun/m/assignments`.
func (e *Engine) ListSessions(ctx context.Context, filter models.SessionFilter) ([]*models.RuntimeSession, error) {
	if e.st == nil {
		return []*models.RuntimeSession{}, nil
	}
	if filter.SyncBackend && !e.opts.DemoMode {
		_, _ = e.SyncRemoteAssignments(ctx)
	}
	var (
		all []*models.RuntimeSession
		err error
	)
	if fl, ok := e.st.(filteredSessionLister); ok {
		all, err = fl.ListSessionsFiltered(ctx, filter)
	} else {
		all, err = e.st.ListSessions(ctx)
	}
	if err != nil {
		return nil, err
	}
	// Batch-load accounts once instead of issuing N+1 GetAccount SQLite lookups per session row.
	var accountsByID map[string]*models.Account
	if len(all) > 0 {
		accountsByID = e.listAccountsByIDBestEffort(ctx)
	}
	now := warmPoolNow()
	out := make([]*models.RuntimeSession, 0, len(all))
	for _, s := range all {
		if s == nil {
			continue
		}
		if filter.AccountID != "" && s.AccountID != filter.AccountID && !strings.EqualFold(s.AccountEmail, filter.AccountID) {
			continue
		}
		if filter.ExperimentID != "" && s.ExperimentID != filter.ExperimentID {
			continue
		}
		if filter.ActiveOnly && (s.Status == models.SessionStopped || s.Status == models.SessionLost) {
			continue
		}
		var acc *models.Account
		if accountsByID != nil && strings.TrimSpace(s.AccountID) != "" {
			acc = accountsByID[s.AccountID]
		}
		PopulateSessionLifetime(s, acc, now)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

func (e *Engine) BeginAccountMaintenance(accountID string) func() {
	targetAcc := strings.TrimSpace(accountID)
	if targetAcc == "" {
		return func() {}
	}
	e.inFlightMu.Lock()
	if e.drainingAccs == nil {
		e.drainingAccs = make(map[string]int)
	}
	e.drainingAccs[targetAcc]++
	e.inFlightMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			e.inFlightMu.Lock()
			if e.drainingAccs[targetAcc] <= 1 {
				delete(e.drainingAccs, targetAcc)
			} else {
				e.drainingAccs[targetAcc]--
			}
			e.inFlightMu.Unlock()
		})
	}
}

// StopManagedSessionsForAccount unassigns active managed sessions and waits for in-flight provisioners.
func (e *Engine) StopManagedSessionsForAccount(ctx context.Context, accountID string) error {
	targetAcc := strings.TrimSpace(accountID)
	if targetAcc == "" || e.st == nil {
		return nil
	}
	release := e.BeginAccountMaintenance(targetAcc)
	defer release()

	waitDeadline := time.Now().Add(20 * time.Second)
	for {
		e.inFlightMu.Lock()
		provCount := e.inFlightProv[targetAcc]
		e.inFlightMu.Unlock()
		if provCount == 0 {
			break
		}
		if !time.Now().Before(waitDeadline) {
			return fmt.Errorf("runtime: timed out waiting for %d in-flight VM provisioning op(s) on account %s before drain", provCount, targetAcc)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}

	var firstErr error
	drainPass := func() error {
		sessions, err := e.st.ListSessions(ctx)
		if err != nil {
			return err
		}
		for _, sess := range sessions {
			if sess == nil || sess.AccountID != targetAcc || sess.AdoptedExternal {
				continue
			}
			if sess.Status == models.SessionStopped || sess.Status == models.SessionLost {
				e.deleteMemState(sess.ID)
				continue
			}
			if sErr := e.ForceDestroySession(ctx, sess.ID); sErr != nil && firstErr == nil {
				firstErr = sErr
			}
		}
		return nil
	}

	if err := drainPass(); err != nil {
		return err
	}

	// Also unassign any still-registered in-flight endpoints directly on Google, then run a final pass!
	e.inFlightMu.Lock()
	var eps []string
	for ep := range e.inFlightEps[targetAcc] {
		eps = append(eps, ep)
	}
	e.inFlightMu.Unlock()

	if len(eps) > 0 {
		acc := e.lookupAccountBestEffort(ctx, targetAcc)
		if acc == nil {
			acc = &models.Account{ID: targetAcc}
		}
		tok, proxyURL, tErr := e.acquireCredentialsForTeardown(ctx, acc)
		if tErr != nil || tok == "" {
			if tErr != nil {
				return tErr
			}
			return fmt.Errorf("runtime: missing teardown credentials for %d pending endpoint(s) on account %s", len(eps), targetAcc)
		}
		hc, _, cErr := e.buildClientAndDialer(proxyURL)
		if cErr != nil || hc == nil {
			if cErr != nil {
				return cErr
			}
			return fmt.Errorf("runtime: failed to build HTTP client for endpoint drain on account %s", targetAcc)
		}
		for _, ep := range eps {
			if uErr := e.unassignProvisionedEndpoint(ctx, acc, ep, hc, tok); uErr != nil {
				if firstErr == nil {
					firstErr = uErr
				}
			} else {
				e.clearEndpointInFlight(targetAcc, ep)
			}
		}
		if pErr := drainPass(); pErr != nil && firstErr == nil {
			firstErr = pErr
		}
	}

	return firstErr
}

// HasWaitingConsumerForSession reports whether a scarce Colab GPU session has sufficient
// remaining lifetime and at least one compatible active (non-SharedPool) consumer Agent waiting
// in the grab queue right now (used by MCP to intercept destructive force_destroy calls and
// hand off the scarce GPU in 0ms instead of destroying it).
func (e *Engine) HasWaitingConsumerForSession(ctx context.Context, sess *models.RuntimeSession) bool {
	if e == nil || sess == nil || sess.AdoptedExternal {
		return false
	}
	if sess.Status == models.SessionStopped || sess.Status == models.SessionLost || sess.Status == models.SessionZombieAlert {
		return false
	}
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	if !isScarceColabWarmPoolEligible(sess, acc) || !hasSufficientWarmPoolLifetime(sess, acc, warmPoolNow()) {
		return false
	}
	return e.hasCompatibleActiveGrabTicketForSession(sess, acc)
}

// IsScarceColabGPUProtectedFromMCPDestroy reports whether a live scarce Google Colab flagship GPU
// (G4 / H100 / A100) should be shielded from destructive MCP `force_destroy=true` and duplicate
// stop calls (e.g. an agent script hitting a local bug and running `finally: force_destroy=true`).
// When WarmPoolScarceGPUs is enabled and the session is healthy with >= 2h remaining lifetime,
// MCP stop calls sanitize VRAM and park/hand off in Warm Pool instead of permanently destroying
// the VM. Desktop UI (`DELETE /api/v1/sessions/{id}?force=true`) and CLI `colab stop --force`
// bypass MCP and retain full unconditional admin force-destroy control.
func (e *Engine) IsScarceColabGPUProtectedFromMCPDestroy(ctx context.Context, sess *models.RuntimeSession) bool {
	if e == nil || sess == nil || sess.AdoptedExternal {
		return false
	}
	if sess.Status == models.SessionStopped || sess.Status == models.SessionLost || sess.Status == models.SessionZombieAlert {
		return false
	}
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	if !isScarceColabWarmPoolEligible(sess, acc) || !hasSufficientWarmPoolLifetime(sess, acc, warmPoolNow()) {
		return false
	}
	enabled, _ := e.warmPoolPolicy(ctx)
	return enabled
}

// StopSession stops a runtime session. By default it tears down immediately via ForceDestroySession.
// When RouterPolicy.WarmPoolScarceGPUs is enabled and the session is a scarce Google Colab flagship GPU
// (G4, H100, A100) not already parked in the warm pool, StopSession parks it in the warm pool via
// ReleaseToWarmPool (falling back to ForceDestroySession if cleanup/restart fails).
// Paid RunPod/Vast.ai instances and SSH sessions ALWAYS terminate immediately via ForceDestroySession.
func (e *Engine) StopSession(ctx context.Context, idOrName string) error {
	target := strings.TrimSpace(idOrName)
	if target == "" {
		return ErrSessionNotFound
	}
	sess, err := e.GetSession(ctx, target)
	if err != nil {
		return err
	}
	if sess.Status == models.SessionStopped {
		e.closeAndDeleteSSHClient(sess.ID)
		e.deleteMemState(sess.ID)
		return nil
	}
	if sess.AdoptedExternal && target != sess.ID && target != sess.Name && target != sess.Endpoint {
		return fmt.Errorf("refusing to stop external Colab runtime %q (%s) without exact session ID, name, or endpoint", sess.Name, sess.ID)
	}
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	if e.shouldParkInWarmPoolOnStop(ctx, sess, acc) {
		if _, wErr := e.ReleaseToWarmPool(ctx, sess.ID, 0); wErr == nil {
			return nil
		}
	}
	// If StopSession chose direct teardown only because the session was ALREADY in WarmPoolHeld,
	// fence the drain with a CAS check so a concurrent claim by a new Agent is never destroyed!
	if sess.WarmPoolHeld {
		snapLeaseID := sess.LeaseID
		opID, dErr := e.beginSessionDrain(ctx, sess, snapLeaseID, false, models.TerminationUserStopped, func(cur *models.RuntimeSession) (bool, error) {
			if !cur.WarmPoolHeld {
				return false, models.ErrSessionLeaseMismatch
			}
			return true, nil
		})
		if dErr != nil || opID == "" {
			return dErr
		}
		defer e.endSessionDrain(sess.ID, opID)
		return e.destroyDrainingSession(ctx, sess, models.TerminationUserStopped, "", nil)
	}
	return e.ForceDestroySession(ctx, sess.ID)
}

func (e *Engine) StopSessionIfLease(ctx context.Context, idOrName, expectedLeaseID string) error {
	if expectedLeaseID == "" {
		return e.StopSession(ctx, idOrName)
	}
	sess, err := e.GetSession(ctx, idOrName)
	if err != nil {
		return err
	}
	opID, err := e.beginSessionDrain(ctx, sess, expectedLeaseID, false, models.TerminationUserStopped, nil)
	if err != nil || opID == "" {
		return err
	}
	defer e.endSessionDrain(sess.ID, opID)
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	if e.shouldParkInWarmPoolOnStop(ctx, sess, acc) {
		if _, err := e.releaseToWarmPoolInternal(ctx, sess.ID, 0, true, opID); err == nil {
			return nil
		}
	}
	return e.destroyDrainingSession(ctx, sess, models.TerminationUserStopped, "", nil)
}

func (e *Engine) ForceDestroySessionIfLease(ctx context.Context, idOrName, expectedLeaseID string) error {
	if expectedLeaseID == "" {
		return e.ForceDestroySession(ctx, idOrName)
	}
	sess, err := e.GetSession(ctx, idOrName)
	if err != nil {
		return err
	}
	opID, err := e.beginSessionDrain(ctx, sess, expectedLeaseID, false, models.TerminationUserStopped, nil)
	if err != nil || opID == "" {
		return err
	}
	defer e.endSessionDrain(sess.ID, opID)
	return e.destroyDrainingSession(ctx, sess, models.TerminationUserStopped, "", nil)
}

// ForceDestroySession performs the immediate zero-leak teardown sequence (NEVER parks in warm pool):
// (a) best-effort DELETE /api/kernels/{id},
// (b) 2-step XSRF GET + POST /tun/m/unassign/{endpoint} (verifying HTTP 2xx or 404) or TerminatePod/DestroyInstance,
// (c) unbinds sticky routing, cleans in-memory state, & records saved idle-waste CUs.
func (e *Engine) ForceDestroySession(ctx context.Context, idOrName string) error {
	return e.ForceDestroySessionWithReason(ctx, idOrName, models.TerminationUserStopped, "")
}

// ForceDestroySessionWithReason immediately tears down a session (never parking in warm pool)
// and stamps TerminationReason (preserving an existing reason such as WARM_POOL_TTL if already set).
func (e *Engine) ForceDestroySessionWithReason(ctx context.Context, idOrName string, reason models.TerminationReason, statusMsg string) error {
	return e.forceDestroySession(ctx, idOrName, reason, statusMsg, false, false)
}

// ForceDestroySessionUnverified performs an explicit operator force-stop: if a remote SSH node is
// unreachable or fails cleanup verification, it abandons local reservations and marks the session STOPPED
// with an explicit warning so dead/decommissioned SSH hosts never remain stuck in DRAINING forever.
func (e *Engine) ForceDestroySessionUnverified(ctx context.Context, idOrName string) error {
	return e.forceDestroySession(ctx, idOrName, models.TerminationUserStopped, "", false, true)
}

func (e *Engine) ForceDestroyIfDraining(ctx context.Context, id string) error {
	return e.forceDestroySession(ctx, id, models.TerminationUserStopped, "", true, false)
}

func (e *Engine) forceDestroySession(ctx context.Context, idOrName string, reason models.TerminationReason, statusMsg string, onlyDraining bool, allowUnverifiedExternal bool) error {
	target := strings.TrimSpace(idOrName)
	if target == "" {
		return ErrSessionNotFound
	}
	sess, err := e.GetSession(ctx, target)
	if err != nil {
		return err
	}
	if sess.AdoptedExternal && target != sess.ID && target != sess.Name && target != sess.Endpoint {
		return fmt.Errorf("refusing to stop external Colab runtime %q (%s) without exact session ID, name, or endpoint", sess.Name, sess.ID)
	}
	opID, err := e.beginSessionDrain(ctx, sess, "", onlyDraining, reason, nil)
	if err != nil || opID == "" {
		return err
	}
	defer e.endSessionDrain(sess.ID, opID)
	return e.destroyDrainingSessionWithOptions(ctx, sess, reason, statusMsg, nil, allowUnverifiedExternal)
}

func (e *Engine) destroyDrainingSession(ctx context.Context, sess *models.RuntimeSession, reason models.TerminationReason, statusMsg string, vramCleaned *bool) error {
	return e.destroyDrainingSessionWithOptions(ctx, sess, reason, statusMsg, vramCleaned, false)
}

func (e *Engine) destroyDrainingSessionWithOptions(ctx context.Context, sess *models.RuntimeSession, reason models.TerminationReason, statusMsg string, vramCleaned *bool, allowUnverifiedExternal bool) error {
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	prov := effectiveSessionProvider(sess, acc)
	isLegacyUnsupported := prov != "" && prov != models.ProviderColab && !isExternalProvider(prov)

	mem := e.getOrCreateMemState(sess.ID, sess.ProxyToken)
	mem.mu.Lock()
	proxyTok := firstNonEmpty(mem.proxyToken, sess.ProxyToken)
	mem.mu.Unlock()

	terminalStatus := models.SessionStopped
	if isLegacyUnsupported {
		// Archived legacy external provider (e.g., runpod/vastai from pre-v1.2 DB):
		// NEVER route to Google Colab `/tun/m/unassign`! Mark locally stopped with explicit notice.
		if statusMsg == "" {
			statusMsg = fmt.Sprintf("Archived legacy provider %q is unmanaged locally; verify instance status directly in cloud console", prov)
		}
	} else if isExternalProvider(prov) && !e.isDemoSession(acc, sess) {
		clean, extErr := e.stopExternalSessionVerified(ctx, acc, sess, prov)
		if extErr != nil {
			if !allowUnverifiedExternal {
				return extErr
			}
			e.releaseExternalSessionUnverified(ctx, sess.ID)
			if statusMsg == "" {
				statusMsg = fmt.Sprintf("Force-stopped locally (remote SSH cleanup unverified: %v)", extErr)
			}
		} else if vramCleaned != nil {
			*vramCleaned = clean
		}
	} else if !e.isDemoSession(acc, sess) && sess.Endpoint != "" {
		pastHardLimit := isColabSessionPastHardLifetime(sess, acc, warmPoolNow())
		accessTok, proxyURL, cErr := e.acquireCredentialsForTeardown(ctx, acc)
		if cErr != nil {
			if pastHardLimit || acc == nil {
				// Account was deleted or auth expired AND Google's hard 12h/24h+2h VM ceiling has
				// already passed: upstream VM is guaranteed recycled, so archive cleanly instead
				// of leaving the card stuck in DRAINING forever!
				terminalStatus = models.SessionLost
				if pastHardLimit {
					reason = models.TerminationMaxLifetimeReached
					if statusMsg == "" {
						statusMsg = "VM exceeded Google Colab hard max lifetime while account auth was unavailable — archived locally"
					}
				} else if statusMsg == "" {
					statusMsg = "Account removed locally; archived unreachable Colab session"
				}
			} else {
				return fmt.Errorf("failed to acquire credentials to unassign %s: %w", sess.Endpoint, cErr)
			}
		} else {
			httpClient, _, dErr := e.buildClientAndDialer(proxyURL)
			if dErr != nil {
				return fmt.Errorf("failed to build HTTP client to unassign %s: %w", sess.Endpoint, dErr)
			}
			if sess.KernelID != "" && sess.ProxyURL != "" && proxyTok != "" {
				_ = e.deleteJupyterKernel(ctx, httpClient, sess.ProxyURL, proxyTok, sess.KernelID)
			}
			uErr := e.unassignProvisionedEndpointWithMeta(ctx, acc, sess.Endpoint, sess.RuntimeName, sess.Backend, httpClient, accessTok)
			if uErr != nil {
				if isAuthFailureErr(uErr) && pastHardLimit {
					terminalStatus = models.SessionLost
					reason = models.TerminationMaxLifetimeReached
					if statusMsg == "" {
						statusMsg = "VM exceeded Google Colab hard max lifetime while account auth was rejected — archived locally"
					}
				} else {
					return fmt.Errorf("failed to unassign upstream runtime %s: %w", sess.Endpoint, uErr)
				}
			}
		}
	}

	now := time.Now().UTC()
	alreadyTerminal := false
	_, saveTermErr := e.mutateSessionState(ctx, sess, true, func(cur *models.RuntimeSession) bool {
		if cur.Status == models.SessionStopped {
			alreadyTerminal = true
			return false
		}
		if cur.Status == models.SessionLost {
			alreadyTerminal = true
		}
		cur.WarmPoolHeld = false
		cur.WarmPoolUntil = nil
		cur.LeaseID = ""
		cur.LeaseHolder = ""
		cur.LeaseTask = ""
		cur.LeaseAcquiredAt = nil
		cur.LeaseExpiresAt = nil
		cur.LeaseState = ""
		cur.Status = terminalStatus
		if terminalStatus == models.SessionLost && reason == models.TerminationMaxLifetimeReached {
			cur.TerminationReason = reason
		} else if cur.TerminationReason == "" {
			if reason != "" {
				cur.TerminationReason = reason
			} else {
				cur.TerminationReason = models.TerminationUserStopped
			}
		}
		if strings.TrimSpace(statusMsg) != "" {
			cur.StatusMessage = strings.TrimSpace(statusMsg)
		}
		cur.StoppedAt = &now
		cur.ProxyToken = ""
		cur.UpdatedAt = now
		PopulateSessionLifetime(cur, acc, now)
		return true
	})
	if saveTermErr != nil && !errors.Is(saveTermErr, sql.ErrNoRows) {
		return fmt.Errorf("failed to persist terminal STOPPED state for session %s: %w", sess.ID, saveTermErr)
	}

	e.deleteMemState(sess.ID)

	if e.st != nil {
		// Credit 15m of prevented idle-reaper waste on deterministic teardown of ColabHive-managed sessions!
		if !alreadyTerminal && terminalStatus == models.SessionStopped && !sess.AdoptedExternal && sess.BurnRateCUHr > 0 {
			_ = e.st.AddSavedWaste(ctx, sess.BurnRateCUHr*0.25, false)
		}
		if sess.AccountID != "" {
			e.syncAccountSessionRollup(ctx, sess.AccountID, now)
			// Post-release cooldown on real Colab scarce GPUs (G4/H100/A100): Google often rejects
			// rapid re-allocation within ~15m of tearing down a flagship GPU on the same account.
			if !alreadyTerminal && terminalStatus == models.SessionStopped &&
				e.strictOAuthSafetyEnabled() && isHighTierGPUAccelerator(sess.Accelerator) &&
				effectiveSessionProvider(sess, acc) == models.ProviderColab {
				e.markGPUEntitlementSafe(ctx, sess.AccountID, sess.Accelerator, models.EntitlementCooldown,
					"post-release 15m cooldown (avoid rapid-recreate 503)", highTierPostReleaseCool)
			}
		}
	}

	if sess.StickyKey != "" && e.rtr != nil {
		e.unbindStickyForCaller(ctx, sess.StickyKey, sess.APIKeyID)
	}

	e.publishEvent(models.WSEventSessionUpdated, sess)
	return nil
}

func (e *Engine) unassignEndpoint(ctx context.Context, client *http.Client, accessToken string, endpoint string) error {
	unassignURL := fmt.Sprintf("%s/tun/m/unassign/%s?authuser=0", e.opts.TunnelBaseURL, url.PathEscape(endpoint))
	reqGet, err := http.NewRequestWithContext(ctx, http.MethodGet, unassignURL, nil)
	if err != nil {
		return err
	}
	reqGet.Header.Set("Authorization", "Bearer "+accessToken)
	reqGet.Header.Set("Accept", "application/json")
	reqGet.Header.Set("X-Colab-Client-Agent", "colab-cli")

	respGet, err := client.Do(reqGet)
	if err != nil {
		return err
	}
	rawGet, _ := io.ReadAll(io.LimitReader(respGet.Body, 1<<20))
	_ = respGet.Body.Close()
	if respGet.StatusCode == http.StatusNotFound {
		return nil
	}
	if respGet.StatusCode < 200 || respGet.StatusCode >= 300 {
		return &httpStatusError{
			StatusCode: respGet.StatusCode,
			Body:       strings.TrimSpace(string(stripXSSIPrefix(rawGet))),
		}
	}
	var tokObj struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(stripXSSIPrefix(rawGet), &tokObj)

	reqPost, err := http.NewRequestWithContext(ctx, http.MethodPost, unassignURL, strings.NewReader("{}"))
	if err != nil {
		return err
	}
	reqPost.Header.Set("Authorization", "Bearer "+accessToken)
	reqPost.Header.Set("Accept", "application/json")
	reqPost.Header.Set("X-Colab-Client-Agent", "colab-cli")
	if tokObj.Token != "" {
		reqPost.Header.Set("X-Goog-Colab-Token", tokObj.Token)
	}

	respPost, err := client.Do(reqPost)
	if err != nil {
		return err
	}
	rawPost, _ := io.ReadAll(io.LimitReader(respPost.Body, 1<<20))
	_ = respPost.Body.Close()
	if respPost.StatusCode == http.StatusNotFound || (respPost.StatusCode >= 200 && respPost.StatusCode < 300) {
		return nil
	}
	return &httpStatusError{
		StatusCode: respPost.StatusCode,
		Body:       strings.TrimSpace(string(stripXSSIPrefix(rawPost))),
	}
}

// RestartKernel resets the Python interpreter RAM/VRAM while preserving `/content` and `/root/.cache/huggingface`.
func (e *Engine) RestartKernel(ctx context.Context, idOrName string) error {
	sess, err := e.GetSession(ctx, idOrName)
	if err != nil {
		return err
	}
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	mem := e.getOrCreateMemState(sess.ID, sess.ProxyToken)

	if e.isDemoSession(acc, sess) || isExternalProvider(effectiveSessionProvider(sess, acc)) {
		mem.mu.Lock()
		mem.execCount = 0
		mem.mu.Unlock()
	} else {
		proxyTok, httpClient, _, pErr := e.prepareSessionProxyClient(ctx, acc, sess, mem)
		if pErr != nil {
			return pErr
		}
		if err := e.postJupyterKernelAction(ctx, httpClient, sess.ProxyURL, proxyTok, sess.KernelID, "restart"); err != nil {
			return err
		}
	}

	now := time.Now().UTC()
	_, _ = e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		cur.Status = models.SessionIdle
		cur.UpdatedAt = now
		return true
	})
	e.publishEvent(models.WSEventSessionUpdated, sess)
	return nil
}

// InterruptKernel sends SIGINT (`KeyboardInterrupt`) to the running Jupyter cell without losing RAM variables.
func (e *Engine) InterruptKernel(ctx context.Context, idOrName string) error {
	sess, err := e.GetSession(ctx, idOrName)
	if err != nil {
		return err
	}
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	mem := e.getOrCreateMemState(sess.ID, sess.ProxyToken)

	if !e.isDemoSession(acc, sess) && !isExternalProvider(effectiveSessionProvider(sess, acc)) {
		proxyTok, httpClient, _, pErr := e.prepareSessionProxyClient(ctx, acc, sess, mem)
		if pErr != nil {
			return pErr
		}
		if err := e.postJupyterKernelAction(ctx, httpClient, sess.ProxyURL, proxyTok, sess.KernelID, "interrupt"); err != nil {
			return err
		}
	}

	now := time.Now().UTC()
	_, _ = e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		cur.Status = models.SessionIdle
		cur.UpdatedAt = now
		return true
	})
	e.publishEvent(models.WSEventSessionUpdated, sess)
	return nil
}

// HotRestartWorker kills and respawns the background worker PID while keeping the Colab VM
// and `/root/.cache/huggingface` 50–70 GB model weights hot on disk!
func (e *Engine) HotRestartWorker(ctx context.Context, idOrName string) error {
	sess, err := e.GetSession(ctx, idOrName)
	if err != nil {
		return err
	}
	acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
	mem := e.getOrCreateMemState(sess.ID, sess.ProxyToken)
	now := time.Now().UTC()

	oldPID := 0
	if sess.Worker != nil {
		oldPID = sess.Worker.PID
	}
	newPID := 0
	if e.isDemoSession(acc, sess) {
		newPID = 4200 + (int(now.UnixNano()%1000) + 1)
	} else {
		mem.mu.Lock()
		cmd := mem.workerCmd
		mem.mu.Unlock()
		restartSnippet := fmt.Sprintf(
			"import os, signal\nif %d > 0:\n    try: os.kill(%d, signal.SIGTERM)\n    except Exception: pass\nprint('Hot-restarted worker (HF cache preserved)')\n",
			oldPID, oldPID,
		)
		if cmd != "" {
			restartSnippet += cmd + "\n"
		}
		execRes, execErr := e.ExecuteCode(ctx, models.KernelExecRequest{
			SessionID:      sess.ID,
			Code:           restartSnippet,
			Silent:         true,
			IdleTimeoutSec: 30,
		})
		if execErr == nil && execRes != nil {
			if parsedPID, ok := parseSpawnedPID(execRes.Stdout); ok {
				newPID = parsedPID
			}
		}
	}

	workerState := &models.WorkerLiveness{
		PID:            newPID,
		ProcState:      "R",
		Alive:          newPID > 0 || e.isDemoSession(acc, sess),
		ZombieDetected: false,
		LastCheckedAt:  &now,
	}
	nextStatus := models.SessionIdle
	if newPID > 0 || e.isDemoSession(acc, sess) {
		nextStatus = models.SessionBusy
	}
	step := models.ExecutionStep{
		ID:          models.NewPrefixedID("step_"),
		Label:       fmt.Sprintf("Hot-Restart Worker PID %d -> %d (HF Cache Kept)", oldPID, newPID),
		Status:      "completed",
		DurationMs:  180,
		StartedAt:   now,
		CompletedAt: &now,
	}
	_, _ = e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		cur.Worker = workerState
		cur.Status = nextStatus
		cur.Timeline = append(cur.Timeline, step)
		cur.UpdatedAt = now
		return true
	})

	e.publishStreamChunk(sess, "colab", fmt.Sprintf("[colabhive] Hot-restarted worker PID %d -> %d (/root/.cache/huggingface kept hot)\n", oldPID, newPID), nil)
	e.publishEvent(models.WSEventSessionUpdated, sess)
	return nil
}

// GetColabWebURL returns the instant browser-attachment URL (`?dbu=...#datalabBackendUrl=...`)
// that attaches Colab Web UI to this live headless runtime without allocating a second VM.
func (e *Engine) GetColabWebURL(ctx context.Context, idOrName string) (string, error) {
	sess, err := e.GetSession(ctx, idOrName)
	if err != nil {
		return "", err
	}
	if sess.ColabWebURL != "" {
		return sess.ColabWebURL, nil
	}
	if sess.Endpoint != "" {
		return models.BuildColabWebAttachURL(sess.Endpoint), nil
	}
	return "", errors.New("session missing endpoint")
}

// ============================================================================
// Virtual Notebook Cells (`get_cells`, `add_code_cell`, `run_code_cell`, etc.)
// ============================================================================

// GetCells returns the headless virtual `.ipynb` cell array for a session.
func (e *Engine) GetCells(ctx context.Context, sessionID string, includeOutputs bool) ([]models.NotebookCell, error) {
	sess, err := e.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]models.NotebookCell, len(sess.Cells))
	for i, c := range sess.Cells {
		cp := c
		cp.Index = i
		if !includeOutputs {
			cp.Outputs = nil
		}
		out[i] = cp
	}
	return out, nil
}

// MutateCell executes `add_code`, `add_text`, `update`, `run`, `delete`, or `move` on a session's virtual notebook.
func (e *Engine) MutateCell(
	ctx context.Context,
	sessionID string,
	req models.CellMutationRequest,
) (*models.NotebookCell, *models.KernelExecResult, error) {
	sess, err := e.GetSession(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}

	op := strings.ToLower(strings.TrimSpace(req.Operation))

	switch op {
	case "add_code", "add_text":
		cellType := "code"
		if op == "add_text" {
			cellType = "markdown"
		}
		var created models.NotebookCell
		_, _ = e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
			cells := append([]models.NotebookCell(nil), cur.Cells...)
			newCell := models.NotebookCell{
				CellID:   models.NewPrefixedID("cell_"),
				CellType: cellType,
				Source:   req.Content,
				Outputs:  []models.KernelRichOutput{},
			}
			insertIdx := len(cells)
			if req.Index != nil && *req.Index >= 0 && *req.Index <= len(cells) {
				insertIdx = *req.Index
			}
			cells = append(cells[:insertIdx], append([]models.NotebookCell{newCell}, cells[insertIdx:]...)...)
			reindexCells(cells)
			cur.Cells = cells
			cur.UpdatedAt = time.Now().UTC()
			created = cells[insertIdx]
			return true
		})

		if cellType == "code" && req.RunOnAdd {
			res, execErr := e.ExecuteCode(ctx, models.KernelExecRequest{
				SessionID:      sess.ID,
				Code:           created.Source,
				IdleTimeoutSec: req.TimeoutSec,
				StoreHistory:   true,
			})
			if execErr != nil {
				return &created, nil, execErr
			}
			return e.attachExecResultToCell(ctx, sess.ID, created.CellID, res)
		}
		return &created, nil, nil

	case "update":
		var updated models.NotebookCell
		var opErr error
		_, _ = e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
			cells := append([]models.NotebookCell(nil), cur.Cells...)
			idx := findCellIndex(cells, req.CellID)
			if idx < 0 {
				opErr = fmt.Errorf("cell %q not found", req.CellID)
				return false
			}
			cells[idx].Source = req.Content
			reindexCells(cells)
			cur.Cells = cells
			cur.UpdatedAt = time.Now().UTC()
			updated = cells[idx]
			return true
		})
		if opErr != nil {
			return nil, nil, opErr
		}
		return &updated, nil, nil

	case "run":
		idx := findCellIndex(sess.Cells, req.CellID)
		if idx < 0 {
			return nil, nil, fmt.Errorf("cell %q not found", req.CellID)
		}
		target := sess.Cells[idx]
		if target.CellType != "code" {
			return &target, nil, fmt.Errorf("cell %q is %s, not code", req.CellID, target.CellType)
		}
		res, execErr := e.ExecuteCode(ctx, models.KernelExecRequest{
			SessionID:      sess.ID,
			Code:           target.Source,
			IdleTimeoutSec: req.TimeoutSec,
			StoreHistory:   true,
		})
		if execErr != nil {
			return &target, nil, execErr
		}
		return e.attachExecResultToCell(ctx, sess.ID, target.CellID, res)

	case "delete":
		var removed models.NotebookCell
		var opErr error
		_, _ = e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
			cells := append([]models.NotebookCell(nil), cur.Cells...)
			idx := findCellIndex(cells, req.CellID)
			if idx < 0 {
				opErr = fmt.Errorf("cell %q not found", req.CellID)
				return false
			}
			removed = cells[idx]
			cells = append(cells[:idx], cells[idx+1:]...)
			reindexCells(cells)
			cur.Cells = cells
			cur.UpdatedAt = time.Now().UTC()
			return true
		})
		if opErr != nil {
			return nil, nil, opErr
		}
		return &removed, nil, nil

	case "move":
		var moved models.NotebookCell
		var opErr error
		_, _ = e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
			cells := append([]models.NotebookCell(nil), cur.Cells...)
			idx := findCellIndex(cells, req.CellID)
			if idx < 0 {
				opErr = fmt.Errorf("cell %q not found", req.CellID)
				return false
			}
			newIdx := 0
			if req.Index != nil {
				newIdx = *req.Index
			}
			if newIdx < 0 {
				newIdx = 0
			}
			if newIdx >= len(cells) {
				newIdx = len(cells) - 1
			}
			moving := cells[idx]
			without := append(cells[:idx], cells[idx+1:]...)
			rebuilt := make([]models.NotebookCell, 0, len(cells))
			rebuilt = append(rebuilt, without[:newIdx]...)
			rebuilt = append(rebuilt, moving)
			rebuilt = append(rebuilt, without[newIdx:]...)
			reindexCells(rebuilt)
			cur.Cells = rebuilt
			cur.UpdatedAt = time.Now().UTC()
			moved = rebuilt[newIdx]
			return true
		})
		if opErr != nil {
			return nil, nil, opErr
		}
		return &moved, nil, nil

	default:
		return nil, nil, fmt.Errorf("unsupported cell operation %q", req.Operation)
	}
}

func (e *Engine) attachExecResultToCell(
	ctx context.Context,
	sessionID string,
	cellID string,
	res *models.KernelExecResult,
) (*models.NotebookCell, *models.KernelExecResult, error) {
	sess, err := e.GetSession(ctx, sessionID)
	if err != nil {
		return nil, res, nil
	}
	var attached *models.NotebookCell
	_, _ = e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
		idx := findCellIndex(cur.Cells, cellID)
		if idx < 0 {
			return false
		}
		cur.Cells[idx].ExecutionCount = res.ExecutionCount
		outputs := make([]models.KernelRichOutput, 0, len(res.RichOutputs)+1)
		if res.Stdout != "" || res.Result != "" {
			outputs = append(outputs, models.KernelRichOutput{
				Index:     0,
				MimeTypes: []string{"text/plain"},
				TextData:  strings.TrimSpace(res.Stdout + "\n" + res.Result),
				SizeBytes: int64(len(res.Stdout) + len(res.Result)),
			})
		}
		outputs = append(outputs, res.RichOutputs...)
		cur.Cells[idx].Outputs = outputs
		cur.UpdatedAt = time.Now().UTC()
		c := cur.Cells[idx]
		attached = &c
		return true
	})
	return attached, res, nil
}

func findCellIndex(cells []models.NotebookCell, cellID string) int {
	for i, c := range cells {
		if c.CellID == cellID {
			return i
		}
	}
	return -1
}

func reindexCells(cells []models.NotebookCell) {
	for i := range cells {
		cells[i].Index = i
	}
}

// ============================================================================
// Internal Helpers
// ============================================================================

func (e *Engine) resolveStickyForCaller(ctx context.Context, stickyKey string, apiKeyID string) (*models.RuntimeSession, bool) {
	if e.rtr == nil || strings.TrimSpace(stickyKey) == "" {
		return nil, false
	}
	if scoped, ok := e.rtr.(stickyKeyScopedResolver); ok {
		return scoped.ResolveStickySessionForKey(ctx, stickyKey, apiKeyID)
	}
	return e.rtr.ResolveStickySession(ctx, stickyKey)
}

func (e *Engine) unbindStickyForCaller(ctx context.Context, stickyKey string, apiKeyID string) {
	if e.rtr == nil || strings.TrimSpace(stickyKey) == "" {
		return
	}
	if scoped, ok := e.rtr.(stickyKeyScopedUnbinder); ok {
		_ = scoped.UnbindStickySessionForKey(ctx, stickyKey, apiKeyID)
		return
	}
	if strings.TrimSpace(apiKeyID) == "" {
		_ = e.rtr.UnbindStickySession(ctx, stickyKey)
	}
}

func (e *Engine) syncAccountSessionRollup(ctx context.Context, accountID string, now time.Time) {
	e.syncAccountSessionRollupWithUpstream(ctx, accountID, nil, now)
}

func (e *Engine) syncAccountSessionRollupWithUpstream(
	ctx context.Context,
	accountID string,
	reconciledUpstreamCount *int,
	now time.Time,
) {
	if accountID == "" {
		return
	}
	if e.pool != nil {
		if syncer, ok := e.pool.(poolAccountRollupSyncer); ok {
			_, _ = syncer.ReconcileAccountSessionRollup(ctx, accountID, reconciledUpstreamCount, now)
			return
		}
	}
	if e.st == nil {
		return
	}

	e.localAcctMu.Lock()
	storedAcc, err := e.st.GetAccount(ctx, accountID)
	if err != nil || storedAcc == nil {
		e.localAcctMu.Unlock()
		return
	}

	allSessions, err := e.st.ListSessions(ctx)
	if err != nil {
		e.localAcctMu.Unlock()
		return
	}

	var active []*models.RuntimeSession
	localBurn := 0.0
	postPollManagedBurn := 0.0
	for _, s := range allSessions {
		if s == nil || s.AccountID != accountID {
			continue
		}
		if s.Status == models.SessionStopped || s.Status == models.SessionLost || s.Status == models.SessionZombieAlert {
			continue
		}
		active = append(active, s)
		localBurn += s.BurnRateCUHr
		if !s.AdoptedExternal && (storedAcc.LastPolledAt == nil || s.CreatedAt.After(*storedAcc.LastPolledAt)) {
			postPollManagedBurn += s.BurnRateCUHr
		}
	}

	sort.Slice(active, func(i, j int) bool {
		return active[i].CreatedAt.Before(active[j].CreatedAt)
	})

	summaries := make([]string, 0, len(active))
	for i, s := range active {
		if i >= 3 {
			summaries = append(summaries, fmt.Sprintf("+%d more", len(active)-3))
			break
		}
		summaries = append(summaries, fmt.Sprintf("%s (%s)", s.Name, s.Accelerator))
	}

	if reconciledUpstreamCount != nil {
		storedAcc.UpstreamUnadoptedCount = 0
		if *reconciledUpstreamCount == 0 && len(active) == 0 {
			storedAcc.UpstreamAssignmentsCount = 0
			storedAcc.UpstreamBurnRateCUHr = 0
		} else if *reconciledUpstreamCount > storedAcc.UpstreamAssignmentsCount {
			storedAcc.UpstreamAssignmentsCount = *reconciledUpstreamCount
		}
	}

	effectiveActive := len(active) + storedAcc.UpstreamUnadoptedCount
	var effectiveBurn float64
	switch {
	case effectiveActive == 0:
		effectiveBurn = 0
	case storedAcc.UpstreamBurnRateCUHr > 0 && storedAcc.UpstreamAssignmentsCount > 0:
		if effectiveActive == storedAcc.UpstreamAssignmentsCount {
			effectiveBurn = storedAcc.UpstreamBurnRateCUHr
		} else if storedAcc.UpstreamUnadoptedCount > 0 {
			effectiveBurn = storedAcc.UpstreamBurnRateCUHr + localBurn
		} else if effectiveActive > storedAcc.UpstreamAssignmentsCount {
			effectiveBurn = storedAcc.UpstreamBurnRateCUHr + postPollManagedBurn
		} else {
			effectiveBurn = localBurn
		}
	default:
		effectiveBurn = localBurn
	}

	prevActive := storedAcc.ActiveAssignments
	storedAcc.ActiveAssignments = effectiveActive
	storedAcc.LiveBurnRateCUHr = math.Round(effectiveBurn*100) / 100
	storedAcc.ActiveSessionSummary = strings.Join(summaries, " + ")

	if effectiveActive < prevActive && storedAcc.Health == models.HealthMaxConcurrency {
		storedAcc.CooldownUntil = nil
		storedAcc.HealthReason = ""
	}
	hasActiveCooldown := storedAcc.CooldownUntil != nil && now.Before(*storedAcc.CooldownUntil)
	if effectiveActive == 0 {
		if storedAcc.Health == models.HealthActiveWorking ||
			(storedAcc.Health == models.HealthMaxConcurrency && !hasActiveCooldown) {
			storedAcc.Health = models.HealthHealthy
		}
	} else {
		if storedAcc.MaxConcurrentVMs > 0 && effectiveActive >= storedAcc.MaxConcurrentVMs {
			storedAcc.Health = models.HealthMaxConcurrency
		} else if storedAcc.Health == models.HealthHealthy ||
			storedAcc.Health == models.HealthActiveWorking ||
			(storedAcc.Health == models.HealthMaxConcurrency && !hasActiveCooldown) {
			storedAcc.Health = models.HealthActiveWorking
		}
	}

	storedAcc.UpdatedAt = now
	_ = e.st.SaveAccount(ctx, storedAcc)
	e.localAcctMu.Unlock()
	e.publishEvent(models.WSEventAccountUpdated, storedAcc)
}

func (e *Engine) lookupAccountBestEffort(ctx context.Context, accountID string) *models.Account {
	if accountID == "" {
		return nil
	}
	if e.pool != nil {
		if a, err := e.pool.GetAccount(ctx, accountID); err == nil && a != nil {
			return a
		}
	}
	if e.st != nil {
		if a, err := e.st.GetAccount(ctx, accountID); err == nil && a != nil {
			return a
		}
	}
	return nil
}

func (e *Engine) markGPUEntitlementSafe(
	ctx context.Context,
	accountID string,
	tier models.AcceleratorType,
	status models.GPUEntitlementStatus,
	reason string,
	cooldown time.Duration,
) {
	if accountID == "" {
		return
	}
	if e.pool != nil {
		_ = e.pool.MarkGPUEntitlement(ctx, accountID, tier, status, reason, cooldown)
		return
	}
	if e.st == nil {
		return
	}
	e.localAcctMu.Lock()
	defer e.localAcctMu.Unlock()
	acc, err := e.st.GetAccount(ctx, accountID)
	if err != nil || acc == nil {
		return
	}
	if acc.GPUEntitlements == nil {
		acc.GPUEntitlements = make(map[models.AcceleratorType]models.GPUEntitlement)
	}
	now := time.Now().UTC()
	ent := acc.GPUEntitlements[tier]
	ent.Accelerator = tier
	ent.Status = status
	ent.Reason = reason
	ent.VerifiedAt = &now
	if cooldown > 0 {
		until := now.Add(cooldown)
		ent.CooldownUntil = &until
	} else {
		ent.CooldownUntil = nil
	}
	acc.GPUEntitlements[tier] = ent
	_ = e.st.SaveAccount(ctx, acc)
}

func (e *Engine) markAccountHealthSafe(
	ctx context.Context,
	accountID string,
	health models.AccountHealth,
	reason string,
	cooldown time.Duration,
) {
	if accountID == "" {
		return
	}
	if e.pool != nil {
		_ = e.pool.MarkAccountHealth(ctx, accountID, health, reason, cooldown)
		return
	}
	if e.st == nil {
		return
	}
	e.localAcctMu.Lock()
	defer e.localAcctMu.Unlock()
	acc, err := e.st.GetAccount(ctx, accountID)
	if err != nil || acc == nil {
		return
	}
	acc.Health = health
	acc.HealthReason = reason
	if cooldown > 0 {
		until := time.Now().UTC().Add(cooldown)
		acc.CooldownUntil = &until
	} else {
		acc.CooldownUntil = nil
	}
	_ = e.st.SaveAccount(ctx, acc)
}

func (e *Engine) publishEvent(evType models.WSEventType, payload any) {
	if e.hub == nil {
		return
	}
	if sess, ok := payload.(*models.RuntimeSession); ok && sess != nil {
		copy := *sess
		PopulateSessionLeaseState(&copy, warmPoolNow())
		payload = &copy
	}
	e.hub.Publish(models.WSEvent{
		Type:      evType,
		Timestamp: time.Now().UTC(),
		Payload:   payload,
	})
}

func (e *Engine) publishStreamChunk(
	sess *models.RuntimeSession,
	stream string,
	text string,
	rich *models.KernelRichOutput,
) {
	if e.hub == nil || sess == nil {
		return
	}
	chunk := models.SessionStreamChunk{
		SessionID:    sess.ID,
		ExperimentID: sess.ExperimentID,
		ShardIndex:   sess.ShardIndex,
		Stream:       stream,
		Text:         text,
		RichOutput:   rich,
		Timestamp:    time.Now().UTC(),
	}
	e.hub.Publish(models.WSEvent{
		Type:      models.WSEventSessionOutput,
		Timestamp: chunk.Timestamp,
		Payload:   chunk,
	})
}

func computeUptimeSec(sess *models.RuntimeSession) int64 {
	if sess == nil || sess.CreatedAt.IsZero() {
		return 0
	}
	end := time.Now().UTC()
	if sess.StoppedAt != nil && !sess.StoppedAt.IsZero() {
		end = *sess.StoppedAt
	}
	sec := int64(end.Sub(sess.CreatedAt).Seconds())
	if sec < 0 {
		return 0
	}
	return sec
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
