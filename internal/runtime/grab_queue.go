package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

const (
	defaultGrabMaxWaitMin  = 30
	minGrabMaxWaitMin      = 1
	maxGrabMaxWaitMin      = 180
	defaultGrabHoldWarmMin = 20
	minGrabHoldWarmMin     = 5
	maxGrabHoldWarmMin     = 60
	maxGrabLongPollSec     = 55
	maxRetainedGrabTickets = 256
	maxActiveGrabTickets   = 128
	terminalGrabRetainTTL  = 4 * time.Hour
	grabAgingStepDuration  = 5 * time.Minute
)

// ErrGrabTicketNotFound is returned when a requested background GPU grab ticket does not exist.
var ErrGrabTicketNotFound = errors.New("runtime: GPU grab ticket not found")

// ErrGrabTicketForbidden is returned when a scoped API key attempts to access another tenant's ticket.
var ErrGrabTicketForbidden = errors.New("runtime: forbidden access to GPU grab ticket")

// Overridable clocks, worker concurrency & backoff schedule for fast, deterministic unit tests.
var (
	grabQueueNow      = func() time.Time { return time.Now().UTC() }
	grabWorkerLimit   = 3 // Up to 3 distinct queued tickets probing 3 distinct accounts concurrently
	grabBaseIntervals = []time.Duration{
		15 * time.Second,
		25 * time.Second,
		35 * time.Second,
		45 * time.Second,
	}
	grabJitterFactor = 0.20
)

type grabAccCapacitySnap struct {
	enabled     bool
	schedulable bool
	freeSlots   int
}

type grabTicketEntry struct {
	ticket        *models.GPUGrabTicket
	req           models.GPUGrabRequest
	fingerprint   string
	notifyCh      chan struct{}
	lastProbedAt  time.Time
	attemptGen    uint64
	attemptCancel context.CancelFunc
}

func computeGrabRequestFingerprint(req models.GPUGrabRequest) string {
	idxParts := make([]string, len(req.GPUIndices))
	for i, idx := range req.GPUIndices {
		idxParts[i] = fmt.Sprintf("%d", idx)
	}
	return fmt.Sprintf(
		"acc=%s|prov=%s|sel=%s|cnt=%d|idx=%s|maxp=%.4f|strict=%t|fb=%t|extfb=%t|hm=%t|grp=%s|sticky=%s",
		req.Accelerator,
		req.Provider,
		strings.ToLower(strings.TrimSpace(req.AccountSelector)),
		req.GPUCount,
		strings.Join(idxParts, ","),
		req.MaxPriceUSDHr,
		req.StrictGPU,
		req.AutoFallback,
		req.AllowExternalFallback,
		req.HighMem,
		strings.ToLower(strings.TrimSpace(req.CallerGroup)),
		strings.TrimSpace(req.StickyKey),
	)
}

type gpuGrabQueue struct {
	mu              sync.Mutex
	tickets         map[string]*grabTicketEntry
	order           []string
	accSnap         map[string]grabAccCapacitySnap
	groupLastServed map[string]time.Time
	wakeCh          chan struct{}
	started         bool
	closed          bool
	stopCh          chan struct{}
}

func newGPUGrabQueue() *gpuGrabQueue {
	return &gpuGrabQueue{
		tickets:         make(map[string]*grabTicketEntry),
		accSnap:         make(map[string]grabAccCapacitySnap),
		groupLastServed: make(map[string]time.Time),
		wakeCh:          make(chan struct{}, 1),
		stopCh:          make(chan struct{}),
	}
}

func (e *Engine) ensureGrabQueue() *gpuGrabQueue {
	e.grabMu.Lock()
	defer e.grabMu.Unlock()
	if e.grabQueue == nil {
		e.grabQueue = newGPUGrabQueue()
	}
	return e.grabQueue
}

type persistedGrabEntry struct {
	Ticket       models.GPUGrabTicket  `json:"ticket"`
	Req          models.GPUGrabRequest `json:"req"`
	LastProbedAt time.Time             `json:"last_probed_at,omitempty"`
}

type persistedGrabQueue struct {
	Version         int                  `json:"version"`
	SavedAt         time.Time            `json:"saved_at"`
	Entries         []persistedGrabEntry `json:"entries"`
	GroupLastServed map[string]time.Time `json:"group_last_served,omitempty"`
}

func (e *Engine) grabQueuePersistPath() string {
	dir := strings.TrimSpace(e.opts.DataDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "grab_queue.json")
}

func snapshotGrabQueueForPersistLocked(q *gpuGrabQueue, now time.Time) []byte {
	if q == nil {
		return nil
	}
	snap := persistedGrabQueue{
		Version:         1,
		SavedAt:         now,
		Entries:         make([]persistedGrabEntry, 0, len(q.order)),
		GroupLastServed: make(map[string]time.Time, len(q.groupLastServed)),
	}
	for k, v := range q.groupLastServed {
		if !v.IsZero() {
			snap.GroupLastServed[k] = v
		}
	}
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil || entry.ticket == nil {
			continue
		}
		tCopy := *entry.ticket
		if isGrabTicketActive(tCopy.Status) {
			if !now.Before(tCopy.ExpiresAt) {
				continue
			}
			// Always persist active probing tickets as QUEUED so restart resumes probing immediately.
			tCopy.Status = models.GrabTicketQueued
		} else if isGrabTicketTerminal(tCopy.Status) {
			if tCopy.CompletedAt != nil && now.Sub(*tCopy.CompletedAt) > terminalGrabRetainTTL {
				continue
			}
		}
		snap.Entries = append(snap.Entries, persistedGrabEntry{
			Ticket:       tCopy,
			Req:          entry.req,
			LastProbedAt: entry.lastProbedAt,
		})
	}
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return nil
	}
	return raw
}

func writeGrabQueueFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".grab_queue_*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_, wErr := tmp.Write(data)
	cErr := tmp.Close()
	if wErr != nil || cErr != nil {
		_ = os.Remove(tmpPath)
		if wErr != nil {
			return wErr
		}
		return cErr
	}
	if rErr := os.Rename(tmpPath, path); rErr != nil {
		_ = os.Remove(tmpPath)
		return rErr
	}
	return nil
}

// persistGrabQueue durably writes the active & recent grab queue snapshot to <DataDir>/grab_queue.json.
// Lock order is strictly e.grabPersistMu -> q.mu (never call while holding q.mu).
func (e *Engine) persistGrabQueue(q *gpuGrabQueue) {
	path := e.grabQueuePersistPath()
	if path == "" || q == nil {
		return
	}
	e.grabPersistMu.Lock()
	defer e.grabPersistMu.Unlock()

	now := grabQueueNow()
	q.mu.Lock()
	data := snapshotGrabQueueForPersistLocked(q, now)
	q.mu.Unlock()
	if len(data) == 0 {
		return
	}
	_ = writeGrabQueueFileAtomic(path, data)
}

// loadPersistedGrabQueue restores unexpired QUEUED tickets and recent READY/terminal tickets
// from <DataDir>/grab_queue.json on engine boot so restarts never wipe waiting agents' queues.
func (e *Engine) loadPersistedGrabQueue() {
	path := e.grabQueuePersistPath()
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return
	}
	var snap persistedGrabQueue
	if err := json.Unmarshal(raw, &snap); err != nil {
		return
	}
	if len(snap.Entries) == 0 && len(snap.GroupLastServed) == 0 {
		return
	}

	now := grabQueueNow()
	q := e.ensureGrabQueue()
	hasActive := false

	q.mu.Lock()
	for k, v := range snap.GroupLastServed {
		if !v.IsZero() {
			q.groupLastServed[k] = v
		}
	}
	for _, saved := range snap.Entries {
		id := strings.TrimSpace(saved.Ticket.ID)
		if id == "" {
			continue
		}
		if _, exists := q.tickets[id]; exists {
			continue
		}
		tCopy := saved.Ticket
		if isGrabTicketActive(tCopy.Status) {
			if !now.Before(tCopy.ExpiresAt) {
				continue
			}
			tCopy.Status = models.GrabTicketQueued
			nextAt := now
			tCopy.NextProbeAt = &nextAt
			hasActive = true
		} else if isGrabTicketTerminal(tCopy.Status) {
			if tCopy.CompletedAt != nil && now.Sub(*tCopy.CompletedAt) > terminalGrabRetainTTL {
				continue
			}
		} else {
			continue
		}
		q.tickets[id] = &grabTicketEntry{
			ticket:       &tCopy,
			req:          saved.Req,
			notifyCh:     make(chan struct{}),
			lastProbedAt: saved.LastProbedAt,
		}
		q.order = append(q.order, id)
	}
	if hasActive {
		e.startGrabPollerLocked(q)
	}
	q.mu.Unlock()

	if hasActive {
		q.nudge()
	}
}

