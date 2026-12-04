// Package proxy provides per-account sticky HTTP/HTTPS and SOCKS5 egress transports,
// WebSocket dialers with consistent User-Agent headers, URL masking, and RTT/exit-IP probing.
package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/gorilla/websocket"
	xproxy "golang.org/x/net/proxy"
)

const (
	// DefaultUserAgent is attached consistently across control-plane HTTP and WebSocket handshakes.
	DefaultUserAgent = "Mozilla/5.0 ColabHive/1.0 colab-cli/0.8.0"

	defaultHTTPTimeout      = 30 * time.Second
	defaultHandshakeTimeout = 20 * time.Second
	defaultProbeTimeout     = 12 * time.Second
	defaultProbeTargetURL   = "https://ipwho.is/"
	fallbackProbeTargetURL  = "https://api.ipify.org?format=json"
	colabProbeTargetURL     = "https://colab.research.google.com/tun/m/assignments?authuser=0"
)

var defaultFactory = NewTransportFactory()

// TransportFactory caches per-proxy sticky connection pools and constructs HTTP clients
// and gorilla/websocket Dialers isolated per account proxy URL.
type TransportFactory struct {
	mu             sync.RWMutex
	userAgent      string
	probeURL       string
	proxyTLSConfig *tls.Config
	transports     map[string]*http.Transport
}

// NewTransportFactory returns a new sticky HTTP/SOCKS5 TransportFactory.
func NewTransportFactory() *TransportFactory {
	return &TransportFactory{
		userAgent:  DefaultUserAgent,
		probeURL:   defaultProbeTargetURL,
		transports: make(map[string]*http.Transport),
	}
}

// SetUserAgent overrides the User-Agent string injected on outbound requests.
func (f *TransportFactory) SetUserAgent(ua string) {
	f.mu.Lock()
	if strings.TrimSpace(ua) != "" {
		f.userAgent = ua
	}
	f.mu.Unlock()
}

// SetProbeURL overrides the HTTP endpoint queried by ProbeProxy (useful in offline/unit tests).
func (f *TransportFactory) SetProbeURL(targetURL string) {
	f.mu.Lock()
	if strings.TrimSpace(targetURL) != "" {
		f.probeURL = targetURL
	}
	f.mu.Unlock()
}

// SetProxyTLSConfig sets an optional custom TLS client configuration for dialing HTTPS proxies (useful in unit tests).
func (f *TransportFactory) SetProxyTLSConfig(cfg *tls.Config) {
	f.mu.Lock()
	f.proxyTLSConfig = cfg
	f.transports = make(map[string]*http.Transport)
	f.mu.Unlock()
}

// UserAgent returns the factory's configured User-Agent header value.
func (f *TransportFactory) UserAgent() string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.userAgent
}

// ParseProtocol validates rawURL and returns its canonical models.ProxyProtocol.
func ParseProtocol(rawURL string) (models.ProxyProtocol, *url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || strings.EqualFold(trimmed, "direct") {
		return models.ProxyDirect, nil, nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return "", nil, fmt.Errorf("proxy: invalid proxy URL %q", MaskProxyURL(trimmed))
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return models.ProxyHTTP, u, nil
	case "https":
		return models.ProxyHTTPS, u, nil
	case "socks5", "socks5h":
		return models.ProxySOCKS5, u, nil
	default:
		return "", nil, fmt.Errorf("proxy: unsupported proxy scheme %q (expected http, https, or socks5)", u.Scheme)
	}
}

// MaskProxyURL strips embedded credentials and masks IP octets (`socks5://u:p@38.12.90.4:1080` -> `socks5://38.12.*.*:1080`).
func MaskProxyURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || strings.EqualFold(trimmed, "direct") {
		return "Direct"
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		if idx := strings.Index(trimmed, "@"); idx != -1 {
			if schemeIdx := strings.Index(trimmed, "://"); schemeIdx != -1 && schemeIdx+3 < idx {
				return trimmed[:schemeIdx+3] + "***@" + trimmed[idx+1:]
			}
		}
		return "***"
	}

	host := u.Hostname()
	maskedHost := maskHost(host)
	port := u.Port()
	if port != "" {
		return fmt.Sprintf("%s://%s:%s", strings.ToLower(u.Scheme), maskedHost, port)
	}
	return fmt.Sprintf("%s://%s", strings.ToLower(u.Scheme), maskedHost)
}

