package browserbridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/colabhive/colabhive/internal/models"
)

const (
	pairingCodePrefix  = "bbp_"
	connectionIDPrefix = "bbc_"
	jobIDPrefix        = "bbj_"
	releaseIDPrefix    = "bbr_"
	maxPairingEntries  = 4096
	maxRecentJobs      = 20
	writeDeadline      = 10 * time.Second
	handshakeTimeout   = 15 * time.Second
	cancelGracePeriod  = 6 * time.Second
	releaseTimeout     = 15 * time.Second
)

// Config configures a browser bridge Service.
type Config struct {
	Version                string
	BaseURL                string // http(s)://host:port used to derive ws_url / pairing_url
	Store                  AccountLookup
	PairingTTL             time.Duration
	JobTimeout             time.Duration
	HeartbeatInterval      time.Duration
	AllowInsecureProxyURLs bool // test-only: bypasses *.colab.dev HTTPS allowlist for httptest servers
	Now                    func() time.Time
	Logf                   func(format string, args ...any)
}

type pairingEntry struct {
	grant PairingGrant
}

type connEntry struct {
	id           string
	accountID    string
	accountEmail string
	origin       string
	connector    string
	version      string
	pageURL      string
	caps         Capabilities
	conn         *websocket.Conn
	connectedAt  time.Time
	lastSeenNano atomic.Int64
	closed       atomic.Bool
	writeMu      sync.Mutex

	// Guarded by Service.mu.
	currentJobID string
}

func (c *connEntry) touch(now time.Time) {
	c.lastSeenNano.Store(now.UnixNano())
}

func (c *connEntry) lastSeen() time.Time {
	n := c.lastSeenNano.Load()
	if n <= 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

func (c *connEntry) writeJSON(v any) error {
	if c == nil || c.conn == nil {
		return errors.New("browser bridge: nil connection")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return errors.New("browser bridge: connection closed")
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(writeDeadline))
	return c.conn.WriteJSON(v)
}

func (c *connEntry) sendError(code, message string) {
	_ = c.writeJSON(map[string]any{
		"type":    MsgError,
		"code":    code,
		"message": message,
	})
}

func (c *connEntry) closeWith(code int, reason string) {
	if c == nil {
		return
	}
	if c.closed.Swap(true) {
		return
	}
	c.writeMu.Lock()
	if c.conn != nil {
		_ = c.conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(code, reason),
			time.Now().Add(2*time.Second),
		)
	}
	c.writeMu.Unlock()
	if c.conn != nil {
		_ = c.conn.Close()
	}
}

type jobEntry struct {
	id        string
	connID    string
	accountID string
	req       GrabRequest
	resultCh  chan *GrabResult
	cancelled atomic.Bool
}

type releaseEntry struct {
	id       string
	connID   string
	endpoint string
	resultCh chan ReleaseResult
}

// Service owns browser connector connections, pairing codes, and in-flight jobs.
type Service struct {
	cfg Config

	mu            sync.Mutex
	closed        bool
	pairings      map[string]pairingEntry
	conns         map[string]*connEntry
	connByAccount map[string]*connEntry
	jobs          map[string]*jobEntry
	releases      map[string]*releaseEntry
	recentJobs    []JobRecord

	wg        sync.WaitGroup
	closeCh   chan struct{}
	closeOnce sync.Once
}

// NewService creates a browser bridge service with safe defaults.
func NewService(cfg Config) *Service {
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = "1.5.0"
	}
	if cfg.PairingTTL <= 0 {
		cfg.PairingTTL = DefaultPairingTTL
	}
	if cfg.JobTimeout <= 0 {
		cfg.JobTimeout = DefaultJobTimeout
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = DefaultHeartbeatInterval
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	return &Service{
		cfg:           cfg,
		pairings:      make(map[string]pairingEntry),
		conns:         make(map[string]*connEntry),
		connByAccount: make(map[string]*connEntry),
		jobs:          make(map[string]*jobEntry),
		releases:      make(map[string]*releaseEntry),
		closeCh:       make(chan struct{}),
	}
}

func (s *Service) now() time.Time {
	return s.cfg.Now().UTC()
}

func (s *Service) logf(format string, args ...any) {
	if s != nil && s.cfg.Logf != nil {
		s.cfg.Logf(format, args...)
	}
}

func (s *Service) wsURL() string {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.BaseURL), "/")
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

func (s *Service) pairingURL(code string) string {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.BaseURL), "/")
	if base == "" {
		return ""
	}
	return base + "/connect/browser?code=" + url.QueryEscape(code)
}

func hashPairingCode(code string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(code)))
	return hex.EncodeToString(sum[:])
}