func (e *Engine) closeGrabQueue() {
	e.grabMu.Lock()
	q := e.grabQueue
	e.grabMu.Unlock()
	if q == nil {
		return
	}
	e.persistGrabQueue(q)
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.stopCh)
		for _, entry := range q.tickets {
			if entry != nil && entry.notifyCh != nil {
				close(entry.notifyCh)
				entry.notifyCh = make(chan struct{})
			}
		}
	}
	q.mu.Unlock()
}

// notifyGrabQueueWarmPoolReady nudges the centralized grab poller immediately when a scarce
// GPU is parked into the warm pool so queued tickets can claim it in 0ms without calling Google.
func (e *Engine) notifyGrabQueueWarmPoolReady() {
	e.grabMu.Lock()
	q := e.grabQueue
	e.grabMu.Unlock()
	if q == nil {
		return
	}
	now := grabQueueNow()
	q.mu.Lock()
	hasQueued := false
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry != nil && entry.ticket.Status == models.GrabTicketQueued {
			entry.ticket.NextProbeAt = &now
			hasQueued = true
		}
	}
	q.mu.Unlock()
	if hasQueued {
		q.nudge()
	}
}

func (q *gpuGrabQueue) nudge() {
	select {
	case q.wakeCh <- struct{}{}:
	default:
	}
}

func isGrabTicketTerminal(st models.GrabTicketStatus) bool {
	switch st {
	case models.GrabTicketReady, models.GrabTicketExpired, models.GrabTicketCancelled, models.GrabTicketFailed:
		return true
	default:
		return false
	}
}

func isGrabTicketActive(st models.GrabTicketStatus) bool {
	return st == models.GrabTicketQueued || st == models.GrabTicketProbing
}

func clampGrabMaxWaitMin(v int) int {
	if v <= 0 {
		return defaultGrabMaxWaitMin
	}
	if v < minGrabMaxWaitMin {
		return minGrabMaxWaitMin
	}
	if v > maxGrabMaxWaitMin {
		return maxGrabMaxWaitMin
	}
	return v
}

func clampGrabHoldWarmMin(v int) int {
	if v <= 0 {
		return defaultGrabHoldWarmMin
	}
	if v < minGrabHoldWarmMin {
		return minGrabHoldWarmMin
	}
	if v > maxGrabHoldWarmMin {
		return maxGrabHoldWarmMin
	}
	return v
}

func nextGrabBackoff(attempt int) time.Duration {
	if len(grabBaseIntervals) == 0 {
		return 15 * time.Second
	}
	idx := attempt - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(grabBaseIntervals) {
		idx = len(grabBaseIntervals) - 1
	}
	base := grabBaseIntervals[idx]
	if grabJitterFactor <= 0 || base <= 0 {
		return base
	}
	// Deterministic-safe symmetric jitter in [1-f, 1+f]
	delta := (rand.Float64()*2.0 - 1.0) * grabJitterFactor
	d := time.Duration(float64(base) * (1.0 + delta))
	if d <= 0 {
		return base
	}
	return d
}

func isPermanentGrabError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	lower := strings.ToLower(err.Error())
	// Temporary VM slot / concurrency saturation is RETRIABLE as soon as a slot frees (R09)!
	for _, retriable := range []string{
		"active vms",
		"max concurrent vms",
		"concurrent vm limit",
		"slot limit",
		"gpu quota reached",
	} {
		if strings.Contains(lower, retriable) {
			return false
		}
	}
	permanentMarkers := []string{
		"not permitted by api key",
		"api key",
		"unauthorized",
		"forbidden",
		"permission denied",
		"cu budget",
		"compute unit budget",
		"budget exhausted",
		"budget exceeded",
		"invalid accelerator",
		"unsupported accelerator",
		"unsupported provider",
		"invalid provider",
		"no accounts registered",
		"no enabled accounts",
		"exceeds max_price_usd_hr",
		"max_price_usd_hr",
	}
	for _, m := range permanentMarkers {
		if strings.Contains(lower, m) {
			if m == "api key" && !strings.Contains(lower, "disabled") && !strings.Contains(lower, "expired") && !strings.Contains(lower, "revoked") && !strings.Contains(lower, "not permitted") && !strings.Contains(lower, "invalid") {
				continue
			}
			return true
		}
	}
	return false
}

func cloneGrabTicket(src *models.GPUGrabTicket, queuePos int, now time.Time) *models.GPUGrabTicket {
	if src == nil {
		return nil
	}
	cp := *src
	if src.NextProbeAt != nil {
		t := *src.NextProbeAt
		cp.NextProbeAt = &t
	}
	if src.WarmPoolUntil != nil {
		t := *src.WarmPoolUntil
		cp.WarmPoolUntil = &t
	}
	if src.CompletedAt != nil {
		t := *src.CompletedAt
		cp.CompletedAt = &t
	}
	cp.QueuePosition = queuePos
	if isGrabTicketActive(cp.Status) {
		if cp.NextProbeAt != nil {
			rem := int64(cp.NextProbeAt.Sub(now).Seconds())
			if rem < 0 {
				rem = 0
			}
			cp.NextProbeInSec = rem
		}
		pollRec := int(cp.NextProbeInSec) + 5
		if pollRec < 15 {
			pollRec = 15
		}
		if pollRec > 60 {
			pollRec = 60
		}
		cp.RecommendedPollAfterSec = pollRec
	} else {
		cp.NextProbeInSec = 0
		cp.RecommendedPollAfterSec = 0
	}
	return &cp
}

func notifyEntryLocked(entry *grabTicketEntry) {
	if entry == nil {
		return
	}
	if entry.notifyCh != nil {
		close(entry.notifyCh)
	}
	entry.notifyCh = make(chan struct{})
}

func (q *gpuGrabQueue) queuePositionLocked(ticketID string, targetGPU models.AcceleratorType) int {
	now := grabQueueNow()
	entries := make([]*grabTicketEntry, 0, len(q.order))
	for _, id := range q.order {
		e := q.tickets[id]
		if e == nil || !isGrabTicketActive(e.ticket.Status) {
			continue
		}
		if !now.Before(e.ticket.ExpiresAt) {
			continue
		}
		if e.ticket.Accelerator != targetGPU {
			continue
		}
		entries = append(entries, e)
	}
	// Rank positions in actual scheduling order (priority + aging + fair-share + round-robin) (R10).
	for i := 1; i < len(entries); i++ {
		cur := entries[i]
		j := i - 1
		for j >= 0 && grabTicketBeatsAt(cur, entries[j], q.groupLastServed, now) {
			entries[j+1] = entries[j]
			j--
		}
		entries[j+1] = cur
	}
	for idx, e := range entries {
		if e.ticket.ID == ticketID {
			return idx + 1
		}
	}
	return 0
}

func (q *gpuGrabQueue) pruneOldLocked(now time.Time) {
	if len(q.order) <= maxRetainedGrabTickets {
		return
	}
	kept := make([]string, 0, len(q.order))
	for _, id := range q.order {
		e := q.tickets[id]
		if e == nil {
			continue
		}
		if isGrabTicketTerminal(e.ticket.Status) && e.ticket.CompletedAt != nil && now.Sub(*e.ticket.CompletedAt) > terminalGrabRetainTTL {
			delete(q.tickets, id)
			continue
		}
		kept = append(kept, id)
	}
	q.order = kept
}

func (e *Engine) startGrabPollerLocked(q *gpuGrabQueue) {
	if q.started || q.closed {
		return
	}
	q.started = true
	e.bgMu.Lock()
	closed := e.bgClosed
	baseCtx := e.bgCtx
	if !closed {
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		e.bgWg.Add(1)
	}
	e.bgMu.Unlock()
	if closed {
		q.started = false
		return
	}
	go func() {
		defer e.bgWg.Done()
		e.runGrabQueueLoop(baseCtx, q)
	}()
}

