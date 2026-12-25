package sshtunnel

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	xproxy "golang.org/x/net/proxy"
)

const (
	defaultConnectTimeout      = 15 * time.Second
	defaultKeepAlivePeriod     = 20 * time.Second
	keepAliveRequestTimeout    = 10 * time.Second
	maxKeepAliveFailures       = 3
	cancelWaitGrace            = 2 * time.Second
	defaultMaxConcurrentExecs  = 8
	defaultMaxDownloadBytes    = 256 << 20 // 256 MiB safety cap against daemon OOM
	defaultStreamMaxCaptureCap = 4 << 20   // 4 MiB ring buffer per stdout/stderr stream
)

// preferredHostKeyAlgos matches OpenSSH client preference (ED25519 first) so fingerprints
// displayed in terminals / known_hosts match Go's negotiated host key instead of falling back to ECDSA.
var preferredHostKeyAlgos = []string{
	ssh.KeyAlgoED25519,
	ssh.KeyAlgoECDSA256,
	ssh.KeyAlgoECDSA384,
	ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA256,
	ssh.KeyAlgoRSASHA512,
	ssh.KeyAlgoRSA,
}

var (
	// ErrHostKeyMismatch indicates the server's SSH host key did not match the pinned SHA256 fingerprint.
	ErrHostKeyMismatch = errors.New("sshtunnel: ssh host key fingerprint mismatch (possible MITM)")
	// ErrUnsafeWorkDir indicates a workspace path failed strict wipe safety validation.
	ErrUnsafeWorkDir = errors.New("sshtunnel: unsafe workspace path refused")
	// ErrUnsafeRemotePath indicates a remote path is malformed or points to a protected system location.
	ErrUnsafeRemotePath = errors.New("sshtunnel: unsafe remote path refused")
	// ErrClientClosed indicates the SSH client has been explicitly closed.
	ErrClientClosed = errors.New("sshtunnel: client is closed")
	// ErrInvalidEnvVar indicates an environment variable name or value is unsafe.
	ErrInvalidEnvVar = errors.New("sshtunnel: invalid environment variable")
	// ErrDownloadTooLarge indicates a remote file exceeded the configured memory download limit.
	ErrDownloadTooLarge = errors.New("sshtunnel: remote file exceeds download size limit")
	// ErrInteractiveAuthRequired indicates the SSH server prompted for 2FA/OTP or password change.
	ErrInteractiveAuthRequired = errors.New("sshtunnel: interactive 2FA/OTP or password change prompt is not supported")
)

// HostKeyMismatchError carries both the expected and observed SHA256 fingerprints so the UI
// can show the exact new fingerprint for out-of-band verification before trusting rotation.
type HostKeyMismatchError struct {
	ExpectedFP   string
	ObservedFP   string
	ObservedAlgo string
}

func (e *HostKeyMismatchError) Error() string {
	return fmt.Sprintf("%s: expected %s, got %s (%s)", ErrHostKeyMismatch.Error(), e.ExpectedFP, e.ObservedFP, e.ObservedAlgo)
}

func (e *HostKeyMismatchError) Unwrap() error {
	return ErrHostKeyMismatch
}

func normalizeHostKeyFP(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) >= 7 && strings.EqualFold(s[:7], "SHA256:") {
		s = "SHA256:" + strings.TrimRight(strings.TrimSpace(s[7:]), "=")
	}
	return s
}

func buildHostKeyAlgorithms(pinnedAlgo string) []string {
	p := strings.TrimSpace(pinnedAlgo)
	if p == "" {
		return append([]string(nil), preferredHostKeyAlgos...)
	}
	out := make([]string, 0, len(preferredHostKeyAlgos)+1)
	out = append(out, p)
	for _, a := range preferredHostKeyAlgos {
		if a != p {
			out = append(out, a)
		}
	}
	return out
}

// Config configures a pure-Go SSH compute & port-forwarding Client.
type Config struct {
	Host              string
	Port              int
	User              string
	Password          string
	PrivateKeyPEM     string
	KeyPassphrase     string
	ExpectedHostKeyFP string        // Standard "SHA256:..." fingerprint; empty enables TOFU capture.
	PinnedHostKeyAlgo string        // Optional SSH host key algorithm (e.g. "ssh-ed25519") to keep negotiation stable.
	Timeout           time.Duration // Dial & SSH handshake timeout (default 15s).
	KeepAliveInterval time.Duration // Interval for keepalive@openssh.com (default 20s; <0 disables).
	ProxyURL          string        // Optional http://, https://, socks5://, socks5h:// proxy URL.
	BlockPrivateLAN   bool          // Optional: enforce ValidateHostAccess(Host, false) before dialing.
}

// ExecStreamOptions configures streaming execution with true idle-reset timeout and bounded capture.
type ExecStreamOptions struct {
	IdleTimeout     time.Duration
	HardTimeout     time.Duration
	MaxCaptureBytes int
	OnStdout        func(chunk string)
	OnStderr        func(chunk string)
}

// ExecResult captures the stdout, stderr, exit status, and duration of a remote command.
type ExecResult struct {
	Stdout   string        `json:"stdout"`
	Stderr   string        `json:"stderr"`
	ExitCode int           `json:"exit_code"`
	Duration time.Duration `json:"duration"`
}

// RemoteFileEntry describes a file or directory returned by ListDir.
type RemoteFileEntry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	IsDir   bool      `json:"is_dir"`
	ModTime time.Time `json:"mod_time,omitempty"`
}

// Client manages a persistent pure-Go SSH connection with TOFU host-key pinning,
// keepalive probing, safe reconnect, remote command/file operations, and direct-tcpip
// port forwarding (implementing DialContext + Close for HTTP, SSE, and WebSockets).
type Client struct {
	cfg        Config
	authMethod []ssh.AuthMethod
	dialBase   func(ctx context.Context, network, addr string) (net.Conn, error)

	connectMu  sync.Mutex // serializes Connect / Reconnect attempts
	sessionSem chan struct{}
	lastActive atomic.Int64 // UnixNano of last successful activity on the SSH connection

	mu                  sync.RWMutex
	sshClient           *ssh.Client
	keepaliveStop       chan struct{}
	observedHostKeyFP   string
	observedHostKeyAlgo string
	closed              bool
}

// NewClient validates cfg and returns an initialized, unconnected SSH Client.
// Call Connect (or Dial for one-step construction and connection) before executing operations.
func NewClient(cfg Config) (*Client, error) {
	normalized, auths, dialBase, err := prepareConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Client{
		cfg:        normalized,
		authMethod: auths,
		dialBase:   dialBase,
		sessionSem: make(chan struct{}, defaultMaxConcurrentExecs),
	}, nil
}