func maskHost(host string) string {
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return fmt.Sprintf("%d.%d.*.*", v4[0], v4[1])
		}
		parts := strings.Split(host, ":")
		if len(parts) >= 2 {
			return fmt.Sprintf("%s:%s:*:*", parts[0], parts[1])
		}
		return "*:*"
	}
	return host
}

type userAgentRoundTripper struct {
	base      http.RoundTripper
	userAgent string
}

func (rt *userAgentRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("User-Agent") == "" {
		cloned := req.Clone(req.Context())
		cloned.Header.Set("User-Agent", rt.userAgent)
		req = cloned
	}
	return rt.base.RoundTrip(req)
}

func buildDialContextForSOCKS5(u *url.URL) (func(ctx context.Context, network, addr string) (net.Conn, error), error) {
	var auth *xproxy.Auth
	if u.User != nil {
		pw, _ := u.User.Password()
		auth = &xproxy.Auth{
			User:     u.User.Username(),
			Password: pw,
		}
	}
	baseDialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	dialer, err := xproxy.SOCKS5("tcp", u.Host, auth, baseDialer)
	if err != nil {
		return nil, fmt.Errorf("proxy: create socks5 dialer: %w", err)
	}
	if cd, ok := dialer.(xproxy.ContextDialer); ok {
		return cd.DialContext, nil
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		type result struct {
			conn net.Conn
			err  error
		}
		ch := make(chan result, 1)
		go func() {
			c, dErr := dialer.Dial(network, addr)
			ch <- result{c, dErr}
		}()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case r := <-ch:
			return r.conn, r.err
		}
	}, nil
}

type bufferedNetConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedNetConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func buildDialContextForHTTPSProxy(
	u *url.URL,
	baseTLS *tls.Config,
	userAgent string,
) func(ctx context.Context, network, addr string) (net.Conn, error) {
	proxyAddr := u.Host
	if u.Port() == "" {
		proxyAddr = net.JoinHostPort(u.Hostname(), "443")
	}
	var authHeader string
	if u.User != nil {
		pw, _ := u.User.Password()
		creds := u.User.Username() + ":" + pw
		authHeader = "Basic " + base64.StdEncoding.EncodeToString([]byte(creds))
	}

	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		baseDialer := &net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		rawConn, err := baseDialer.DialContext(ctx, network, proxyAddr)
		if err != nil {
			return nil, fmt.Errorf("proxy: dial https proxy %s: %w", MaskProxyURL(u.String()), err)
		}

		var tlsCfg *tls.Config
		if baseTLS != nil {
			tlsCfg = baseTLS.Clone()
		} else {
			tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		if tlsCfg.ServerName == "" && net.ParseIP(u.Hostname()) == nil {
			tlsCfg.ServerName = u.Hostname()
		}

		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("proxy: tls handshake with https proxy: %w", err)
		}

		deadline := time.Now().Add(15 * time.Second)
		if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
			deadline = dl
		}
		_ = tlsConn.SetDeadline(deadline)

		var reqBuf strings.Builder
		fmt.Fprintf(&reqBuf, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", addr, addr)
		if userAgent != "" {
			fmt.Fprintf(&reqBuf, "User-Agent: %s\r\n", userAgent)
		}
		if authHeader != "" {
			fmt.Fprintf(&reqBuf, "Proxy-Authorization: %s\r\n", authHeader)
		}
		reqBuf.WriteString("\r\n")

		if _, err := io.WriteString(tlsConn, reqBuf.String()); err != nil {
			_ = tlsConn.Close()
			return nil, fmt.Errorf("proxy: write CONNECT to https proxy: %w", err)
		}

		br := bufio.NewReader(tlsConn)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil {
			_ = tlsConn.Close()
			return nil, fmt.Errorf("proxy: read CONNECT response from https proxy: %w", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = tlsConn.Close()
			return nil, fmt.Errorf("proxy: https proxy CONNECT rejected with HTTP %d", resp.StatusCode)
		}

		_ = tlsConn.SetDeadline(time.Time{})
		if br.Buffered() > 0 {
			return &bufferedNetConn{Conn: tlsConn, r: br}, nil
		}
		return tlsConn, nil
	}
}

