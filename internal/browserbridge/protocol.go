// Package browserbridge implements the ColabHive Browser Bridge protocol:
// a narrow WebSocket control plane that lets a real, logged-in Colab browser tab
// (driven either by the companion extension or by the desktop CDP host) allocate
// G4/H100/A100 runtimes through Google's page-authenticated gRPC channel.
//
// Security invariants:
//   - Google cookies never cross the bridge; only the allocated runtime's endpoint
//     and runtime-proxy token are returned.
//   - Every connector connection must redeem a single-use, short-lived pairing code.
//   - One browser connection maps to one ColabHive account at a time.
package browserbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

const (
	// ProtocolVersion is the wire protocol version spoken by ColabHive and connectors.
	ProtocolVersion = 1

	// ConnectorExtension is the Chrome/Edge MV3 extension host.
	ConnectorExtension = "extension"
	// ConnectorDesktopCDP is the desktop-managed Chrome/Edge CDP host.
	ConnectorDesktopCDP = "desktop_cdp"

	// DefaultPairingTTL is how long a pairing code remains redeemable.
	DefaultPairingTTL = 5 * time.Minute
	// DefaultJobTimeout bounds one browser allocation round.
	DefaultJobTimeout = 120 * time.Second
	// DefaultHeartbeatInterval controls JSON ping/pong keepalive.
	DefaultHeartbeatInterval = 15 * time.Second

	maxPairingTTL = 30 * time.Minute
	minPairingTTL = 30 * time.Second
	maxJobTimeout = 5 * time.Minute
	minJobTimeout = 10 * time.Second

	// MaxWireMessageBytes bounds a single connector frame.
	MaxWireMessageBytes = 256 << 10
)

// Message types (server <-> connector).
const (
	MsgHello          = "hello"
	MsgHelloAck       = "hello_ack"
	MsgError          = "error"
	MsgPing           = "ping"
	MsgPong           = "pong"
	MsgGrabRequest    = "grab_request"
	MsgGrabProgress   = "grab_progress"
	MsgGrabResult     = "grab_result"
	MsgCancelGrab     = "cancel_grab"
	MsgReleaseRequest = "release_request"
	MsgReleaseResult  = "release_result"
)

// Stable machine-readable failure codes returned by connectors or the service.
const (
	CodeNoBackends       = "no_backends"          // AssignFailure[4] / capacity stockout
	CodeRateLimited      = "rate_limited"         // HTTP 429 / quota throttle
	CodeTooManySessions  = "too_many_sessions"    // Google concurrency cap / 412
	CodeAccountBusy      = "account_busy"         // page reports an existing high-tier session
	CodeNotEligible      = "not_eligible"         // accelerator/shape not offered to this account
	CodeCaptchaRequired  = "captcha_required"     // page requires interactive verification
	CodeNotLoggedIn      = "not_logged_in"        // Colab page is not signed in
	CodePageError        = "page_error"           // DOM/API failure inside Colab page
	CodeUnsupported      = "unsupported"          // connector cannot service this request
	CodeBadRequest       = "bad_request"          // malformed/unsupported request parameters
	CodeTimeout          = "timeout"              // allocation job timed out
	CodeCancelled        = "cancelled"            // allocation job was cancelled
	CodeDisconnected     = "disconnected"         // browser connector disappeared mid-job
	CodeNotConnected     = "not_connected"        // no browser connector bound to account
	CodeConnectorBusy    = "connector_busy"       // connector already servicing a job
	CodeInvalidToken     = "invalid_token"        // pairing code invalid/expired/used
	CodeAccountMismatch  = "account_mismatch"     // page login does not match pairing account
	CodeAccountNotFound  = "account_not_found"    // pairing/hello email is not in the pool
	CodeServiceClosed    = "service_closed"       // bridge shutting down
	CodeReleaseFailed    = "release_failed"       // connector could not release an endpoint
	CodeProtocolError    = "protocol_error"       // malformed/incompatible connector frame
	CodeUnsupportedProto = "unsupported_protocol" // protocol version mismatch
)