// Dial constructs a Client and establishes the initial SSH connection immediately.
func Dial(ctx context.Context, cfg Config) (*Client, error) {
	c, err := NewClient(cfg)
	if err != nil {
		return nil, err
	}
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func prepareConfig(cfg Config) (Config, []ssh.AuthMethod, func(context.Context, string, string) (net.Conn, error), error) {
	cfg.Host = strings.TrimSpace(cfg.Host)
	cfg.User = strings.TrimSpace(cfg.User)
	cfg.ExpectedHostKeyFP = strings.TrimSpace(cfg.ExpectedHostKeyFP)
	cfg.ProxyURL = strings.TrimSpace(cfg.ProxyURL)

	if cfg.Port == 0 {
		cfg.Port = defaultSSHPort
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return cfg, nil, nil, fmt.Errorf("%w: port %d out of range 1..65535", ErrInvalidSSHCommand, cfg.Port)
	}
	if cfg.User == "" {
		cfg.User = defaultSSHUser
	}
	if err := ValidateSSHHost(cfg.Host); err != nil {
		return cfg, nil, nil, err
	}
	if err := ValidateSSHUser(cfg.User); err != nil {
		return cfg, nil, nil, err
	}
	if cfg.BlockPrivateLAN {
		if err := ValidateHostAccess(cfg.Host, false); err != nil {
			return cfg, nil, nil, err
		}
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultConnectTimeout
	}
	if cfg.KeepAliveInterval == 0 {
		cfg.KeepAliveInterval = defaultKeepAlivePeriod
	}

	var auths []ssh.AuthMethod
	if strings.TrimSpace(cfg.PrivateKeyPEM) != "" {
		signer, err := ParsePrivateKeySigner(cfg.PrivateKeyPEM, cfg.KeyPassphrase)
		if err != nil {
			return cfg, nil, nil, err
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if cfg.Password != "" {
		pw := cfg.Password
		auths = append(auths, ssh.Password(pw))
		auths = append(auths, ssh.KeyboardInteractive(func(_, _ string, questions []string, _ []bool) ([]string, error) {
			answers := make([]string, len(questions))
			for i, q := range questions {
				low := strings.ToLower(strings.TrimSpace(q))
				if strings.Contains(low, "verification") ||
					strings.Contains(low, "one-time") ||
					strings.Contains(low, "otp") ||
					strings.Contains(low, "authenticator") ||
					strings.Contains(low, "2fa") ||
					strings.Contains(low, "duo") ||
					strings.Contains(low, "new password") ||
					strings.Contains(low, "retype") {
					return nil, fmt.Errorf("%w: prompt %q", ErrInteractiveAuthRequired, strings.TrimSpace(q))
				}
				answers[i] = pw
			}
			return answers, nil
		}))
	}
	if len(auths) == 0 {
		return cfg, nil, nil, errors.New("sshtunnel: either Password or PrivateKeyPEM must be provided")
	}

	dialBase, err := buildBaseDialer(cfg.ProxyURL, cfg.Timeout, cfg.BlockPrivateLAN)
	if err != nil {
		return cfg, nil, nil, err
	}
	return cfg, auths, dialBase, nil
}

// Connect establishes the persistent SSH connection if not already connected.
func (c *Client) Connect(ctx context.Context) error {
	_, err := c.ensureConnected(ctx)
	return err
}

// Reconnect tears down any existing SSH connection and dials a fresh one.
// If a host key was previously captured via TOFU, Reconnect pins against that fingerprint.
func (c *Client) Reconnect(ctx context.Context) error {
	c.mu.RLock()
	cur := c.sshClient
	c.mu.RUnlock()
	return c.reconnectIfCurrent(ctx, cur)
}

// reconnectIfCurrent performs a generation-checked CAS reconnect: if another concurrent caller
// already replaced `broken` with a fresh healthy *ssh.Client, it reuses the new client instead
// of tearing it down (eliminating post-disconnect thundering-herd reconnect storms).
func (c *Client) reconnectIfCurrent(ctx context.Context, broken *ssh.Client) error {
	c.connectMu.Lock()
	defer c.connectMu.Unlock()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClientClosed
	}
	if broken != nil && c.sshClient != nil && c.sshClient != broken {
		// Another goroutine already reconnected and attached a newer healthy client.
		c.mu.Unlock()
		return nil
	}
	oldClient := c.sshClient
	oldStop := c.keepaliveStop
	c.sshClient = nil
	c.keepaliveStop = nil
	c.mu.Unlock()

	closeSSHResources(oldClient, oldStop)

	_, err := c.dialAndAttachLocked(ctx)
	return err
}

func (c *Client) touchActivity() {
	c.lastActive.Store(time.Now().UnixNano())
}

// ObservedHostKeyAlgo returns the SSH host key algorithm negotiated with the server (e.g. "ssh-ed25519").
func (c *Client) ObservedHostKeyAlgo() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.observedHostKeyAlgo
}

// CaptureHostKey connects through the SSH transport handshake ONLY and aborts inside HostKeyCallback
// BEFORE transmitting any password or key authentication material (two-phase TOFU verification).
func CaptureHostKey(ctx context.Context, cfg Config) (fp string, algo string, err error) {
	cfg.Host = strings.TrimSpace(cfg.Host)
	cfg.User = strings.TrimSpace(cfg.User)
	if cfg.Port == 0 {
		cfg.Port = defaultSSHPort
	}
	if cfg.User == "" {
		cfg.User = defaultSSHUser
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultConnectTimeout
	}
	if err := ValidateSSHHost(cfg.Host); err != nil {
		return "", "", err
	}
	if cfg.BlockPrivateLAN {
		if err := ValidateHostAccess(cfg.Host, false); err != nil {
			return "", "", err
		}
	}
	dialBase, err := buildBaseDialer(cfg.ProxyURL, cfg.Timeout, cfg.BlockPrivateLAN)
	if err != nil {
		return "", "", err
	}

	targetAddr := joinHostPort(cfg.Host, cfg.Port)
	dialCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	rawConn, err := dialBase(dialCtx, "tcp", targetAddr)
	if err != nil {
		return "", "", fmt.Errorf("sshtunnel: dial %s: %w", targetAddr, err)
	}
	defer func() { _ = rawConn.Close() }()

	deadline := time.Now().Add(cfg.Timeout)
	if dl, ok := dialCtx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = rawConn.SetDeadline(deadline)

	sentinel := errors.New("sshtunnel: host-key capture complete")
	var capturedFP, capturedAlgo string
	sshCfg := &ssh.ClientConfig{
		User:              cfg.User,
		Auth:              nil, // Never transmit credentials during host-key capture!
		HostKeyAlgorithms: buildHostKeyAlgorithms(cfg.PinnedHostKeyAlgo),
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			capturedFP = ssh.FingerprintSHA256(key)
			capturedAlgo = key.Type()
			return sentinel
		},
		Timeout: cfg.Timeout,
	}
	sshConn, _, _, hsErr := ssh.NewClientConn(rawConn, targetAddr, sshCfg)
	if sshConn != nil {
		_ = sshConn.Close()
	}
	if capturedFP != "" {
		return capturedFP, capturedAlgo, nil
	}
	if hsErr != nil {
		return "", "", fmt.Errorf("sshtunnel: capture host key %s: %w", targetAddr, hsErr)
	}
	return "", "", errors.New("sshtunnel: remote host did not present a host key")
}

// Close terminates the keepalive loop and closes the underlying SSH connection.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	oldClient := c.sshClient
	oldStop := c.keepaliveStop
	c.sshClient = nil
	c.keepaliveStop = nil
	c.mu.Unlock()

	return closeSSHResources(oldClient, oldStop)
}

// IsConnected reports whether an active underlying SSH client is currently attached.
func (c *Client) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !c.closed && c.sshClient != nil
}

// ObservedHostKeyFP returns the SHA256 host key fingerprint observed (or pinned) for the server.
func (c *Client) ObservedHostKeyFP() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.observedHostKeyFP
}

// RemoteAddr returns the canonical "host:port" address of the SSH server.
func (c *Client) RemoteAddr() string {
	return joinHostPort(c.cfg.Host, c.cfg.Port)
}

// String returns a safe log-friendly representation with all secrets redacted.
func (cfg Config) String() string {
	authMode := "none"
	switch {
	case strings.TrimSpace(cfg.PrivateKeyPEM) != "" && cfg.Password != "":
		authMode = "key+password"
	case strings.TrimSpace(cfg.PrivateKeyPEM) != "":
		authMode = "key"
	case cfg.Password != "":
		authMode = "password"
	}
	port := cfg.Port
	if port == 0 {
		port = defaultSSHPort
	}
	return fmt.Sprintf("sshtunnel.Config{user=%s host=%s port=%d auth=%s fp=%s}",
		cfg.User, cfg.Host, port, authMode, cfg.ExpectedHostKeyFP)
}

// String returns a safe log-friendly representation of Client with all secrets redacted.
func (c *Client) String() string {
	return fmt.Sprintf("sshtunnel.Client{remote=%s user=%s connected=%t fp=%s}",
		c.RemoteAddr(), c.cfg.User, c.IsConnected(), c.ObservedHostKeyFP())
}

func (c *Client) ensureConnected(ctx context.Context) (*ssh.Client, error) {
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return nil, ErrClientClosed
	}
	existing := c.sshClient
	c.mu.RUnlock()
	if existing != nil {
		return existing, nil
	}

	c.connectMu.Lock()
	defer c.connectMu.Unlock()

	// Double-check after acquiring connectMu.
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return nil, ErrClientClosed
	}
	existing = c.sshClient
	c.mu.RUnlock()
	if existing != nil {
		return existing, nil
	}

	return c.dialAndAttachLocked(ctx)
}