func (f *TransportFactory) getOrCreateTransport(rawProxyURL string) (*http.Transport, error) {
	key := strings.TrimSpace(rawProxyURL)
	if strings.EqualFold(key, "direct") {
		key = ""
	}

	f.mu.RLock()
	if tr, ok := f.transports[key]; ok {
		f.mu.RUnlock()
		return tr, nil
	}
	customTLS := f.proxyTLSConfig
	f.mu.RUnlock()

	proto, parsedURL, err := ParseProtocol(key)
	if err != nil {
		return nil, err
	}

	baseDialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	if customTLS != nil {
		tlsCfg = customTLS.Clone()
		if tlsCfg.MinVersion == 0 {
			tlsCfg.MinVersion = tls.VersionTLS12
		}
	}

	tr := &http.Transport{
		DialContext:           baseDialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   12 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       tlsCfg,
	}

	switch proto {
	case models.ProxyDirect:
		// Respect HTTP_PROXY / HTTPS_PROXY / NO_PROXY from environment when no per-account proxy is pinned.
		tr.Proxy = http.ProxyFromEnvironment
	case models.ProxyHTTP, models.ProxyHTTPS:
		tr.Proxy = http.ProxyURL(parsedURL)
	case models.ProxySOCKS5:
		dialCtx, err := buildDialContextForSOCKS5(parsedURL)
		if err != nil {
			return nil, err
		}
		tr.DialContext = dialCtx
	}

	f.mu.Lock()
	if existing, ok := f.transports[key]; ok {
		f.mu.Unlock()
		return existing, nil
	}
	f.transports[key] = tr
	f.mu.Unlock()
	return tr, nil
}

// HTTPClient returns a sticky *http.Client bound to rawProxyURL with consistent User-Agent injection.
func (f *TransportFactory) HTTPClient(rawProxyURL string, timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	tr, err := f.getOrCreateTransport(rawProxyURL)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &userAgentRoundTripper{
			base:      tr,
			userAgent: f.UserAgent(),
		},
	}, nil
}

// WebSocketDialer returns a gorilla/websocket Dialer routed through rawProxyURL.
func (f *TransportFactory) WebSocketDialer(rawProxyURL string, handshakeTimeout time.Duration) (*websocket.Dialer, error) {
	if handshakeTimeout <= 0 {
		handshakeTimeout = defaultHandshakeTimeout
	}
	proto, parsedURL, err := ParseProtocol(rawProxyURL)
	if err != nil {
		return nil, err
	}

	f.mu.RLock()
	customTLS := f.proxyTLSConfig
	ua := f.userAgent
	f.mu.RUnlock()

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	if customTLS != nil {
		tlsCfg = customTLS.Clone()
		if tlsCfg.MinVersion == 0 {
			tlsCfg.MinVersion = tls.VersionTLS12
		}
	}

	d := &websocket.Dialer{
		HandshakeTimeout:  handshakeTimeout,
		EnableCompression: false,
		TLSClientConfig:   tlsCfg,
	}

	switch proto {
	case models.ProxyDirect:
		d.Proxy = http.ProxyFromEnvironment
	case models.ProxyHTTP:
		d.Proxy = http.ProxyURL(parsedURL)
	case models.ProxyHTTPS:
		// gorilla/websocket only registers "http" in x/net/proxy; dial HTTPS proxy via TLS CONNECT tunnel!
		d.NetDialContext = buildDialContextForHTTPSProxy(parsedURL, customTLS, ua)
	case models.ProxySOCKS5:
		dialCtx, err := buildDialContextForSOCKS5(parsedURL)
		if err != nil {
			return nil, err
		}
		d.NetDialContext = dialCtx
	}
	return d, nil
}