// Error is a structured browser-bridge failure that runtime can map onto
// existing per-tier cooldowns / account health rules.
type Error struct {
	Code          string
	Message       string
	RetryAfterSec int
	Cause         error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.Message) != "" {
		return fmt.Sprintf("browser bridge %s: %s", e.Code, e.Message)
	}
	if e.Cause != nil {
		return fmt.Sprintf("browser bridge %s: %v", e.Code, e.Cause)
	}
	return "browser bridge " + e.Code
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ErrorCode extracts the stable machine code from err when it is a bridge error.
func ErrorCode(err error) string {
	var be *Error
	if errors.As(err, &be) && be != nil {
		return be.Code
	}
	return ""
}

// RetryAfter returns the connector-suggested backoff, if any.
func (e *Error) RetryAfter() time.Duration {
	if e == nil || e.RetryAfterSec <= 0 {
		return 0
	}
	return time.Duration(e.RetryAfterSec) * time.Second
}

func newBridgeError(code, msg string) *Error {
	return &Error{Code: code, Message: msg}
}

// Capabilities advertises what a connector/page can allocate.
type Capabilities struct {
	Accelerators []string `json:"accelerators,omitempty"`
	A100Shapes   []string `json:"a100_shapes,omitempty"`
}

// PairingGrant is the server-side record created when a pairing code is issued.
// It is injected into the WebSocket upgrade request context after the code is consumed.
type PairingGrant struct {
	ID              string
	AccountID       string
	ExpectedEmail   string
	ExpectedOrigin  string
	ConnectedOrigin string
	Connector       string
	CreatedAt       time.Time
	ExpiresAt       time.Time
}

type pairingGrantCtxKey struct{}

// WithPairingGrant attaches a redeemed pairing grant to ctx.
func WithPairingGrant(ctx context.Context, grant PairingGrant) context.Context {
	return context.WithValue(ctx, pairingGrantCtxKey{}, grant)
}

// PairingGrantFromContext retrieves a redeemed pairing grant from ctx.
func PairingGrantFromContext(ctx context.Context) (PairingGrant, bool) {
	if ctx == nil {
		return PairingGrant{}, false
	}
	grant, ok := ctx.Value(pairingGrantCtxKey{}).(PairingGrant)
	return grant, ok
}

// PairingRequest is the REST body for POST /api/v1/browser-bridge/pairing.
type PairingRequest struct {
	AccountID      string `json:"account_id,omitempty"`
	AccountEmail   string `json:"account_email,omitempty"`
	Connector      string `json:"connector,omitempty"`
	TTLSeconds     int    `json:"ttl_sec,omitempty"`
	ExpectedOrigin string `json:"-"`
}