// SubmitGPUGrab enqueues (or deduplicates) a polite, centralized background GPU grab ticket.
// Returns (ticket, deduplicated, error). If an active ticket already matches the caller's
// tenant + idempotency key (or tenant + stickyKey + GPU + provider), the existing ticket is
// returned instead of spawning a duplicate probe loop.
func (e *Engine) SubmitGPUGrab(ctx context.Context, req models.GPUGrabRequest) (*models.GPUGrabTicket, bool, error) {
	rawAcc := strings.TrimSpace(string(req.Accelerator))
	if rawAcc == "" {
		rawAcc = string(models.AcceleratorA100)
	}
	normAcc, err := models.NormalizeAccelerator(rawAcc)
	if err != nil {
		return nil, false, err
	}
	req.Accelerator = normAcc

	if rawProv := strings.TrimSpace(string(req.Provider)); rawProv != "" {
		normProv := models.NormalizeProviderType(rawProv)
		switch normProv {
		case models.ProviderColab, models.ProviderSSH:
			req.Provider = normProv
		default:
			return nil, false, fmt.Errorf("invalid provider %q (allowed: colab, ssh)", rawProv)
		}
	}

	req.MaxWaitMin = clampGrabMaxWaitMin(req.MaxWaitMin)
	req.HoldWarmMin = clampGrabHoldWarmMin(req.HoldWarmMin)
	req.Priority = NormalizeGrabPriority(req.Priority)
	req.APIKeyID = strings.TrimSpace(req.APIKeyID)
	req.StickyKey = strings.TrimSpace(req.StickyKey)
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	req.LeaseHolder = DeriveLeaseHolder(req.LeaseHolder, req.CallerName, req.StickyKey)
	req.CallerGroup = NormalizeCallerGroup(req.CallerGroup, req.CallerName, req.LeaseHolder)
	if isScarceWarmPoolGPU(req.Accelerator) && !req.AutoFallback {
		req.StrictGPU = true
	}

	q := e.ensureGrabQueue()
	now := grabQueueNow()

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil, false, errors.New("runtime engine is shutting down")
	}
	q.pruneOldLocked(now)

	reqFP := computeGrabRequestFingerprint(req)

	// Expire any stale active tickets inline before dedup/cap checks (R10).
	activeCount := 0
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil || !isGrabTicketActive(entry.ticket.Status) {
			continue
		}
		if !now.Before(entry.ticket.ExpiresAt) {
			if entry.attemptCancel != nil {
				entry.attemptCancel()
				entry.attemptCancel = nil
			}
			entry.attemptGen++
			entry.ticket.Status = models.GrabTicketExpired
			entry.ticket.StatusMessage = fmt.Sprintf("Grab window (%dm) expired without acquiring %s", entry.ticket.MaxWaitMin, entry.ticket.Accelerator)
			entry.ticket.NextProbeAt = nil
			entry.ticket.UpdatedAt = now
			entry.ticket.CompletedAt = &now
			notifyEntryLocked(entry)
			continue
		}
		activeCount++
	}

	// Deduplicate against unexpired active (or recently completed READY for explicit idempotency_key)
	// tickets matching the same tenant + normalized request fingerprint (R10/M01).
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil || entry.ticket == nil {
			continue
		}
		if entry.ticket.APIKeyID != req.APIKeyID {
			continue
		}
		entryFP := entry.fingerprint
		if entryFP == "" {
			entryFP = computeGrabRequestFingerprint(entry.req)
		}
		if req.IdempotencyKey != "" && entry.ticket.IdempotencyKey == req.IdempotencyKey {
			recentReady := entry.ticket.Status == models.GrabTicketReady && entry.ticket.CompletedAt != nil && now.Sub(*entry.ticket.CompletedAt) <= 10*time.Minute
			if isGrabTicketActive(entry.ticket.Status) || recentReady {
				if entryFP != reqFP {
					q.mu.Unlock()
					return nil, false, fmt.Errorf("idempotency_key %q already used for a different GPU grab request", req.IdempotencyKey)
				}
				cp := cloneGrabTicket(entry.ticket, q.queuePositionLocked(id, entry.ticket.Accelerator), now)
				q.mu.Unlock()
				return cp, true, nil
			}
		}
		if !isGrabTicketActive(entry.ticket.Status) {
			continue
		}
		if req.IdempotencyKey == "" && req.StickyKey != "" && entryFP == reqFP {
			cp := cloneGrabTicket(entry.ticket, q.queuePositionLocked(id, entry.ticket.Accelerator), now)
			q.mu.Unlock()
			return cp, true, nil
		}
	}

	if activeCount >= maxActiveGrabTickets {
		q.mu.Unlock()
		return nil, false, fmt.Errorf("grab queue active ticket cap (%d) reached; cancel unused tickets or retry shortly", maxActiveGrabTickets)
	}

	ticketID := models.NewPrefixedID("grab_")
	nextProbe := now
	t := &models.GPUGrabTicket{
		ID:                    ticketID,
		Name:                  strings.TrimSpace(req.Name),
		Accelerator:           req.Accelerator,
		Provider:              req.Provider,
		Strategy:              req.Strategy,
		AccountSelector:       strings.TrimSpace(req.AccountSelector),
		AllowExternalFallback: req.AllowExternalFallback,
		MaxPriceUSDHr:         req.MaxPriceUSDHr,
		StrictGPU:             req.StrictGPU,
		AutoFallback:          req.AutoFallback,
		Priority:              req.Priority,
		CallerGroup:           req.CallerGroup,
		LeaseHolder:           req.LeaseHolder,
		LeaseTask:             strings.TrimSpace(req.LeaseTask),
		Status:                models.GrabTicketQueued,
		StatusMessage:         fmt.Sprintf("Queued for polite single-flight %s acquisition (up to %dm)", req.Accelerator, req.MaxWaitMin),
		Attempts:              0,
		NextProbeAt:           &nextProbe,
		HoldWarmMin:           req.HoldWarmMin,
		MaxWaitMin:            req.MaxWaitMin,
		StickyKey:             req.StickyKey,
		APIKeyID:              req.APIKeyID,
		CallerName:            strings.TrimSpace(req.CallerName),
		IdempotencyKey:        req.IdempotencyKey,
		CreatedAt:             now,
		UpdatedAt:             now,
		ExpiresAt:             now.Add(time.Duration(req.MaxWaitMin) * time.Minute),
	}
	entry := &grabTicketEntry{
		ticket:      t,
		req:         req,
		fingerprint: reqFP,
		notifyCh:    make(chan struct{}),
	}
	q.tickets[ticketID] = entry
	q.order = append(q.order, ticketID)
	e.startGrabPollerLocked(q)
	cp := cloneGrabTicket(t, q.queuePositionLocked(ticketID, t.Accelerator), now)
	q.mu.Unlock()

	e.persistGrabQueue(q)
	q.nudge()
	return cp, false, nil
}

// GetGPUGrabTicket returns the current state of ticketID, optionally long-polling up to
// waitSec (clamped 0..55s) until the ticket transitions to a terminal state (READY/FAILED/CANCELLED/EXPIRED)
// or ctx is cancelled.
func (e *Engine) GetGPUGrabTicket(ctx context.Context, ticketID string, apiKeyID string, waitSec int) (*models.GPUGrabTicket, error) {
	id := strings.TrimSpace(ticketID)
	if id == "" {
		return nil, ErrGrabTicketNotFound
	}
	if waitSec < 0 {
		waitSec = 0
	}
	if waitSec > maxGrabLongPollSec {
		waitSec = maxGrabLongPollSec
	}

	q := e.ensureGrabQueue()
	callerKey := strings.TrimSpace(apiKeyID)

	var deadline time.Time
	if waitSec > 0 {
		deadline = time.Now().Add(time.Duration(waitSec) * time.Second)
	}

	for {
		now := grabQueueNow()
		q.mu.Lock()
		entry := q.tickets[id]
		if entry == nil {
			q.mu.Unlock()
			return nil, ErrGrabTicketNotFound
		}
		if callerKey != "" && entry.ticket.APIKeyID != callerKey {
			q.mu.Unlock()
			return nil, ErrGrabTicketForbidden
		}
		cp := cloneGrabTicket(entry.ticket, q.queuePositionLocked(id, entry.ticket.Accelerator), now)
		notifyCh := entry.notifyCh
		closed := q.closed
		q.mu.Unlock()

		if waitSec == 0 || closed || isGrabTicketTerminal(cp.Status) {
			return cp, nil
		}
		remWait := time.Until(deadline)
		if remWait <= 0 {
			return cp, nil
		}
		timer := time.NewTimer(remWait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-q.stopCh:
			timer.Stop()
			return cp, nil
		case <-notifyCh:
			timer.Stop()
			// Re-evaluate immediately; loop returns instantly if terminal!
		case <-timer.C:
			// Final snapshot after bounded long-poll window elapsed.
			waitSec = 0
		}
	}
}