func (c *Client) dialAndAttachLocked(ctx context.Context) (*ssh.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.cfg.BlockPrivateLAN {
		if err := ValidateHostAccess(c.cfg.Host, false); err != nil {
			return nil, err
		}
	}

	// Pin against explicit ExpectedHostKeyFP, or against previously captured TOFU fingerprint on reconnect.
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return nil, ErrClientClosed
	}
	pinnedFP := normalizeHostKeyFP(c.cfg.ExpectedHostKeyFP)
	if pinnedFP == "" {
		pinnedFP = normalizeHostKeyFP(c.observedHostKeyFP)
	}
	pinnedAlgo := strings.TrimSpace(c.cfg.PinnedHostKeyAlgo)
	if pinnedAlgo == "" {
		pinnedAlgo = c.observedHostKeyAlgo
	}
	c.mu.RUnlock()

	var observedFP string
	var observedAlgo string
	hostKeyCallback := func(_ string, _ net.Addr, key ssh.PublicKey) error {
		fp := ssh.FingerprintSHA256(key)
		algo := key.Type()
		observedFP = fp
		observedAlgo = algo
		if pinnedFP != "" {
			normObs := normalizeHostKeyFP(fp)
			if subtle.ConstantTimeCompare([]byte(normObs), []byte(pinnedFP)) != 1 {
				return &HostKeyMismatchError{
					ExpectedFP:   pinnedFP,
					ObservedFP:   fp,
					ObservedAlgo: algo,
				}
			}
		}
		return nil
	}

	targetAddr := joinHostPort(c.cfg.Host, c.cfg.Port)

	dialCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	rawConn, err := c.dialBase(dialCtx, "tcp", targetAddr)
	if err != nil {
		return nil, fmt.Errorf("sshtunnel: dial %s: %w", targetAddr, err)
	}

	// Enforce deadline + context cancellation during SSH handshake.
	deadline := time.Now().Add(c.cfg.Timeout)
	if dl, ok := dialCtx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = rawConn.SetDeadline(deadline)

	handshakeDone := make(chan struct{})
	go func() {
		select {
		case <-dialCtx.Done():
			_ = rawConn.Close()
		case <-handshakeDone:
		}
	}()

	sshCfg := &ssh.ClientConfig{
		User:              c.cfg.User,
		Auth:              c.authMethod,
		HostKeyAlgorithms: buildHostKeyAlgorithms(pinnedAlgo),
		HostKeyCallback:   hostKeyCallback,
		Timeout:           c.cfg.Timeout,
	}

	sshConn, chans, reqs, err := ssh.NewClientConn(rawConn, targetAddr, sshCfg)
	close(handshakeDone)
	if err != nil {
		_ = rawConn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("sshtunnel: ssh handshake %s: %w", targetAddr, err)
	}
	_ = rawConn.SetDeadline(time.Time{})

	client := ssh.NewClient(sshConn, chans, reqs)
	c.touchActivity()

	var stopCh chan struct{}
	if c.cfg.KeepAliveInterval > 0 {
		stopCh = make(chan struct{})
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = client.Close()
		return nil, ErrClientClosed
	}
	oldClient := c.sshClient
	oldStop := c.keepaliveStop
	c.sshClient = client
	c.keepaliveStop = stopCh
	if observedFP != "" {
		c.observedHostKeyFP = observedFP
	}
	if observedAlgo != "" {
		c.observedHostKeyAlgo = observedAlgo
	}
	c.mu.Unlock()

	closeSSHResources(oldClient, oldStop)

	if stopCh != nil {
		go c.runKeepAlive(client, stopCh, c.cfg.KeepAliveInterval)
	}

	return client, nil
}

func (c *Client) runKeepAlive(client *ssh.Client, stopCh <-chan struct{}, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	failures := 0
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			errCh := make(chan error, 1)
			go func() {
				_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
				errCh <- err
			}()

			timer := time.NewTimer(keepAliveRequestTimeout)
			var reqErr error
			select {
			case <-stopCh:
				timer.Stop()
				return
			case reqErr = <-errCh:
				timer.Stop()
			case <-timer.C:
				reqErr = errors.New("keepalive timeout")
			}

			if reqErr == nil {
				c.touchActivity()
				failures = 0
				continue
			}

			// If active channel traffic succeeded recently while the keepalive reply queued behind
			// heavy data transfer, treat the link as alive instead of falsely tearing it down.
			if lastAct := c.lastActive.Load(); lastAct > 0 && time.Since(time.Unix(0, lastAct)) < interval {
				failures = 0
				continue
			}

			failures++
			if failures >= maxKeepAliveFailures {
				c.detachBrokenClient(client)
				_ = client.Close()
				return
			}
		}
	}
}

func (c *Client) detachBrokenClient(broken *ssh.Client) {
	c.mu.Lock()
	var stopCh chan struct{}
	if c.sshClient == broken {
		c.sshClient = nil
		stopCh = c.keepaliveStop
		c.keepaliveStop = nil
	}
	c.mu.Unlock()

	if stopCh != nil {
		closeOnce(stopCh)
	}
}

func closeSSHResources(client *ssh.Client, stopCh chan struct{}) error {
	if stopCh != nil {
		closeOnce(stopCh)
	}
	if client != nil {
		return client.Close()
	}
	return nil
}

func closeOnce(ch chan struct{}) {
	defer func() { _ = recover() }()
	close(ch)
}

func (c *Client) acquireSessionSlot(ctx context.Context) (func(), error) {
	if c.sessionSem == nil {
		return func() {}, nil
	}
	select {
	case c.sessionSem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-c.sessionSem })
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Client) openSession(ctx context.Context) (*ssh.Session, *ssh.Client, func(), error) {
	releaseSlot, err := c.acquireSessionSlot(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	client, err := c.ensureConnected(ctx)
	if err != nil {
		releaseSlot()
		return nil, nil, nil, err
	}
	sess, err := client.NewSession()
	if err == nil {
		c.touchActivity()
		return sess, client, releaseSlot, nil
	}
	// If the existing SSH connection died, attempt one CAS-guarded reconnect before giving up.
	if ctx.Err() != nil {
		releaseSlot()
		return nil, nil, nil, ctx.Err()
	}
	var openErr *ssh.OpenChannelError
	if errors.As(err, &openErr) {
		releaseSlot()
		return nil, nil, nil, fmt.Errorf("sshtunnel: open session: %w", err)
	}
	if rErr := c.reconnectIfCurrent(ctx, client); rErr != nil {
		releaseSlot()
		return nil, nil, nil, fmt.Errorf("sshtunnel: open session (%v); reconnect failed: %w", err, rErr)
	}
	client, err = c.ensureConnected(ctx)
	if err != nil {
		releaseSlot()
		return nil, nil, nil, err
	}
	sess, err = client.NewSession()
	if err != nil {
		releaseSlot()
		return nil, nil, nil, fmt.Errorf("sshtunnel: open session after reconnect: %w", err)
	}
	c.touchActivity()
	return sess, client, releaseSlot, nil
}

// DialContext opens a direct-tcpip TCP tunnel through the SSH server to addr (e.g. "127.0.0.1:8188").
// It satisfies standard http.Transport.DialContext, websocket.Dialer.NetDialContext, and
// models.RemoteTunnelDialer for HTTP, SSE, and WebSocket traffic without third-party relays.
func (c *Client) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if network == "" {
		network = "tcp"
	}
	switch network {
	case "tcp", "tcp4", "tcp6", "unix":
	default:
		return nil, fmt.Errorf("sshtunnel: unsupported tunnel network %q", network)
	}

	client, err := c.ensureConnected(ctx)
	if err != nil {
		return nil, err
	}

	conn, err := client.DialContext(ctx, network, addr)
	if err == nil {
		c.touchActivity()
		return wrapTunnelConn(conn), nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Distinguish target connection failure (SSH tunnel alive) from broken SSH transport.
	var openErr *ssh.OpenChannelError
	if errors.As(err, &openErr) {
		return nil, fmt.Errorf("sshtunnel: direct-tcpip %s: %w", addr, err)
	}

	if rErr := c.reconnectIfCurrent(ctx, client); rErr != nil {
		return nil, fmt.Errorf("sshtunnel: direct-tcpip %s (%v); reconnect failed: %w", addr, err, rErr)
	}
	client, err = c.ensureConnected(ctx)
	if err != nil {
		return nil, err
	}
	conn, err = client.DialContext(ctx, network, addr)
	if err != nil {
		return nil, fmt.Errorf("sshtunnel: direct-tcpip %s after reconnect: %w", addr, err)
	}
	c.touchActivity()
	return wrapTunnelConn(conn), nil
}

// sshTunnelConn wraps an ssh direct-tcpip net.Conn to emulate SetDeadline /
// SetReadDeadline / SetWriteDeadline (golang.org/x/crypto/ssh's tcpChan returns
// "deadline not supported", which would otherwise break gorilla/websocket and http.Transport).
//
// Crucially, destructive timeout timers are ONLY armed while a Read or Write call is actively
// in-flight. Idle connections (for example after gorilla/websocket's WriteControl sets a short
// write deadline for a Ping/Pong frame and does not clear it) are never closed by lingering timers.
type sshTunnelConn struct {
	net.Conn
	mu            sync.Mutex
	readDeadline  time.Time
	writeDeadline time.Time
	readTimer     *time.Timer
	writeTimer    *time.Timer
	readGen       uint64
	writeGen      uint64
	readInFlight  bool
	writeInFlight bool
	readTimedOut  bool
	writeTimedOut bool
	closed        bool
}

func wrapTunnelConn(conn net.Conn) net.Conn {
	if conn == nil {
		return nil
	}
	return &sshTunnelConn{Conn: conn}
}

func (c *sshTunnelConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}
	if !c.readDeadline.IsZero() && !time.Now().Before(c.readDeadline) {
		c.mu.Unlock()
		return 0, os.ErrDeadlineExceeded
	}
	c.readInFlight = true
	c.readTimedOut = false
	c.armReadTimerLocked()
	c.mu.Unlock()

	n, err := c.Conn.Read(p)

	c.mu.Lock()
	c.readInFlight = false
	c.readGen++
	if c.readTimer != nil {
		c.readTimer.Stop()
		c.readTimer = nil
	}
	timedOut := c.readTimedOut
	c.readTimedOut = false
	c.mu.Unlock()

	if err != nil && timedOut {
		return n, os.ErrDeadlineExceeded
	}
	return n, err
}