// PairingInfo is returned to the UI / connector launcher.
type PairingInfo struct {
	Code         string    `json:"code"`
	WSURL        string    `json:"ws_url"`
	PairingURL   string    `json:"pairing_url,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
	ExpiresInSec int       `json:"expires_in_sec"`
	AccountID    string    `json:"account_id,omitempty"`
	Connector    string    `json:"connector,omitempty"`
}

// HelloMessage is the first frame sent by a connector after WS upgrade.
type HelloMessage struct {
	Type         string       `json:"type"`
	Protocol     int          `json:"protocol"`
	Connector    string       `json:"connector"`
	Version      string       `json:"version"`
	Email        string       `json:"email,omitempty"`
	PageURL      string       `json:"page_url,omitempty"`
	Capabilities Capabilities `json:"capabilities,omitempty"`
}

// HelloAckMessage acknowledges a valid hello and registers the connection.
type HelloAckMessage struct {
	Type          string `json:"type"`
	Protocol      int    `json:"protocol"`
	ConnectionID  string `json:"connection_id"`
	ServerVersion string `json:"server_version,omitempty"`
	HeartbeatSec  int    `json:"heartbeat_sec"`
	AccountID     string `json:"account_id,omitempty"`
	AccountEmail  string `json:"account_email,omitempty"`
}

// GrabRequest is the server -> connector allocation command.
type GrabRequest struct {
	Type                string   `json:"type"`
	JobID               string   `json:"job_id"`
	AccountID           string   `json:"-"`
	Accelerator         string   `json:"accelerator"`
	AllowedAccelerators []string `json:"allowed_accelerators,omitempty"`
	MachineShape        string   `json:"machine_shape,omitempty"` // "standard" | "high_ram"
	MinVRAMGB           int      `json:"min_vram_gb,omitempty"`
	TimeoutSec          int      `json:"timeout_sec,omitempty"`
	NotebookHash        string   `json:"notebook_hash,omitempty"`
}

// EffectiveAllowedAccelerators returns the normalized deduplicated set of GPU tiers
// acceptable for this grab request, always starting with the primary Accelerator.
func (r GrabRequest) EffectiveAllowedAccelerators() []string {
	out := make([]string, 0, 1+len(r.AllowedAccelerators))
	seen := make(map[string]struct{}, 1+len(r.AllowedAccelerators))
	add := func(raw string) {
		if norm, ok := NormalizeAccelerator(raw); ok {
			if _, exists := seen[norm]; !exists {
				seen[norm] = struct{}{}
				out = append(out, norm)
			}
		}
	}
	add(r.Accelerator)
	for _, raw := range r.AllowedAccelerators {
		add(raw)
	}
	return out
}

// GrabProgress is an optional connector -> server progress event.
type GrabProgress struct {
	Type    string `json:"type"`
	JobID   string `json:"job_id"`
	Phase   string `json:"phase,omitempty"`
	Message string `json:"message,omitempty"`
	Target  string `json:"target,omitempty"`
}

// RuntimeProxyInfo mirrors the Jupyter runtime proxy capability returned by Google.
type RuntimeProxyInfo struct {
	URL               string `json:"url"`
	Token             string `json:"token"`
	TokenExpiresInSec int    `json:"token_expires_in_sec,omitempty"`
}

// GrabResult is the connector -> server result for one grab job.
type GrabResult struct {
	Type          string            `json:"type"`
	JobID         string            `json:"job_id"`
	Status        string            `json:"status"` // "ready" | "failed" | "cancelled"
	Endpoint      string            `json:"endpoint,omitempty"`
	ManagedID     string            `json:"managed_id,omitempty"`
	Accelerator   string            `json:"accelerator,omitempty"`
	Shape         string            `json:"shape,omitempty"` // "standard" | "high_ram"
	VRAMGB        int               `json:"vram_gb,omitempty"`
	RuntimeProxy  *RuntimeProxyInfo `json:"runtime_proxy,omitempty"`
	ErrorCode     string            `json:"error_code,omitempty"`
	ErrorMessage  string            `json:"error_message,omitempty"`
	RetryAfterSec int               `json:"retry_after_sec,omitempty"`
	// Cancelled is informational: set when a late ready result was produced after
	// the server had already cancelled the job.
	Cancelled bool `json:"cancelled,omitempty"`
}

// UnmarshalJSON tolerates fractional VRAM numbers (e.g., 79.6 or 95.6 GiB) from Colab telemetry.
func (r *GrabResult) UnmarshalJSON(data []byte) error {
	type alias GrabResult
	var wire struct {
		alias
		VRAMGB float64 `json:"vram_gb,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*r = GrabResult(wire.alias)
	if wire.VRAMGB > 0 {
		r.VRAMGB = int(wire.VRAMGB + 0.5)
	}
	return nil
}

// CancelGrab asks the connector to stop a running job without deleting unrelated sessions.
type CancelGrab struct {
	Type  string `json:"type"`
	JobID string `json:"job_id"`
}

// ReleaseRequest asks the connector to delete one specific assignment created by a job.
type ReleaseRequest struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Endpoint  string `json:"endpoint"`
}