// ProbeProxy tests connectivity through rawURL, measuring round-trip latency and exit IP.
func ProbeProxy(ctx context.Context, rawURL string) (*models.ProxyProbeResult, error) {
	return defaultFactory.ProbeProxy(ctx, rawURL)
}

// ProbeProxy tests connectivity through rawURL against the factory's configured probe endpoint.
func (f *TransportFactory) ProbeProxy(ctx context.Context, rawURL string) (*models.ProxyProbeResult, error) {
	f.mu.RLock()
	target := f.probeURL
	f.mu.RUnlock()
	return f.ProbeProxyWithTarget(ctx, rawURL, target)
}

// ProbeProxyWithTarget probes rawURL against an explicit target HTTP URL.
func (f *TransportFactory) ProbeProxyWithTarget(ctx context.Context, rawURL string, targetURL string) (*models.ProxyProbeResult, error) {
	now := time.Now().UTC()
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultProbeTimeout)
		defer cancel()
	}

	client, err := f.HTTPClient(rawURL, defaultProbeTimeout)
	if err != nil {
		return &models.ProxyProbeResult{
			Healthy:   false,
			Error:     err.Error(),
			CheckedAt: now,
		}, err
	}

	if strings.TrimSpace(targetURL) == "" {
		targetURL = defaultProbeTargetURL
	}
	isDefaultProbe := targetURL == defaultProbeTargetURL

	doGet := func(u string) (int, []byte, int64, error) {
		req, rErr := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if rErr != nil {
			return 0, nil, 0, fmt.Errorf("proxy: create probe request: %w", rErr)
		}
		req.Header.Set("Accept", "application/json")
		t0 := time.Now()
		resp, dErr := client.Do(req)
		rtt := time.Since(t0).Milliseconds()
		if rtt <= 0 {
			rtt = 1
		}
		if dErr != nil {
			return 0, nil, rtt, dErr
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return resp.StatusCode, b, rtt, nil
	}

	statusCode, body, latencyMs, err := doGet(targetURL)
	if isDefaultProbe && (err != nil || statusCode < 200 || statusCode >= 400) {
		// Fallback to ipify if ipwho.is is temporarily unreachable or rate-limited.
		fbCode, fbBody, fbRtt, fbErr := doGet(fallbackProbeTargetURL)
		if fbErr == nil && fbCode >= 200 && fbCode < 400 {
			statusCode, body, latencyMs, err = fbCode, fbBody, fbRtt, nil
		}
	}

	if err != nil {
		errText := err.Error()
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURL)), "http://") &&
			(strings.Contains(errText, "EOF") || strings.Contains(strings.ToLower(errText), "reset")) {
			errText += " (hint: plaintext HTTP CONNECT may be reset on your network — switch protocol to SOCKS5)"
		}
		return &models.ProxyProbeResult{
			Healthy:   false,
			LatencyMs: latencyMs,
			Error:     errText,
			CheckedAt: time.Now().UTC(),
		}, nil
	}

	exitIP, region := extractProbeIPAndRegion(body)
	healthy := statusCode >= 200 && statusCode < 400
	colabOK := false
	errMsg := ""
	if !healthy {
		errMsg = fmt.Sprintf("probe returned HTTP %d", statusCode)
	} else if isDefaultProbe {
		// Verify real reachability & RTT against Google Colab's actual control-plane endpoint
		// (`/tun/m/assignments?authuser=0`). Without an OAuth token Google returns HTTP 401
		// Unauthorized when the edge is reachable and NOT blocking the IP (unlike `/robots.txt`
		// which returns 403 even on clean IPs!).
		cCtx, cCancel := context.WithTimeout(ctx, 8*time.Second)
		cReq, cReqErr := http.NewRequestWithContext(cCtx, http.MethodGet, colabProbeTargetURL, nil)
		if cReqErr == nil {
			tColab := time.Now()
			cResp, cErr := client.Do(cReq)
			cRtt := time.Since(tColab).Milliseconds()
			if cRtt <= 0 {
				cRtt = 1
			}
			if cErr == nil && cResp != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(cResp.Body, 2048))
				_ = cResp.Body.Close()
				if (cResp.StatusCode >= 200 && cResp.StatusCode < 400) || cResp.StatusCode == http.StatusUnauthorized {
					colabOK = true
					latencyMs = cRtt
				} else if cResp.StatusCode == http.StatusTooManyRequests || cResp.StatusCode == http.StatusForbidden {
					healthy = false
					errMsg = fmt.Sprintf("Google Colab blocked this IP (HTTP %d)", cResp.StatusCode)
				} else {
					healthy = false
					errMsg = fmt.Sprintf("Google Colab returned HTTP %d", cResp.StatusCode)
				}
			} else if cErr != nil {
				healthy = false
				errMsg = fmt.Sprintf("cannot reach Google Colab via proxy: %v", cErr)
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURL)), "http://") &&
					(strings.Contains(errMsg, "EOF") || strings.Contains(strings.ToLower(errMsg), "reset")) {
					errMsg += " (hint: switch protocol to SOCKS5)"
				}
			}
		}
		cCancel()
	}

	return &models.ProxyProbeResult{
		Healthy:    healthy,
		ColabOK:    colabOK,
		ExitIP:     exitIP,
		Region:     region,
		LatencyMs:  latencyMs,
		StatusCode: statusCode,
		Error:      errMsg,
		CheckedAt:  time.Now().UTC(),
	}, nil
}