func (c *sshTunnelConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}
	if !c.writeDeadline.IsZero() && !time.Now().Before(c.writeDeadline) {
		c.mu.Unlock()
		return 0, os.ErrDeadlineExceeded
	}
	c.writeInFlight = true
	c.writeTimedOut = false
	c.armWriteTimerLocked()
	c.mu.Unlock()

	n, err := c.Conn.Write(p)

	c.mu.Lock()
	c.writeInFlight = false
	c.writeGen++
	if c.writeTimer != nil {
		c.writeTimer.Stop()
		c.writeTimer = nil
	}
	timedOut := c.writeTimedOut
	c.writeTimedOut = false
	c.mu.Unlock()

	if err != nil && timedOut {
		return n, os.ErrDeadlineExceeded
	}
	return n, err
}

func (c *sshTunnelConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	c.setReadDeadlineLocked(t)
	c.setWriteDeadlineLocked(t)
	return nil
}

func (c *sshTunnelConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	c.setReadDeadlineLocked(t)
	return nil
}

func (c *sshTunnelConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	c.setWriteDeadlineLocked(t)
	return nil
}

func (c *sshTunnelConn) setReadDeadlineLocked(t time.Time) {
	c.readDeadline = t
	c.readGen++
	if c.readTimer != nil {
		c.readTimer.Stop()
		c.readTimer = nil
	}
	if t.IsZero() {
		c.readTimedOut = false
		return
	}
	// Only arm/fire the destructive timeout if a Read is currently blocked in-flight.
	if c.readInFlight {
		c.armReadTimerLocked()
	}
}

func (c *sshTunnelConn) armReadTimerLocked() {
	c.readGen++
	gen := c.readGen
	if c.readTimer != nil {
		c.readTimer.Stop()
		c.readTimer = nil
	}
	if c.readDeadline.IsZero() {
		return
	}
	d := time.Until(c.readDeadline)
	if d <= 0 {
		c.readTimedOut = true
		go func() { _ = c.Conn.Close() }()
		return
	}
	c.readTimer = time.AfterFunc(d, func() {
		c.mu.Lock()
		if c.closed || !c.readInFlight || c.readGen != gen {
			c.mu.Unlock()
			return
		}
		c.readTimedOut = true
		c.mu.Unlock()
		_ = c.Conn.Close()
	})
}

func (c *sshTunnelConn) setWriteDeadlineLocked(t time.Time) {
	c.writeDeadline = t
	c.writeGen++
	if c.writeTimer != nil {
		c.writeTimer.Stop()
		c.writeTimer = nil
	}
	if t.IsZero() {
		c.writeTimedOut = false
		return
	}
	// Only arm/fire the destructive timeout if a Write is currently blocked in-flight.
	if c.writeInFlight {
		c.armWriteTimerLocked()
	}
}

func (c *sshTunnelConn) armWriteTimerLocked() {
	c.writeGen++
	gen := c.writeGen
	if c.writeTimer != nil {
		c.writeTimer.Stop()
		c.writeTimer = nil
	}
	if c.writeDeadline.IsZero() {
		return
	}
	d := time.Until(c.writeDeadline)
	if d <= 0 {
		c.writeTimedOut = true
		go func() { _ = c.Conn.Close() }()
		return
	}
	c.writeTimer = time.AfterFunc(d, func() {
		c.mu.Lock()
		if c.closed || !c.writeInFlight || c.writeGen != gen {
			c.mu.Unlock()
			return
		}
		c.writeTimedOut = true
		c.mu.Unlock()
		_ = c.Conn.Close()
	})
}

func (c *sshTunnelConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.readGen++
	c.writeGen++
	if c.readTimer != nil {
		c.readTimer.Stop()
		c.readTimer = nil
	}
	if c.writeTimer != nil {
		c.writeTimer.Stop()
		c.writeTimer = nil
	}
	c.mu.Unlock()
	return c.Conn.Close()
}

