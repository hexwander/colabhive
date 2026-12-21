package server

import (
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/gorilla/websocket"

	"github.com/colabhive/colabhive/internal/browserbridge"
)

const browserBridgeWSPath = "/api/v1/browser-bridge/ws"

// SetBrowserBridge attaches the optional Browser Bridge service used by the companion
// extension / desktop CDP host. It may be nil to disable the feature.
func (s *Server) SetBrowserBridge(svc *browserbridge.Service) {
	if s == nil {
		return
	}
	s.browserBridgeMu.Lock()
	s.browserBridge = svc
	s.browserBridgeMu.Unlock()
}

func (s *Server) getBrowserBridge() *browserbridge.Service {
	if s == nil {
		return nil
	}
	s.browserBridgeMu.RLock()
	svc := s.browserBridge
	s.browserBridgeMu.RUnlock()
	return svc
}

func (s *Server) handleCreateBrowserBridgePairing(w http.ResponseWriter, r *http.Request) {
	svc := s.getBrowserBridge()
	if svc == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "browser bridge is not enabled")
		return
	}
	var req browserbridge.PairingRequest
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	info, err := svc.CreatePairingToken(r.Context(), req)
	if err != nil {
		writeBrowserBridgeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleGetBrowserBridgeStatus(w http.ResponseWriter, r *http.Request) {
	svc := s.getBrowserBridge()
	if svc == nil {
		writeJSON(w, http.StatusOK, browserbridge.StatusSnapshot{
			Enabled:         false,
			ProtocolVersion: browserbridge.ProtocolVersion,
			Connections:     []browserbridge.ConnectionInfo{},
		})
		return
	}
	writeJSON(w, http.StatusOK, svc.Status())
}

func (s *Server) handleDisconnectBrowserBridge(w http.ResponseWriter, r *http.Request) {
	svc := s.getBrowserBridge()
	if svc == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "browser bridge is not enabled")
		return
	}
	var req struct {
		ConnectionID string `json:"connection_id,omitempty"`
		AccountID    string `json:"account_id,omitempty"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	id := strings.TrimSpace(req.ConnectionID)
	if id == "" {
		id = strings.TrimSpace(req.AccountID)
	}
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "connection_id or account_id is required")
		return
	}
	if !svc.Disconnect(id) {
		writeJSONError(w, http.StatusNotFound, "browser connection not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"disconnected": true, "id": id})
}

func writeBrowserBridgeError(w http.ResponseWriter, err error) {
	code := browserbridge.ErrorCode(err)
	status := http.StatusInternalServerError
	msg := "browser bridge error"
	if err != nil && strings.TrimSpace(err.Error()) != "" {
		msg = err.Error()
	}
	switch code {
	case browserbridge.CodeBadRequest, browserbridge.CodeUnsupported, browserbridge.CodeInvalidToken:
		status = http.StatusBadRequest
	case browserbridge.CodeAccountNotFound:
		status = http.StatusNotFound
	case browserbridge.CodeAccountMismatch:
		status = http.StatusForbidden
	case browserbridge.CodeServiceClosed, browserbridge.CodeNotConnected, browserbridge.CodeDisconnected:
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{
		"error":   msg,
		"message": msg,
		"code":    code,
		"status":  status,
	})
}

func (s *Server) handleBrowserBridgeWS(w http.ResponseWriter, r *http.Request) {
	svc := s.getBrowserBridge()
	if svc == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "browser bridge is not enabled")
		return
	}
	grant, ok := browserbridge.PairingGrantFromContext(r.Context())
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized: missing browser bridge pairing grant")
		return
	}
	upgrader := websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 16384,
		CheckOrigin: func(req *http.Request) bool {
			return s.browserBridgeOriginAllowed(req)
		},
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	svc.ServeConn(r.Context(), conn, grant, r.RemoteAddr)
}

func (s *Server) handleConnectBrowserPage(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	serverURL := strings.TrimRight(strings.TrimSpace(s.cfg.PublicURL), "/")
	if serverURL == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		serverURL = scheme + "://" + r.Host
	}
	wsURL := serverURL
	switch {
	case strings.HasPrefix(strings.ToLower(wsURL), "https://"):
		wsURL = "wss://" + wsURL[len("https://"):]
	case strings.HasPrefix(strings.ToLower(wsURL), "http://"):
		wsURL = "ws://" + wsURL[len("http://"):]
	}
	wsURL = strings.TrimRight(wsURL, "/") + browserBridgeWSPath

	var body strings.Builder
	body.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Connect Browser — ColabHive</title>`)
	body.WriteString(`<style>body{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;background:#0f172a;color:#e2e8f0;margin:0;padding:32px;line-height:1.55}main{max-width:720px;margin:0 auto;background:#1e293b;border:1px solid #334155;border-radius:14px;padding:24px 28px}h1{margin:0 0 6px;font-size:22px}p{color:#cbd5e1}code,pre{background:#0f172a;border:1px solid #334155;border-radius:8px;padding:2px 6px;color:#93c5fd}pre{padding:12px;overflow:auto;white-space:pre-wrap;word-break:break-all}.code{font-size:18px;padding:10px 14px;display:inline-block;margin:8px 0;user-select:all}.steps li{margin:8px 0}.warn{border-left:3px solid #f59e0b;padding-left:12px;color:#fcd34d}</style></head><body><main>`)
	body.WriteString(`<h1>ColabHive Browser Connector</h1>`)
	if code == "" {
		body.WriteString(`<p>No pairing code was provided. Open <strong>ColabHive → Accounts &amp; Pool → Browser Bridge</strong>, select a Google Colab account, and click <strong>Generate one-time pairing code</strong> (or run <code>colabhive browser-pair --account-email you@gmail.com</code>), then reopen the pairing link.</p>`)
	} else {
		escapedCode := html.EscapeString(code)
		escapedServer := html.EscapeString(serverURL)
		escapedWS := html.EscapeString(wsURL)
		body.WriteString(`<p>Pairing code (single-use, expires shortly):</p><div><code class="code">` + escapedCode + `</code></div>`)
		body.WriteString(`<ol class="steps">`)
		body.WriteString(`<li>This code is bound to one Google Colab account in your ColabHive pool. Need a new one? Open <strong>ColabHive → Accounts &amp; Pool → Browser Bridge</strong> and click <strong>Generate one-time pairing code</strong> (or run <code>colabhive browser-pair --account-email you@gmail.com</code>).</li>`)
		body.WriteString(`<li>Install the <strong>ColabHive Browser Connector</strong> extension (load the unpacked <code>browser-extension/</code> folder in Chrome/Edge; one-time install).</li>`)
		body.WriteString(`<li>Open the extension popup and enter:<br>Server URL: <code>` + escapedServer + `</code><br>Pairing code: <code>` + escapedCode + `</code><br>WebSocket URL (optional): <code>` + escapedWS + `</code><br>You can also paste this full pairing link into the pairing code field.</li>`)
		body.WriteString(`<li>Click <strong>Connect</strong>. Keep one <code>colab.research.google.com</code> notebook tab open and signed in to the Google account you want ColabHive to use.</li>`)
		body.WriteString(`<li>Alternatively, on a desktop with ColabHive installed (when this code was created for <code>desktop_cdp</code> or <code>any</code> — the UI and <code>browser-pair</code> default), run:<pre>colabhive browser-host --server ` + escapedServer + ` --pair-code ` + escapedCode + ` --ws-url ` + escapedWS + `</pre></li>`)
		body.WriteString(`</ol>`)
		body.WriteString(`<p class="warn">This code is single-use and expires shortly. Never share it or run untrusted commands. ColabHive never receives your Google cookies; it only receives the allocated runtime endpoint and proxy token. If a connection attempt fails, generate a fresh code.</p>`)
	}
	body.WriteString(`</main></body></html>`)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body.String())
}

// browserBridgeOriginAllowed accepts extension origins, Colab page origins (for userscript-style
// hosts), loopback desktop origins, and the configured public origin. Pairing tokens remain the
// primary authentication factor; this check is defense in depth against cross-site WebSocket abuse.
func (s *Server) browserBridgeOriginAllowed(r *http.Request) bool {
	if r == nil {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	lower := strings.ToLower(origin)
	if isBrowserExtensionOrigin(origin) {
		return isAllowedLocalExtensionOrigin(origin)
	}
	if lower == "https://colab.research.google.com" || lower == "https://colab.google.com" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.Path != "" && u.Path != "/" {
		return false
	}
	if isAllowedLoopbackHost(u.Host) {
		return true
	}
	if pub := strings.TrimRight(strings.TrimSpace(s.cfg.PublicURL), "/"); pub != "" {
		if pu, pErr := url.Parse(pub); pErr == nil && pu.Host != "" {
			if strings.EqualFold(u.Scheme, pu.Scheme) && strings.EqualFold(u.Host, pu.Host) {
				return true
			}
		}
	}
	return false
}