// ListGPUGrabTickets lists background GPU grab tickets visible to apiKeyID (empty = admin/all).
func (e *Engine) ListGPUGrabTickets(_ context.Context, apiKeyID string, activeOnly bool) []*models.GPUGrabTicket {
	q := e.ensureGrabQueue()
	callerKey := strings.TrimSpace(apiKeyID)
	now := grabQueueNow()

	q.mu.Lock()
	defer q.mu.Unlock()
	q.pruneOldLocked(now)

	out := make([]*models.GPUGrabTicket, 0, len(q.order))
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil {
			continue
		}
		if callerKey != "" && entry.ticket.APIKeyID != callerKey {
			continue
		}
		if activeOnly && !isGrabTicketActive(entry.ticket.Status) {
			continue
		}
		out = append(out, cloneGrabTicket(entry.ticket, q.queuePositionLocked(id, entry.ticket.Accelerator), now))
	}
	return out
}

// CancelGPUGrabTicket cancels a queued/probing ticket with zero CU burn.
func (e *Engine) CancelGPUGrabTicket(_ context.Context, ticketID string, apiKeyID string) (*models.GPUGrabTicket, error) {
	id := strings.TrimSpace(ticketID)
	if id == "" {
		return nil, ErrGrabTicketNotFound
	}
	q := e.ensureGrabQueue()
	callerKey := strings.TrimSpace(apiKeyID)
	now := grabQueueNow()

	q.mu.Lock()
	entry := q.tickets[id]
	if entry == nil {
		q.mu.Unlock()
		return nil, ErrGrabTicketNotFound
	}
	if callerKey != "" && entry.ticket.APIKeyID != callerKey {
		q.mu.Unlock()
		return nil, ErrGrabTicketForbidden
	}
	changed := false
	var cancelProbe context.CancelFunc
	if !isGrabTicketTerminal(entry.ticket.Status) {
		wasProbing := entry.ticket.Status == models.GrabTicketProbing
		cancelProbe = entry.attemptCancel
		entry.attemptCancel = nil
		entry.attemptGen++
		entry.ticket.Status = models.GrabTicketCancelled
		if wasProbing {
			entry.ticket.StatusMessage = "Cancelled by caller (aborting in-flight probe & cleaning up any allocated VM)"
		} else {
			entry.ticket.StatusMessage = "Cancelled by caller (0 CU burned)"
		}
		entry.ticket.NextProbeAt = nil
		entry.ticket.UpdatedAt = now
		entry.ticket.CompletedAt = &now
		notifyEntryLocked(entry)
		changed = true
	}
	cp := cloneGrabTicket(entry.ticket, 0, now)
	q.mu.Unlock()
	if cancelProbe != nil {
		cancelProbe()
	}
	if changed {
		e.persistGrabQueue(q)
	}
	return cp, nil
}

func computeAccountFreeSlots(acc *models.Account) int {
	if acc == nil || !acc.Enabled || !acc.Health.IsSchedulable() {
		return 0
	}
	maxVMs := acc.EffectiveMaxConcurrentVMs()
	free := maxVMs - acc.ActiveAssignments
	if free < 0 {
		return 0
	}
	return free
}

func accountMatchesGrabSelector(acc *models.Account, selector string) bool {
	sel := strings.TrimSpace(selector)
	if sel == "" || strings.EqualFold(sel, "all") {
		return true
	}
	if acc == nil {
		return false
	}
	lower := strings.ToLower(sel)
	if strings.HasPrefix(lower, "provider:") {
		wantProv := models.NormalizeProviderType(strings.TrimSpace(sel[len("provider:"):]))
		return wantProv != "" && acc.EffectiveProvider() == wantProv
	}
	if strings.HasPrefix(lower, "id:") {
		return strings.EqualFold(acc.ID, strings.TrimSpace(sel[3:]))
	}
	if strings.HasPrefix(lower, "email:") {
		return strings.EqualFold(acc.Email, strings.TrimSpace(sel[6:]))
	}
	if strings.HasPrefix(lower, "tag:") {
		want := strings.TrimSpace(sel[4:])
		for _, t := range acc.Tags {
			if strings.EqualFold(strings.TrimSpace(t), want) {
				return true
			}
		}
		return false
	}
	if strings.HasPrefix(lower, "group:") {
		want := strings.TrimSpace(sel[6:])
		for _, g := range acc.Groups {
			if strings.EqualFold(strings.TrimSpace(g), want) {
				return true
			}
		}
		return false
	}
	return strings.EqualFold(acc.ID, sel) ||
		strings.EqualFold(acc.Email, sel) ||
		strings.EqualFold(acc.Alias, sel)
}

func (e *Engine) seedGrabAccountSnapshots(ctx context.Context, q *gpuGrabQueue) {
	var accs []*models.Account
	if e.pool != nil {
		accs, _ = e.pool.ListAccounts(ctx)
	} else if e.st != nil {
		accs, _ = e.st.ListAccounts(ctx)
	}
	if len(accs) == 0 {
		return
	}
	q.mu.Lock()
	for _, acc := range accs {
		if acc == nil || acc.ID == "" {
			continue
		}
		q.accSnap[acc.ID] = grabAccCapacitySnap{
			enabled:     acc.Enabled,
			schedulable: acc.Enabled && acc.Health.IsSchedulable(),
			freeSlots:   computeAccountFreeSlots(acc),
		}
	}
	q.mu.Unlock()
}

// handleGrabAccountEvent wakes ONLY tickets that can actually use `acc` AND ONLY when
// genuine new capacity appeared (new account added, account re-enabled/recovered from
// MAX_CONCURRENCY/PAUSED, or active VM count dropped freeing a slot). Routine 10s CU-burn
// and telemetry updates are ignored so polite backoff timers are NEVER reset!
func (e *Engine) handleGrabAccountEvent(q *gpuGrabQueue, ev models.WSEvent) {
	if ev.Type != models.WSEventAccountUpdated {
		return
	}
	var acc *models.Account
	switch p := ev.Payload.(type) {
	case *models.Account:
		acc = p
	case models.Account:
		cp := p
		acc = &cp
	}
	if acc == nil || acc.ID == "" {
		return
	}

	nextSnap := grabAccCapacitySnap{
		enabled:     acc.Enabled,
		schedulable: acc.Enabled && acc.Health.IsSchedulable(),
		freeSlots:   computeAccountFreeSlots(acc),
	}

	now := grabQueueNow()
	q.mu.Lock()
	prev, existed := q.accSnap[acc.ID]
	q.accSnap[acc.ID] = nextSnap

	capacityIncreased := (!existed && nextSnap.schedulable) ||
		(existed && !prev.schedulable && nextSnap.schedulable) ||
		(existed && nextSnap.schedulable && nextSnap.freeSlots > prev.freeSlots)

	wokeAny := false
	if capacityIncreased {
		accProv := models.NormalizeProviderType(string(acc.Provider))
		for _, id := range q.order {
			entry := q.tickets[id]
			if entry == nil || entry.ticket.Status != models.GrabTicketQueued {
				continue
			}
			if !accountMatchesGrabSelector(acc, entry.req.AccountSelector) {
				continue
			}
			if entry.req.Provider != "" && entry.req.Provider != accProv {
				continue
			}
			entry.ticket.NextProbeAt = &now
			wokeAny = true
		}
	}
	q.mu.Unlock()

	if wokeAny {
		q.nudge()
	}
}