// ReleaseResult reports the outcome of a ReleaseRequest.
type ReleaseResult struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
}

// ConnectionInfo is the sanitized status view returned to the UI/API.
type ConnectionInfo struct {
	ConnectionID string       `json:"connection_id"`
	AccountID    string       `json:"account_id"`
	AccountEmail string       `json:"account_email"`
	Connector    string       `json:"connector"`
	Version      string       `json:"version,omitempty"`
	PageURL      string       `json:"page_url,omitempty"`
	Capabilities Capabilities `json:"capabilities,omitempty"`
	ConnectedAt  time.Time    `json:"connected_at"`
	LastSeenAt   time.Time    `json:"last_seen_at"`
	Busy         bool         `json:"busy"`
	CurrentJobID string       `json:"current_job_id,omitempty"`
}

// JobRecord captures a sanitized summary of a recent or active Browser Bridge grab job
// for live diagnostics without exposing any tokens or cookies.
type JobRecord struct {
	JobID                string     `json:"job_id"`
	AccountID            string     `json:"account_id"`
	AccountEmail         string     `json:"account_email"`
	Accelerator          string     `json:"accelerator"`
	AllowedAccelerators  []string   `json:"allowed_accelerators,omitempty"`
	MachineShape         string     `json:"machine_shape,omitempty"`
	Status               string     `json:"status"` // "running" | "ready" | "failed" | "cancelled"
	AllocatedAccelerator string     `json:"allocated_accelerator,omitempty"`
	Endpoint             string     `json:"endpoint,omitempty"`
	LastPhase            string     `json:"last_phase,omitempty"`
	LastPhaseMessage     string     `json:"last_phase_message,omitempty"`
	ErrorCode            string     `json:"error_code,omitempty"`
	ErrorMessage         string     `json:"error_message,omitempty"`
	StartedAt            time.Time  `json:"started_at"`
	FinishedAt           *time.Time `json:"finished_at,omitempty"`
	DurationMs           int64      `json:"duration_ms,omitempty"`
}

// StatusSnapshot is returned by GET /api/v1/browser-bridge/status.
type StatusSnapshot struct {
	Enabled         bool             `json:"enabled"`
	ProtocolVersion int              `json:"protocol_version"`
	Connections     []ConnectionInfo `json:"connections"`
	PendingPairings int              `json:"pending_pairings"`
	PendingJobs     int              `json:"pending_jobs"`
	RecentJobs      []JobRecord      `json:"recent_jobs,omitempty"`
}

// Allocator is the narrow runtime-facing contract implemented by *Service.
type Allocator interface {
	Connected(accountID string) bool
	Allocate(ctx context.Context, req GrabRequest) (*GrabResult, error)
	Release(ctx context.Context, accountID, endpoint string) error
}

var _ Allocator = (*Service)(nil)