func extractProbeIPAndRegion(body []byte) (string, string) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "", ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err == nil {
		var ip, countryCode, region, city string
		for _, k := range []string{"ip", "origin", "exit_ip", "query"} {
			if v, ok := obj[k].(string); ok && v != "" {
				ip = strings.TrimSpace(strings.Split(v, ",")[0])
				break
			}
		}
		for _, k := range []string{"country_code", "countryCode"} {
			if v, ok := obj[k].(string); ok && v != "" {
				countryCode = strings.ToUpper(strings.TrimSpace(v))
				break
			}
		}
		for _, k := range []string{"region", "regionName", "country"} {
			if v, ok := obj[k].(string); ok && v != "" {
				region = strings.TrimSpace(v)
				break
			}
		}
		if v, ok := obj["city"].(string); ok && v != "" {
			city = strings.TrimSpace(v)
		}
		var loc string
		switch {
		case countryCode != "" && city != "":
			loc = countryCode + " · " + city
		case countryCode != "" && region != "":
			loc = countryCode + " · " + region
		case region != "":
			loc = region
		case countryCode != "":
			loc = countryCode
		default:
			if v, ok := obj["loc"].(string); ok && v != "" {
				loc = strings.TrimSpace(v)
			}
		}
		return ip, loc
	}
	if parsed := net.ParseIP(trimmed); parsed != nil {
		return parsed.String(), ""
	}
	return "", ""
}