// ShellQuote wraps s in POSIX single quotes, escaping embedded single quotes as '\''.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildEnvPrefix validates every env key and builds a deterministic POSIX `export K='V'; ` prefix.
func buildEnvPrefix(env map[string]string) (string, error) {
	if len(env) == 0 {
		return "", nil
	}
	keys := make([]string, 0, len(env))
	for k, v := range env {
		if !isValidEnvKey(k) {
			return "", fmt.Errorf("%w: invalid key %q", ErrInvalidEnvVar, k)
		}
		if strings.IndexByte(v, 0) != -1 {
			return "", fmt.Errorf("%w: value for %q contains NUL byte", ErrInvalidEnvVar, k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var sb strings.Builder
	sb.WriteString("export")
	for _, k := range keys {
		sb.WriteByte(' ')
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(ShellQuote(env[k]))
	}
	sb.WriteString("; ")
	return sb.String(), nil
}

func isValidEnvKey(k string) bool {
	if k == "" || len(k) > 128 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isAlpha && c != '_' {
				return false
			}
		} else if !isAlpha && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

// Exec runs cmd over a fresh SSH exec channel with optional POSIX single-quoted environment variables.
// On non-zero exit status, Exec returns both a populated *ExecResult (Stdout, Stderr, ExitCode)
// and a non-nil error wrapping *ssh.ExitError.
func (c *Client) Exec(ctx context.Context, cmd string, env map[string]string) (*ExecResult, error) {
	if strings.TrimSpace(cmd) == "" {
		return nil, errors.New("sshtunnel: empty command")
	}
	if strings.IndexByte(cmd, 0) != -1 {
		return nil, errors.New("sshtunnel: command contains NUL byte")
	}
	envPrefix, err := buildEnvPrefix(env)
	if err != nil {
		return nil, err
	}
	return c.runRawCommand(ctx, envPrefix+cmd, nil)
}

// ExecStream runs cmd over a fresh SSH exec channel with POSIX `/bin/sh -c` isolation (safe on
// fish/tcsh login shells), incremental stdout/stderr callbacks, a true idle-reset timeout (re-armed
// on every output chunk instead of wall-clock killing long training jobs), and a bounded tail buffer.
func (c *Client) ExecStream(ctx context.Context, cmd string, env map[string]string, opts ExecStreamOptions) (*ExecResult, error) {
	if strings.TrimSpace(cmd) == "" {
		return nil, errors.New("sshtunnel: empty command")
	}
	if strings.IndexByte(cmd, 0) != -1 {
		return nil, errors.New("sshtunnel: command contains NUL byte")
	}
	envPrefix, err := buildEnvPrefix(env)
	if err != nil {
		return nil, err
	}
	fullCmd := "/bin/sh -c " + ShellQuote(envPrefix+cmd)
	return c.runStreamCommand(ctx, fullCmd, nil, opts)
}

// boundedStreamWriter captures at most `limit` tail bytes (preventing daemon OOM on 10h logs),
// streams incremental chunks to onChunk, and signals activity to reset the idle-timeout timer.
type boundedStreamWriter struct {
	mu        sync.Mutex
	buf       []byte
	limit     int
	truncated bool
	onChunk   func(string)
	onActive  func()
}

func newBoundedStreamWriter(limit int, onChunk func(string), onActive func()) *boundedStreamWriter {
	if limit <= 0 {
		limit = defaultStreamMaxCaptureCap
	}
	return &boundedStreamWriter{
		limit:    limit,
		onChunk:  onChunk,
		onActive: onActive,
	}
}

func (w *boundedStreamWriter) Write(p []byte) (int, error) {
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	if w.onActive != nil {
		w.onActive()
	}
	if w.onChunk != nil {
		w.onChunk(string(p))
	}
	w.mu.Lock()
	if n >= w.limit {
		w.buf = append(w.buf[:0], p[n-w.limit:]...)
		w.truncated = true
	} else {
		excess := len(w.buf) + n - w.limit
		if excess > 0 {
			copy(w.buf, w.buf[excess:])
			w.buf = w.buf[:len(w.buf)-excess]
			w.truncated = true
		}
		w.buf = append(w.buf, p...)
	}
	w.mu.Unlock()
	return n, nil
}

func (w *boundedStreamWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.truncated {
		return string(w.buf)
	}
	return "...[output truncated to tail]...\n" + string(w.buf)
}

func (c *Client) runStreamCommand(ctx context.Context, fullCmd string, stdin io.Reader, opts ExecStreamOptions) (*ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runCtx := ctx
	var hardCancel context.CancelFunc
	if opts.HardTimeout > 0 {
		runCtx, hardCancel = context.WithTimeout(ctx, opts.HardTimeout)
		defer hardCancel()
	}

	sess, _, releaseSlot, err := c.openSession(runCtx)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = sess.Close()
		releaseSlot()
	}()

	activityCh := make(chan struct{}, 1)
	signalActive := func() {
		c.touchActivity()
		select {
		case activityCh <- struct{}{}:
		default:
		}
	}

	capLimit := opts.MaxCaptureBytes
	if capLimit <= 0 {
		capLimit = defaultStreamMaxCaptureCap
	}
	stdoutW := newBoundedStreamWriter(capLimit, opts.OnStdout, signalActive)
	stderrW := newBoundedStreamWriter(capLimit, opts.OnStderr, signalActive)
	sess.Stdout = stdoutW
	sess.Stderr = stderrW
	if stdin != nil {
		sess.Stdin = stdin
	}

	start := time.Now()
	if err := sess.Start(fullCmd); err != nil {
		return nil, fmt.Errorf("sshtunnel: start remote command: %w", err)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- sess.Wait()
	}()

	var idleTimer *time.Timer
	var idleC <-chan time.Time
	if opts.IdleTimeout > 0 {
		idleTimer = time.NewTimer(opts.IdleTimeout)
		idleC = idleTimer.C
		defer idleTimer.Stop()
	}

	var waitErr error
	var abortErr error
	var aborted bool
	for {
		select {
		case waitErr = <-waitCh:
			goto done
		case <-activityCh:
			if idleTimer != nil {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(opts.IdleTimeout)
			}
		case <-idleC:
			abortErr = fmt.Errorf("sshtunnel: remote command idle timeout after %s without output: %w", opts.IdleTimeout, context.DeadlineExceeded)
			aborted = true
			goto done
		case <-runCtx.Done():
			abortErr = runCtx.Err()
			aborted = true
			goto done
		}
	}

done:
	if aborted {
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		grace := time.NewTimer(cancelWaitGrace)
		select {
		case <-waitCh:
			grace.Stop()
		case <-grace.C:
		}
		return &ExecResult{
			Stdout:   stdoutW.String(),
			Stderr:   stderrW.String(),
			ExitCode: -1,
			Duration: time.Since(start),
		}, abortErr
	}

	c.touchActivity()
	res := &ExecResult{
		Stdout:   stdoutW.String(),
		Stderr:   stderrW.String(),
		ExitCode: 0,
		Duration: time.Since(start),
	}
	if waitErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(waitErr, &exitErr) {
			res.ExitCode = exitErr.ExitStatus()
			return res, fmt.Errorf("sshtunnel: remote command exited with code %d: %w", res.ExitCode, waitErr)
		}
		res.ExitCode = -1
		return res, fmt.Errorf("sshtunnel: wait remote command: %w", waitErr)
	}
	return res, nil
}

func (c *Client) runRawCommand(ctx context.Context, fullCmd string, stdin io.Reader) (*ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sess, _, releaseSlot, err := c.openSession(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = sess.Close()
		releaseSlot()
	}()

	stdoutW := newBoundedStreamWriter(defaultStreamMaxCaptureCap, nil, c.touchActivity)
	stderrW := newBoundedStreamWriter(defaultStreamMaxCaptureCap, nil, c.touchActivity)
	sess.Stdout = stdoutW
	sess.Stderr = stderrW
	if stdin != nil {
		sess.Stdin = stdin
	}

	start := time.Now()
	if err := sess.Start(fullCmd); err != nil {
		return nil, fmt.Errorf("sshtunnel: start remote command: %w", err)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- sess.Wait()
	}()

	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		grace := time.NewTimer(cancelWaitGrace)
		select {
		case <-waitCh:
			grace.Stop()
		case <-grace.C:
		}
		return &ExecResult{
			Stdout:   stdoutW.String(),
			Stderr:   stderrW.String(),
			ExitCode: -1,
			Duration: time.Since(start),
		}, ctx.Err()
	}

	c.touchActivity()
	res := &ExecResult{
		Stdout:   stdoutW.String(),
		Stderr:   stderrW.String(),
		ExitCode: 0,
		Duration: time.Since(start),
	}

	if waitErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(waitErr, &exitErr) {
			res.ExitCode = exitErr.ExitStatus()
			return res, fmt.Errorf("sshtunnel: remote command exited with code %d: %w", res.ExitCode, waitErr)
		}
		res.ExitCode = -1
		return res, fmt.Errorf("sshtunnel: wait remote command: %w", waitErr)
	}
	return res, nil
}

// ExecDetached launches cmd in the background via nohup with stdin/stdout/stderr redirected
// to logFile (or /dev/null if empty) so the remote process survives SSH session closure.
// Returns the spawned remote PID.
func (c *Client) ExecDetached(ctx context.Context, cmd string, env map[string]string, logFile string) (int, error) {
	if strings.TrimSpace(cmd) == "" {
		return 0, errors.New("sshtunnel: empty command")
	}
	if strings.IndexByte(cmd, 0) != -1 {
		return 0, errors.New("sshtunnel: command contains NUL byte")
	}
	envPrefix, err := buildEnvPrefix(env)
	if err != nil {
		return 0, err
	}
	if logFile == "" {
		logFile = "/dev/null"
	} else if err := validateBasicRemotePath(logFile); err != nil {
		return 0, err
	}

	inner := envPrefix + cmd
	var fullCmd string
	logDir := path.Dir(logFile)
	if logFile != "/dev/null" && logDir != "" && logDir != "." && logDir != "/" {
		fullCmd = fmt.Sprintf("mkdir -p -- %s && nohup sh -c %s > %s 2>&1 < /dev/null & echo $!",
			ShellQuote(logDir), ShellQuote(inner), ShellQuote(logFile))
	} else {
		fullCmd = fmt.Sprintf("nohup sh -c %s > %s 2>&1 < /dev/null & echo $!",
			ShellQuote(inner), ShellQuote(logFile))
	}

	res, err := c.runRawCommand(ctx, fullCmd, nil)
	if err != nil {
		return 0, err
	}
	pidStr := strings.TrimSpace(res.Stdout)
	if lines := strings.Split(pidStr, "\n"); len(lines) > 0 {
		pidStr = strings.TrimSpace(lines[len(lines)-1])
	}
	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("sshtunnel: failed to parse detached PID from %q", strings.TrimSpace(res.Stdout))
	}
	return pid, nil
}