// MessageHeader is used for cheap two-pass decoding of incoming frames.
type MessageHeader struct {
	Type      string `json:"type"`
	JobID     string `json:"job_id,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	Protocol  int    `json:"protocol,omitempty"`
}

// DecodeHeader parses only the routing fields of a raw connector frame.
func DecodeHeader(raw []byte) (MessageHeader, error) {
	var h MessageHeader
	if err := json.Unmarshal(raw, &h); err != nil {
		return MessageHeader{}, err
	}
	h.Type = strings.TrimSpace(h.Type)
	return h, nil
}

// NormalizeConnector canonicalizes connector names; empty means "any".
func NormalizeConnector(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "any", "*":
		return ""
	case ConnectorExtension, "chrome_extension", "browser_extension":
		return ConnectorExtension
	case ConnectorDesktopCDP, "desktop", "cdp", "desktop_browser":
		return ConnectorDesktopCDP
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// NormalizeAccelerator validates and canonicalizes the requested GPU tier.
func NormalizeAccelerator(raw string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "G4":
		return "G4", true
	case "H100":
		return "H100", true
	case "A100":
		return "A100", true
	case "L4":
		return "L4", true
	case "T4":
		return "T4", true
	default:
		return "", false
	}
}

// NormalizeShape canonicalizes machine shape and applies fixed shapes for G4/H100/L4/T4.
func NormalizeShape(accelerator, raw string) string {
	acc := strings.ToUpper(strings.TrimSpace(accelerator))
	switch acc {
	case "G4", "H100", "L4", "T4":
		return "high_ram"
	case "A100":
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "high_ram", "high-ram", "hm", "highmem", "high_mem":
			return "high_ram"
		default:
			return "standard"
		}
	default:
		if strings.EqualFold(strings.TrimSpace(raw), "high_ram") || strings.EqualFold(strings.TrimSpace(raw), "hm") {
			return "high_ram"
		}
		return "standard"
	}
}

// ValidateGrabRequest checks the wire request and fills normalized shape defaults.
func ValidateGrabRequest(req *GrabRequest) error {
	if req == nil {
		return newBridgeError(CodeBadRequest, "empty grab request")
	}
	acc, ok := NormalizeAccelerator(req.Accelerator)
	if !ok {
		return newBridgeError(CodeUnsupported, fmt.Sprintf("unsupported accelerator %q", req.Accelerator))
	}
	req.Accelerator = acc
	req.MachineShape = NormalizeShape(acc, req.MachineShape)
	if len(req.AllowedAccelerators) > 0 {
		normalized := make([]string, 0, len(req.AllowedAccelerators)+1)
		seen := make(map[string]struct{}, len(req.AllowedAccelerators)+1)
		normalized = append(normalized, acc)
		seen[acc] = struct{}{}
		for _, raw := range req.AllowedAccelerators {
			cand, ok := NormalizeAccelerator(raw)
			if !ok {
				return newBridgeError(CodeUnsupported, fmt.Sprintf("unsupported allowed accelerator %q", raw))
			}
			if _, dup := seen[cand]; !dup {
				seen[cand] = struct{}{}
				normalized = append(normalized, cand)
			}
		}
		req.AllowedAccelerators = normalized
	}
	if req.MinVRAMGB < 0 || req.MinVRAMGB > 1024 {
		return newBridgeError(CodeBadRequest, fmt.Sprintf("invalid min_vram_gb %d", req.MinVRAMGB))
	}
	if req.TimeoutSec < 0 {
		return newBridgeError(CodeBadRequest, "negative timeout_sec")
	}
	if req.TimeoutSec > int(maxJobTimeout/time.Second) {
		req.TimeoutSec = int(maxJobTimeout / time.Second)
	}
	if req.TimeoutSec > 0 && req.TimeoutSec < int(minJobTimeout/time.Second) {
		req.TimeoutSec = int(minJobTimeout / time.Second)
	}
	return nil
}

// SupportedAccelerator reports whether the bridge can allocate this tier.
func SupportedAccelerator(acc string) bool {
	switch strings.ToUpper(strings.TrimSpace(acc)) {
	case "G4", "H100", "A100":
		return true
	default:
		return false
	}
}

// IsAllowedRuntimeProxyURL enforces that a connector-supplied Jupyter runtime proxy URL
// uses HTTPS and points to an official Google Colab runtime proxy subdomain (blocking SSRF
// to loopback/private hosts and code/token exfiltration to attacker-controlled domains).
func IsAllowedRuntimeProxyURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || u.User != nil || u.Opaque != "" {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	if net.ParseIP(host) != nil {
		return false
	}
	for _, suffix := range []string{".colab.dev", ".colab.googleusercontent.com"} {
		if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			return true
		}
	}
	return false
}

// AccountLookup is the minimal store surface required to bind connections to accounts.
type AccountLookup interface {
	GetAccount(ctx context.Context, id string) (*models.Account, error)
	GetAccountByEmail(ctx context.Context, email string) (*models.Account, error)
}