func randomToken(bytesLen int) (string, error) {
	buf := make([]byte, bytesLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func newPrefixedID(prefix string) (string, error) {
	tok, err := randomToken(9)
	if err != nil {
		return "", err
	}
	return prefix + tok, nil
}

// CreatePairingToken issues a single-use pairing code. When AccountID is set, the
// connector is bound to that account (and its page email must match if reported).
func (s *Service) CreatePairingToken(ctx context.Context, req PairingRequest) (*PairingInfo, error) {
	if s == nil {
		return nil, newBridgeError(CodeServiceClosed, "browser bridge unavailable")
	}
	connector := NormalizeConnector(req.Connector)
	switch connector {
	case "", ConnectorExtension, ConnectorDesktopCDP:
	default:
		return nil, newBridgeError(CodeBadRequest, fmt.Sprintf("unsupported connector %q", req.Connector))
	}

	ttl := s.cfg.PairingTTL
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	}
	if ttl < minPairingTTL {
		ttl = minPairingTTL
	}
	if ttl > maxPairingTTL {
		ttl = maxPairingTTL
	}

	now := s.now()
	grant := PairingGrant{
		Connector:      connector,
		ExpectedOrigin: strings.TrimSpace(req.ExpectedOrigin),
		CreatedAt:      now,
		ExpiresAt:      now.Add(ttl),
	}
	if accountID := strings.TrimSpace(req.AccountID); accountID != "" {
		acc, err := s.lookupAccountByID(ctx, accountID)
		if err != nil {
			return nil, err
		}
		grant.AccountID = acc.ID
		grant.ExpectedEmail = strings.TrimSpace(acc.Email)
	} else if email := strings.TrimSpace(req.AccountEmail); email != "" {
		acc, err := s.lookupAccountByEmail(ctx, email)
		if err != nil {
			return nil, err
		}
		grant.AccountID = acc.ID
		grant.ExpectedEmail = strings.TrimSpace(acc.Email)
	}
	grantID, err := newPrefixedID("bbpg_")
	if err != nil {
		return nil, newBridgeError(CodeServiceClosed, "failed to generate pairing id")
	}
	grant.ID = grantID

	code := ""
	for attempt := 0; attempt < 4; attempt++ {
		raw, rErr := randomToken(24)
		if rErr != nil {
			return nil, newBridgeError(CodeServiceClosed, "failed to generate pairing code")
		}
		code = pairingCodePrefix + raw
		key := hashPairingCode(code)
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, newBridgeError(CodeServiceClosed, "browser bridge shutting down")
		}
		s.prunePairingsLocked(now)
		if _, exists := s.pairings[key]; exists {
			s.mu.Unlock()
			continue
		}
		if len(s.pairings) >= maxPairingEntries {
			s.evictOldestPairingLocked()
		}
		s.pairings[key] = pairingEntry{grant: grant}
		s.mu.Unlock()
		return &PairingInfo{
			Code:         code,
			WSURL:        s.wsURL(),
			PairingURL:   s.pairingURL(code),
			ExpiresAt:    grant.ExpiresAt,
			ExpiresInSec: int(ttl / time.Second),
			AccountID:    grant.AccountID,
			Connector:    connector,
		}, nil
	}
	return nil, newBridgeError(CodeServiceClosed, "failed to allocate unique pairing code")
}

// ConsumePairingToken validates and atomically burns a single-use pairing code.
func (s *Service) ConsumePairingToken(code string) (PairingGrant, bool) {
	grant, ok, _ := s.ConsumePairingTokenForOrigin(code, "")
	return grant, ok
}

// ConsumePairingTokenForOrigin validates a single-use pairing code against the caller's Origin.
// If the grant is bound to an ExpectedOrigin and the caller's Origin does not match, it returns
// (zero, false, true) WITHOUT consuming the token so an untrusted peer cannot burn a valid code.
func (s *Service) ConsumePairingTokenForOrigin(code, origin string) (PairingGrant, bool, bool) {
	if s == nil || strings.TrimSpace(code) == "" {
		return PairingGrant{}, false, false
	}
	key := hashPairingCode(code)
	now := s.now()
	origin = strings.TrimSpace(origin)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return PairingGrant{}, false, false
	}
	ent, ok := s.pairings[key]
	if !ok {
		return PairingGrant{}, false, false
	}
	if !now.Before(ent.grant.ExpiresAt) {
		delete(s.pairings, key)
		return PairingGrant{}, false, false
	}
	if ent.grant.ExpectedOrigin != "" && !strings.EqualFold(origin, ent.grant.ExpectedOrigin) {
		return PairingGrant{}, false, true
	}
	delete(s.pairings, key)
	grant := ent.grant
	grant.ConnectedOrigin = origin
	return grant, true, false
}

// ActiveOriginForAccount returns the HTTP Origin of the live connector bound to accountID, if any.
func (s *Service) ActiveOriginForAccount(accountID string) string {
	if s == nil || strings.TrimSpace(accountID) == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.connByAccount[strings.TrimSpace(accountID)]
	if entry == nil || entry.closed.Load() {
		return ""
	}
	return strings.TrimSpace(entry.origin)
}

func (s *Service) prunePairingsLocked(now time.Time) {
	for k, ent := range s.pairings {
		if !now.Before(ent.grant.ExpiresAt) {
			delete(s.pairings, k)
		}
	}
}

func (s *Service) evictOldestPairingLocked() {
	var oldestKey string
	var oldest time.Time
	for k, ent := range s.pairings {
		if oldestKey == "" || ent.grant.CreatedAt.Before(oldest) {
			oldestKey = k
			oldest = ent.grant.CreatedAt
		}
	}
	if oldestKey != "" {
		delete(s.pairings, oldestKey)
	}
}