func (e *Engine) runGrabQueueLoop(ctx context.Context, q *gpuGrabQueue) {
	e.seedGrabAccountSnapshots(ctx, q)

	// Subscribe to EventHub account updates so ONLY genuine new capacity (new account,
	// recovered health, or freed VM slot) wakes matching grab tickets in 0ms!
	var hubCh <-chan models.WSEvent
	var hubUnsub func()
	if e.hub != nil {
		hubCh, hubUnsub = e.hub.Subscribe(ctx)
		if hubUnsub != nil {
			defer hubUnsub()
		}
	}

	limit := grabWorkerLimit
	if limit < 1 {
		limit = 1
	}
	sem := make(chan struct{}, limit)
	doneCh := make(chan struct{}, limit)
	expiryTicker := time.NewTicker(1 * time.Second)
	defer expiryTicker.Stop()
	var workerWg sync.WaitGroup
	defer workerWg.Wait()

	for {
		select {
		case <-ctx.Done():
			return
		case <-q.stopCh:
			return
		default:
		}

		e.sweepExpiredGrabTickets(q)

		// Dispatch up to `limit` due tickets concurrently; router enforces at most 1 in-flight
		// grab probe per Google account (`pendingByAccount[acc.ID] == 0`) so accounts are never hammered.
		var waitDur time.Duration
		for len(sem) < cap(sem) {
			nextID, nextWait := e.pickNextGrabTicket(q)
			if nextID == "" {
				waitDur = nextWait
				break
			}
			sem <- struct{}{}
			workerWg.Add(1)
			go func(tid string) {
				defer func() {
					<-sem
					select {
					case doneCh <- struct{}{}:
					default:
					}
					workerWg.Done()
				}()
				e.processGrabTicketOnce(ctx, q, tid)
			}(nextID)
		}

		if len(sem) >= cap(sem) {
			select {
			case <-ctx.Done():
				return
			case <-q.stopCh:
				return
			case <-expiryTicker.C:
				e.sweepExpiredGrabTickets(q)
			case <-doneCh:
			case ev, ok := <-hubCh:
				if !ok {
					hubCh = nil
					continue
				}
				e.handleGrabAccountEvent(q, ev)
			}
			continue
		}

		if waitDur <= 0 {
			waitDur = 5 * time.Second
		}
		if waitDur > 2*time.Second {
			waitDur = 2 * time.Second
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-q.stopCh:
			timer.Stop()
			return
		case <-doneCh:
			timer.Stop()
		case ev, ok := <-hubCh:
			timer.Stop()
			if !ok {
				hubCh = nil
				continue
			}
			e.handleGrabAccountEvent(q, ev)
		case <-q.wakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// hasWaitingGrabTicketForGPU reports whether an active background grab ticket is currently
// queued for gpu under apiKeyID (used by tryClaimWarmPoolSession to prevent synchronous
// create_runtime callers from cutting in line ahead of queued agents).
func (e *Engine) hasWaitingGrabTicketForGPU(gpu models.AcceleratorType, apiKeyID string) bool {
	e.grabMu.Lock()
	q := e.grabQueue
	e.grabMu.Unlock()
	if q == nil {
		return false
	}
	wantKey := strings.TrimSpace(apiKeyID)
	now := grabQueueNow()
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil || !isGrabTicketActive(entry.ticket.Status) {
			continue
		}
		if entry.ticket.Accelerator != gpu {
			continue
		}
		if strings.TrimSpace(entry.ticket.APIKeyID) != wantKey {
			continue
		}
		if now.Before(entry.ticket.ExpiresAt) {
			return true
		}
	}
	return false
}

// hasCompatibleActiveGrabTicketForSession reports whether an active (QUEUED or PROBING) grab
// ticket matches sess's accelerator, tenant APIKeyID, Colab provider, and account selector.
func (e *Engine) hasCompatibleActiveGrabTicketForSession(sess *models.RuntimeSession, acc *models.Account) bool {
	if sess == nil {
		return false
	}
	e.grabMu.Lock()
	q := e.grabQueue
	e.grabMu.Unlock()
	if q == nil {
		return false
	}
	wantKey := strings.TrimSpace(sess.APIKeyID)
	now := grabQueueNow()
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil || !isGrabTicketActive(entry.ticket.Status) {
			continue
		}
		if !now.Before(entry.ticket.ExpiresAt) {
			continue
		}
		if entry.ticket.Accelerator != sess.Accelerator {
			continue
		}
		if strings.TrimSpace(entry.ticket.APIKeyID) != wantKey {
			continue
		}
		if entry.req.Provider != "" && entry.req.Provider != models.ProviderColab {
			continue
		}
		if !accountMatchesGrabSelector(acc, entry.req.AccountSelector) {
			continue
		}
		return true
	}
	return false
}

// handoffWarmSessionToGrabQueue directly transfers a freshly cleaned warm-pool GPU in 0ms
// to the highest-priority fair-share waiting grab ticket across all fleets (Antigravity / Orca).
func (e *Engine) handoffWarmSessionToGrabQueue(ctx context.Context, warmSess *models.RuntimeSession) (ticketID string, holder string, handed bool) {
	if warmSess == nil || !warmSess.WarmPoolHeld {
		return "", "", false
	}
	e.grabMu.Lock()
	q := e.grabQueue
	e.grabMu.Unlock()
	if q == nil {
		return "", "", false
	}
	acc := e.lookupAccountBestEffort(ctx, warmSess.AccountID)
	now := grabQueueNow()

	q.mu.Lock()
	var bestID string
	var bestEntry *grabTicketEntry
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil || entry.ticket.Status != models.GrabTicketQueued {
			continue
		}
		if !now.Before(entry.ticket.ExpiresAt) {
			continue
		}
		if entry.ticket.Accelerator != warmSess.Accelerator {
			continue
		}
		if strings.TrimSpace(entry.ticket.APIKeyID) != strings.TrimSpace(warmSess.APIKeyID) {
			continue
		}
		if entry.req.Provider != "" && entry.req.Provider != models.ProviderColab {
			continue
		}
		if !accountMatchesGrabSelector(acc, entry.req.AccountSelector) {
			continue
		}
		if bestEntry == nil || grabTicketBeats(entry, bestEntry, q.groupLastServed) {
			bestID = id
			bestEntry = entry
		}
	}
	if bestEntry == nil {
		q.mu.Unlock()
		return "", "", false
	}
	bestEntry.attemptGen++
	myGen := bestEntry.attemptGen
	expiresAt := bestEntry.ticket.ExpiresAt
	handoffCtx, handoffCancel := context.WithDeadline(ctx, expiresAt)
	bestEntry.attemptCancel = handoffCancel
	bestEntry.ticket.Status = models.GrabTicketProbing
	bestEntry.ticket.UpdatedAt = now
	req := bestEntry.req
	q.mu.Unlock()
	defer handoffCancel()

	allocReq := models.SessionAllocRequest{
		Name:            firstNonEmpty(req.Name, warmSess.Name),
		Accelerator:     req.Accelerator,
		HighMem:         req.HighMem,
		Strategy:        req.Strategy,
		AccountSelector: req.AccountSelector,
		AllowedGroups:   append([]string(nil), req.AllowedGroups...),
		StickyKey:       req.StickyKey,
		APIKeyID:        req.APIKeyID,
		CallerName:      firstNonEmpty(req.CallerName, "grab-queue"),
		LeaseHolder:     req.LeaseHolder,
		LeaseTask:       req.LeaseTask,
		LeaseTTLMin:     req.LeaseTTLMin,
		FromGrabQueue:   true,
	}

	claimed, ok, err := e.tryClaimSpecificWarmPoolSession(handoffCtx, allocReq, req.Accelerator, allocReq.Name, warmSess.ID)
	nowDone := grabQueueNow()
	if err != nil || !ok || claimed == nil {
		q.mu.Lock()
		if bestEntry.ticket.Status == models.GrabTicketProbing && bestEntry.attemptGen == myGen {
			bestEntry.attemptCancel = nil
			bestEntry.ticket.Status = models.GrabTicketQueued
			bestEntry.ticket.NextProbeAt = &nowDone
			bestEntry.ticket.UpdatedAt = nowDone
		}
		q.mu.Unlock()
		return "", "", false
	}

	// Keep the newly handed-off card reserved exclusively for this winning ticket's LeaseHolder!
	holdUntil := nowDone.Add(time.Duration(req.HoldWarmMin) * time.Minute)
	expectedLeaseID := claimed.LeaseID
	var reservedOK bool
	e.warmPoolMu.Lock()
	reserved, resErr := e.mutateSessionState(ctx, claimed, false, func(cur *models.RuntimeSession) bool {
		reservedOK = false
		if cur.Status != models.SessionIdle || cur.LeaseID != expectedLeaseID {
			return false
		}
		cur.WarmPoolHeld = true
		cur.WarmPoolUntil = &holdUntil
		cur.LeaseHolder = req.LeaseHolder
		cur.LeaseTask = strings.TrimSpace(req.LeaseTask)
		if cur.LeaseID == "" {
			cur.LeaseID = models.NewPrefixedID("lease_")
		}
		cur.LeaseAcquiredAt = &nowDone
		exp := nowDone.Add(clampLeaseTTL(time.Duration(req.LeaseTTLMin) * time.Minute))
		if holdUntil.After(exp) {
			exp = holdUntil
		}
		cur.LeaseExpiresAt = &exp
		cur.LeaseState = models.LeaseStateLocked
		cur.StatusMessage = fmt.Sprintf("0ms handoff to %s (%s) — reserved until %s", firstNonEmpty(req.LeaseHolder, req.CallerGroup), bestID, holdUntil.Format(time.RFC3339))
		cur.UpdatedAt = nowDone
		reservedOK = true
		return true
	})
	e.warmPoolMu.Unlock()
	if resErr != nil || reserved == nil || !reservedOK {
		q.mu.Lock()
		if bestEntry.ticket.Status == models.GrabTicketProbing && bestEntry.attemptGen == myGen {
			bestEntry.attemptCancel = nil
			bestEntry.ticket.Status = models.GrabTicketQueued
			bestEntry.ticket.NextProbeAt = &nowDone
			bestEntry.ticket.UpdatedAt = nowDone
		}
		q.mu.Unlock()
		return "", "", false
	}
	claimed = reserved
	expectedLeaseID = reserved.LeaseID

	// Atomic terminal CAS: ONLY transition to READY if ticket is still PROBING on the exact same
	// attempt generation and has NOT been cancelled or expired during handoff (R06)!
	q.mu.Lock()
	canCommit := bestEntry.ticket.Status == models.GrabTicketProbing &&
		bestEntry.attemptGen == myGen &&
		nowDone.Before(expiresAt)
	if canCommit {
		bestEntry.attemptCancel = nil
		bestEntry.ticket.Status = models.GrabTicketReady
		bestEntry.ticket.SessionID = claimed.ID
		bestEntry.ticket.AssignedGPU = claimed.Accelerator
		bestEntry.ticket.AssignedProvider = models.ProviderColab
		bestEntry.ticket.WarmPoolHeld = claimed.WarmPoolHeld
		bestEntry.ticket.WarmPoolUntil = claimed.WarmPoolUntil
		bestEntry.ticket.NextProbeAt = nil
		bestEntry.ticket.LastError = ""
		bestEntry.ticket.StatusMessage = fmt.Sprintf("0ms warm handoff (%s) locked for %s -> session %s", claimed.Accelerator, firstNonEmpty(req.LeaseHolder, req.CallerGroup), claimed.ID)
		bestEntry.ticket.UpdatedAt = nowDone
		bestEntry.ticket.CompletedAt = &nowDone
		q.groupLastServed[req.CallerGroup] = nowDone
		notifyEntryLocked(bestEntry)
	} else if bestEntry.attemptGen == myGen {
		bestEntry.attemptCancel = nil
	}
	q.mu.Unlock()

	if !canCommit {
		// Ticket was cancelled/expired mid-handoff: release reservation back to shared warm pool!
		e.warmPoolMu.Lock()
		_, _ = e.mutateSessionState(context.Background(), claimed, false, func(cur *models.RuntimeSession) bool {
			if cur.LeaseID != expectedLeaseID || !cur.WarmPoolHeld || cur.Status != models.SessionIdle {
				return false
			}
			cur.LeaseID = ""
			cur.LeaseHolder = ""
			cur.LeaseTask = ""
			cur.LeaseAcquiredAt = nil
			cur.LeaseExpiresAt = nil
			cur.LeaseState = models.LeaseStateWarmAvailable
			cur.WarmPoolHeld = true
			cur.UpdatedAt = grabQueueNow()
			return true
		})
		e.warmPoolMu.Unlock()
		return "", "", false
	}

	e.publishEvent(models.WSEventSessionUpdated, claimed)
	e.persistGrabQueue(q)
	return bestID, firstNonEmpty(req.LeaseHolder, req.CallerGroup), true
}