// ParseProxyLine normalizes a single user-supplied proxy line into a canonical proxy URL and
// dedup key (`host:port`). Supports:
//   - Full URL: `http://user:pass@host:port`, `https://...`, `socks5://...`, `socks5h://...`
//   - Webshare standard: `host:port:user:pass`
//   - Auth shorthand: `user:pass@host:port`
//   - Open/IP-whitelisted: `host:port`
func ParseProxyLine(rawLine string, defaultScheme string) (canonicalURL string, hostPort string, err error) {
	line := strings.TrimSpace(strings.TrimPrefix(rawLine, "\uFEFF"))
	if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
		return "", "", nil
	}
	scheme := strings.ToLower(strings.TrimSpace(defaultScheme))
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		scheme = "http"
	}

	if strings.Contains(line, "://") {
		_, parsed, pErr := ParseProtocol(line)
		if pErr != nil {
			return "", "", pErr
		}
		if parsed == nil {
			return "", "", nil
		}
		return parsed.String(), strings.ToLower(parsed.Host), nil
	}

	// `user:pass@host:port` ONLY when the segment after the last `@` is a valid `host:port`
	// (so `host:port:user:p@ssword` with `@` inside password falls through to the colon parser!).
	if atIdx := strings.LastIndex(line, "@"); atIdx > 0 {
		hostPart := strings.TrimSpace(line[atIdx+1:])
		if h, p, spErr := net.SplitHostPort(hostPart); spErr == nil && h != "" && isNumericPort(p) {
			credPart := line[:atIdx]
			u := &url.URL{
				Scheme: scheme,
				Host:   net.JoinHostPort(h, p),
			}
			if cIdx := strings.IndexByte(credPart, ':'); cIdx >= 0 {
				u.User = url.UserPassword(credPart[:cIdx], credPart[cIdx+1:])
			} else if credPart != "" {
				u.User = url.User(credPart)
			}
			if _, parsed, pErr := ParseProtocol(u.String()); pErr == nil && parsed != nil {
				return parsed.String(), strings.ToLower(parsed.Host), nil
			}
		}
	}

	parts := strings.Split(line, ":")
	switch len(parts) {
	case 2:
		// `host:port`
		host := strings.TrimSpace(parts[0])
		port := strings.TrimSpace(parts[1])
		if host == "" || !isNumericPort(port) {
			return "", "", fmt.Errorf("invalid host:port entry %q", line)
		}
		candidate := fmt.Sprintf("%s://%s:%s", scheme, host, port)
		_, parsed, pErr := ParseProtocol(candidate)
		if pErr != nil {
			return "", "", pErr
		}
		return parsed.String(), strings.ToLower(parsed.Host), nil

	case 4:
		// Webshare standard: `host:port:user:pass`
		host := strings.TrimSpace(parts[0])
		port := strings.TrimSpace(parts[1])
		user := strings.TrimSpace(parts[2])
		pass := strings.TrimSpace(parts[3])
		if host == "" || !isNumericPort(port) {
			return "", "", fmt.Errorf("invalid host:port:user:pass entry")
		}
		u := &url.URL{
			Scheme: scheme,
			Host:   net.JoinHostPort(host, port),
		}
		if user != "" || pass != "" {
			u.User = url.UserPassword(user, pass)
		}
		if _, _, pErr := ParseProtocol(u.String()); pErr != nil {
			return "", "", pErr
		}
		return u.String(), strings.ToLower(u.Host), nil

	default:
		// Fallback for passwords containing ':' in `host:port:user:pa:ss`
		if len(parts) > 4 {
			host := strings.TrimSpace(parts[0])
			port := strings.TrimSpace(parts[1])
			user := strings.TrimSpace(parts[2])
			pass := strings.TrimSpace(strings.Join(parts[3:], ":"))
			if host != "" && isNumericPort(port) {
				u := &url.URL{
					Scheme: scheme,
					Host:   net.JoinHostPort(host, port),
					User:   url.UserPassword(user, pass),
				}
				if _, _, pErr := ParseProtocol(u.String()); pErr == nil {
					return u.String(), strings.ToLower(u.Host), nil
				}
			}
		}
		return "", "", fmt.Errorf("unrecognized proxy format (expected ip:port:user:pass or scheme://user:pass@ip:port)")
	}
}

func isNumericPort(s string) bool {
	if s == "" || len(s) > 5 {
		return false
	}
	v := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
		v = v*10 + int(s[i]-'0')
	}
	return v >= 1 && v <= 65535
}

// HostPortKey extracts a lowercase `host:port` deduplication key from any stored proxy URL.
func HostPortKey(rawURL string) string {
	_, parsed, err := ParseProtocol(rawURL)
	if err != nil || parsed == nil {
		return strings.ToLower(strings.TrimSpace(rawURL))
	}
	return strings.ToLower(parsed.Host)
}

// DefaultHeadersForWebSocket returns standard HTTP headers including the factory's User-Agent
// for gorilla/websocket Dial calls.
func (f *TransportFactory) DefaultHeadersForWebSocket(extra http.Header) http.Header {
	hdr := make(http.Header)
	for k, vals := range extra {
		for _, v := range vals {
			hdr.Add(k, v)
		}
	}
	if hdr.Get("User-Agent") == "" {
		hdr.Set("User-Agent", f.UserAgent())
	}
	return hdr
}

// ValidateProxyURL checks whether rawURL is empty/direct or a valid http/https/socks5 URL.
func ValidateProxyURL(rawURL string) error {
	_, _, err := ParseProtocol(rawURL)
	if err != nil {
		return errors.New(err.Error())
	}
	return nil
}