// UploadBytes streams data atomically to remotePath over SSH stdin (writing to a unique sibling
// temp file, verifying the exact remote byte count, and moving into place with `mv -f` so
// mid-transfer disconnects or concurrent uploads never truncate existing checkpoints).
func (c *Client) UploadBytes(ctx context.Context, remotePath string, data []byte) error {
	if err := validateBasicRemotePath(remotePath); err != nil {
		return err
	}
	var suffix [8]byte
	_, _ = rand.Read(suffix[:])
	dir := path.Dir(remotePath)
	tmpPath := fmt.Sprintf("%s.ch_tmp_%s", remotePath, hex.EncodeToString(suffix[:]))
	qTmp := ShellQuote(tmpPath)
	qDst := ShellQuote(remotePath)
	writeVerifyMove := fmt.Sprintf(
		"cat > %s && [ \"$(wc -c < %s | tr -d '[:space:]')\" = \"%d\" ] && mv -f -- %s %s || { ec=$?; rm -f -- %s; exit $ec; }",
		qTmp, qTmp, len(data), qTmp, qDst, qTmp,
	)
	var cmd string
	if dir != "" && dir != "." && dir != "/" {
		cmd = fmt.Sprintf("mkdir -p -- %s && (%s)", ShellQuote(dir), writeVerifyMove)
	} else {
		cmd = writeVerifyMove
	}
	_, err := c.runRawCommand(ctx, cmd, bytes.NewReader(data))
	return err
}

// DownloadBytes reads remotePath as raw bytes over SSH stdout (`cat -- 'path'`) up to
// defaultMaxDownloadBytes (256 MiB) so giant remote checkpoints cannot OOM the local daemon.
func (c *Client) DownloadBytes(ctx context.Context, remotePath string) ([]byte, error) {
	return c.DownloadBytesLimit(ctx, remotePath, defaultMaxDownloadBytes)
}

// DownloadBytesLimit reads remotePath as raw bytes capped at maxBytes (default 256 MiB if <= 0).
func (c *Client) DownloadBytesLimit(ctx context.Context, remotePath string, maxBytes int64) ([]byte, error) {
	if err := validateBasicRemotePath(remotePath); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxDownloadBytes
	}
	sess, _, releaseSlot, err := c.openSession(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = sess.Close()
		releaseSlot()
	}()

	stdoutPipe, err := sess.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("sshtunnel: download stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	sess.Stderr = &stderrBuf

	cmd := fmt.Sprintf("cat -- %s", ShellQuote(remotePath))
	if err := sess.Start(cmd); err != nil {
		return nil, fmt.Errorf("sshtunnel: start download %q: %w", remotePath, err)
	}

	type readResult struct {
		data []byte
		err  error
	}
	readCh := make(chan readResult, 1)
	go func() {
		data, rErr := io.ReadAll(io.LimitReader(stdoutPipe, maxBytes+1))
		readCh <- readResult{data: data, err: rErr}
	}()

	var rr readResult
	select {
	case rr = <-readCh:
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		return nil, ctx.Err()
	}

	if int64(len(rr.data)) > maxBytes {
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		return nil, fmt.Errorf("%w: %q exceeds %d bytes", ErrDownloadTooLarge, remotePath, maxBytes)
	}
	if rr.err != nil {
		_ = sess.Close()
		return nil, fmt.Errorf("sshtunnel: read download %q: %w", remotePath, rr.err)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- sess.Wait()
	}()

	select {
	case waitErr := <-waitCh:
		if waitErr != nil {
			msg := strings.TrimSpace(stderrBuf.String())
			if msg != "" {
				return nil, fmt.Errorf("sshtunnel: download %q: %s: %w", remotePath, msg, waitErr)
			}
			return nil, fmt.Errorf("sshtunnel: download %q: %w", remotePath, waitErr)
		}
		c.touchActivity()
		return rr.data, nil
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		grace := time.NewTimer(cancelWaitGrace)
		select {
		case <-waitCh:
			grace.Stop()
		case <-grace.C:
		}
		return nil, ctx.Err()
	}
}

// ListDir returns the immediate entries of remotePath on the remote server.
func (c *Client) ListDir(ctx context.Context, remotePath string) ([]RemoteFileEntry, error) {
	if err := validateBasicRemotePath(remotePath); err != nil {
		return nil, err
	}
	quoted := ShellQuote(remotePath)
	cmd := fmt.Sprintf(
		"if [ ! -d %s ]; then echo 'directory not found' >&2; exit 1; fi; find %s -maxdepth 1 -mindepth 1 -printf '%%y\\t%%s\\t%%T@\\t%%f\\n' 2>/dev/null || ls -1Ap -- %s",
		quoted, quoted, quoted,
	)
	res, err := c.runRawCommand(ctx, cmd, nil)
	if err != nil {
		return nil, err
	}
	return parseListDirOutput(remotePath, res.Stdout), nil
}

func parseListDirOutput(baseDir, raw string) []RemoteFileEntry {
	lines := strings.Split(raw, "\n")
	entries := make([]RemoteFileEntry, 0, len(lines))
	cleanBase := path.Clean(baseDir)

	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 4)
		if len(parts) == 4 && len(parts[0]) == 1 {
			name := parts[3]
			if name == "" || name == "." || name == ".." {
				continue
			}
			size, _ := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
			var modTime time.Time
			if epochF, err := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64); err == nil && epochF > 0 {
				sec := int64(epochF)
				nsec := int64((epochF - float64(sec)) * 1e9)
				modTime = time.Unix(sec, nsec).UTC()
			}
			entries = append(entries, RemoteFileEntry{
				Name:    name,
				Path:    path.Join(cleanBase, name),
				Size:    size,
				IsDir:   parts[0] == "d",
				ModTime: modTime,
			})
			continue
		}

		// Fallback for `ls -1Ap` output.
		name := line
		isDir := strings.HasSuffix(name, "/")
		if isDir {
			name = strings.TrimSuffix(name, "/")
		}
		if name == "" || name == "." || name == ".." {
			continue
		}
		entries = append(entries, RemoteFileEntry{
			Name:  name,
			Path:  path.Join(cleanBase, name),
			IsDir: isDir,
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return entries[i].Name < entries[j].Name
	})
	return entries
}

// DeletePath removes a file or directory on the remote server while refusing root and
// protected system directories or path traversal segments.
func (c *Client) DeletePath(ctx context.Context, remotePath string) error {
	cleanPath, err := validateDeletableRemotePath(remotePath)
	if err != nil {
		return err
	}
	cmd := fmt.Sprintf("rm -rf -- %s", ShellQuote(cleanPath))
	_, err = c.runRawCommand(ctx, cmd, nil)
	return err
}

// DeletePathInWorkspace safely deletes a remote file/directory ONLY when it resolves
// strictly inside allowedRoots (typically the session's RemoteWorkDir, plus /content and
// /tmp/colabhive_<sess> when relevant). Protects against `..` traversal, root data-disk
// deletion (/root/autodl-tmp, /workspace, /data, ~/.ssh), and symlink escapes via remote
// canonical path verification.
func (c *Client) DeletePathInWorkspace(ctx context.Context, rawTarget string, workDir string) error {
	cleaned, err := ValidateDeletablePathInWorkspace(rawTarget, workDir)
	if err != nil {
		return err
	}
	qTarget := ShellQuote(cleaned)
	var allowedRoots []string
	if cleanWD := path.Clean(strings.TrimSpace(workDir)); strings.HasPrefix(cleanWD, "/") && cleanWD != "/" {
		allowedRoots = append(allowedRoots, cleanWD)
	}
	allowedRoots = append(allowedRoots, "/content")

	// Canonicalize target on the remote host (best-effort via realpath/python3) to block symlink escapes.
	var rootChecks strings.Builder
	for i, root := range allowedRoots {
		if i > 0 {
			rootChecks.WriteString(" || ")
		}
		qRoot := ShellQuote(root)
		fmt.Fprintf(&rootChecks, `(
r=$(realpath -m -- %s 2>/dev/null || printf '%%s' %s)
case "$canon" in "$r"/*) true;; *) false;; esac
)`, qRoot, qRoot)
	}
	cmd := fmt.Sprintf(
		`t=%s
if [ -L "$t" ]; then
  rm -f -- "$t"
else
  canon=$(realpath -m -- "$t" 2>/dev/null || printf '%%s' "$t")
  if %s; then
    rm -rf -- "$t"
  else
    echo "refusing to delete path outside workspace: $canon" >&2
    exit 1
  fi
fi`,
		qTarget,
		rootChecks.String(),
	)
	_, err = c.runRawCommand(ctx, cmd, nil)
	return err
}