// sweepExpiredGrabTickets expires both QUEUED and PROBING tickets past ExpiresAt independently
// of worker slot availability and cancels any in-flight probing contexts (R07).
func (e *Engine) sweepExpiredGrabTickets(q *gpuGrabQueue) {
	now := grabQueueNow()
	var cancels []context.CancelFunc
	expiredAny := false

	q.mu.Lock()
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil || !isGrabTicketActive(entry.ticket.Status) {
			continue
		}
		if !now.Before(entry.ticket.ExpiresAt) {
			if entry.attemptCancel != nil {
				cancels = append(cancels, entry.attemptCancel)
				entry.attemptCancel = nil
			}
			entry.attemptGen++
			entry.ticket.Status = models.GrabTicketExpired
			entry.ticket.StatusMessage = fmt.Sprintf("Grab window (%dm) expired without acquiring %s", entry.ticket.MaxWaitMin, entry.ticket.Accelerator)
			entry.ticket.NextProbeAt = nil
			entry.ticket.UpdatedAt = now
			entry.ticket.CompletedAt = &now
			notifyEntryLocked(entry)
			expiredAny = true
		}
	}
	q.mu.Unlock()

	for _, c := range cancels {
		c()
	}
	if expiredAny {
		e.persistGrabQueue(q)
	}
}

func effectiveGrabPriorityRank(entry *grabTicketEntry, now time.Time) int {
	rank := grabPriorityRank(entry.req.Priority)
	if grabAgingStepDuration > 0 && !entry.ticket.CreatedAt.IsZero() && now.After(entry.ticket.CreatedAt) {
		steps := int(now.Sub(entry.ticket.CreatedAt) / grabAgingStepDuration)
		if steps > 2 {
			steps = 2
		}
		rank += steps
	}
	return rank
}

func grabTicketBeats(cand, best *grabTicketEntry, groupLastServed map[string]time.Time) bool {
	return grabTicketBeatsAt(cand, best, groupLastServed, grabQueueNow())
}

func grabTicketBeatsAt(cand, best *grabTicketEntry, groupLastServed map[string]time.Time, now time.Time) bool {
	if best == nil {
		return true
	}
	// 1. Explicit priority tier with anti-starvation aging (R10): high > normal > low, boosted after waiting >= 5m.
	pCand := effectiveGrabPriorityRank(cand, now)
	pBest := effectiveGrabPriorityRank(best, now)
	if pCand != pBest {
		return pCand > pBest
	}
	// 2. Fair-Share across caller fleets (e.g. antigravity vs orca): least recently served group goes first!
	gCand := groupLastServed[cand.req.CallerGroup]
	gBest := groupLastServed[best.req.CallerGroup]
	if !gCand.Equal(gBest) {
		return gCand.Before(gBest)
	}
	// 3. Anti-starvation round-robin within group: oldest lastProbedAt (0-attempt tickets) goes first!
	if !cand.lastProbedAt.Equal(best.lastProbedAt) {
		return cand.lastProbedAt.Before(best.lastProbedAt)
	}
	return cand.ticket.CreatedAt.Before(best.ticket.CreatedAt)
}

// pickNextGrabTicket uses Priority + Fair-Share across CallerGroups (Antigravity/Orca) +
// Round-Robin (oldest lastProbedAt first) among all due QUEUED tickets so no fleet or ticket starves!
func (e *Engine) pickNextGrabTicket(q *gpuGrabQueue) (ticketID string, nextWait time.Duration) {
	now := grabQueueNow()
	q.mu.Lock()

	var earliestWait time.Duration
	var chosenID string
	var chosenEntry *grabTicketEntry
	expiredAny := false

	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil || entry.ticket.Status != models.GrabTicketQueued {
			continue
		}
		if !now.Before(entry.ticket.ExpiresAt) {
			entry.ticket.Status = models.GrabTicketExpired
			entry.ticket.StatusMessage = fmt.Sprintf("Grab window (%dm) expired without acquiring %s", entry.ticket.MaxWaitMin, entry.ticket.Accelerator)
			entry.ticket.NextProbeAt = nil
			entry.ticket.UpdatedAt = now
			entry.ticket.CompletedAt = &now
			notifyEntryLocked(entry)
			expiredAny = true
			continue
		}
		if entry.ticket.NextProbeAt == nil || !now.Before(*entry.ticket.NextProbeAt) {
			if chosenEntry == nil || grabTicketBeats(entry, chosenEntry, q.groupLastServed) {
				chosenID = id
				chosenEntry = entry
			}
			continue
		}
		d := entry.ticket.NextProbeAt.Sub(now)
		if earliestWait == 0 || d < earliestWait {
			earliestWait = d
		}
	}

	if chosenEntry != nil {
		chosenEntry.lastProbedAt = now
		chosenEntry.attemptGen++
		chosenEntry.ticket.Status = models.GrabTicketProbing
		chosenEntry.ticket.UpdatedAt = now
		q.mu.Unlock()
		if expiredAny {
			e.persistGrabQueue(q)
		}
		return chosenID, 0
	}
	if earliestWait <= 0 {
		earliestWait = 30 * time.Second
	}
	q.mu.Unlock()
	if expiredAny {
		e.persistGrabQueue(q)
	}
	return "", earliestWait
}