func (s *Service) lookupAccountByID(ctx context.Context, id string) (*models.Account, error) {
	if s.cfg.Store == nil {
		return nil, newBridgeError(CodeAccountNotFound, "account lookup unavailable")
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	acc, err := s.cfg.Store.GetAccount(lookupCtx, strings.TrimSpace(id))
	if err != nil || acc == nil || strings.TrimSpace(acc.ID) == "" {
		return nil, newBridgeError(CodeAccountNotFound, fmt.Sprintf("account %q not found", id))
	}
	if acc.EffectiveProvider() != models.ProviderColab {
		return nil, newBridgeError(CodeAccountNotFound, fmt.Sprintf("account %q is not a Colab account", id))
	}
	return acc, nil
}

func (s *Service) lookupAccountByEmail(ctx context.Context, email string) (*models.Account, error) {
	if s.cfg.Store == nil {
		return nil, newBridgeError(CodeAccountNotFound, "account lookup unavailable")
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	acc, err := s.cfg.Store.GetAccountByEmail(lookupCtx, strings.TrimSpace(email))
	if err != nil || acc == nil || strings.TrimSpace(acc.ID) == "" {
		return nil, newBridgeError(CodeAccountNotFound, fmt.Sprintf("account for %q not found in pool", email))
	}
	if acc.EffectiveProvider() != models.ProviderColab {
		return nil, newBridgeError(CodeAccountNotFound, fmt.Sprintf("account %q is not a Colab account", email))
	}
	return acc, nil
}

func (s *Service) resolveHelloAccount(ctx context.Context, grant PairingGrant, hello HelloMessage) (*models.Account, *Error) {
	helloEmail := strings.TrimSpace(hello.Email)
	if grant.AccountID != "" {
		acc, err := s.lookupAccountByID(ctx, grant.AccountID)
		if err != nil {
			return nil, asBridgeError(err, CodeAccountNotFound)
		}
		if grant.ExpectedEmail != "" {
			if helloEmail == "" {
				return nil, newBridgeError(CodeAccountMismatch,
					fmt.Sprintf("browser page did not report a signed-in Google email (expected %s); sign in to Google Colab and reconnect", grant.ExpectedEmail))
			}
			if !strings.EqualFold(helloEmail, grant.ExpectedEmail) {
				return nil, newBridgeError(CodeAccountMismatch,
					fmt.Sprintf("browser is signed in as %s but the selected ColabHive account is %s", helloEmail, grant.ExpectedEmail))
			}
		}
		return acc, nil
	}
	if helloEmail == "" {
		return nil, newBridgeError(CodeAccountMismatch, "connector hello must include the signed-in Google account email for a generic pairing code")
	}
	acc, err := s.lookupAccountByEmail(ctx, helloEmail)
	if err != nil {
		return nil, asBridgeError(err, CodeAccountNotFound)
	}
	return acc, nil
}

func asBridgeError(err error, fallbackCode string) *Error {
	if err == nil {
		return nil
	}
	var be *Error
	if errors.As(err, &be) && be != nil {
		return be
	}
	return &Error{Code: fallbackCode, Message: err.Error(), Cause: err}
}

func sendErrorFrame(conn *websocket.Conn, code, message string) {
	if conn == nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(writeDeadline))
	_ = conn.WriteJSON(map[string]any{
		"type":    "error",
		"code":    code,
		"message": message,
	})
}

// ServeConn runs the WebSocket session for one connector after pairing-token redemption.
func (s *Service) ServeConn(ctx context.Context, conn *websocket.Conn, grant PairingGrant, remote string) {
	if s == nil || conn == nil {
		if conn != nil {
			_ = conn.Close()
		}
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.Close()
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()

	conn.SetReadLimit(MaxWireMessageBytes)
	_ = conn.SetReadDeadline(time.Now().Add(handshakeTimeout))
	mt, raw, err := conn.ReadMessage()
	if err != nil || (mt != websocket.TextMessage && mt != websocket.BinaryMessage) {
		sendErrorFrame(conn, CodeProtocolError, "expected hello frame")
		_ = conn.Close()
		return
	}
	header, hErr := DecodeHeader(raw)
	if hErr != nil || header.Type != MsgHello {
		sendErrorFrame(conn, CodeProtocolError, "first frame must be hello")
		_ = conn.Close()
		return
	}
	var hello HelloMessage
	if err := json.Unmarshal(raw, &hello); err != nil {
		sendErrorFrame(conn, CodeProtocolError, "malformed hello frame")
		_ = conn.Close()
		return
	}
	if hello.Protocol != ProtocolVersion {
		sendErrorFrame(conn, CodeUnsupportedProto, fmt.Sprintf("protocol %d not supported (want %d)", hello.Protocol, ProtocolVersion))
		_ = conn.Close()
		return
	}
	connector := NormalizeConnector(hello.Connector)
	if connector != ConnectorExtension && connector != ConnectorDesktopCDP {
		sendErrorFrame(conn, CodeProtocolError, fmt.Sprintf("unsupported connector %q", hello.Connector))
		_ = conn.Close()
		return
	}
	if grant.Connector != "" && connector != grant.Connector {
		sendErrorFrame(conn, CodeAccountMismatch, fmt.Sprintf("pairing code is for connector %q, got %q", grant.Connector, connector))
		_ = conn.Close()
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	acc, accErr := s.resolveHelloAccount(ctx, grant, hello)
	if accErr != nil {
		sendErrorFrame(conn, accErr.Code, accErr.Message)
		_ = conn.Close()
		return
	}

	connID, err := newPrefixedID(connectionIDPrefix)
	if err != nil {
		sendErrorFrame(conn, CodeServiceClosed, "failed to allocate connection id")
		_ = conn.Close()
		return
	}
	now := s.now()
	entry := &connEntry{
		id:           connID,
		accountID:    acc.ID,
		accountEmail: acc.Email,
		origin:       strings.TrimSpace(grant.ConnectedOrigin),
		connector:    connector,
		version:      strings.TrimSpace(hello.Version),
		pageURL:      truncate(hello.PageURL, 512),
		caps:         sanitizeCapabilities(hello.Capabilities),
		conn:         conn,
		connectedAt:  now,
	}
	entry.touch(now)

	var replaced *connEntry
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		sendErrorFrame(conn, CodeServiceClosed, "browser bridge shutting down")
		_ = conn.Close()
		return
	}
	if existing := s.connByAccount[acc.ID]; existing != nil {
		replaced = existing
		s.detachConnLocked(existing, CodeDisconnected, "replaced by a newer browser connection")
	}
	s.conns[connID] = entry
	s.connByAccount[acc.ID] = entry
	s.mu.Unlock()
	if replaced != nil {
		replaced.closeWith(websocket.CloseNormalClosure, "replaced by newer browser connection")
	}

	ack := HelloAckMessage{
		Type:          MsgHelloAck,
		Protocol:      ProtocolVersion,
		ConnectionID:  connID,
		ServerVersion: s.cfg.Version,
		HeartbeatSec:  int(s.cfg.HeartbeatInterval / time.Second),
		AccountID:     acc.ID,
		AccountEmail:  acc.Email,
	}
	if err := entry.writeJSON(ack); err != nil {
		s.cleanupConn(entry)
		entry.closeWith(websocket.CloseInternalServerErr, "failed to send hello_ack")
		return
	}

	done := make(chan struct{})
	var doneOnce sync.Once
	stop := func() { doneOnce.Do(func() { close(done) }) }

	// Heartbeat writer: JSON ping keeps browser tabs/extensions alive and detects dead peers.
	go func() {
		ticker := time.NewTicker(s.cfg.HeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				entry.closeWith(websocket.CloseGoingAway, "server request context canceled")
				return
			case <-ticker.C:
				if err := entry.writeJSON(map[string]any{
					"type": MsgPing,
					"ts":   s.now().UnixMilli(),
				}); err != nil {
					entry.closeWith(websocket.CloseAbnormalClosure, "heartbeat write failed")
					return
				}
			}
		}
	}()

	readTimeout := 3 * s.cfg.HeartbeatInterval
	if readTimeout < 30*time.Second {
		readTimeout = 30 * time.Second
	}

	defer func() {
		stop()
		s.cleanupConn(entry)
		entry.closeWith(websocket.CloseNormalClosure, "connection closed")
	}()

	for {
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		msgType, frame, readErr := conn.ReadMessage()
		if readErr != nil {
			return
		}
		if msgType != websocket.TextMessage && msgType != websocket.BinaryMessage {
			continue
		}
		entry.touch(s.now())
		hdr, dErr := DecodeHeader(frame)
		if dErr != nil {
			entry.sendError(CodeProtocolError, "malformed json frame")
			return
		}
		switch hdr.Type {
		case MsgPong:
			// liveness already refreshed above
		case MsgGrabProgress:
			var prog GrabProgress
			if json.Unmarshal(frame, &prog) == nil && strings.TrimSpace(prog.JobID) != "" {
				s.recordJobProgress(prog.JobID, prog.Phase, prog.Message)
				s.logf("browser bridge[%s]: progress job=%s phase=%s target=%s msg=%s", entry.accountEmail, prog.JobID, prog.Phase, prog.Target, prog.Message)
			}
		case MsgGrabResult:
			var res GrabResult
			if uErr := json.Unmarshal(frame, &res); uErr != nil {
				entry.sendError(CodeProtocolError, "malformed grab_result")
				return
			}
			s.handleGrabResult(entry, &res)
		case MsgReleaseResult:
			var res ReleaseResult
			if uErr := json.Unmarshal(frame, &res); uErr != nil {
				entry.sendError(CodeProtocolError, "malformed release_result")
				return
			}
			s.handleReleaseResult(entry, &res)
		case MsgHello:
			// Duplicate hello is a protocol violation; keep the original binding.
			entry.sendError(CodeProtocolError, "duplicate hello frame")
			return
		case MsgError:
			// Optional connector diagnostics; never fatal.
			s.logf("browser bridge[%s]: connector error frame", entry.accountEmail)
		default:
			// Forward-compatible: ignore unknown frame types.
		}
	}
}

func sanitizeCapabilities(caps Capabilities) Capabilities {
	out := Capabilities{}
	seen := make(map[string]bool)
	for _, a := range caps.Accelerators {
		if n, ok := NormalizeAccelerator(a); ok && !seen[n] {
			seen[n] = true
			out.Accelerators = append(out.Accelerators, n)
		}
	}
	seenShape := make(map[string]bool)
	for _, s := range caps.A100Shapes {
		shape := strings.ToLower(strings.TrimSpace(s))
		if shape == "standard" || shape == "high_ram" || shape == "hm" || shape == "s" {
			if shape == "hm" {
				shape = "high_ram"
			}
			if shape == "s" {
				shape = "standard"
			}
			if !seenShape[shape] {
				seenShape[shape] = true
				out.A100Shapes = append(out.A100Shapes, shape)
			}
		}
	}
	return out
}

func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}

