package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/runtime"
)

type httpGPUGrabber interface {
	SubmitGPUGrab(ctx context.Context, req models.GPUGrabRequest) (*models.GPUGrabTicket, bool, error)
	GetGPUGrabTicket(ctx context.Context, ticketID string, apiKeyID string, waitSec int) (*models.GPUGrabTicket, error)
	ListGPUGrabTickets(ctx context.Context, apiKeyID string, activeOnly bool) []*models.GPUGrabTicket
	CancelGPUGrabTicket(ctx context.Context, ticketID string, apiKeyID string) (*models.GPUGrabTicket, error)
}

func (s *Server) handleListGrabTickets(w http.ResponseWriter, r *http.Request) {
	grabber, ok := s.runtime.(httpGPUGrabber)
	if !ok || grabber == nil {
		writeJSON(w, http.StatusOK, map[string]any{"tickets": []*models.GPUGrabTicket{}})
		return
	}
	keyID := ""
	if k := s.requestAPIKey(r); k != nil {
		keyID = k.ID
	}
	activeOnly := strings.EqualFold(r.URL.Query().Get("active_only"), "true") || r.URL.Query().Get("active_only") == "1"
	tickets := grabber.ListGPUGrabTickets(r.Context(), keyID, activeOnly)
	writeJSON(w, http.StatusOK, map[string]any{"tickets": tickets})
}

func (s *Server) handleSubmitGrabTicket(w http.ResponseWriter, r *http.Request) {
	grabber, ok := s.runtime.(httpGPUGrabber)
	if !ok || grabber == nil {
		writeJSONError(w, http.StatusNotImplemented, "GPU grab queue is unavailable on this runtime engine")
		return
	}
	var req models.GPUGrabRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.LeaseHolder == "" {
		req.LeaseHolder = strings.TrimSpace(r.Header.Get("X-ColabHive-Lease-Holder"))
	}
	if req.CallerName == "" {
		req.CallerName = strings.TrimSpace(r.Header.Get("X-ColabHive-Caller"))
	}
	if k := s.requestAPIKey(r); k != nil {
		req.APIKeyID = k.ID
		req.AllowedGroups = append([]string(nil), k.AllowedGroups...)
		if req.CallerName == "" {
			req.CallerName = k.Name
		}
	}
	ticket, deduplicated, err := grabber.SubmitGPUGrab(r.Context(), req)
	if err != nil {
		msg := err.Error()
		if s.requestAPIKey(r) != nil {
			msg = redactEmailsInServerText(msg, "")
		}
		writeJSONError(w, http.StatusBadRequest, msg)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ticket":       ticket,
		"deduplicated": deduplicated,
	})
}