// checkTargetedAccountWait avoids sending pointless Google API calls when a ticket pins a
// specific account (`account_selector`) that is already paused, at max concurrency (e.g. 2/2),
// or inside an active cooldown window.
func (e *Engine) checkTargetedAccountWait(ctx context.Context, req models.GPUGrabRequest, now time.Time) (selector string, waitDur time.Duration, reason string, shouldWait bool) {
	sel := strings.TrimSpace(req.AccountSelector)
	if sel == "" {
		return sel, 0, "", false
	}
	lowerSel := strings.ToLower(sel)
	if strings.HasPrefix(lowerSel, "tag:") || strings.HasPrefix(lowerSel, "group:") || strings.HasPrefix(lowerSel, "provider:") {
		return sel, 0, "", false
	}

	var accs []*models.Account
	if e.pool != nil {
		accs, _ = e.pool.ListAccounts(ctx)
	} else if e.st != nil {
		accs, _ = e.st.ListAccounts(ctx)
	}
	var matched *models.Account
	for _, a := range accs {
		if a != nil && accountMatchesGrabSelector(a, sel) {
			matched = a
			break
		}
	}
	if matched == nil {
		return sel, 0, "", false
	}
	sel = "id:" + matched.ID

	if !matched.Enabled || matched.Health == models.HealthPausedManual || matched.Health == models.HealthRevokedByUser || matched.Health == models.HealthAuthExpired {
		return sel, 120 * time.Second, fmt.Sprintf("Waiting: target account is paused/unavailable (%s)", matched.Health), true
	}
	maxVMs := matched.MaxConcurrentVMs
	if maxVMs > 0 && matched.ActiveAssignments >= maxVMs {
		d := 60 * time.Second
		if matched.CooldownUntil != nil && matched.CooldownUntil.After(now) {
			if rem := matched.CooldownUntil.Sub(now) + 2*time.Second; rem > d {
				d = rem
			}
		}
		return sel, d, fmt.Sprintf("Waiting: target account full (%d/%d slots active); will auto-probe when a slot frees", matched.ActiveAssignments, maxVMs), true
	}
	if matched.CooldownUntil != nil && matched.CooldownUntil.After(now) {
		rem := matched.CooldownUntil.Sub(now) + 2*time.Second
		return sel, rem, fmt.Sprintf("Waiting: target account cooling down (%s, %ds left)", matched.Health, int(rem.Seconds())), true
	}
	if ent, ok := matched.GPUEntitlements[req.Accelerator]; ok && ent.Status == models.EntitlementCooldown && ent.CooldownUntil != nil && ent.CooldownUntil.After(now) {
		rem := ent.CooldownUntil.Sub(now) + 2*time.Second
		return sel, rem, fmt.Sprintf("Waiting: %s cooling down on target account (%ds left)", req.Accelerator, int(rem.Seconds())), true
	}
	return sel, 0, "", false
}

func (e *Engine) processGrabTicketOnce(ctx context.Context, q *gpuGrabQueue, ticketID string) {
	q.mu.Lock()
	entry := q.tickets[ticketID]
	if entry == nil || entry.ticket.Status != models.GrabTicketProbing {
		q.mu.Unlock()
		return
	}
	req := entry.req
	expiresAt := entry.ticket.ExpiresAt
	myGen := entry.attemptGen
	q.mu.Unlock()

	nowPre := grabQueueNow()
	// Enforce hard MaxWaitMin deadline before launching a new probe (R07).
	if !nowPre.Before(expiresAt) {
		e.sweepExpiredGrabTickets(q)
		return
	}

	// Skip pointless Google network probes when a pinned target account is currently full/paused/cooling!
	selector, waitDur, waitReason, shouldWait := e.checkTargetedAccountWait(ctx, req, nowPre)
	if shouldWait {
		q.mu.Lock()
		if entry.ticket.Status == models.GrabTicketProbing && entry.attemptGen == myGen {
			nextAt := nowPre.Add(waitDur)
			if nextAt.After(expiresAt) {
				nextAt = expiresAt
			}
			entry.ticket.Status = models.GrabTicketQueued
			entry.ticket.NextProbeAt = &nextAt
			entry.ticket.StatusMessage = waitReason
			entry.ticket.UpdatedAt = nowPre
			notifyEntryLocked(entry)
		}
		q.mu.Unlock()
		e.persistGrabQueue(q)
		return
	}

	probeCtx, probeCancel := context.WithDeadline(ctx, expiresAt)
	defer probeCancel()

	q.mu.Lock()
	if entry.ticket.Status != models.GrabTicketProbing || entry.attemptGen != myGen {
		q.mu.Unlock()
		return
	}
	entry.attemptCancel = probeCancel
	entry.ticket.Attempts++
	attempt := entry.ticket.Attempts
	entry.ticket.StatusMessage = fmt.Sprintf("Probing %s across eligible pool (attempt #%d)", entry.ticket.Accelerator, attempt)
	entry.ticket.UpdatedAt = nowPre
	q.mu.Unlock()

	allocReq := models.SessionAllocRequest{
		Name:                  req.Name,
		Accelerator:           req.Accelerator,
		HighMem:               req.HighMem,
		Strategy:              req.Strategy,
		AccountSelector:       selector,
		AllowedGroups:         append([]string(nil), req.AllowedGroups...),
		AutoFallback:          req.AutoFallback && !req.StrictGPU,
		StickyKey:             req.StickyKey,
		APIKeyID:              req.APIKeyID,
		CallerName:            firstNonEmpty(req.CallerName, "grab-queue"),
		Provider:              req.Provider,
		GPUCount:              req.GPUCount,
		GPUIndices:            append([]int(nil), req.GPUIndices...),
		MaxPriceUSDHr:         req.MaxPriceUSDHr,
		AllowExternalFallback: req.AllowExternalFallback,
		LeaseHolder:           req.LeaseHolder,
		LeaseTask:             req.LeaseTask,
		LeaseTTLMin:           req.LeaseTTLMin,
		FromGrabQueue:         true,
		MaxSlowAttempts:       1, // Probe 1 slow account per turn so parallel workers sweep the pool 3x faster!
	}

	sess, err := e.CreateSession(probeCtx, allocReq)
	now := grabQueueNow()

	if err == nil && sess != nil {
		expectedLeaseID := sess.LeaseID
		// Check if caller cancelled OR ticket expired while CreateSession was in-flight (R06/R07)!
		q.mu.Lock()
		stillValidPre := entry.ticket.Status == models.GrabTicketProbing &&
			entry.attemptGen == myGen &&
			now.Before(expiresAt)
		q.mu.Unlock()
		if !stillValidPre {
			// Immediately destroy to guarantee zero orphan VM leak on cancelled/expired tickets.
			e.destroyCanceledGrabSession(sess, expectedLeaseID)
			return
		}

		acc := e.lookupAccountBestEffort(ctx, sess.AccountID)
		prov := effectiveSessionProvider(sess, acc)

		// Auto-hold newly acquired scarce Colab GPUs in warm pool for HoldWarmMin so the card
		// stays alive and protected against idle reaping until the Agent claims it, and STILL
		// automatically destroys if the Agent never returns!
		if isScarceColabWarmPoolEligible(sess, acc) && req.HoldWarmMin > 0 && hasSufficientWarmPoolLifetime(sess, acc, now) {
			holdUntil := now.Add(time.Duration(req.HoldWarmMin) * time.Minute)
			e.warmPoolMu.Lock()
			updated, _ := e.mutateSessionState(ctx, sess, false, func(cur *models.RuntimeSession) bool {
				if cur.Status != models.SessionIdle || cur.LeaseID != expectedLeaseID {
					return false
				}
				cur.WarmPoolHeld = true
				cur.WarmPoolUntil = &holdUntil
				if req.LeaseHolder != "" {
					cur.LeaseHolder = req.LeaseHolder
					cur.LeaseTask = strings.TrimSpace(req.LeaseTask)
					if cur.LeaseID == "" {
						cur.LeaseID = models.NewPrefixedID("lease_")
					}
					cur.LeaseAcquiredAt = &now
					exp := now.Add(clampLeaseTTL(time.Duration(req.LeaseTTLMin) * time.Minute))
					if holdUntil.After(exp) {
						exp = holdUntil
					}
					cur.LeaseExpiresAt = &exp
					cur.LeaseState = models.LeaseStateLocked
				}
				cur.Status = models.SessionIdle
				cur.StatusMessage = fmt.Sprintf("Grabbed by background queue (%s) — reserved for %s until %s", ticketID, firstNonEmpty(req.LeaseHolder, req.CallerGroup), holdUntil.Format(time.RFC3339))
				cur.UpdatedAt = now
				return true
			})
			e.warmPoolMu.Unlock()
			if updated != nil {
				sess = updated
				e.publishEvent(models.WSEventSessionUpdated, updated)
			}
		}

		nowCommit := grabQueueNow()
		q.mu.Lock()
		canCommit := entry.ticket.Status == models.GrabTicketProbing &&
			entry.attemptGen == myGen &&
			nowCommit.Before(expiresAt)
		if canCommit {
			entry.attemptCancel = nil
			entry.ticket.Status = models.GrabTicketReady
			entry.ticket.SessionID = sess.ID
			entry.ticket.AssignedGPU = sess.Accelerator
			entry.ticket.AssignedProvider = prov
			entry.ticket.WarmPoolHeld = sess.WarmPoolHeld
			entry.ticket.WarmPoolUntil = sess.WarmPoolUntil
			entry.ticket.NextProbeAt = nil
			entry.ticket.LastError = ""
			entry.ticket.StatusMessage = fmt.Sprintf("Acquired %s (%s) on attempt #%d -> session %s", sess.Accelerator, prov, attempt, sess.ID)
			entry.ticket.UpdatedAt = nowCommit
			entry.ticket.CompletedAt = &nowCommit
			q.groupLastServed[req.CallerGroup] = nowCommit
			notifyEntryLocked(entry)
		} else if entry.attemptGen == myGen {
			entry.attemptCancel = nil
		}
		q.mu.Unlock()
		if !canCommit {
			// Late cancel/expiry between CreateSession and terminal commit: NEVER leak the allocated VM (R06)!
			e.destroyCanceledGrabSession(sess, expectedLeaseID)
			return
		}
		e.persistGrabQueue(q)
		return
	}

	// Check whether other uncooled eligible accounts remain right now before entering pool-wide backoff.
	hasReadyOther, earliestCool := e.inspectGrabPoolAvailability(ctx, req, now)

	// Provision attempt failed: either fail fast on permanent error, expire if out of time, or backoff politely.
	q.mu.Lock()
	if entry.ticket.Status != models.GrabTicketProbing || entry.attemptGen != myGen {
		q.mu.Unlock()
		return
	}
	entry.attemptCancel = nil
	errMsg := "allocation failed"
	if err != nil {
		errMsg = err.Error()
	}
	entry.ticket.LastError = errMsg
	entry.ticket.UpdatedAt = now

	if isPermanentGrabError(err) {
		entry.ticket.Status = models.GrabTicketFailed
		entry.ticket.StatusMessage = "Grab aborted due to non-transient error: " + errMsg
		entry.ticket.NextProbeAt = nil
		entry.ticket.CompletedAt = &now
		notifyEntryLocked(entry)
		q.mu.Unlock()
		e.persistGrabQueue(q)
		return
	}
	if !now.Before(expiresAt) {
		entry.ticket.Status = models.GrabTicketExpired
		entry.ticket.StatusMessage = fmt.Sprintf("Grab window (%dm) expired after %d attempts: %s", entry.ticket.MaxWaitMin, attempt, errMsg)
		entry.ticket.NextProbeAt = nil
		entry.ticket.CompletedAt = &now
		notifyEntryLocked(entry)
		q.mu.Unlock()
		e.persistGrabQueue(q)
		return
	}

	var backoff time.Duration
	lowerErr := strings.ToLower(errMsg)
	if hasReadyOther && !strings.Contains(lowerErr, "no eligible") && !strings.Contains(lowerErr, "no accounts") {
		// Another healthy uncooled account is ready right now -> step immediately to it instead of sleeping!
		backoff = 1 * time.Second
	} else {
		backoff = nextGrabBackoff(attempt)
		if earliestCool > 0 {
			coolWake := earliestCool + 1*time.Second
			if coolWake < 1*time.Second {
				coolWake = 1 * time.Second
			}
			if coolWake < backoff {
				backoff = coolWake
			}
		}
	}
	nextAt := now.Add(backoff)
	if nextAt.After(expiresAt) {
		nextAt = expiresAt
	}
	entry.ticket.Status = models.GrabTicketQueued
	entry.ticket.NextProbeAt = &nextAt
	if backoff <= 2*time.Second {
		entry.ticket.StatusMessage = fmt.Sprintf("Attempt #%d unavailable (%s); trying next free account immediately", attempt, truncateGrabReason(errMsg, 80))
	} else {
		entry.ticket.StatusMessage = fmt.Sprintf("Attempt #%d unavailable (%s); next polite probe in %ds", attempt, truncateGrabReason(errMsg, 90), int(backoff.Seconds()))
	}
	notifyEntryLocked(entry)
	q.mu.Unlock()
	e.persistGrabQueue(q)
}

