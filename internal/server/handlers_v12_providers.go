package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/pool"
	"github.com/colabhive/colabhive/internal/sshtunnel"
)

const (
	maxSSHRequestBodyBytes = 256 << 10 // 256 KiB (accommodates PEM private keys safely)
)

// v12ProviderPoolService is an optional capability interface implemented by *pool.Service
// for v1.2 SSH GPU hosts, local ~/.ssh discovery, SSH verify, and pre-checkout workspace wipes.
// Type-asserted cleanly at runtime so lightweight test mocks implementing models.AccountPoolService
// remain 100% source-compatible.
type v12ProviderPoolService interface {
	ProbeSSHNode(ctx context.Context, req models.SSHConnectRequest) (*models.SSHProbeResult, error)
	ConnectSSHNode(ctx context.Context, req models.SSHConnectRequest) (*models.Account, error)
	WipeAccountWorkspace(ctx context.Context, accountID string) (*models.ProviderWipeResult, error)
	DiscoverLocalSSH(ctx context.Context) (*sshtunnel.LocalSSHDiscovery, error)
	VerifySSHAccount(ctx context.Context, accountID string, runKernelSmoke bool) (*models.AccountVerifyResult, error)
}

func (s *Server) v12ProviderPool() (v12ProviderPoolService, bool) {
	if s == nil || s.pool == nil {
		return nil, false
	}
	p, ok := any(s.pool).(v12ProviderPoolService)
	return p, ok
}

// GET /api/v1/providers/ssh/local-keys
// Returns metadata ONLY for local ~/.ssh private keys & ~/.ssh/config hosts (blocked in `--mode cloud`).
func (s *Server) handleDiscoverLocalSSH(w http.ResponseWriter, r *http.Request) {
	v12Pool, ok := s.v12ProviderPool()
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "external provider pool service not configured")
		return
	}
	res, err := v12Pool.DiscoverLocalSSH(r.Context())
	if err != nil {
		writeJSONError(w, mapV12ProviderErrorStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// POST /api/v1/providers/ssh/probe
func (s *Server) handleProbeSSHNode(w http.ResponseWriter, r *http.Request) {
	v12Pool, ok := s.v12ProviderPool()
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "external provider pool service not configured")
		return
	}
	var req models.SSHConnectRequest
	if err := decodeJSONBodyLimit(r, &req, maxSSHRequestBodyBytes); err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	res, err := v12Pool.ProbeSSHNode(r.Context(), req)
	if err != nil {
		msg := sanitizeV12SSHHTTPMessage(err, req)
		status := mapV12ProviderErrorStatus(err)
		// Preserve probe payload (including observed new host-key fingerprint!) on 409 mismatch
		// so the UI can display BOTH old and new fingerprints before asking the user to trust rotation.
		if res != nil && (status == http.StatusConflict || res.HostKeyChanged) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":   msg,
				"message": msg,
				"probe":   res,
			})
			return
		}
		writeJSONError(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// POST /api/v1/providers/ssh/connect
func (s *Server) handleConnectSSHNode(w http.ResponseWriter, r *http.Request) {
	v12Pool, ok := s.v12ProviderPool()
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "external provider pool service not configured")
		return
	}
	var req models.SSHConnectRequest
	if err := decodeJSONBodyLimit(r, &req, maxSSHRequestBodyBytes); err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	acc, err := v12Pool.ConnectSSHNode(r.Context(), req)
	if err != nil {
		writeJSONError(w, mapV12ProviderErrorStatus(err), sanitizeV12SSHHTTPMessage(err, req))
		return
	}
	writeJSON(w, http.StatusOK, acc)
}

// POST /api/v1/accounts/{id}/wipe
func (s *Server) handleWipeAccountWorkspace(w http.ResponseWriter, r *http.Request) {
	v12Pool, ok := s.v12ProviderPool()
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "external provider pool service not configured")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "account id is required")
		return
	}

	res, err := v12Pool.WipeAccountWorkspace(r.Context(), id)
	if err != nil {
		status := mapV12ProviderErrorStatus(err)
		msg := sanitizeV12SSHHTTPMessage(err, models.SSHConnectRequest{})
		if res != nil {
			// Surface the partial wipe report (e.g. aborted-before-wipe on drain failure) alongside the error.
			out := *res
			out.Success = false
			out.Error = msg
			writeJSON(w, status, map[string]any{
				"error":   msg,
				"message": msg,
				"result":  &out,
			})
			return
		}
		writeJSONError(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func mapV12ProviderErrorStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	switch {
	case errors.Is(err, models.ErrUnsupportedProvider):
		return http.StatusBadRequest
	case errors.Is(err, pool.ErrWorkspaceDrainFailed):
		// Active sessions could not be drained: the wipe was aborted, retry once they stop.
		return http.StatusConflict
	case errors.Is(err, sshtunnel.ErrHostAccessDenied),
		errors.Is(err, sshtunnel.ErrLocalKeyAccessDenied):
		return http.StatusForbidden
	case errors.Is(err, sshtunnel.ErrHostKeyMismatch):
		return http.StatusConflict
	case errors.Is(err, sshtunnel.ErrInvalidSSHCommand),
		errors.Is(err, sshtunnel.ErrUnsafeWorkDir),
		errors.Is(err, sshtunnel.ErrUnsafeRemotePath),
		errors.Is(err, sshtunnel.ErrPassphraseRequired),
		errors.Is(err, sshtunnel.ErrInvalidPassphrase),
		errors.Is(err, sshtunnel.ErrPuTTYKeyUnsupported):
		return http.StatusBadRequest
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "ssh connect") || strings.Contains(lower, "dial ") || strings.Contains(lower, "ssh handshake") {
		return http.StatusBadGateway
	}
	return mapServiceErrorStatus(err)
}

func sanitizeV12SSHHTTPMessage(err error, req models.SSHConnectRequest) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, secret := range []string{req.Password, req.PrivateKey, req.PrivateKeyPassphrase} {
		if secret != "" && strings.Contains(msg, secret) {
			msg = strings.ReplaceAll(msg, secret, "[REDACTED]")
		}
	}
	return msg
}