func (s *Service) handleGrabResult(entry *connEntry, res *GrabResult) {
	if entry == nil || res == nil {
		return
	}
	jobID := strings.TrimSpace(res.JobID)
	s.mu.Lock()
	job := s.jobs[jobID]
	if job == nil || job.connID != entry.id {
		s.mu.Unlock()
		// Late/orphan ready result: ask the connector to release the VM so it cannot leak.
		if strings.EqualFold(res.Status, "ready") && strings.TrimSpace(res.Endpoint) != "" {
			s.sendReleaseAsync(entry, strings.TrimSpace(res.Endpoint))
		}
		return
	}
	select {
	case job.resultCh <- res:
	default:
	}
	s.mu.Unlock()
}

func (s *Service) handleReleaseResult(entry *connEntry, res *ReleaseResult) {
	if entry == nil || res == nil {
		return
	}
	id := strings.TrimSpace(res.RequestID)
	s.mu.Lock()
	rel := s.releases[id]
	if rel == nil || rel.connID != entry.id {
		s.mu.Unlock()
		return
	}
	delete(s.releases, id)
	s.mu.Unlock()
	select {
	case rel.resultCh <- *res:
	default:
	}
}

func (s *Service) detachConnLocked(entry *connEntry, jobCode, jobMsg string) {
	if entry == nil {
		return
	}
	if s.conns[entry.id] == entry {
		delete(s.conns, entry.id)
	}
	if s.connByAccount[entry.accountID] == entry {
		delete(s.connByAccount, entry.accountID)
	}
	entry.currentJobID = ""
	for id, job := range s.jobs {
		if job.connID != entry.id {
			continue
		}
		delete(s.jobs, id)
		select {
		case job.resultCh <- &GrabResult{
			Type:         MsgGrabResult,
			JobID:        job.id,
			Status:       "failed",
			ErrorCode:    jobCode,
			ErrorMessage: jobMsg,
		}:
		default:
		}
	}
	for id, rel := range s.releases {
		if rel.connID != entry.id {
			continue
		}
		delete(s.releases, id)
		select {
		case rel.resultCh <- ReleaseResult{Type: MsgReleaseResult, RequestID: rel.id, OK: false, Error: jobMsg}:
		default:
		}
	}
}

