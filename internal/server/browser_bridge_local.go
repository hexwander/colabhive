package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/colabhive/colabhive/internal/browserbridge"
	"github.com/colabhive/colabhive/internal/models"
)

const (
	browserBridgeLocalAccountsPath = "/api/v1/browser-bridge/local/accounts"
	browserBridgeLocalPairPath     = "/api/v1/browser-bridge/local/pair"
	browserBridgeExtensionHeader   = "X-ColabHive-Extension"
	envBrowserBridgeAllowedExtIDs  = "COLABHIVE_BROWSER_BRIDGE_ALLOWED_EXTENSION_IDS"
)

type browserBridgeLocalAccount struct {
	ID                string `json:"id"`
	Email             string `json:"email"`
	Enabled           bool   `json:"enabled"`
	Health            string `json:"health"`
	SubscriptionTier  string `json:"subscription_tier,omitempty"`
	ActiveAssignments int    `json:"active_assignments"`
	BrowserConnected  bool   `json:"browser_connected"`
}

func isBrowserExtensionOrigin(origin string) bool {
	trimmed := strings.TrimSpace(origin)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Path != "" && u.Path != "/" {
		return false
	}
	if strings.TrimSpace(u.Host) == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "chrome-extension", "moz-extension", "safari-web-extension":
		return true
	default:
		return false
	}
}

func isAllowedLocalExtensionOrigin(origin string) bool {
	if !isBrowserExtensionOrigin(origin) {
		return false
	}
	allowRaw := strings.TrimSpace(os.Getenv(envBrowserBridgeAllowedExtIDs))
	if allowRaw == "" {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || u == nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Host))
	full := strings.ToLower(strings.TrimSpace(origin))
	for _, part := range strings.Split(allowRaw, ",") {
		cand := strings.ToLower(strings.TrimSpace(part))
		if cand == "" {
			continue
		}
		if cand == host || cand == full {
			return true
		}
	}
	return false
}

func isBrowserBridgeLocalExtensionPath(p string) bool {
	return p == browserBridgeLocalAccountsPath || p == browserBridgeLocalPairPath
}

func (s *Server) browserBridgeLocalAutoAllowed(w http.ResponseWriter) bool {
	if s == nil || s.isAuthRequired() {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error":   "local auto-pairing is only available in keyless local mode; use a one-time pairing code",
			"message": "local auto-pairing is only available in keyless local mode; use a one-time pairing code",
			"code":    "local_pairing_disabled",
			"status":  http.StatusForbidden,
		})
		return false
	}
	if s.getBrowserBridge() == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":   "browser bridge is not enabled",
			"message": "browser bridge is not enabled",
			"code":    browserbridge.CodeServiceClosed,
			"status":  http.StatusServiceUnavailable,
		})
		return false
	}
	return true
}

func (s *Server) validateBrowserBridgeLocalRequest(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !s.browserBridgeLocalAutoAllowed(w) {
		return "", false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		if !isAllowedLocalExtensionOrigin(origin) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":   "forbidden: extension origin is not allowed for local browser bridge",
				"message": "forbidden: extension origin is not allowed for local browser bridge",
				"code":    "origin_not_allowed",
				"status":  http.StatusForbidden,
			})
			return "", false
		}
		if strings.TrimSpace(r.Header.Get(browserBridgeExtensionHeader)) != "1" {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":   "forbidden: missing required X-ColabHive-Extension header",
				"message": "forbidden: missing required X-ColabHive-Extension header",
				"code":    "missing_extension_header",
				"status":  http.StatusForbidden,
			})
			return "", false
		}
	}
	return origin, true
}

func (s *Server) listLocalColabAccounts(r *http.Request) ([]*models.Account, error) {
	var list []*models.Account
	var err error
	if s.pool != nil {
		list, err = s.pool.ListAccounts(r.Context())
	} else if s.st != nil {
		list, err = s.st.ListAccounts(r.Context())
	}
	if err != nil {
		return nil, err
	}
	out := make([]*models.Account, 0, len(list))
	for _, acc := range list {
		if acc == nil || strings.TrimSpace(acc.ID) == "" {
			continue
		}
		if acc.EffectiveProvider() != models.ProviderColab {
			continue
		}
		out = append(out, acc)
	}
	return out, nil
}

func (s *Server) handleBrowserBridgeLocalAccounts(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.validateBrowserBridgeLocalRequest(w, r); !ok {
		return
	}
	accs, err := s.listLocalColabAccounts(r)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to list accounts")
		return
	}
	connected := map[string]bool{}
	if svc := s.getBrowserBridge(); svc != nil {
		for _, c := range svc.Status().Connections {
			connected[c.AccountID] = true
		}
	}
	out := make([]browserBridgeLocalAccount, 0, len(accs))
	for _, acc := range accs {
		out = append(out, browserBridgeLocalAccount{
			ID:                acc.ID,
			Email:             acc.Email,
			Enabled:           acc.Enabled,
			Health:            string(acc.Health),
			SubscriptionTier:  string(acc.SubscriptionTier),
			ActiveAssignments: acc.ActiveAssignments,
			BrowserConnected:  connected[acc.ID],
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":  true,
		"accounts": out,
	})
}

func (s *Server) handleBrowserBridgeLocalPair(w http.ResponseWriter, r *http.Request) {
	origin, ok := s.validateBrowserBridgeLocalRequest(w, r)
	if !ok {
		return
	}
	var req struct {
		AccountID    string `json:"account_id,omitempty"`
		AccountEmail string `json:"account_email,omitempty"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	accountID := strings.TrimSpace(req.AccountID)
	accountEmail := strings.TrimSpace(req.AccountEmail)
	accs, listErr := s.listLocalColabAccounts(r)
	if accountID == "" && accountEmail == "" {
		if listErr != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to list accounts")
			return
		}
		for _, acc := range accs {
			if acc.Enabled && acc.Health != models.HealthAuthExpired && acc.Health != models.HealthRevokedByUser {
				accountID = acc.ID
				break
			}
		}
		if accountID == "" && len(accs) > 0 {
			accountID = accs[0].ID
		}
	}
	if accountID == "" && accountEmail == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error":   "no Google Colab account in pool; add one in ColabHive first",
			"message": "no Google Colab account in pool; add one in ColabHive first",
			"code":    browserbridge.CodeAccountNotFound,
			"status":  http.StatusNotFound,
		})
		return
	}
	resolvedID := accountID
	if resolvedID == "" && accountEmail != "" && listErr == nil {
		for _, acc := range accs {
			if strings.EqualFold(strings.TrimSpace(acc.Email), accountEmail) {
				resolvedID = acc.ID
				break
			}
		}
	}
	svc := s.getBrowserBridge()
	if resolvedID != "" && origin != "" {
		if existingOrigin := svc.ActiveOriginForAccount(resolvedID); existingOrigin != "" && !strings.EqualFold(existingOrigin, origin) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":   "account already has an active browser connection from a different extension; disconnect it in ColabHive first",
				"message": "account already has an active browser connection from a different extension; disconnect it in ColabHive first",
				"code":    "origin_conflict",
				"status":  http.StatusConflict,
			})
			return
		}
	}
	info, err := svc.CreatePairingToken(r.Context(), browserbridge.PairingRequest{
		AccountID:      accountID,
		AccountEmail:   accountEmail,
		Connector:      browserbridge.ConnectorExtension,
		ExpectedOrigin: origin,
	})
	if err != nil {
		writeBrowserBridgeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}