// ValidateDeletablePathInWorkspace validates that rawTarget has no `..` traversal, does not
// target protected system/user/data roots, and stays strictly inside workDir (or /content).
func ValidateDeletablePathInWorkspace(rawTarget, workDir string) (string, error) {
	cleaned, err := validateDeletableRemotePath(rawTarget)
	if err != nil {
		return "", err
	}
	cleanWD := path.Clean(strings.TrimSpace(workDir))
	inWorkspace := strings.HasPrefix(cleanWD, "/") && cleanWD != "/" && strings.HasPrefix(cleaned, cleanWD+"/")
	inContent := strings.HasPrefix(cleaned, "/content/")
	inSessionTmp := strings.HasPrefix(cleaned, "/tmp/colabhive_") && strings.Count(strings.TrimPrefix(cleaned, "/tmp/"), "/") >= 1
	if !inWorkspace && !inContent && !inSessionTmp {
		return "", fmt.Errorf("%w: refusing to delete %q outside session workspace %q", ErrUnsafeRemotePath, cleaned, cleanWD)
	}
	return cleaned, nil
}

// WipeWorkspace securely removes a validated dedicated ColabHive workspace directory
// (such as "/root/.colabhive_work", "/workspace/.colabhive_work", or "/tmp/colabhive_<id>").
// Strictly refuses "/", "~", "$HOME", "/root", "/etc", "/home", paths with "..", symlinks,
// wildcards, or non-dedicated directories.
func (c *Client) WipeWorkspace(ctx context.Context, workDir string) error {
	if err := ValidateSafeWorkDir(workDir); err != nil {
		return err
	}
	cleanDir := path.Clean(workDir)
	quoted := ShellQuote(cleanDir)
	// Refuse symlink targets and strictly enforce `--one-file-system` (never fall back to
	// unconstrained `rm -rf`) so bind mounts or FUSE mounts inside a workspace cannot wipe external storage.
	cmd := fmt.Sprintf(
		"if [ -L %s ]; then echo 'refusing to wipe symlink' >&2; exit 1; fi; rm -rf --one-file-system -- %s",
		quoted, quoted,
	)
	_, err := c.runRawCommand(ctx, cmd, nil)
	return err
}

var protectedSystemDirs = map[string]struct{}{
	"/":                {},
	"/root":            {},
	"/root/autodl-tmp": {},
	"/root/autodl-fs":  {},
	"/root/.ssh":       {},
	"/workspace":       {},
	"/data":            {},
	"/content":         {},
	"/home":            {},
	"/etc":             {},
	"/usr":             {},
	"/var":             {},
	"/bin":             {},
	"/sbin":            {},
	"/lib":             {},
	"/lib64":           {},
	"/boot":            {},
	"/dev":             {},
	"/proc":            {},
	"/sys":             {},
	"/opt":             {},
	"/srv":             {},
	"/tmp":             {},
	"/run":             {},
	"/mnt":             {},
	"/media":           {},
}

var forbiddenSystemPrefixes = []string{
	"/etc/", "/usr/", "/var/", "/bin/", "/sbin/", "/lib/", "/lib64/",
	"/boot/", "/dev/", "/proc/", "/sys/", "/run/",
}

// ValidateSafeWorkDir verifies that workDir is an absolute, traversal-free, dedicated
// ColabHive workspace directory safe to recursively wipe.
func ValidateSafeWorkDir(workDir string) error {
	if strings.TrimSpace(workDir) == "" || strings.TrimSpace(workDir) != workDir {
		return fmt.Errorf("%w: empty or padded workspace path", ErrUnsafeWorkDir)
	}
	for i := 0; i < len(workDir); i++ {
		b := workDir[i]
		if b < 0x20 || b == 0x7f {
			return fmt.Errorf("%w: control character in workspace path", ErrUnsafeWorkDir)
		}
	}
	if strings.ContainsAny(workDir, "$~`*?[\\;'\"|&<>(){}") {
		return fmt.Errorf("%w: forbidden shell/glob/expansion character in %q", ErrUnsafeWorkDir, workDir)
	}
	if !strings.HasPrefix(workDir, "/") {
		return fmt.Errorf("%w: workspace path %q must be absolute", ErrUnsafeWorkDir, workDir)
	}

	rawSegs := strings.Split(workDir, "/")
	for _, seg := range rawSegs {
		if seg == ".." {
			return fmt.Errorf("%w: path traversal '..' is forbidden in %q", ErrUnsafeWorkDir, workDir)
		}
	}

	cleaned := path.Clean(workDir)
	if _, blocked := protectedSystemDirs[cleaned]; blocked {
		return fmt.Errorf("%w: protected directory %q cannot be wiped", ErrUnsafeWorkDir, cleaned)
	}
	for _, pfx := range forbiddenSystemPrefixes {
		if strings.HasPrefix(cleaned, pfx) {
			return fmt.Errorf("%w: system directory %q cannot be wiped", ErrUnsafeWorkDir, cleaned)
		}
	}

	// Must have at least 2 path segments (e.g. "/root/.colabhive_work" or "/tmp/colabhive_abc")
	// and at least one segment at depth >= 2 must be a dedicated ColabHive workspace name.
	segs := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	if len(segs) < 2 {
		return fmt.Errorf("%w: top-level path %q cannot be wiped", ErrUnsafeWorkDir, cleaned)
	}

	dedicated := false
	for i := 1; i < len(segs); i++ {
		if isDedicatedWorkDirSegment(segs[i], segs[i-1]) {
			dedicated = true
			break
		}
	}
	if !dedicated {
		return fmt.Errorf("%w: %q is not a dedicated ColabHive workspace directory", ErrUnsafeWorkDir, cleaned)
	}

	return nil
}

func isDedicatedWorkDirSegment(seg, parentSeg string) bool {
	if seg == ".colabhive_work" || seg == "colabhive_work" {
		return true
	}
	for _, prefix := range []string{".colabhive_work_", "colabhive_work_"} {
		if strings.HasPrefix(seg, prefix) && len(seg) > len(prefix) {
			if isSafeSlug(seg[len(prefix):]) {
				return true
			}
		}
	}
	// Only permit generic `colabhive_<slug>` directly under `/tmp/` — never `/home/colabhive_bob`
	// or `/data/colabhive_models` which could be real user directories!
	if parentSeg == "tmp" && strings.HasPrefix(seg, "colabhive_") && len(seg) > len("colabhive_") {
		return isSafeSlug(seg[len("colabhive_"):])
	}
	return false
}