func (e *Engine) destroyCanceledGrabSession(sess *models.RuntimeSession, expectedLeaseID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	opID, err := e.beginSessionDrain(ctx, sess, "", false, models.TerminationUserStopped, func(cur *models.RuntimeSession) (bool, error) {
		return cur.LeaseID == expectedLeaseID, nil
	})
	if err == nil && opID != "" {
		defer e.endSessionDrain(sess.ID, opID)
		_ = e.destroyDrainingSession(ctx, sess, models.TerminationUserStopped, "Grab ticket canceled or expired", nil)
	}
}

// inspectGrabPoolAvailability checks whether any eligible matching account is currently free and
// out of cooldown (not in-flight), or returns the soonest remaining cooldown across the pool.
func (e *Engine) inspectGrabPoolAvailability(ctx context.Context, req models.GPUGrabRequest, now time.Time) (hasReady bool, earliestCooldown time.Duration) {
	var accs []*models.Account
	if e.pool != nil {
		accs, _ = e.pool.ListAccounts(ctx)
	} else if e.st != nil {
		accs, _ = e.st.ListAccounts(ctx)
	}
	if len(accs) == 0 {
		return false, 0
	}

	e.inFlightMu.Lock()
	inFlight := make(map[string]int, len(e.inFlightProv))
	for k, v := range e.inFlightProv {
		inFlight[k] = v
	}
	e.inFlightMu.Unlock()

	for _, acc := range accs {
		if acc == nil || !acc.Enabled {
			continue
		}
		if !accountMatchesGrabSelector(acc, req.AccountSelector) {
			continue
		}
		prov := acc.EffectiveProvider()
		if req.Provider != "" && prov != req.Provider {
			continue
		}
		if req.Provider == "" && !req.AllowExternalFallback && prov != models.ProviderColab {
			continue
		}
		if acc.Health == models.HealthPausedManual || acc.Health == models.HealthRevokedByUser ||
			acc.Health == models.HealthAuthExpired || acc.Health == models.HealthQuarantinedDenylist {
			continue
		}
		if acc.MaxConcurrentVMs > 0 && acc.ActiveAssignments >= acc.MaxConcurrentVMs {
			continue
		}
		if inFlight[acc.ID] > 0 {
			continue
		}
		if acc.CooldownUntil != nil && acc.CooldownUntil.After(now) {
			rem := acc.CooldownUntil.Sub(now)
			if earliestCooldown == 0 || rem < earliestCooldown {
				earliestCooldown = rem
			}
			continue
		}
		if ent, ok := acc.GPUEntitlements[req.Accelerator]; ok {
			switch ent.Status {
			case models.EntitlementIneligible:
				continue
			case models.EntitlementTierRestricted:
				if ent.CooldownUntil == nil || ent.CooldownUntil.After(now) {
					continue
				}
			case models.EntitlementCooldown:
				if ent.CooldownUntil != nil && ent.CooldownUntil.After(now) {
					rem := ent.CooldownUntil.Sub(now)
					if earliestCooldown == 0 || rem < earliestCooldown {
						earliestCooldown = rem
					}
					continue
				}
			}
		}
		hasReady = true
	}
	return hasReady, earliestCooldown
}

func truncateGrabReason(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen || maxLen <= 3 {
		return s
	}
	return s[:maxLen-3] + "..."
}