func (s *Server) handleGetGrabTicket(w http.ResponseWriter, r *http.Request) {
	grabber, ok := s.runtime.(httpGPUGrabber)
	if !ok || grabber == nil {
		writeJSONError(w, http.StatusNotImplemented, "GPU grab queue is unavailable on this runtime engine")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	keyID := ""
	if k := s.requestAPIKey(r); k != nil {
		keyID = k.ID
	}
	waitSec := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("wait_sec")); raw != "" {
		if parsed, pErr := strconv.Atoi(raw); pErr == nil && parsed > 0 {
			waitSec = parsed
		}
	}
	ticket, err := grabber.GetGPUGrabTicket(r.Context(), id, keyID, waitSec)
	if err != nil {
		if errors.Is(err, runtime.ErrGrabTicketForbidden) {
			writeJSONError(w, http.StatusForbidden, "forbidden: GPU grab ticket belongs to another principal")
			return
		}
		if errors.Is(err, runtime.ErrGrabTicketNotFound) {
			writeJSONError(w, http.StatusNotFound, "GPU grab ticket not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": ticket})
}

func (s *Server) handleCancelGrabTicket(w http.ResponseWriter, r *http.Request) {
	grabber, ok := s.runtime.(httpGPUGrabber)
	if !ok || grabber == nil {
		writeJSONError(w, http.StatusNotImplemented, "GPU grab queue is unavailable on this runtime engine")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	keyID := ""
	if k := s.requestAPIKey(r); k != nil {
		keyID = k.ID
	}
	ticket, err := grabber.CancelGPUGrabTicket(r.Context(), id, keyID)
	if err != nil {
		if errors.Is(err, runtime.ErrGrabTicketForbidden) {
			writeJSONError(w, http.StatusForbidden, "forbidden: GPU grab ticket belongs to another principal")
			return
		}
		if errors.Is(err, runtime.ErrGrabTicketNotFound) {
			writeJSONError(w, http.StatusNotFound, "GPU grab ticket not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": ticket})
}

type httpGPUGrabUnpinner interface {
	UnpinGPUGrabTicket(ctx context.Context, ticketID string, apiKeyID string) (*models.GPUGrabTicket, error)
	UnpinAllColabGrabTickets(ctx context.Context, apiKeyID string) ([]*models.GPUGrabTicket, int)
}

func (s *Server) handleUnpinGrabTicket(w http.ResponseWriter, r *http.Request) {
	unpinner, ok := s.runtime.(httpGPUGrabUnpinner)
	if !ok || unpinner == nil {
		writeJSONError(w, http.StatusNotImplemented, "GPU grab queue unpin is unavailable on this runtime engine")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	keyID := ""
	if k := s.requestAPIKey(r); k != nil {
		keyID = k.ID
	}
	ticket, err := unpinner.UnpinGPUGrabTicket(r.Context(), id, keyID)
	if err != nil {
		if errors.Is(err, runtime.ErrGrabTicketForbidden) {
			writeJSONError(w, http.StatusForbidden, "forbidden: GPU grab ticket belongs to another principal")
			return
		}
		if errors.Is(err, runtime.ErrGrabTicketNotFound) {
			writeJSONError(w, http.StatusNotFound, "GPU grab ticket not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": ticket})
}

func (s *Server) handleUnpinAllGrabTickets(w http.ResponseWriter, r *http.Request) {
	unpinner, ok := s.runtime.(httpGPUGrabUnpinner)
	if !ok || unpinner == nil {
		writeJSONError(w, http.StatusNotImplemented, "GPU grab queue unpin is unavailable on this runtime engine")
		return
	}
	keyID := ""
	if k := s.requestAPIKey(r); k != nil {
		keyID = k.ID
	}
	tickets, count := unpinner.UnpinAllColabGrabTickets(r.Context(), keyID)
	writeJSON(w, http.StatusOK, map[string]any{
		"tickets":        tickets,
		"unpinned_count": count,
	})
}

type httpGPUGrabFallbackUnlocker interface {
	EnableLargeVRAMFallbackTicket(ctx context.Context, ticketID string, apiKeyID string) (*models.GPUGrabTicket, error)
	EnableLargeVRAMFallbackAllTickets(ctx context.Context, apiKeyID string) ([]*models.GPUGrabTicket, int)
}

func (s *Server) handleEnableFallbackGrabTicket(w http.ResponseWriter, r *http.Request) {
	unlocker, ok := s.runtime.(httpGPUGrabFallbackUnlocker)
	if !ok || unlocker == nil {
		writeJSONError(w, http.StatusNotImplemented, "GPU grab queue fallback unlock is unavailable on this runtime engine")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	keyID := ""
	if k := s.requestAPIKey(r); k != nil {
		keyID = k.ID
	}
	ticket, err := unlocker.EnableLargeVRAMFallbackTicket(r.Context(), id, keyID)
	if err != nil {
		if errors.Is(err, runtime.ErrGrabTicketForbidden) {
			writeJSONError(w, http.StatusForbidden, "forbidden: GPU grab ticket belongs to another principal")
			return
		}
		if errors.Is(err, runtime.ErrGrabTicketNotFound) {
			writeJSONError(w, http.StatusNotFound, "GPU grab ticket not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": ticket})
}

func (s *Server) handleEnableFallbackAllGrabTickets(w http.ResponseWriter, r *http.Request) {
	unlocker, ok := s.runtime.(httpGPUGrabFallbackUnlocker)
	if !ok || unlocker == nil {
		writeJSONError(w, http.StatusNotImplemented, "GPU grab queue fallback unlock is unavailable on this runtime engine")
		return
	}
	keyID := ""
	if k := s.requestAPIKey(r); k != nil {
		keyID = k.ID
	}
	tickets, count := unlocker.EnableLargeVRAMFallbackAllTickets(r.Context(), keyID)
	writeJSON(w, http.StatusOK, map[string]any{
		"tickets":        tickets,
		"unlocked_count": count,
	})
}

type httpLeaseManager interface {
	ForceUnlockSessionLease(ctx context.Context, idOrName string) (*models.RuntimeSession, error)
	ReleaseSessionLease(ctx context.Context, idOrName, callerHolder string, forceSteal bool, warmTTL time.Duration) (*runtime.LeaseReleaseResult, error)
}

func (s *Server) handleUnlockSessionLease(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if _, status, err := s.authorizeSessionForAPIKey(r.Context(), r, id); err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	if s.requestAPIKey(r) != nil {
		writeJSONError(w, http.StatusForbidden, "admin privileges required to force-unlock another agent's lease")
		return
	}
	lm, ok := s.runtime.(httpLeaseManager)
	if !ok || lm == nil {
		writeJSONError(w, http.StatusNotImplemented, "lease manager unavailable")
		return
	}
	updated, err := lm.ForceUnlockSessionLease(r.Context(), id)
	if err != nil {
		writeJSONError(w, mapServiceErrorStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.prepareSessionForResponse(r, updated))
}

type httpExperimentDeleter interface {
	DeleteExperiment(ctx context.Context, id string) error
}

func (s *Server) handleDeleteExperiment(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "experiment id is required")
		return
	}
	if s.requestAPIKey(r) != nil {
		exp, err := s.runtime.GetExperiment(r.Context(), id)
		if err != nil {
			writeJSONError(w, mapServiceErrorStatus(err), err.Error())
			return
		}
		if !s.canAPIKeyAccessExperiment(r.Context(), r, exp) {
			writeJSONError(w, http.StatusForbidden, "forbidden: experiment belongs to a different API key or principal")
			return
		}
		id = exp.ID
	}
	if del, ok := s.runtime.(httpExperimentDeleter); ok && del != nil {
		if err := del.DeleteExperiment(r.Context(), id); err != nil {
			writeJSONError(w, mapServiceErrorStatus(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
		return
	}
	writeJSONError(w, http.StatusNotImplemented, "experiment delete unavailable")
}