func isSafeSlug(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

func validateBasicRemotePath(p string) error {
	if strings.TrimSpace(p) == "" {
		return fmt.Errorf("%w: empty remote path", ErrUnsafeRemotePath)
	}
	for i := 0; i < len(p); i++ {
		b := p[i]
		if b == 0 || b == '\r' || b == '\n' {
			return fmt.Errorf("%w: remote path contains NUL or newline", ErrUnsafeRemotePath)
		}
	}
	return nil
}

func validateDeletableRemotePath(p string) (string, error) {
	if err := validateBasicRemotePath(p); err != nil {
		return "", err
	}
	if strings.HasPrefix(p, "~") || strings.Contains(p, "$") {
		return "", fmt.Errorf("%w: shell expansion not allowed in delete path %q", ErrUnsafeRemotePath, p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal '..' forbidden in delete path %q", ErrUnsafeRemotePath, p)
		}
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == "/" {
		return "", fmt.Errorf("%w: refusing to delete %q", ErrUnsafeRemotePath, cleaned)
	}
	if _, blocked := protectedSystemDirs[cleaned]; blocked {
		return "", fmt.Errorf("%w: refusing to delete protected directory %q", ErrUnsafeRemotePath, cleaned)
	}
	for _, pfx := range forbiddenSystemPrefixes {
		if strings.HasPrefix(cleaned, pfx) {
			return "", fmt.Errorf("%w: refusing to delete system path %q", ErrUnsafeRemotePath, cleaned)
		}
	}
	if isProtectedUserOrDataRoot(cleaned) {
		return "", fmt.Errorf("%w: refusing to delete protected user/data path %q", ErrUnsafeRemotePath, cleaned)
	}
	return cleaned, nil
}

// isProtectedUserOrDataRoot guards against deleting top-level user homes (`/home/alice`),
// SSH credential directories (`*/.ssh`, `*/.ssh/*`), top-level mounts (`/mnt/disk`, `/data/vol`),
// and well-known cloud data-disk roots.
func isProtectedUserOrDataRoot(cleaned string) bool {
	if cleaned == "/root/.ssh" || strings.HasPrefix(cleaned, "/root/.ssh/") {
		return true
	}
	segs := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	for _, seg := range segs {
		if seg == ".ssh" {
			return true
		}
	}
	if len(segs) == 2 && (segs[0] == "home" || segs[0] == "mnt" || segs[0] == "media") {
		return true
	}
	if len(segs) == 1 && strings.HasPrefix(segs[0], "data") {
		return true
	}
	return false
}

// --- Optional HTTP CONNECT / SOCKS5 proxy dialing ---

type bufferedNetConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedNetConn) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

// makeDialAccessControl enforces resolved-IP SSRF policy inside net.Dialer.Control right
// before connect(), blocking DNS rebinding and hostnames resolving to IMDS or disallowed ranges.
func makeDialAccessControl(allowPrivateLAN bool) func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return fmt.Errorf("%w: parse resolved address %q: %v", ErrHostAccessDenied, address, err)
		}
		addr, err := netip.ParseAddr(host)
		if err != nil {
			return fmt.Errorf("%w: parse resolved IP %q: %v", ErrHostAccessDenied, host, err)
		}
		return validateAddrAccess(addr.WithZone(""), allowPrivateLAN)
	}
}

func buildBaseDialer(rawProxyURL string, timeout time.Duration, blockPrivateLAN bool) (func(ctx context.Context, network, addr string) (net.Conn, error), error) {
	trimmed := strings.TrimSpace(rawProxyURL)
	if trimmed == "" || strings.EqualFold(trimmed, "direct") {
		directDialer := &net.Dialer{
			Timeout:   timeout,
			KeepAlive: 30 * time.Second,
			Control:   makeDialAccessControl(!blockPrivateLAN),
		}
		return directDialer.DialContext, nil
	}

	// In local/LAN mode, proxy-hop dials remain exempt from direct-target Control so local 127.0.0.1
	// HTTP/SOCKS5 proxies work seamlessly. In cloud mode (`blockPrivateLAN == true`), enforce
	// SSRF protection on BOTH the proxy hop AND the locally-resolved target IP before forwarding!
	baseDialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	}
	if blockPrivateLAN {
		baseDialer.Control = makeDialAccessControl(false)
	}

	resolveValidatedTarget := func(ctx context.Context, addr string) (string, error) {
		if !blockPrivateLAN {
			return addr, nil
		}
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return "", fmt.Errorf("%w: parse target address %q: %v", ErrHostAccessDenied, addr, err)
		}
		if ip, ipErr := netip.ParseAddr(host); ipErr == nil {
			if vErr := validateAddrAccess(ip.WithZone(""), false); vErr != nil {
				return "", vErr
			}
			return net.JoinHostPort(ip.Unmap().String(), portStr), nil
		}
		if err := ValidateHostAccess(host, false); err != nil {
			return "", err
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil || len(ips) == 0 {
			return "", fmt.Errorf("%w: resolve target host %q: %v", ErrHostAccessDenied, host, err)
		}
		for _, ip := range ips {
			if vErr := validateAddrAccess(ip.WithZone(""), false); vErr != nil {
				return "", vErr
			}
		}
		// Send the validated IP literal to the proxy so the proxy cannot resolve to an internal IP.
		return net.JoinHostPort(ips[0].Unmap().String(), portStr), nil
	}

	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("sshtunnel: invalid proxy URL")
	}
	if blockPrivateLAN {
		if err := ValidateHostAccess(u.Hostname(), false); err != nil {
			return nil, fmt.Errorf("sshtunnel: proxy host denied in cloud mode: %w", err)
		}
	}

	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks5h":
		var auth *xproxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &xproxy.Auth{
				User:     u.User.Username(),
				Password: pw,
			}
		}
		d, err := xproxy.SOCKS5("tcp", u.Host, auth, baseDialer)
		if err != nil {
			return nil, fmt.Errorf("sshtunnel: create socks5 dialer: %w", err)
		}
		if cd, ok := d.(xproxy.ContextDialer); ok {
			return func(ctx context.Context, network, addr string) (net.Conn, error) {
				safeAddr, rErr := resolveValidatedTarget(ctx, addr)
				if rErr != nil {
					return nil, rErr
				}
				return cd.DialContext(ctx, network, safeAddr)
			}, nil
		}
		return func(ctx context.Context, network, addr string) (net.Conn, error) {
			safeAddr, rErr := resolveValidatedTarget(ctx, addr)
			if rErr != nil {
				return nil, rErr
			}
			type result struct {
				conn net.Conn
				err  error
			}
			ch := make(chan result, 1)
			go func() {
				c, dErr := d.Dial(network, safeAddr)
				ch <- result{c, dErr}
			}()
			select {
			case <-ctx.Done():
				go func() {
					if r := <-ch; r.conn != nil {
						_ = r.conn.Close()
					}
				}()
				return nil, ctx.Err()
			case r := <-ch:
				return r.conn, r.err
			}
		}, nil

	case "http", "https":
		useTLS := strings.EqualFold(u.Scheme, "https")
		proxyAddr := u.Host
		if u.Port() == "" {
			if useTLS {
				proxyAddr = net.JoinHostPort(u.Hostname(), "443")
			} else {
				proxyAddr = net.JoinHostPort(u.Hostname(), "80")
			}
		}
		var authHeader string
		if u.User != nil {
			pw, _ := u.User.Password()
			creds := u.User.Username() + ":" + pw
			authHeader = "Basic " + base64.StdEncoding.EncodeToString([]byte(creds))
		}
		proxyHost := u.Hostname()
		return func(ctx context.Context, network, addr string) (net.Conn, error) {
			safeAddr, rErr := resolveValidatedTarget(ctx, addr)
			if rErr != nil {
				return nil, rErr
			}
			conn, err := baseDialer.DialContext(ctx, network, proxyAddr)
			if err != nil {
				return nil, fmt.Errorf("sshtunnel: dial proxy: %w", err)
			}
			if useTLS {
				tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
				if net.ParseIP(proxyHost) == nil {
					tlsCfg.ServerName = proxyHost
				}
				tlsConn := tls.Client(conn, tlsCfg)
				if err := tlsConn.HandshakeContext(ctx); err != nil {
					_ = conn.Close()
					return nil, fmt.Errorf("sshtunnel: proxy tls handshake: %w", err)
				}
				conn = tlsConn
			}

			deadline := time.Now().Add(timeout)
			if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
				deadline = dl
			}
			_ = conn.SetDeadline(deadline)

			var reqBuf strings.Builder
			fmt.Fprintf(&reqBuf, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", safeAddr, safeAddr)
			if authHeader != "" {
				fmt.Fprintf(&reqBuf, "Proxy-Authorization: %s\r\n", authHeader)
			}
			reqBuf.WriteString("\r\n")

			if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("sshtunnel: proxy write CONNECT: %w", err)
			}
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
			if err != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("sshtunnel: proxy read CONNECT response: %w", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				_ = conn.Close()
				return nil, fmt.Errorf("sshtunnel: proxy CONNECT rejected with HTTP %d", resp.StatusCode)
			}

			_ = conn.SetDeadline(time.Time{})
			if br.Buffered() > 0 {
				return &bufferedNetConn{Conn: conn, r: br}, nil
			}
			return conn, nil
		}, nil

	default:
		return nil, fmt.Errorf("sshtunnel: unsupported proxy scheme %q", u.Scheme)
	}
}