func (s *Service) cleanupConn(entry *connEntry) {
	if entry == nil {
		return
	}
	s.mu.Lock()
	s.detachConnLocked(entry, CodeDisconnected, "browser connector disconnected")
	s.mu.Unlock()
}

// Connected reports whether an account currently has a live browser connector.
func (s *Service) Connected(accountID string) bool {
	if s == nil || strings.TrimSpace(accountID) == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	entry := s.connByAccount[strings.TrimSpace(accountID)]
	return entry != nil && !entry.closed.Load()
}

// Allocate dispatches one high-tier allocation job to the account's browser connector.
func (s *Service) Allocate(ctx context.Context, req GrabRequest) (*GrabResult, error) {
	if s == nil {
		return nil, newBridgeError(CodeServiceClosed, "browser bridge unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ValidateGrabRequest(&req); err != nil {
		return nil, err
	}
	if !SupportedAccelerator(req.Accelerator) {
		return nil, newBridgeError(CodeUnsupported, fmt.Sprintf("browser bridge does not allocate %s", req.Accelerator))
	}
	accountID := strings.TrimSpace(req.AccountID)
	if accountID == "" {
		return nil, newBridgeError(CodeBadRequest, "grab request missing account_id")
	}

	timeout := s.cfg.JobTimeout
	if req.TimeoutSec > 0 {
		timeout = time.Duration(req.TimeoutSec) * time.Second
	}
	if timeout > maxJobTimeout {
		timeout = maxJobTimeout
	}
	if timeout < minJobTimeout {
		timeout = minJobTimeout
	}
	req.TimeoutSec = int(timeout / time.Second)

	jobID, err := newPrefixedID(jobIDPrefix)
	if err != nil {
		return nil, newBridgeError(CodeServiceClosed, "failed to allocate job id")
	}
	job := &jobEntry{
		id:        jobID,
		accountID: accountID,
		req:       req,
		resultCh:  make(chan *GrabResult, 1),
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, newBridgeError(CodeServiceClosed, "browser bridge shutting down")
	}
	entry := s.connByAccount[accountID]
	if entry == nil || entry.closed.Load() {
		s.mu.Unlock()
		return nil, newBridgeError(CodeNotConnected, fmt.Sprintf("no browser connector connected for account %s", accountID))
	}
	if entry.currentJobID != "" {
		s.mu.Unlock()
		return nil, newBridgeError(CodeConnectorBusy, "browser connector is already servicing another grab job")
	}
	entry.currentJobID = jobID
	job.connID = entry.id
	s.jobs[jobID] = job
	s.recordJobStartLocked(JobRecord{
		JobID:               jobID,
		AccountID:           entry.accountID,
		AccountEmail:        entry.accountEmail,
		Accelerator:         req.Accelerator,
		AllowedAccelerators: append([]string(nil), req.AllowedAccelerators...),
		MachineShape:        req.MachineShape,
		Status:              "running",
		StartedAt:           s.now(),
	})
	s.mu.Unlock()

	wire := GrabRequest{
		Type:                MsgGrabRequest,
		JobID:               jobID,
		Accelerator:         req.Accelerator,
		AllowedAccelerators: append([]string(nil), req.AllowedAccelerators...),
		MachineShape:        req.MachineShape,
		MinVRAMGB:           req.MinVRAMGB,
		TimeoutSec:          req.TimeoutSec,
		NotebookHash:        req.NotebookHash,
	}
	if err := entry.writeJSON(wire); err != nil {
		s.finishJob(jobID, entry.id)
		s.recordJobEnd(jobID, "failed", "", "", CodeDisconnected, "failed to send grab_request to browser connector")
		return nil, &Error{Code: CodeDisconnected, Message: "failed to send grab_request to browser connector", Cause: err}
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var res *GrabResult
	timedOut := false
	select {
	case res = <-job.resultCh:
	case <-waitCtx.Done():
		if ctx.Err() == nil && errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			timedOut = true
		}
	}

	// A result racing with cancellation/timeout must still be handled safely:
	// - If parent ctx was cancelled, release any racing ready result and return cancellation.
	// - If only the job timeout expired AFTER a result already arrived on job.resultCh,
	//   process that valid result instead of discarding a hard-won GPU!
	if ctx.Err() != nil || (waitCtx.Err() != nil && res == nil) {
		if res != nil {
			s.finishJob(jobID, entry.id)
			if strings.EqualFold(res.Status, "ready") && strings.TrimSpace(res.Endpoint) != "" {
				s.sendReleaseAsync(entry, strings.TrimSpace(res.Endpoint))
			}
			s.recordJobEnd(jobID, "cancelled", res.Accelerator, res.Endpoint, CodeCancelled, ctx.Err().Error())
			return nil, ctx.Err()
		}
		cErr := s.cancelJob(ctx, entry, job, timeout, timedOut)
		code := ErrorCode(cErr)
		st := "cancelled"
		if timedOut {
			st = "failed"
		}
		errMsg := ""
		if cErr != nil {
			errMsg = cErr.Error()
		}
		s.recordJobEnd(jobID, st, "", "", code, errMsg)
		return nil, cErr
	}

	s.finishJob(jobID, entry.id)
	if res == nil {
		s.recordJobEnd(jobID, "failed", "", "", CodePageError, "browser connector returned an empty result")
		return nil, newBridgeError(CodePageError, "browser connector returned an empty result")
	}
	outRes, procErr := s.processResult(ctx, entry, &req, res)
	if procErr != nil {
		st := "failed"
		if ErrorCode(procErr) == CodeCancelled {
			st = "cancelled"
		}
		s.recordJobEnd(jobID, st, res.Accelerator, firstNonEmpty(res.Endpoint, res.ManagedID), ErrorCode(procErr), procErr.Error())
		return nil, procErr
	}
	s.recordJobEnd(jobID, "ready", outRes.Accelerator, outRes.Endpoint, "", "")
	return outRes, nil
}

func (s *Service) finishJob(jobID, connID string) {
	s.mu.Lock()
	delete(s.jobs, jobID)
	if entry := s.conns[connID]; entry != nil && entry.currentJobID == jobID {
		entry.currentJobID = ""
	}
	s.mu.Unlock()
}

func (s *Service) cancelJob(parentCtx context.Context, entry *connEntry, job *jobEntry, timeout time.Duration, timedOut bool) error {
	job.cancelled.Store(true)
	_ = entry.writeJSON(CancelGrab{Type: MsgCancelGrab, JobID: job.id})
	graceTimer := time.NewTimer(cancelGracePeriod)
	defer graceTimer.Stop()

	var late *GrabResult
	select {
	case late = <-job.resultCh:
	case <-graceTimer.C:
	}
	s.finishJob(job.id, entry.id)
	if late != nil && strings.EqualFold(late.Status, "ready") && strings.TrimSpace(late.Endpoint) != "" {
		s.sendReleaseAsync(entry, strings.TrimSpace(late.Endpoint))
	}
	if parentCtx != nil && parentCtx.Err() != nil {
		return parentCtx.Err()
	}
	if timedOut {
		return newBridgeError(CodeTimeout, fmt.Sprintf("browser allocation timed out after %s", timeout))
	}
	return newBridgeError(CodeCancelled, "browser allocation cancelled")
}

func (s *Service) processResult(ctx context.Context, entry *connEntry, req *GrabRequest, res *GrabResult) (*GrabResult, error) {
	status := strings.ToLower(strings.TrimSpace(res.Status))
	switch status {
	case "ready":
		if err := s.validateReadyResult(req, res); err != nil {
			if endpoint := strings.TrimSpace(firstNonEmpty(res.Endpoint, res.ManagedID)); endpoint != "" {
				relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
				_ = s.releaseOnConn(relCtx, entry, endpoint)
				cancel()
			}
			return nil, err
		}
		res.Type = MsgGrabResult
		res.Status = "ready"
		res.Endpoint = strings.TrimSpace(firstNonEmpty(res.Endpoint, res.ManagedID))
		res.ManagedID = strings.TrimSpace(firstNonEmpty(res.ManagedID, res.Endpoint))
		actualAcc := strings.ToUpper(strings.TrimSpace(res.Accelerator))
		if actualAcc == "" {
			actualAcc = req.Accelerator
		} else if norm, ok := NormalizeAccelerator(actualAcc); ok {
			actualAcc = norm
		}
		res.Accelerator = actualAcc
		res.Shape = NormalizeShape(actualAcc, res.Shape)
		if res.RuntimeProxy.TokenExpiresInSec <= 0 {
			res.RuntimeProxy.TokenExpiresInSec = 3600
		}
		return res, nil
	case "failed":
		code := strings.TrimSpace(res.ErrorCode)
		if code == "" {
			code = CodePageError
		}
		return nil, &Error{
			Code:          code,
			Message:       truncate(res.ErrorMessage, 512),
			RetryAfterSec: res.RetryAfterSec,
		}
	case "cancelled":
		return nil, &Error{Code: CodeCancelled, Message: truncate(res.ErrorMessage, 512)}
	default:
		return nil, newBridgeError(CodeProtocolError, fmt.Sprintf("unexpected grab_result status %q", res.Status))
	}
}

func (s *Service) validateReadyResult(req *GrabRequest, res *GrabResult) error {
	if res == nil {
		return newBridgeError(CodePageError, "empty browser result")
	}
	endpoint := strings.TrimSpace(firstNonEmpty(res.Endpoint, res.ManagedID))
	if endpoint == "" || len(endpoint) > 256 {
		return newBridgeError(CodePageError, "browser result missing valid endpoint")
	}
	for _, r := range endpoint {
		if r < 0x21 || r > 0x7e {
			return newBridgeError(CodePageError, "browser result endpoint contains invalid characters")
		}
	}
	if res.RuntimeProxy == nil {
		return newBridgeError(CodePageError, "browser result missing runtime_proxy")
	}
	proxyURL := strings.TrimSpace(res.RuntimeProxy.URL)
	proxyToken := strings.TrimSpace(res.RuntimeProxy.Token)
	if proxyURL == "" || proxyToken == "" {
		return newBridgeError(CodePageError, "browser result missing runtime proxy url/token")
	}
	if s != nil && s.cfg.AllowInsecureProxyURLs {
		u, err := url.Parse(proxyURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return newBridgeError(CodePageError, "browser result has invalid runtime proxy url")
		}
	} else if !IsAllowedRuntimeProxyURL(proxyURL) {
		return newBridgeError(CodePageError, "browser result runtime proxy url must be an HTTPS Google Colab runtime proxy host")
	}
	if len(proxyToken) > 16<<10 {
		return newBridgeError(CodePageError, "browser result runtime proxy token is too large")
	}

	allowedList := req.EffectiveAllowedAccelerators()
	allowedSet := make(map[string]struct{}, len(allowedList))
	for _, a := range allowedList {
		allowedSet[a] = struct{}{}
	}
	actualAcc := req.Accelerator
	if acc := strings.ToUpper(strings.TrimSpace(res.Accelerator)); acc != "" {
		n, ok := NormalizeAccelerator(acc)
		if !ok {
			return newBridgeError(CodePageError, fmt.Sprintf("browser allocated unsupported accelerator %q", res.Accelerator))
		}
		if _, allowed := allowedSet[n]; !allowed {
			return newBridgeError(CodePageError, fmt.Sprintf("browser allocated %s but only %s was allowed", n, strings.Join(allowedList, "/")))
		}
		actualAcc = n
	}
	shape := NormalizeShape(actualAcc, res.Shape)
	if actualAcc == req.Accelerator {
		if actualAcc == "A100" && shape != req.MachineShape {
			return newBridgeError(CodePageError, fmt.Sprintf("browser allocated A100 %s but %s was requested", shape, req.MachineShape))
		}
		if actualAcc != "A100" && shape != "high_ram" {
			return newBridgeError(CodePageError, fmt.Sprintf("browser allocated %s with unexpected shape %q", actualAcc, res.Shape))
		}
	} else {
		// Permitted fallback tier (e.g., G4 -> A100 80GB High-RAM).
		if actualAcc == "A100" && req.MinVRAMGB > 40 && shape != "high_ram" {
			return newBridgeError(CodePageError, fmt.Sprintf("browser fallback allocated A100 %s (40GB) but min_vram_gb=%d was requested", shape, req.MinVRAMGB))
		}
		if (actualAcc == "G4" || actualAcc == "H100") && shape != "high_ram" {
			return newBridgeError(CodePageError, fmt.Sprintf("browser fallback allocated %s with unexpected shape %q", actualAcc, res.Shape))
		}
	}
	if req.MinVRAMGB > 0 && res.VRAMGB > 0 && res.VRAMGB < req.MinVRAMGB-4 {
		return newBridgeError(CodePageError, fmt.Sprintf("browser allocated %dGB VRAM but min_vram_gb=%d was requested", res.VRAMGB, req.MinVRAMGB))
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// Release asks the connector to delete one specific endpoint created by a job.
func (s *Service) Release(ctx context.Context, accountID, endpoint string) error {
	if s == nil {
		return newBridgeError(CodeServiceClosed, "browser bridge unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	accountID = strings.TrimSpace(accountID)
	endpoint = strings.TrimSpace(endpoint)
	if accountID == "" || endpoint == "" {
		return newBridgeError(CodeBadRequest, "release requires account_id and endpoint")
	}
	releaseID, err := newPrefixedID(releaseIDPrefix)
	if err != nil {
		return newBridgeError(CodeServiceClosed, "failed to allocate release id")
	}
	rel := &releaseEntry{
		id:       releaseID,
		endpoint: endpoint,
		resultCh: make(chan ReleaseResult, 1),
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return newBridgeError(CodeServiceClosed, "browser bridge shutting down")
	}
	entry := s.connByAccount[accountID]
	if entry == nil || entry.closed.Load() {
		s.mu.Unlock()
		return newBridgeError(CodeNotConnected, "browser connector not connected")
	}
	rel.connID = entry.id
	s.releases[releaseID] = rel
	s.mu.Unlock()

	if err := entry.writeJSON(ReleaseRequest{Type: MsgReleaseRequest, RequestID: releaseID, Endpoint: endpoint}); err != nil {
		s.mu.Lock()
		delete(s.releases, releaseID)
		s.mu.Unlock()
		return &Error{Code: CodeDisconnected, Message: "failed to send release_request", Cause: err}
	}
	waitCtx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	var res ReleaseResult
	select {
	case res = <-rel.resultCh:
	case <-waitCtx.Done():
		s.mu.Lock()
		delete(s.releases, releaseID)
		s.mu.Unlock()
		return &Error{Code: CodeReleaseFailed, Message: "timed out waiting for connector release_result", Cause: waitCtx.Err()}
	}
	if !res.OK {
		return &Error{Code: CodeReleaseFailed, Message: truncate(firstNonEmpty(res.Error, "connector failed to release endpoint"), 512)}
	}
	return nil
}

func (s *Service) sendReleaseAsync(entry *connEntry, endpoint string) {
	if entry == nil || strings.TrimSpace(endpoint) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
		defer cancel()
		_ = s.releaseOnConn(ctx, entry, endpoint)
	}()
}

func (s *Service) releaseOnConn(ctx context.Context, entry *connEntry, endpoint string) error {
	if entry == nil || entry.closed.Load() {
		return newBridgeError(CodeNotConnected, "browser connector not connected")
	}
	releaseID, err := newPrefixedID(releaseIDPrefix)
	if err != nil {
		return err
	}
	rel := &releaseEntry{
		id:       releaseID,
		connID:   entry.id,
		endpoint: endpoint,
		resultCh: make(chan ReleaseResult, 1),
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return newBridgeError(CodeServiceClosed, "browser bridge shutting down")
	}
	s.releases[releaseID] = rel
	s.mu.Unlock()
	if err := entry.writeJSON(ReleaseRequest{Type: MsgReleaseRequest, RequestID: releaseID, Endpoint: endpoint}); err != nil {
		s.mu.Lock()
		delete(s.releases, releaseID)
		s.mu.Unlock()
		return err
	}
	select {
	case res := <-rel.resultCh:
		if !res.OK {
			return newBridgeError(CodeReleaseFailed, truncate(firstNonEmpty(res.Error, "release failed"), 512))
		}
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.releases, releaseID)
		s.mu.Unlock()
		return ctx.Err()
	}
}

// Status returns a sanitized snapshot for the UI/API.
func (s *Service) Status() StatusSnapshot {
	if s == nil {
		return StatusSnapshot{Enabled: false, ProtocolVersion: ProtocolVersion}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := StatusSnapshot{
		Enabled:         !s.closed,
		ProtocolVersion: ProtocolVersion,
		PendingPairings: len(s.pairings),
		PendingJobs:     len(s.jobs),
	}
	snap.Connections = make([]ConnectionInfo, 0, len(s.conns))
	for _, entry := range s.conns {
		if entry == nil {
			continue
		}
		snap.Connections = append(snap.Connections, ConnectionInfo{
			ConnectionID: entry.id,
			AccountID:    entry.accountID,
			AccountEmail: entry.accountEmail,
			Connector:    entry.connector,
			Version:      entry.version,
			PageURL:      entry.pageURL,
			Capabilities: entry.caps,
			ConnectedAt:  entry.connectedAt,
			LastSeenAt:   entry.lastSeen(),
			Busy:         entry.currentJobID != "",
			CurrentJobID: entry.currentJobID,
		})
	}
	sort.Slice(snap.Connections, func(i, j int) bool {
		if snap.Connections[i].AccountEmail != snap.Connections[j].AccountEmail {
			return snap.Connections[i].AccountEmail < snap.Connections[j].AccountEmail
		}
		return snap.Connections[i].ConnectionID < snap.Connections[j].ConnectionID
	})
	if len(s.recentJobs) > 0 {
		snap.RecentJobs = make([]JobRecord, len(s.recentJobs))
		for i, jr := range s.recentJobs {
			if len(jr.AllowedAccelerators) > 0 {
				jr.AllowedAccelerators = append([]string(nil), jr.AllowedAccelerators...)
			}
			snap.RecentJobs[i] = jr
		}
	}
	return snap
}

func (s *Service) recordJobStartLocked(rec JobRecord) {
	s.recentJobs = append([]JobRecord{rec}, s.recentJobs...)
	if len(s.recentJobs) > maxRecentJobs {
		s.recentJobs = s.recentJobs[:maxRecentJobs]
	}
}

func (s *Service) recordJobProgress(jobID, phase, msg string) {
	if s == nil {
		return
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return
	}
	s.mu.Lock()
	for i := range s.recentJobs {
		if s.recentJobs[i].JobID == jobID {
			if strings.TrimSpace(phase) != "" {
				s.recentJobs[i].LastPhase = truncate(phase, 64)
			}
			if strings.TrimSpace(msg) != "" {
				s.recentJobs[i].LastPhaseMessage = truncate(msg, 240)
			}
			break
		}
	}
	s.mu.Unlock()
}

func (s *Service) recordJobEnd(jobID, status, allocatedAcc, endpoint, errCode, errMsg string) {
	if s == nil {
		return
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return
	}
	now := s.now()
	s.mu.Lock()
	for i := range s.recentJobs {
		if s.recentJobs[i].JobID == jobID {
			s.recentJobs[i].Status = status
			if strings.TrimSpace(allocatedAcc) != "" {
				s.recentJobs[i].AllocatedAccelerator = strings.ToUpper(strings.TrimSpace(allocatedAcc))
			}
			if strings.TrimSpace(endpoint) != "" {
				s.recentJobs[i].Endpoint = strings.TrimSpace(endpoint)
			}
			s.recentJobs[i].ErrorCode = strings.TrimSpace(errCode)
			s.recentJobs[i].ErrorMessage = truncate(errMsg, 400)
			s.recentJobs[i].FinishedAt = &now
			dur := now.Sub(s.recentJobs[i].StartedAt).Milliseconds()
			if dur < 0 {
				dur = 0
			}
			s.recentJobs[i].DurationMs = dur
			break
		}
	}
	s.mu.Unlock()
}

// Disconnect closes a connection by connection_id or account_id.
func (s *Service) Disconnect(id string) bool {
	if s == nil {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	s.mu.Lock()
	entry := s.conns[id]
	if entry == nil {
		entry = s.connByAccount[id]
	}
	if entry == nil {
		s.mu.Unlock()
		return false
	}
	s.detachConnLocked(entry, CodeDisconnected, "disconnected by server")
	s.mu.Unlock()
	entry.closeWith(websocket.CloseNormalClosure, "disconnected by server")
	return true
}

// CloseAllConnections closes every live browser WebSocket without closing the service.
func (s *Service) CloseAllConnections() {
	if s == nil {
		return
	}
	s.mu.Lock()
	entries := make([]*connEntry, 0, len(s.conns))
	for _, entry := range s.conns {
		if entry != nil {
			entries = append(entries, entry)
			s.detachConnLocked(entry, CodeDisconnected, "server shutting down")
		}
	}
	s.mu.Unlock()
	for _, entry := range entries {
		entry.closeWith(websocket.CloseGoingAway, "server shutting down")
	}
}

// Close terminates all connections and prevents new work from being accepted.
func (s *Service) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		close(s.closeCh)
		entries := make([]*connEntry, 0, len(s.conns))
		for _, entry := range s.conns {
			if entry != nil {
				entries = append(entries, entry)
				s.detachConnLocked(entry, CodeDisconnected, "server shutting down")
			}
		}
		s.pairings = make(map[string]pairingEntry)
		s.mu.Unlock()
		for _, entry := range entries {
			entry.closeWith(websocket.CloseGoingAway, "server shutting down")
		}
	})
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	return nil
}
