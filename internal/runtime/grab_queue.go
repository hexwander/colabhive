package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/colabhive/colabhive/internal/browserbridge"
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
	readyGrabRetainTTL     = 12 * time.Hour
	grabAgingStepDuration  = 5 * time.Minute
)

// ErrGrabTicketNotFound is returned when a requested background GPU grab ticket does not exist.
var ErrGrabTicketNotFound = errors.New("runtime: GPU grab ticket not found")

// ErrGrabTicketForbidden is returned when a scoped API key attempts to access another tenant's ticket.
var ErrGrabTicketForbidden = errors.New("runtime: forbidden access to GPU grab ticket")

// Overridable clocks, worker concurrency & backoff schedule for fast, deterministic unit tests.
var (
	grabQueueNow         = func() time.Time { return time.Now().UTC() }
	grabWorkerLimit      = 6  // Up to 6 distinct queued tickets active concurrently
	grabHedgeWidth       = 8  // Single unpinned ticket streams up to 8 distinct accounts in a sliding window
	grabGlobalProbeLimit = 12 // Global pool-wide cap on simultaneous in-flight grab probes (<=1 per Google account)
	grabHedgeStagger     = 80 * time.Millisecond
	grabBaseIntervals    = []time.Duration{
		4 * time.Second,
		8 * time.Second,
		15 * time.Second,
		25 * time.Second,
	}
	grabJitterFactor = 0.20
)

type grabAccCapacitySnap struct {
	enabled     bool
	schedulable bool
	freeSlots   int
}

type grabTicketEntry struct {
	ticket          *models.GPUGrabTicket
	req             models.GPUGrabRequest
	fingerprint     string
	notifyCh        chan struct{}
	lastProbedAt    time.Time
	attemptGen      uint64
	attemptCancel   context.CancelFunc
	waitingInFlight bool
}

func isSingleColabAccountSelector(sel string) bool {
	trimmed := strings.TrimSpace(sel)
	if trimmed == "" || strings.EqualFold(trimmed, "all") {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "group:") || strings.HasPrefix(lower, "tag:") || strings.HasPrefix(lower, "provider:") {
		return false
	}
	return true
}

func computeGrabRequestFingerprint(req models.GPUGrabRequest) string {
	idxParts := make([]string, len(req.GPUIndices))
	for i, idx := range req.GPUIndices {
		idxParts[i] = fmt.Sprintf("%d", idx)
	}
	return fmt.Sprintf(
		"acc=%s|prov=%s|sel=%s|pref=%s|sacc=%t|name=%s|holder=%s|cnt=%d|idx=%s|maxp=%.4f|strict=%t|fb=%t|extfb=%t|hm=%t|vram=%d|shared=%t|grp=%s|sticky=%s",
		req.Accelerator,
		req.Provider,
		strings.ToLower(strings.TrimSpace(req.AccountSelector)),
		strings.ToLower(strings.TrimSpace(req.PreferredAccount)),
		req.StrictAccount,
		strings.ToLower(strings.TrimSpace(req.Name)),
		strings.ToLower(strings.TrimSpace(req.LeaseHolder)),
		req.GPUCount,
		strings.Join(idxParts, ","),
		req.MaxPriceUSDHr,
		req.StrictGPU,
		req.AutoFallback,
		req.AllowExternalFallback,
		req.HighMem,
		req.MinVRAMGB,
		req.SharedPool,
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
	hedgedInFlight  map[string]int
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
		hedgedInFlight:  make(map[string]int),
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

type grabQueueSnapshotStore interface {
	SaveGrabQueueSnapshot(ctx context.Context, raw []byte) error
	LoadGrabQueueSnapshot(ctx context.Context) ([]byte, error)
}

func (e *Engine) grabQueuePersistPath() string {
	dir := strings.TrimSpace(e.opts.DataDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "grab_queue.json")
}

func (e *Engine) grabQueuePersistenceEnabled() bool {
	return strings.TrimSpace(e.opts.DataDir) != ""
}

func grabTicketRetainTTL(status models.GrabTicketStatus) time.Duration {
	if status == models.GrabTicketReady {
		return readyGrabRetainTTL
	}
	return terminalGrabRetainTTL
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
			if tCopy.CompletedAt != nil && now.Sub(*tCopy.CompletedAt) > grabTicketRetainTTL(tCopy.Status) {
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
	// On Windows, AV scanners or concurrent readers can transiently hold a sharing lock on path
	// causing os.Rename to fail with "Access is denied". Retry briefly, then fall back to direct write.
	var rErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 25 * time.Millisecond)
		}
		rErr = os.Rename(tmpPath, path)
		if rErr == nil {
			return nil
		}
	}
	_ = os.Remove(tmpPath)
	if fwErr := os.WriteFile(path, data, 0o644); fwErr == nil {
		return nil
	}
	return rErr
}

// persistGrabQueue durably writes the active & recent grab queue snapshot to SQLite WAL
// (primary, crash-safe & immune to Windows file locks) and mirrors it to <DataDir>/grab_queue.json.
// Lock order is strictly e.grabPersistMu -> q.mu (never call while holding q.mu).
func (e *Engine) persistGrabQueue(q *gpuGrabQueue) {
	if !e.grabQueuePersistenceEnabled() || q == nil {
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
	if qs, ok := e.st.(grabQueueSnapshotStore); ok && qs != nil {
		saveCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = qs.SaveGrabQueueSnapshot(saveCtx, data)
		cancel()
	}
	if path := e.grabQueuePersistPath(); path != "" {
		_ = writeGrabQueueFileAtomic(path, data)
	}
}

func mergePersistedGrabSnapshots(primary, secondary *persistedGrabQueue) *persistedGrabQueue {
	if primary == nil {
		return secondary
	}
	if secondary == nil {
		return primary
	}
	// Prefer the fresher snapshot's entry state when a ticket ID exists in both; keep unique entries from both.
	newer, older := primary, secondary
	if secondary.SavedAt.After(primary.SavedAt) {
		newer, older = secondary, primary
	}
	merged := &persistedGrabQueue{
		Version:         1,
		SavedAt:         newer.SavedAt,
		Entries:         make([]persistedGrabEntry, 0, len(newer.Entries)+len(older.Entries)),
		GroupLastServed: make(map[string]time.Time, len(newer.GroupLastServed)+len(older.GroupLastServed)),
	}
	for k, v := range older.GroupLastServed {
		if !v.IsZero() {
			merged.GroupLastServed[k] = v
		}
	}
	for k, v := range newer.GroupLastServed {
		if !v.IsZero() && v.After(merged.GroupLastServed[k]) {
			merged.GroupLastServed[k] = v
		}
	}
	byID := make(map[string]persistedGrabEntry, len(newer.Entries)+len(older.Entries))
	var order []string
	addEntry := func(ent persistedGrabEntry) {
		id := strings.TrimSpace(ent.Ticket.ID)
		if id == "" {
			return
		}
		prev, exists := byID[id]
		if !exists {
			byID[id] = ent
			order = append(order, id)
			return
		}
		if ent.Ticket.UpdatedAt.After(prev.Ticket.UpdatedAt) {
			byID[id] = ent
		}
	}
	for _, ent := range older.Entries {
		addEntry(ent)
	}
	for _, ent := range newer.Entries {
		addEntry(ent)
	}
	for _, id := range order {
		merged.Entries = append(merged.Entries, byID[id])
	}
	return merged
}

// loadPersistedGrabQueue restores unexpired QUEUED tickets and recent READY/terminal tickets
// from SQLite (and migrates/merges any legacy <DataDir>/grab_queue.json) on engine boot so
// restarts never wipe waiting agents' queues or recently acquired tickets.
func (e *Engine) loadPersistedGrabQueue() {
	if !e.grabQueuePersistenceEnabled() {
		return
	}
	var dbSnap, fileSnap *persistedGrabQueue
	if qs, ok := e.st.(grabQueueSnapshotStore); ok && qs != nil {
		loadCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		rawDB, err := qs.LoadGrabQueueSnapshot(loadCtx)
		cancel()
		if err == nil && len(rawDB) > 0 {
			var parsed persistedGrabQueue
			if json.Unmarshal(rawDB, &parsed) == nil {
				dbSnap = &parsed
			}
		}
	}
	if path := e.grabQueuePersistPath(); path != "" {
		if rawFile, err := os.ReadFile(path); err == nil && len(rawFile) > 0 {
			var parsed persistedGrabQueue
			if json.Unmarshal(rawFile, &parsed) == nil {
				fileSnap = &parsed
			}
		}
	}
	snap := mergePersistedGrabSnapshots(dbSnap, fileSnap)
	if snap == nil || (len(snap.Entries) == 0 && len(snap.GroupLastServed) == 0) {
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
			if tCopy.CompletedAt != nil && now.Sub(*tCopy.CompletedAt) > grabTicketRetainTTL(tCopy.Status) {
				continue
			}
		} else {
			continue
		}
		q.tickets[id] = &grabTicketEntry{
			ticket:       &tCopy,
			req:          saved.Req,
			fingerprint:  computeGrabRequestFingerprint(saved.Req),
			notifyCh:     make(chan struct{}),
			lastProbedAt: saved.LastProbedAt,
		}
		q.order = append(q.order, id)
	}
	if hasActive {
		e.startGrabPollerLocked(q)
	}
	q.mu.Unlock()

	// If we migrated/merged legacy grab_queue.json into SQLite, write the merged state durably now.
	if dbSnap == nil && fileSnap != nil {
		e.persistGrabQueue(q)
	}

	if hasActive {
		q.nudge()
	}
}

// freezeGrabQueueForShutdown marks the grab queue closed and writes a clean checkpoint BEFORE
// bgCtx is cancelled, so in-flight probes know this is a clean restart rather than a caller cancel.
func (e *Engine) freezeGrabQueueForShutdown() {
	e.grabMu.Lock()
	q := e.grabQueue
	e.grabMu.Unlock()
	if q == nil {
		return
	}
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
	e.persistGrabQueue(q)
}

func (e *Engine) flushGrabQueueOnShutdown() {
	e.grabMu.Lock()
	q := e.grabQueue
	e.grabMu.Unlock()
	if q == nil {
		return
	}
	e.persistGrabQueue(q)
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
		if entry != nil && entry.ticket.Status == models.GrabTicketQueued && !entry.req.SharedPool {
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
	if be, ok := asBrowserBridgeError(err); ok {
		switch be.Code {
		case browserbridge.CodeNotEligible, browserbridge.CodeBadRequest, browserbridge.CodeUnsupported:
			return true
		default:
			return false
		}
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
		if isGrabTicketTerminal(e.ticket.Status) && e.ticket.CompletedAt != nil && now.Sub(*e.ticket.CompletedAt) > grabTicketRetainTTL(e.ticket.Status) {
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
	if req.MinVRAMGB < 0 || req.MinVRAMGB > 1024 {
		return nil, false, fmt.Errorf("invalid min_vram_gb %d: must be between 0 and 1024", req.MinVRAMGB)
	}
	if req.Accelerator == models.AcceleratorA100 && req.MinVRAMGB > 40 {
		// On Google Colab, A100-80GB is exclusively provisioned via shape=hm (HIGH_RAM).
		req.HighMem = true
	}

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
	if req.SharedPool {
		// Preserve caller_group for queue visibility/fair-share, while leaving lease_holder
		// empty so the acquired GPU enters the shared public warm pool unlocked for all Agents.
		req.CallerGroup = NormalizeCallerGroup(req.CallerGroup, req.CallerName, req.LeaseHolder)
		req.LeaseHolder = ""
	} else {
		req.LeaseHolder = DeriveLeaseHolder(req.LeaseHolder, req.CallerName, req.StickyKey)
		req.CallerGroup = NormalizeCallerGroup(req.CallerGroup, req.CallerName, req.LeaseHolder)
	}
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
		HighMem:               req.HighMem,
		MinVRAMGB:             req.MinVRAMGB,
		Provider:              req.Provider,
		Strategy:              req.Strategy,
		AccountSelector:       strings.TrimSpace(req.AccountSelector),
		PreferredAccount:      strings.TrimSpace(req.PreferredAccount),
		StrictAccount:         req.StrictAccount,
		AllowExternalFallback: req.AllowExternalFallback,
		MaxPriceUSDHr:         req.MaxPriceUSDHr,
		StrictGPU:             req.StrictGPU,
		AutoFallback:          req.AutoFallback,
		Priority:              req.Priority,
		CallerGroup:           req.CallerGroup,
		LeaseHolder:           req.LeaseHolder,
		LeaseTask:             strings.TrimSpace(req.LeaseTask),
		SharedPool:            req.SharedPool,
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

func unpinGrabEntryLocked(entry *grabTicketEntry, now time.Time) bool {
	if entry == nil || entry.ticket == nil || !isGrabTicketActive(entry.ticket.Status) {
		return false
	}
	if entry.req.Provider == models.ProviderSSH {
		return false
	}
	sel := strings.TrimSpace(entry.req.AccountSelector)
	if !isSingleColabAccountSelector(sel) {
		return false
	}
	if strings.TrimSpace(entry.req.PreferredAccount) == "" {
		entry.req.PreferredAccount = sel
	}
	entry.req.AccountSelector = ""
	entry.req.StrictAccount = false
	entry.ticket.AccountSelector = ""
	entry.ticket.PreferredAccount = entry.req.PreferredAccount
	entry.ticket.StrictAccount = false
	entry.fingerprint = computeGrabRequestFingerprint(entry.req)
	entry.waitingInFlight = false
	if entry.ticket.Status == models.GrabTicketQueued {
		nextAt := now
		entry.ticket.NextProbeAt = &nextAt
		entry.ticket.StatusMessage = fmt.Sprintf("Unpinned from single account (soft preference: %s) — sweeping all eligible pool accounts", entry.req.PreferredAccount)
	}
	entry.ticket.UpdatedAt = now
	notifyEntryLocked(entry)
	return true
}

// UnpinGPUGrabTicket converts an active single-account-pinned Colab ticket in-place into full-pool
// soft-preference mode without changing its ticket_id or queue priority, so waiting Agents polling
// colab_grab_status(ticket_id) immediately gain access to all healthy & newly added accounts.
func (e *Engine) UnpinGPUGrabTicket(_ context.Context, ticketID string, apiKeyID string) (*models.GPUGrabTicket, error) {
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
	changed := unpinGrabEntryLocked(entry, now)
	cp := cloneGrabTicket(entry.ticket, q.queuePositionLocked(id, entry.ticket.Accelerator), now)
	q.mu.Unlock()

	if changed {
		e.persistGrabQueue(q)
		q.nudge()
	}
	return cp, nil
}

// UnpinAllColabGrabTickets unpins all active single-account-pinned Colab tickets visible to apiKeyID
// (or all tickets when apiKeyID is empty/admin) in-place, preserving every ticket_id and waking the poller.
func (e *Engine) UnpinAllColabGrabTickets(_ context.Context, apiKeyID string) ([]*models.GPUGrabTicket, int) {
	q := e.ensureGrabQueue()
	callerKey := strings.TrimSpace(apiKeyID)
	now := grabQueueNow()

	q.mu.Lock()
	unpinnedCount := 0
	updated := make([]*models.GPUGrabTicket, 0)
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil || entry.ticket == nil {
			continue
		}
		if callerKey != "" && entry.ticket.APIKeyID != callerKey {
			continue
		}
		if unpinGrabEntryLocked(entry, now) {
			unpinnedCount++
			updated = append(updated, cloneGrabTicket(entry.ticket, q.queuePositionLocked(id, entry.ticket.Accelerator), now))
		}
	}
	q.mu.Unlock()

	if unpinnedCount > 0 {
		e.persistGrabQueue(q)
		q.nudge()
	}
	return updated, unpinnedCount
}

func isLargeVRAMFallbackUnlockableLocked(entry *grabTicketEntry) bool {
	if entry == nil || entry.ticket == nil || !isGrabTicketActive(entry.ticket.Status) {
		return false
	}
	if entry.req.Provider == models.ProviderSSH {
		return false
	}
	if !isScarceWarmPoolGPU(entry.req.Accelerator) {
		return false
	}
	if entry.req.StrictGPU || !entry.req.AutoFallback {
		return true
	}
	return entry.req.Accelerator == models.AcceleratorA100 && entry.req.MinVRAMGB > 40
}

func enableLargeVRAMFallbackEntryLocked(entry *grabTicketEntry, now time.Time) bool {
	if !isLargeVRAMFallbackUnlockableLocked(entry) {
		return false
	}
	entry.req.StrictGPU = false
	entry.req.AutoFallback = true
	// Anchor MinVRAMGB at 40GB so RequireLargeVRAM=true keeps fallback strictly inside the
	// flagship >=40GB pool (G4 / H100 / A100 80GB & 40GB) and NEVER drops down to L4/T4/CPU.
	entry.req.MinVRAMGB = 40
	entry.ticket.StrictGPU = false
	entry.ticket.AutoFallback = true
	entry.ticket.MinVRAMGB = 40
	entry.fingerprint = computeGrabRequestFingerprint(entry.req)
	entry.waitingInFlight = false
	if entry.ticket.Status == models.GrabTicketQueued {
		nextAt := now
		entry.ticket.NextProbeAt = &nextAt
		entry.ticket.StatusMessage = "Large-VRAM fallback enabled (G4/H100 <-> A100 >=40GB) — sweeping flagship pool"
	}
	entry.ticket.UpdatedAt = now
	notifyEntryLocked(entry)
	return true
}

// EnableLargeVRAMFallbackTicket unlocks an active locked flagship Colab ticket (G4 / H100 / A100-80GB)
// in-place so it can automatically fall back across the >=40GB flagship pool (G4 / H100 / A100 80GB & 40GB)
// without changing its ticket_id, lease_holder, or queue priority (and never dropping to L4/T4).
func (e *Engine) EnableLargeVRAMFallbackTicket(_ context.Context, ticketID string, apiKeyID string) (*models.GPUGrabTicket, error) {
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
	changed := enableLargeVRAMFallbackEntryLocked(entry, now)
	cp := cloneGrabTicket(entry.ticket, q.queuePositionLocked(id, entry.ticket.Accelerator), now)
	q.mu.Unlock()

	if changed {
		e.persistGrabQueue(q)
		q.nudge()
		e.notifyGrabQueueWarmPoolReady()
	}
	return cp, nil
}

// EnableLargeVRAMFallbackAllTickets unlocks all active locked flagship Colab tickets (G4 / H100 / A100-80GB)
// visible to apiKeyID (or all tickets for admin) in-place into >=40GB flagship fallback mode.
func (e *Engine) EnableLargeVRAMFallbackAllTickets(_ context.Context, apiKeyID string) ([]*models.GPUGrabTicket, int) {
	q := e.ensureGrabQueue()
	callerKey := strings.TrimSpace(apiKeyID)
	now := grabQueueNow()

	q.mu.Lock()
	updatedCount := 0
	updated := make([]*models.GPUGrabTicket, 0)
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil || entry.ticket == nil {
			continue
		}
		if callerKey != "" && entry.ticket.APIKeyID != callerKey {
			continue
		}
		if enableLargeVRAMFallbackEntryLocked(entry, now) {
			updatedCount++
			updated = append(updated, cloneGrabTicket(entry.ticket, q.queuePositionLocked(id, entry.ticket.Accelerator), now))
		}
	}
	q.mu.Unlock()

	if updatedCount > 0 {
		e.persistGrabQueue(q)
		q.nudge()
		e.notifyGrabQueueWarmPoolReady()
	}
	return updated, updatedCount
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
// SharedPool producer tickets are excluded because they intentionally stock the shared warm
// pool for synchronous/agent callers rather than competing for already-warm cards.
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
		if entry.req.SharedPool {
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

type activeGrabMatcher struct {
	selector  string
	minVRAMGB int
}

// activeConsumerGrabMatchers snapshots the AccountSelector & MinVRAMGB constraints of all active
// (QUEUED or PROBING, non-SharedPool) Colab grab tickets matching gpu and apiKeyID. Used by
// tryClaimWarmPoolSession to enforce per-session fair-queue protection without nesting grabMu
// inside warmPoolMu, so tickets hard-pinned to other accounts or requiring >=80GB VRAM never
// deadlock an open 40GB warm card.
func (e *Engine) activeConsumerGrabMatchers(gpu models.AcceleratorType, apiKeyID string) []activeGrabMatcher {
	e.grabMu.Lock()
	q := e.grabQueue
	e.grabMu.Unlock()
	if q == nil {
		return nil
	}
	wantKey := strings.TrimSpace(apiKeyID)
	now := grabQueueNow()
	q.mu.Lock()
	defer q.mu.Unlock()
	var matchers []activeGrabMatcher
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil || !isGrabTicketActive(entry.ticket.Status) {
			continue
		}
		if entry.req.SharedPool {
			continue
		}
		if entry.ticket.Accelerator != gpu {
			continue
		}
		if strings.TrimSpace(entry.ticket.APIKeyID) != wantKey {
			continue
		}
		if entry.req.Provider != "" && entry.req.Provider != models.ProviderColab {
			continue
		}
		if !now.Before(entry.ticket.ExpiresAt) {
			continue
		}
		matchers = append(matchers, activeGrabMatcher{
			selector:  strings.TrimSpace(entry.req.AccountSelector),
			minVRAMGB: entry.req.MinVRAMGB,
		})
	}
	return matchers
}

// hasCompatibleActiveGrabTicketForSession reports whether an active (QUEUED or PROBING) consumer
// grab ticket matches sess's accelerator, tenant APIKeyID, Colab provider, min_vram_gb, and account selector.
func (e *Engine) hasCompatibleActiveGrabTicketForSession(sess *models.RuntimeSession, acc *models.Account) bool {
	return e.hasCompatibleActiveGrabTicketForSessionWithOptions(sess, acc, false)
}

func (e *Engine) hasCompatibleActiveGrabTicketForSessionWithOptions(sess *models.RuntimeSession, acc *models.Account, includeSharedPool bool) bool {
	if sess == nil {
		return false
	}
	e.grabMu.Lock()
	q := e.grabQueue
	e.grabMu.Unlock()
	if q == nil {
		return false
	}
	var pol *models.RouterPolicy
	if e.rtr != nil {
		pol, _ = e.rtr.GetPolicy(context.Background())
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
		if !includeSharedPool && entry.req.SharedPool {
			continue
		}
		if !now.Before(entry.ticket.ExpiresAt) {
			continue
		}
		tiers := resolveGrabCandidateTiersWithPolicy(entry.req, pol)
		if !containsAcceleratorRuntime(tiers, sess.Accelerator) {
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
		if !warmSessionSatisfiesMinVRAM(sess, entry.req.MinVRAMGB) {
			continue
		}
		return true
	}
	return false
}

// handoffWarmSessionToGrabQueue directly transfers a freshly cleaned warm-pool GPU in 0ms
// to the highest-priority fair-share waiting consumer grab ticket across all fleets (Antigravity / Orca).
// SharedPool producer tickets are skipped for normal warm-pool releases so unlocking/releasing a
// card leaves it in the public warm pool (or hands it to a waiting Agent) rather than consuming a
// producer ticket meant to acquire an additional GPU.
func (e *Engine) handoffWarmSessionToGrabQueue(ctx context.Context, warmSess *models.RuntimeSession) (ticketID string, holder string, handed bool) {
	return e.handoffWarmSessionToGrabQueueInternal(ctx, warmSess, false)
}

func (e *Engine) handoffWarmSessionToGrabQueueInternal(ctx context.Context, warmSess *models.RuntimeSession, allowSharedPool bool) (ticketID string, holder string, handed bool) {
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
	var pol *models.RouterPolicy
	if e.rtr != nil {
		pol, _ = e.rtr.GetPolicy(ctx)
	}
	now := grabQueueNow()

	q.mu.Lock()
	var bestID string
	var bestEntry *grabTicketEntry
	bestExactTier := false
	for _, id := range q.order {
		entry := q.tickets[id]
		if entry == nil || entry.ticket.Status != models.GrabTicketQueued {
			continue
		}
		if !allowSharedPool && entry.req.SharedPool {
			continue
		}
		if !now.Before(entry.ticket.ExpiresAt) {
			continue
		}
		exactTier := entry.ticket.Accelerator == warmSess.Accelerator
		if !exactTier {
			tiers := resolveGrabCandidateTiersWithPolicy(entry.req, pol)
			if !containsAcceleratorRuntime(tiers, warmSess.Accelerator) {
				continue
			}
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
		if !warmSessionSatisfiesMinVRAM(warmSess, entry.req.MinVRAMGB) {
			continue
		}
		if bestEntry == nil ||
			(exactTier && !bestExactTier) ||
			(exactTier == bestExactTier &&
				((bestEntry.req.SharedPool && !entry.req.SharedPool) ||
					(bestEntry.req.SharedPool == entry.req.SharedPool && grabTicketBeats(entry, bestEntry, q.groupLastServed)))) {
			bestID = id
			bestEntry = entry
			bestExactTier = exactTier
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
		Name:             firstNonEmpty(req.Name, warmSess.Name),
		Accelerator:      req.Accelerator,
		HighMem:          req.HighMem,
		MinVRAMGB:        req.MinVRAMGB,
		RequireLargeVRAM: req.MinVRAMGB >= 40,
		Strategy:         req.Strategy,
		AccountSelector:  req.AccountSelector,
		AllowedGroups:    append([]string(nil), req.AllowedGroups...),
		StickyKey:        req.StickyKey,
		APIKeyID:         req.APIKeyID,
		CallerName:       firstNonEmpty(req.CallerName, "grab-queue"),
		LeaseHolder:      req.LeaseHolder,
		LeaseTask:        req.LeaseTask,
		LeaseTTLMin:      req.LeaseTTLMin,
		FromGrabQueue:    true,
	}
	if req.SharedPool {
		allocReq.LeaseHolder = "grab-staging:" + bestID
		allocReq.StickyKey = ""
	}

	claimed, ok, err := e.tryClaimSpecificWarmPoolSession(handoffCtx, allocReq, warmSess.Accelerator, allocReq.Name, warmSess.ID)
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

	// Keep the newly handed-off card reserved exclusively for this winning ticket's LeaseHolder,
	// or unlocked in the public warm pool when the winning ticket requested SharedPool mode.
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
		if req.SharedPool {
			cur.LeaseID = ""
			cur.LeaseHolder = ""
			cur.LeaseTask = ""
			cur.LeaseAcquiredAt = nil
			cur.LeaseExpiresAt = nil
			cur.LeaseState = models.LeaseStateWarmAvailable
			PopulateSessionLeaseState(cur, nowDone)
			cur.StatusMessage = fmt.Sprintf("0ms bonus handoff (%s) into shared warm pool — any Agent can claim until %s", bestID, holdUntil.Format(time.RFC3339))
		} else {
			cur.LeaseHolder = firstNonEmpty(req.LeaseHolder, req.CallerName, req.CallerGroup, "grab:"+bestID)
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
			PopulateSessionLeaseState(cur, nowDone)
			cur.StatusMessage = fmt.Sprintf("0ms handoff to %s (%s) — reserved until %s", firstNonEmpty(req.LeaseHolder, req.CallerGroup), bestID, holdUntil.Format(time.RFC3339))
		}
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
		if req.SharedPool {
			bestEntry.ticket.StatusMessage = fmt.Sprintf("Acquired %s into shared warm pool (0ms bonus handoff) -> session %s", claimed.Accelerator, claimed.ID)
		} else {
			bestEntry.ticket.StatusMessage = fmt.Sprintf("0ms warm handoff (%s) locked for %s -> session %s", claimed.Accelerator, firstNonEmpty(req.LeaseHolder, req.CallerGroup), claimed.ID)
		}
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
	if req.SharedPool {
		return bestID, "shared-pool", true
	}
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
	// Anti-starvation aging applies only to real waiting consumer tickets, never speculative
	// SharedPool background stockers (otherwise old workbench-ui grabs outrank fresh Agents!).
	if !entry.req.SharedPool && grabAgingStepDuration > 0 && !entry.ticket.CreatedAt.IsZero() && now.After(entry.ticket.CreatedAt) {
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
	// 2. Real waiting consumer tickets (Agents / pinned jobs) beat speculative shared-pool producer
	// tickets at the same priority tier so bulk manual grabs never starve queued Agents!
	if cand.req.SharedPool != best.req.SharedPool {
		return !cand.req.SharedPool
	}
	// 3. Fair-Share across caller fleets (e.g. antigravity vs orca): least recently served group goes first!
	gCand := groupLastServed[cand.req.CallerGroup]
	gBest := groupLastServed[best.req.CallerGroup]
	if !gCand.Equal(gBest) {
		return gCand.Before(gBest)
	}
	// 4. Anti-starvation round-robin within group: oldest lastProbedAt (0-attempt tickets) goes first!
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
	return e.checkTargetedAccountWaitWithOccupancy(ctx, req, now, e.activeHighTierGPUAccountIDs(ctx))
}

func (e *Engine) checkTargetedAccountWaitWithOccupancy(ctx context.Context, req models.GPUGrabRequest, now time.Time, highTierOccupied map[string]int) (selector string, waitDur time.Duration, reason string, shouldWait bool) {
	sel := strings.TrimSpace(req.AccountSelector)
	if sel == "" || strings.EqualFold(sel, "all") {
		return "", 0, "", false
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
		rem := matched.CooldownUntil.Sub(now) + 250*time.Millisecond
		return sel, rem, fmt.Sprintf("Waiting: target account cooling down (%s, %ds left)", matched.Health, int(rem.Seconds())), true
	}
	tiers := e.grabCandidateTiers(ctx, req)
	// Do NOT permanently block pinned accounts that already hold 1 high-tier GPU: off-peak
	// Google allows 2-5 concurrent A100s on AI Ultra, and if peak-hour Google returns HTTP 412
	// the real HealthMaxConcurrency CooldownUntil check above handles waiting cleanly.
	anyTierReady := false
	var soonestTierCool time.Duration
	for _, tier := range tiers {
		ent, ok := matched.GPUEntitlements[tier]
		if ok && ent.Status == models.EntitlementCooldown && ent.CooldownUntil != nil && ent.CooldownUntil.After(now) {
			rem := ent.CooldownUntil.Sub(now) + 250*time.Millisecond
			if soonestTierCool == 0 || rem < soonestTierCool {
				soonestTierCool = rem
			}
			continue
		}
		if ok && (ent.Status == models.EntitlementIneligible || (ent.Status == models.EntitlementTierRestricted && (ent.CooldownUntil == nil || ent.CooldownUntil.After(now)))) {
			continue
		}
		anyTierReady = true
		break
	}
	if !anyTierReady && soonestTierCool > 0 {
		return sel, soonestTierCool, fmt.Sprintf("Waiting: %s cooling down on target account (%ds left)", req.Accelerator, int(soonestTierCool.Seconds())), true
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
	highTierOccupied := e.activeHighTierGPUAccountIDs(ctx)

	// Skip pointless Google network probes when a pinned target account is currently full/paused/cooling,
	// EXCEPT always check 0ms Warm Pool reuse FIRST (a full pinned account may already hold an idle
	// compatible warm-pool GPU that consumes zero additional concurrent slots!).
	selector, waitDur, waitReason, shouldWait := e.checkTargetedAccountWaitWithOccupancy(ctx, req, nowPre, highTierOccupied)
	var preClaimedWarm *models.RuntimeSession
	if shouldWait && !req.SharedPool && strings.TrimSpace(selector) != "" {
		warmSessName := strings.TrimSpace(req.Name)
		if warmSessName != "" {
			warmSessName = sanitizeFileComponent(warmSessName, "")
		}
		if warmSessName == "" {
			warmSessName = "ch-grab"
		}
		warmReq := models.SessionAllocRequest{
			Name:             req.Name,
			Accelerator:      req.Accelerator,
			HighMem:          req.HighMem,
			MinVRAMGB:        req.MinVRAMGB,
			RequireLargeVRAM: req.MinVRAMGB >= 40,
			Strategy:         req.Strategy,
			AccountSelector:  selector,
			AllowedGroups:    append([]string(nil), req.AllowedGroups...),
			StickyKey:        req.StickyKey,
			APIKeyID:         req.APIKeyID,
			CallerName:       firstNonEmpty(req.CallerName, "grab-queue"),
			Provider:         req.Provider,
			GPUCount:         req.GPUCount,
			GPUIndices:       append([]int(nil), req.GPUIndices...),
			LeaseHolder:      req.LeaseHolder,
			LeaseTask:        req.LeaseTask,
			LeaseTTLMin:      req.LeaseTTLMin,
			FromGrabQueue:    true,
		}
		warmCtx, warmCancel := context.WithDeadline(ctx, expiresAt)
		claimed, ok, cErr := e.tryClaimWarmPoolSession(warmCtx, warmReq, req.Accelerator, warmSessName)
		warmCancel()
		if cErr == nil && ok && claimed != nil {
			preClaimedWarm = claimed
			shouldWait = false
		}
	}
	if shouldWait {
		q.mu.Lock()
		if entry.ticket.Status == models.GrabTicketProbing && entry.attemptGen == myGen {
			nextAt := nowPre.Add(waitDur)
			if nextAt.After(expiresAt) {
				nextAt = expiresAt
			}
			entry.waitingInFlight = false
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

	// Pool-aware pre-dispatch gate: avoid wasting worker turns, inflating `attempts`, clobbering
	// `last_error`, or triggering 25-29s backoff when ALL eligible accounts are currently being
	// probed in-flight by sibling workers or cooling down across the pool. Always check 0ms Warm
	// Pool reuse first so waiting consumer tickets can still claim a warm GPU immediately!
	if preClaimedWarm == nil {
		avail := e.inspectGrabPoolAvailabilityDetailWithOccupancy(ctx, q, req, nowPre, highTierOccupied)
		if !avail.hasDemoOrSSH && !avail.hasReady && (avail.inFlightEligible > 0 || avail.earliestCooldown > 0 || avail.highTierOccupied > 0) {
			if !req.SharedPool {
				warmSessName := strings.TrimSpace(req.Name)
				if warmSessName != "" {
					warmSessName = sanitizeFileComponent(warmSessName, "")
				}
				if warmSessName == "" {
					warmSessName = "ch-grab"
				}
				warmReq := models.SessionAllocRequest{
					Name:             req.Name,
					Accelerator:      req.Accelerator,
					HighMem:          req.HighMem,
					MinVRAMGB:        req.MinVRAMGB,
					RequireLargeVRAM: req.MinVRAMGB >= 40,
					Strategy:         req.Strategy,
					AccountSelector:  selector,
					AllowedGroups:    append([]string(nil), req.AllowedGroups...),
					StickyKey:        req.StickyKey,
					APIKeyID:         req.APIKeyID,
					CallerName:       firstNonEmpty(req.CallerName, "grab-queue"),
					Provider:         req.Provider,
					GPUCount:         req.GPUCount,
					GPUIndices:       append([]int(nil), req.GPUIndices...),
					LeaseHolder:      req.LeaseHolder,
					LeaseTask:        req.LeaseTask,
					LeaseTTLMin:      req.LeaseTTLMin,
					FromGrabQueue:    true,
				}
				warmCtx, warmCancel := context.WithDeadline(ctx, expiresAt)
				claimed, ok, cErr := e.tryClaimWarmPoolSession(warmCtx, warmReq, req.Accelerator, warmSessName)
				warmCancel()
				if cErr == nil && ok && claimed != nil {
					preClaimedWarm = claimed
				}
			}
			if preClaimedWarm == nil {
				var deferDur time.Duration
				var deferMsg string
				waitInFlight := false
				if avail.inFlightEligible > 0 {
					waitInFlight = true
					deferDur = 3 * time.Second
					deferMsg = fmt.Sprintf("Sharing active %s pool sweep (%d account(s) probing); auto-resuming as soon as slot frees", req.Accelerator, avail.inFlightEligible)
				} else if avail.earliestCooldown > 0 {
					deferDur = avail.earliestCooldown + 300*time.Millisecond
					if deferDur < 250*time.Millisecond {
						deferDur = 250 * time.Millisecond
					}
					if deferDur > 90*time.Second {
						deferDur = 90 * time.Second
					}
					deferMsg = fmt.Sprintf("Waiting: all eligible accounts cooling down for %s (%ds left)", req.Accelerator, int(deferDur.Seconds()))
				} else {
					deferDur = 30 * time.Second
					deferMsg = fmt.Sprintf("Waiting: all eligible accounts already hold an active high-tier GPU session (%d occupied; 1 per account cap)", avail.highTierOccupied)
				}
				q.mu.Lock()
				if entry.ticket.Status == models.GrabTicketProbing && entry.attemptGen == myGen {
					nextAt := nowPre.Add(deferDur)
					if nextAt.After(expiresAt) {
						nextAt = expiresAt
					}
					entry.waitingInFlight = waitInFlight
					entry.ticket.Status = models.GrabTicketQueued
					entry.ticket.NextProbeAt = &nextAt
					entry.ticket.StatusMessage = deferMsg
					entry.ticket.UpdatedAt = nowPre
					notifyEntryLocked(entry)
				}
				q.mu.Unlock()
				return
			}
		}
	}

	probeCtx, probeCancel := context.WithDeadline(ctx, expiresAt)
	defer probeCancel()

	q.mu.Lock()
	if entry.ticket.Status != models.GrabTicketProbing || entry.attemptGen != myGen {
		q.mu.Unlock()
		if preClaimedWarm != nil {
			e.destroyCanceledGrabSession(preClaimedWarm, preClaimedWarm.LeaseID)
		}
		return
	}
	entry.waitingInFlight = false
	entry.attemptCancel = probeCancel
	prevLastErr := entry.ticket.LastError
	entry.ticket.Attempts++
	attempt := entry.ticket.Attempts
	probeHighMem, switchedPool := effectiveGrabProbeHighMem(req, attempt, prevLastErr)
	if switchedPool {
		if req.Accelerator == models.AcceleratorG4 || req.Accelerator == models.AcceleratorH100 {
			if probeHighMem {
				entry.ticket.StatusMessage = fmt.Sprintf("Probing %s with A100 80GB HIGH_RAM fallback after 40GB capacity error (attempt #%d)", req.Accelerator, attempt)
			} else {
				entry.ticket.StatusMessage = fmt.Sprintf("Probing %s with A100 40GB STANDARD fallback after 80GB capacity error (attempt #%d)", req.Accelerator, attempt)
			}
		} else if probeHighMem {
			entry.ticket.StatusMessage = fmt.Sprintf("Probing A100 80GB HIGH_RAM alternate pool after 40GB capacity error (attempt #%d)", attempt)
		} else {
			entry.ticket.StatusMessage = fmt.Sprintf("Probing A100 40GB STANDARD fallback pool after 80GB capacity error (attempt #%d)", attempt)
		}
	} else {
		entry.ticket.StatusMessage = fmt.Sprintf("Probing %s across eligible pool (attempt #%d)", entry.ticket.Accelerator, attempt)
	}
	entry.ticket.UpdatedAt = nowPre
	q.mu.Unlock()

	maxSlowAttempts := 1
	if req.AutoFallback && !req.StrictGPU &&
		(req.Accelerator == models.AcceleratorG4 || req.Accelerator == models.AcceleratorH100) {
		// Browser-like G4/H100 -> A100 80GB fallback: allow the primary slow failure
		// plus one slow fallback-tier probe in the same account turn instead of aborting
		// after G4 alone.
		maxSlowAttempts = 2
	}
	allocReq := models.SessionAllocRequest{
		Name:                  req.Name,
		Accelerator:           req.Accelerator,
		HighMem:               probeHighMem,
		MinVRAMGB:             req.MinVRAMGB,
		RequireLargeVRAM:      req.MinVRAMGB >= 40,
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
		SkipWarmPool:          req.SharedPool,
		MaxSlowAttempts:       maxSlowAttempts,
	}
	if req.SharedPool {
		// Use a short internal staging lease during acquisition so concurrent callers cannot touch
		// the VM before commit (and late cancellation tears down only this VM). Unlocked right on commit.
		allocReq.LeaseHolder = "grab-staging:" + ticketID
		allocReq.StickyKey = ""
		if reservedIDs := e.collectConsumerPinnedAccountIDs(ctx, q, req.Accelerator, nowPre); len(reservedIDs) > 0 {
			for accID := range reservedIDs {
				allocReq.ExcludedAccountIDs = appendUniqueStr(allocReq.ExcludedAccountIDs, accID)
			}
		}
	}
	if len(highTierOccupied) > 0 {
		// Soft idle-first deprioritization: while at least one non-high-tier-occupied account is
		// ready right now, exclude high-tier-occupied accounts so idle accounts always go first
		// without risking peak-hour HTTP 412s. When NO idle account is ready (e.g. all accounts
		// hold 1 A100 off-peak), leave HighTierOccupiedAccountIDs empty so uncooled accounts can
		// probe for a 2nd GPU or enter real HTTP 412 cooldown.
		availPre := e.inspectGrabPoolAvailabilityDetailWithOccupancy(ctx, q, req, nowPre, highTierOccupied)
		if availPre.hasIdleReady {
			for accID := range highTierOccupied {
				allocReq.HighTierOccupiedAccountIDs = appendUniqueStr(allocReq.HighTierOccupiedAccountIDs, accID)
			}
		}
	}

	var sess *models.RuntimeSession
	var err error
	if preClaimedWarm != nil {
		sess = preClaimedWarm
	} else {
		sess, err = e.probeGrabWithHedging(probeCtx, q, req, allocReq, attempt, nowPre)
	}
	now := grabQueueNow()

	if err == nil && sess != nil {
		expectedLeaseID := sess.LeaseID
		// Check if caller cancelled OR ticket expired while CreateSession was in-flight (R06/R07)!
		// Note: clean engine shutdown (`q.closed`) is NOT a caller cancel — preserve & commit the
		// freshly allocated GPU using a short detached context so restarts NEVER destroy a just-won GPU!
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

		commitCtx := ctx
		var commitCancel context.CancelFunc
		if commitCtx.Err() != nil {
			commitCtx, commitCancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer commitCancel()
		}

		acc := e.lookupAccountBestEffort(commitCtx, sess.AccountID)
		prov := effectiveSessionProvider(sess, acc)

		// Auto-hold newly acquired scarce Colab GPUs in warm pool for HoldWarmMin so the card
		// stays alive and protected against idle reaping until an Agent claims it, and STILL
		// automatically destroys if nobody claims it before HoldWarmMin expires!
		if req.SharedPool {
			warmEligible := isScarceColabWarmPoolEligible(sess, acc) && req.HoldWarmMin > 0 && hasSufficientWarmPoolLifetime(sess, acc, now)
			holdUntil := now.Add(time.Duration(req.HoldWarmMin) * time.Minute)
			var updatedOK bool
			e.warmPoolMu.Lock()
			updated, mutErr := e.mutateSessionState(commitCtx, sess, false, func(cur *models.RuntimeSession) bool {
				updatedOK = false
				if cur.Status != models.SessionIdle || cur.LeaseID != expectedLeaseID {
					return false
				}
				cur.LeaseID = ""
				cur.LeaseHolder = ""
				cur.LeaseTask = ""
				cur.LeaseAcquiredAt = nil
				cur.LeaseExpiresAt = nil
				if warmEligible {
					cur.WarmPoolHeld = true
					cur.WarmPoolUntil = &holdUntil
					cur.StatusMessage = fmt.Sprintf("Grabbed into shared warm pool (%s) — any Agent can claim in 0ms until %s", ticketID, holdUntil.Format(time.RFC3339))
				} else {
					cur.WarmPoolHeld = false
					cur.WarmPoolUntil = nil
					cur.StatusMessage = fmt.Sprintf("Grabbed into shared pool (%s) — open for any Agent", ticketID)
				}
				cur.Status = models.SessionIdle
				PopulateSessionLeaseState(cur, now)
				cur.UpdatedAt = now
				updatedOK = true
				return true
			})
			e.warmPoolMu.Unlock()
			if mutErr != nil || updated == nil || !updatedOK {
				// Reservation did not commit (DB error or concurrent owner took the session); NEVER
				// overwrite expectedLeaseID with another owner's lease or falsely mark ticket READY!
				e.destroyCanceledGrabSession(sess, expectedLeaseID)
				q.mu.Lock()
				if entry.ticket.Status == models.GrabTicketProbing && entry.attemptGen == myGen {
					entry.attemptCancel = nil
					entry.ticket.Status = models.GrabTicketQueued
					nextAt := grabQueueNow().Add(2 * time.Second)
					if nextAt.After(expiresAt) {
						nextAt = expiresAt
					}
					entry.ticket.NextProbeAt = &nextAt
					entry.ticket.UpdatedAt = grabQueueNow()
				}
				q.mu.Unlock()
				return
			}
			sess = updated
			expectedLeaseID = sess.LeaseID
			e.publishEvent(models.WSEventSessionUpdated, updated)
		} else if isScarceColabWarmPoolEligible(sess, acc) && req.HoldWarmMin > 0 && hasSufficientWarmPoolLifetime(sess, acc, now) {
			holdUntil := now.Add(time.Duration(req.HoldWarmMin) * time.Minute)
			var updatedOK bool
			e.warmPoolMu.Lock()
			updated, mutErr := e.mutateSessionState(commitCtx, sess, false, func(cur *models.RuntimeSession) bool {
				updatedOK = false
				if cur.Status != models.SessionIdle || cur.LeaseID != expectedLeaseID {
					return false
				}
				cur.WarmPoolHeld = true
				cur.WarmPoolUntil = &holdUntil
				resHolder := firstNonEmpty(req.LeaseHolder, req.CallerName, req.CallerGroup, "grab:"+ticketID)
				cur.LeaseHolder = resHolder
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
				PopulateSessionLeaseState(cur, now)
				cur.Status = models.SessionIdle
				cur.StatusMessage = fmt.Sprintf("Grabbed by background queue (%s) — reserved for %s until %s", ticketID, firstNonEmpty(req.LeaseHolder, req.CallerGroup), holdUntil.Format(time.RFC3339))
				cur.UpdatedAt = now
				updatedOK = true
				return true
			})
			e.warmPoolMu.Unlock()
			if mutErr != nil || updated == nil || !updatedOK {
				// Reservation did not commit; do NOT adopt a concurrent owner's LeaseID or mark READY!
				e.destroyCanceledGrabSession(sess, expectedLeaseID)
				q.mu.Lock()
				if entry.ticket.Status == models.GrabTicketProbing && entry.attemptGen == myGen {
					entry.attemptCancel = nil
					entry.ticket.Status = models.GrabTicketQueued
					nextAt := grabQueueNow().Add(2 * time.Second)
					if nextAt.After(expiresAt) {
						nextAt = expiresAt
					}
					entry.ticket.NextProbeAt = &nextAt
					entry.ticket.UpdatedAt = grabQueueNow()
				}
				q.mu.Unlock()
				return
			}
			sess = updated
			expectedLeaseID = sess.LeaseID
			e.publishEvent(models.WSEventSessionUpdated, updated)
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
			if req.SharedPool {
				if sess.WarmPoolHeld {
					entry.ticket.StatusMessage = fmt.Sprintf("Acquired %s (%s) into shared warm pool on attempt #%d -> session %s (any Agent can claim in 0ms)", sess.Accelerator, prov, attempt, sess.ID)
				} else {
					entry.ticket.StatusMessage = fmt.Sprintf("Acquired %s (%s) into shared pool on attempt #%d -> session %s (unlocked for any Agent)", sess.Accelerator, prov, attempt, sess.ID)
				}
			} else {
				entry.ticket.StatusMessage = fmt.Sprintf("Acquired %s (%s) on attempt #%d -> session %s", sess.Accelerator, prov, attempt, sess.ID)
			}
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
		// If a SharedPool grab parked a fresh scarce GPU into the public warm pool and a consumer
		// Agent is already waiting in the grab queue, hand it off in 0ms immediately!
		if req.SharedPool && sess.WarmPoolHeld && !e.isShuttingDown() {
			if _, _, handed := e.handoffWarmSessionToGrabQueue(commitCtx, sess); !handed {
				e.notifyGrabQueueWarmPoolReady()
			}
		}
		return
	}

	// If this probe was interrupted by clean engine shutdown/restart, revert cleanly back to QUEUED
	// without recording "context canceled" as a failure or pushing NextProbeAt into the future!
	if err != nil && errors.Is(err, context.Canceled) && (e.isShuttingDown() || ctx.Err() != nil) {
		q.mu.Lock()
		isShutdown := q.closed || e.isShuttingDown()
		if isShutdown && entry.ticket.Status == models.GrabTicketProbing && entry.attemptGen == myGen {
			entry.attemptCancel = nil
			if entry.ticket.Attempts > 0 {
				entry.ticket.Attempts--
			}
			entry.ticket.Status = models.GrabTicketQueued
			nextAt := now
			entry.ticket.NextProbeAt = &nextAt
			entry.ticket.UpdatedAt = now
		}
		q.mu.Unlock()
		if isShutdown {
			return
		}
	}

	// Check whether other uncooled eligible accounts remain right now before entering pool-wide backoff.
	availAfter := e.inspectGrabPoolAvailabilityDetail(ctx, q, req, now)
	hasReadyOther := availAfter.hasReady
	earliestCool := availAfter.earliestCooldown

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
	lowerErr := strings.ToLower(errMsg)
	inFlightCollision := strings.Contains(lowerErr, "grab probe already in flight")
	is412Noise := isConcurrencyLimitGrabErr(err)
	// Don't clobber a real upstream capacity failure reason (e.g. HTTP 503) with transient sibling
	// in-flight noise or a full-account HTTP 412 (preserving A100 80GB<->40GB dual-pool alternation).
	if (!inFlightCollision && !is412Noise) || strings.TrimSpace(entry.ticket.LastError) == "" {
		entry.ticket.LastError = errMsg
	}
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
	waitInFlight := false
	if inFlightCollision && !hasReadyOther {
		// Transient TOCTOU race with a sibling probe on the same account: never penalize with 25-29s
		// backoff or count as a wasted attempt — park briefly and wake in 0ms when the sibling finishes.
		if entry.ticket.Attempts > 0 {
			entry.ticket.Attempts--
		}
		waitInFlight = true
		backoff = 2*time.Second + time.Duration(rand.Intn(1000))*time.Millisecond
	} else if hasReadyOther && !strings.Contains(lowerErr, "no eligible") && !strings.Contains(lowerErr, "no accounts") {
		// Another healthy uncooled account is ready right now -> step quickly without spin-looping!
		backoff = 1500 * time.Millisecond
		if grabBaseIntervals[0] > 0 && grabBaseIntervals[0] < backoff {
			backoff = grabBaseIntervals[0]
		}
	} else {
		backoff = nextGrabBackoff(attempt)
		if earliestCool > 0 {
			coolWake := earliestCool + 300*time.Millisecond
			if coolWake < 250*time.Millisecond {
				coolWake = 250 * time.Millisecond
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
	entry.waitingInFlight = waitInFlight
	entry.ticket.Status = models.GrabTicketQueued
	entry.ticket.NextProbeAt = &nextAt
	if waitInFlight {
		entry.ticket.StatusMessage = fmt.Sprintf("Sharing active %s pool sweep; auto-resuming as soon as slot frees", req.Accelerator)
	} else if backoff <= 2*time.Second {
		entry.ticket.StatusMessage = fmt.Sprintf("Attempt #%d unavailable (%s); trying next free account immediately", attempt, truncateGrabReason(errMsg, 80))
	} else {
		entry.ticket.StatusMessage = fmt.Sprintf("Attempt #%d unavailable (%s); next probe in %ds", attempt, truncateGrabReason(errMsg, 90), int(backoff.Seconds()))
	}
	notifyEntryLocked(entry)
	q.mu.Unlock()
	if !waitInFlight {
		e.persistGrabQueue(q)
	}
	e.wakeInFlightWaiters(q, req.Accelerator, hasReadyOther)
}

// effectiveGrabProbeHighMem implements bidirectional A100 dual-pool probing:
// Google Colab maintains separate capacity pools for A100 80GB (shape=hm) and A100 40GB (shape="").
// When an A100 ticket — or a G4/H100 auto-fallback ticket that accepts <=40GB — gets a
// 503/capacity/timeout error, even attempts alternate to the opposite A100 pool (80GB <-> 40GB)
// so neither pool's stockout starves the ticket (G4/H100 themselves omit shape=hm unconditionally).
// Tickets with MinVRAMGB > 40 remain strictly locked to 80GB HIGH_RAM.
func effectiveGrabProbeHighMem(req models.GPUGrabRequest, attempt int, prevLastErr string) (probeHighMem bool, switched bool) {
	isA100Capable := req.Accelerator == models.AcceleratorA100 ||
		((req.Accelerator == models.AcceleratorG4 || req.Accelerator == models.AcceleratorH100) && req.AutoFallback && !req.StrictGPU)
	if !isA100Capable || req.MinVRAMGB > 40 {
		return req.HighMem, false
	}
	if req.Provider == models.ProviderSSH {
		return req.HighMem, false
	}
	if attempt < 2 || attempt%2 != 0 {
		return req.HighMem, false
	}
	lower := strings.ToLower(prevLastErr)
	if strings.Contains(lower, "503") ||
		strings.Contains(lower, "unavailable") ||
		strings.Contains(lower, "capacity") ||
		strings.Contains(lower, "stockout") ||
		strings.Contains(lower, "no eligible") ||
		strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "deadline") {
		return !req.HighMem, true
	}
	return req.HighMem, false
}

func shouldProbeA100StandardFallback(req models.GPUGrabRequest, attempt int, prevLastErr string) bool {
	probeHighMem, switched := effectiveGrabProbeHighMem(req, attempt, prevLastErr)
	return switched && !probeHighMem
}

func (e *Engine) destroyCanceledGrabSession(sess *models.RuntimeSession, expectedLeaseID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	opID, err := e.beginSessionDrain(ctx, sess, "", false, models.TerminationUserStopped, func(cur *models.RuntimeSession) (bool, error) {
		if expectedLeaseID == "" {
			return cur.Status == models.SessionIdle && cur.LeaseID == "" && strings.TrimSpace(cur.LeaseHolder) == "", nil
		}
		return cur.LeaseID == expectedLeaseID, nil
	})
	if err == nil && opID != "" {
		defer e.endSessionDrain(sess.ID, opID)
		_ = e.destroyDrainingSession(ctx, sess, models.TerminationUserStopped, "Grab ticket canceled or expired", nil)
	}
}

// isHighTierGPUAccelerator reports whether tier is one of the scarce flagship GPUs that
// Google Colab caps at one active assignment per account (at peak hours a second request
// gets HTTP 412 TooManyAssignments even when the account's nominal MaxConcurrentVMs is 5).
func isHighTierGPUAccelerator(tier models.AcceleratorType) bool {
	switch tier {
	case models.AcceleratorG4, models.AcceleratorH100, models.AcceleratorA100:
		return true
	default:
		return false
	}
}

func isActiveHighTierSession(sess *models.RuntimeSession) bool {
	if sess == nil || sess.AccountID == "" {
		return false
	}
	switch sess.Status {
	case models.SessionProvisioning, models.SessionIdle, models.SessionBusy, models.SessionReconnecting, models.SessionDraining:
	default:
		return false
	}
	accel := sess.Accelerator
	if strings.TrimSpace(string(accel)) == "" {
		accel = sess.RequestedAccelerator
	}
	return isHighTierGPUAccelerator(accel)
}

// activeHighTierGPUAccountIDs returns accounts currently holding at least one live
// G4/H100/A100 session. Those accounts must not be probed for another high-tier GPU:
// Google's per-account high-tier cap is 1 at peak, so extra probes only return 412.
func (e *Engine) activeHighTierGPUAccountIDs(ctx context.Context) map[string]int {
	if e == nil || e.st == nil {
		return nil
	}
	sessions, err := e.st.ListSessions(ctx)
	if err != nil || len(sessions) == 0 {
		return nil
	}
	out := make(map[string]int)
	for _, sess := range sessions {
		if isActiveHighTierSession(sess) {
			out[sess.AccountID]++
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// evaluateGrabAccountEligibility checks whether acc can realistically serve `tier` right now
// (or returns a remaining cooldown duration if it is temporarily cooling down). Shared by both
// inspectGrabPoolAvailability and planSlidingGrabSweep so pre-filtering matches router.go rules
// and never wastes concurrency slots on 0-CU Free accounts or paused contributor accounts.
func evaluateGrabAccountEligibility(
	acc *models.Account,
	tier models.AcceleratorType,
	allowedGroups map[string]bool,
	now time.Time,
) (ready bool, neverCool bool, coolRemaining time.Duration) {
	return evaluateGrabAccountEligibilityWithOccupancy(acc, tier, allowedGroups, now, false)
}

func evaluateGrabAccountEligibilityWithOccupancy(
	acc *models.Account,
	tier models.AcceleratorType,
	allowedGroups map[string]bool,
	now time.Time,
	highTierOccupied bool,
) (ready bool, neverCool bool, coolRemaining time.Duration) {
	if acc == nil || !acc.Enabled || acc.ID == "" {
		return false, false, 0
	}
	if len(allowedGroups) > 0 {
		matchedGroup := false
		for _, g := range acc.Groups {
			if allowedGroups[strings.ToLower(strings.TrimSpace(g))] {
				matchedGroup = true
				break
			}
		}
		if !matchedGroup {
			return false, false, 0
		}
	}
	// Permanent / manual / auth / denylist blocks are ineligible.
	switch acc.Health {
	case models.HealthPausedManual, models.HealthRevokedByUser, models.HealthAuthExpired,
		models.HealthQuarantinedDenylist, models.HealthPausedCapReached,
		models.HealthPausedScheduleWindow:
		return false, false, 0
	}
	// Transient cooldown health (429 / 412 / transient proxy blip) recovers automatically once CooldownUntil passes (matches router.go:714).
	if acc.CooldownUntil != nil && acc.CooldownUntil.After(now) {
		return false, false, acc.CooldownUntil.Sub(now)
	}
	if !acc.Health.IsSchedulable() &&
		acc.Health != models.HealthCooldownRateLimit &&
		acc.Health != models.HealthMaxConcurrency &&
		!(acc.Health == models.HealthProxyError && acc.CooldownUntil != nil) {
		return false, false, 0
	}
	maxVMs := acc.EffectiveMaxConcurrentVMs()
	if maxVMs > 0 && acc.ActiveAssignments >= maxVMs {
		return false, false, 0
	}

	// Pre-filter Free / 0-CU accounts and Contributor guardrails for paid tiers so we never waste
	// sliding-window slots on accounts router.go would immediately reject.
	spec, hasSpec := models.GetHardwareSpec(tier)
	if hasSpec && acc.EffectiveProvider() == models.ProviderColab {
		if acc.IsContributor {
			g := acc.Guardrails
			if g.Paused || (g.ExpiresAt != nil && now.After(*g.ExpiresAt)) {
				return false, false, 0
			}
			if g.MaxConcurrentVMs > 0 && acc.ActiveAssignments >= g.MaxConcurrentVMs {
				return false, false, 0
			}
			if len(g.AllowedGPUs) > 0 && !containsAcceleratorRuntime(g.AllowedGPUs, tier) {
				return false, false, 0
			}
			if !g.AllowPaidCUBurn && !spec.FreeTierEligible && spec.DefaultBurnRateCUHr > 0 {
				return false, false, 0
			}
		} else if !spec.FreeTierEligible {
			if acc.Health == models.HealthQuotaLowFreeOnly {
				return false, false, 0
			}
			if acc.SchedulableCU <= 0.25 && acc.PaidCUBalance <= 0.25 {
				return false, false, 0
			}
		}
	}

	neverCool = true
	if ent, ok := acc.GPUEntitlements[tier]; ok {
		switch ent.Status {
		case models.EntitlementIneligible:
			return false, false, 0
		case models.EntitlementTierRestricted:
			if ent.CooldownUntil == nil || ent.CooldownUntil.After(now) {
				return false, false, 0
			}
		case models.EntitlementCooldown:
			if ent.CooldownUntil != nil && ent.CooldownUntil.After(now) {
				return false, false, ent.CooldownUntil.Sub(now)
			}
			neverCool = false
		}
	}
	if highTierOccupied && isHighTierGPUAccelerator(tier) {
		// Account already holds a live G4/H100/A100 session; Google caps high-tier GPUs at
		// 1 per account at peak, so probing another high-tier tier would only return 412.
		return false, false, 0
	}
	return true, neverCool, 0
}

func resolveGrabCandidateTiersWithPolicy(req models.GPUGrabRequest, pol *models.RouterPolicy) []models.AcceleratorType {
	autoFallback := req.AutoFallback && !req.StrictGPU
	if !autoFallback {
		return []models.AcceleratorType{req.Accelerator}
	}
	var chain []models.AcceleratorType
	var largeChain []models.AcceleratorType
	if pol != nil {
		if !pol.AutoFallbackEnabled {
			return []models.AcceleratorType{req.Accelerator}
		}
		largeChain = pol.LargeVRAMFallbackChain
		if req.MinVRAMGB >= 40 {
			chain = pol.LargeVRAMFallbackChain
		} else {
			chain = pol.FallbackChain
		}
	} else {
		largeChain = models.LargeVRAMFallbackChain
		if req.MinVRAMGB >= 40 {
			chain = models.LargeVRAMFallbackChain
		} else {
			chain = models.DefaultGPUFallbackChain
		}
	}
	tiers := models.FallbackCandidatesFrom(req.Accelerator, true, chain)
	if req.MinVRAMGB < 40 && len(tiers) == 1 && len(largeChain) > 0 &&
		!containsAcceleratorRuntime(chain, req.Accelerator) &&
		containsAcceleratorRuntime(largeChain, req.Accelerator) {
		tiers = models.FallbackCandidatesFrom(req.Accelerator, true, largeChain)
	}
	if len(tiers) == 0 {
		return []models.AcceleratorType{req.Accelerator}
	}
	return tiers
}

func (e *Engine) grabCandidateTiers(ctx context.Context, req models.GPUGrabRequest) []models.AcceleratorType {
	if !req.AutoFallback || req.StrictGPU {
		return []models.AcceleratorType{req.Accelerator}
	}
	var pol *models.RouterPolicy
	if e.rtr != nil {
		pol, _ = e.rtr.GetPolicy(ctx)
	}
	return resolveGrabCandidateTiersWithPolicy(req, pol)
}

func evaluateGrabAccountEligibilityAcrossTiers(
	acc *models.Account,
	tiers []models.AcceleratorType,
	allowedGroups map[string]bool,
	now time.Time,
) (ready bool, neverCool bool, soonestCool time.Duration) {
	return evaluateGrabAccountEligibilityAcrossTiersWithOccupancy(acc, tiers, allowedGroups, now, false)
}

func tiersContainHighTier(tiers []models.AcceleratorType) bool {
	for _, tier := range tiers {
		if isHighTierGPUAccelerator(tier) {
			return true
		}
	}
	return false
}

func evaluateGrabAccountEligibilityAcrossTiersWithOccupancy(
	acc *models.Account,
	tiers []models.AcceleratorType,
	allowedGroups map[string]bool,
	now time.Time,
	highTierOccupied bool,
) (ready bool, neverCool bool, soonestCool time.Duration) {
	if len(tiers) == 0 {
		return false, false, 0
	}
	// Evaluate each tier individually so high-tier occupancy only defers high-tier slots
	// (G4/H100/A100) while NEVER blocking legitimate L4/T4 fallback on the same account!
	for _, tier := range tiers {
		r, nc, cool := evaluateGrabAccountEligibilityWithOccupancy(acc, tier, allowedGroups, now, highTierOccupied)
		if r {
			ready = true
			if nc {
				neverCool = true
			}
			continue
		}
		if cool > 0 && (soonestCool == 0 || cool < soonestCool) {
			soonestCool = cool
		}
	}
	if ready {
		return true, neverCool, 0
	}
	return false, false, soonestCool
}

// collectConsumerPinnedAccountIDs returns Colab account IDs currently targeted by active
// non-SharedPool consumer tickets for `gpu`, provided at least one other enabled Colab account
// exists in the pool. SharedPool producer tickets yield these accounts so pinned Agents never
// starve behind `grab probe already in flight` collisions.
func (e *Engine) collectConsumerPinnedAccountIDs(
	ctx context.Context,
	q *gpuGrabQueue,
	gpu models.AcceleratorType,
	now time.Time,
) map[string]bool {
	if q == nil {
		return nil
	}
	var accs []*models.Account
	if e.pool != nil {
		accs, _ = e.pool.ListAccounts(ctx)
	} else if e.st != nil {
		accs, _ = e.st.ListAccounts(ctx)
	}
	if len(accs) < 2 {
		return nil
	}
	q.mu.Lock()
	selectors := collectConsumerPinnedSelectorsLocked(q, gpu, now)
	q.mu.Unlock()
	return matchConsumerPinnedAccounts(accs, selectors)
}

func collectConsumerPinnedSelectorsLocked(q *gpuGrabQueue, gpu models.AcceleratorType, now time.Time) []string {
	if q == nil {
		return nil
	}
	var selectors []string
	for _, id := range q.order {
		ent := q.tickets[id]
		if ent == nil || ent.req.SharedPool || !isGrabTicketActive(ent.ticket.Status) || !now.Before(ent.ticket.ExpiresAt) {
			continue
		}
		if ent.ticket.Accelerator != gpu {
			continue
		}
		if sel := strings.TrimSpace(ent.req.AccountSelector); sel != "" {
			selectors = append(selectors, sel)
		}
	}
	return selectors
}

func matchConsumerPinnedAccounts(accs []*models.Account, selectors []string) map[string]bool {
	if len(selectors) == 0 {
		return nil
	}
	pinned := make(map[string]bool)
	enabledColabCount := 0
	for _, acc := range accs {
		if acc == nil || !acc.Enabled || acc.ID == "" || acc.EffectiveProvider() != models.ProviderColab {
			continue
		}
		enabledColabCount++
		for _, sel := range selectors {
			if accountMatchesGrabSelector(acc, sel) {
				pinned[acc.ID] = true
				break
			}
		}
	}
	// Only yield pinned accounts when at least one other enabled Colab account exists for SharedPool.
	if len(pinned) == 0 || len(pinned) >= enabledColabCount {
		return nil
	}
	return pinned
}

type grabPoolAvailability struct {
	hasReady         bool
	hasIdleReady     bool
	inFlightEligible int
	earliestCooldown time.Duration
	highTierOccupied int
	hasDemoOrSSH     bool
}

// wakeInFlightWaiters immediately wakes QUEUED tickets that deferred while all eligible accounts
// were being probed in-flight: cross-GPU tickets always wake on any freed account (since cooldowns
// are per-GPU), and same-GPU tickets wake whenever ready uncooled accounts remain.
func (e *Engine) wakeInFlightWaiters(q *gpuGrabQueue, probedGPU models.AcceleratorType, sameGPUReady bool) {
	if q == nil {
		return
	}
	now := grabQueueNow()
	q.mu.Lock()
	woke := false
	for _, id := range q.order {
		ent := q.tickets[id]
		if ent == nil || ent.ticket == nil || ent.ticket.Status != models.GrabTicketQueued || !ent.waitingInFlight {
			continue
		}
		if ent.ticket.Accelerator != probedGPU || sameGPUReady {
			ent.waitingInFlight = false
			ent.ticket.NextProbeAt = &now
			woke = true
		}
	}
	q.mu.Unlock()
	if woke {
		q.nudge()
	}
}

// inspectGrabPoolAvailability checks whether any eligible matching account is currently free and
// out of cooldown (not in-flight), or returns the soonest remaining cooldown across the pool.
func (e *Engine) inspectGrabPoolAvailability(ctx context.Context, req models.GPUGrabRequest, now time.Time) (hasReady bool, earliestCooldown time.Duration) {
	e.grabMu.Lock()
	q := e.grabQueue
	e.grabMu.Unlock()
	d := e.inspectGrabPoolAvailabilityDetail(ctx, q, req, now)
	return d.hasReady, d.earliestCooldown
}

func (e *Engine) inspectGrabPoolAvailabilityDetail(ctx context.Context, q *gpuGrabQueue, req models.GPUGrabRequest, now time.Time) grabPoolAvailability {
	return e.inspectGrabPoolAvailabilityDetailWithOccupancy(ctx, q, req, now, e.activeHighTierGPUAccountIDs(ctx))
}

func (e *Engine) inspectGrabPoolAvailabilityDetailWithOccupancy(ctx context.Context, q *gpuGrabQueue, req models.GPUGrabRequest, now time.Time, highTierOccupied map[string]int) grabPoolAvailability {
	var out grabPoolAvailability
	if e.opts.DemoMode || req.Provider == models.ProviderSSH || req.AllowExternalFallback {
		out.hasDemoOrSSH = true
	}
	var accs []*models.Account
	if e.pool != nil {
		accs, _ = e.pool.ListAccounts(ctx)
	} else if e.st != nil {
		accs, _ = e.st.ListAccounts(ctx)
	}
	if len(accs) == 0 {
		return out
	}

	var yieldedPinned map[string]bool
	var hedged map[string]int
	if q != nil {
		q.mu.Lock()
		if req.SharedPool && strings.TrimSpace(req.AccountSelector) == "" {
			selectors := collectConsumerPinnedSelectorsLocked(q, req.Accelerator, now)
			yieldedPinned = matchConsumerPinnedAccounts(accs, selectors)
		}
		if len(q.hedgedInFlight) > 0 {
			hedged = make(map[string]int, len(q.hedgedInFlight))
			for k, v := range q.hedgedInFlight {
				hedged[k] = v
			}
		}
		q.mu.Unlock()
	}

	e.inFlightMu.Lock()
	inFlight := make(map[string]int, len(e.inFlightProv))
	for k, v := range e.inFlightProv {
		inFlight[k] = v
	}
	e.inFlightMu.Unlock()

	allowedGroups := make(map[string]bool, len(req.AllowedGroups))
	for _, g := range req.AllowedGroups {
		if t := strings.ToLower(strings.TrimSpace(g)); t != "" {
			allowedGroups[t] = true
		}
	}

	tiers := e.grabCandidateTiers(ctx, req)

	for _, acc := range accs {
		if acc == nil || !acc.Enabled {
			continue
		}
		if yieldedPinned[acc.ID] {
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
		if e.isDemoSession(acc, nil) || prov == models.ProviderSSH {
			out.hasDemoOrSSH = true
		}
		occupied := highTierOccupied[acc.ID] > 0
		idleReady, _, coolRem := evaluateGrabAccountEligibilityAcrossTiersWithOccupancy(acc, tiers, allowedGroups, now, occupied)
		rawReady := idleReady
		if !idleReady && occupied {
			rawReady, _, coolRem = evaluateGrabAccountEligibilityAcrossTiersWithOccupancy(acc, tiers, allowedGroups, now, false)
			if rawReady {
				out.highTierOccupied++
			}
		}
		if idleReady {
			if inFlight[acc.ID] > 0 || hedged[acc.ID] > 0 {
				out.inFlightEligible++
				continue
			}
			out.hasIdleReady = true
			out.hasReady = true
			continue
		}
		if rawReady {
			if inFlight[acc.ID] > 0 || hedged[acc.ID] > 0 {
				out.inFlightEligible++
				continue
			}
			out.hasReady = true
			continue
		}
		if coolRem > 0 && (out.earliestCooldown == 0 || coolRem < out.earliestCooldown) {
			out.earliestCooldown = coolRem
		}
	}
	return out
}

func truncateGrabReason(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen || maxLen <= 3 {
		return s
	}
	return s[:maxLen-3] + "..."
}

type scoredGrabCandidate struct {
	id          string
	proxyKey    string
	freeSlots   int
	activeVMs   int
	wasMaxConc  bool
	cu          float64
	neverCool   bool
	tierWeight  int
	preferred   bool
	browserConn bool
	publicAPI   bool
}

func isConcurrencyLimitGrabErr(err error) bool {
	if err == nil {
		return false
	}
	if be, ok := asBrowserBridgeError(err); ok {
		switch be.Code {
		case browserbridge.CodeTooManySessions, browserbridge.CodeAccountBusy:
			return true
		}
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "http 412") ||
		strings.Contains(lower, "error 412") ||
		strings.Contains(lower, "toomanyassignments") ||
		strings.Contains(lower, "max_concurrency")
}

// interleaveGrabCandidatesByProxy spreads candidates round-robin across distinct proxy / exit-IP
// buckets so each concurrent sliding-window wave probes multiple Google Colab regional GPU pools
// (e.g. US-West + US-East + EU + Asia) simultaneously instead of hammering one sold-out POP.
func interleaveGrabCandidatesByProxy(sorted []scoredGrabCandidate) []scoredGrabCandidate {
	if len(sorted) <= 2 {
		return sorted
	}
	buckets := make(map[string][]scoredGrabCandidate)
	bucketOrder := make([]string, 0, 8)
	for _, c := range sorted {
		if _, exists := buckets[c.proxyKey]; !exists {
			bucketOrder = append(bucketOrder, c.proxyKey)
		}
		buckets[c.proxyKey] = append(buckets[c.proxyKey], c)
	}
	if len(bucketOrder) <= 1 {
		return sorted
	}
	out := make([]scoredGrabCandidate, 0, len(sorted))
	for len(out) < len(sorted) {
		progressed := false
		for _, pk := range bucketOrder {
			list := buckets[pk]
			if len(list) == 0 {
				continue
			}
			out = append(out, list[0])
			buckets[pk] = list[1:]
			progressed = true
		}
		if !progressed {
			break
		}
	}
	return out
}

// planSlidingGrabSweep builds an ordered, proxy-interleaved list of ALL eligible uncooled Colab
// accounts for req plus the concurrency window cap (`windowCap`, `globalCap`). Callers stream
// through the list with zero head-of-line blocking (fast 503s immediately launch the next account).
func (e *Engine) planSlidingGrabSweep(ctx context.Context, q *gpuGrabQueue, req models.GPUGrabRequest, now time.Time, attempt int) (candIDs []string, windowCap int, globalCap int) {
	if sel := strings.TrimSpace(req.AccountSelector); sel != "" && !strings.EqualFold(sel, "all") {
		return nil, 0, 0
	}
	if req.Provider != "" && req.Provider != models.ProviderColab {
		return nil, 0, 0
	}
	if grabHedgeWidth <= 1 {
		return nil, 0, 0
	}
	var accs []*models.Account
	if e.pool != nil {
		accs, _ = e.pool.ListAccounts(ctx)
	} else if e.st != nil {
		accs, _ = e.st.ListAccounts(ctx)
	}
	if len(accs) < 2 {
		return nil, 0, 0
	}

	e.inFlightMu.Lock()
	inFlight := make(map[string]int, len(e.inFlightProv))
	totalInFlight := 0
	for k, v := range e.inFlightProv {
		inFlight[k] = v
		totalInFlight += v
	}
	e.inFlightMu.Unlock()

	throttled := e.isRateLimitThrottled(now)
	tiers := e.grabCandidateTiers(ctx, req)
	highTierOccupied := e.activeHighTierGPUAccountIDs(ctx)

	q.mu.Lock()
	activeGPUTiers := make(map[models.AcceleratorType]struct{}, 4)
	for _, id := range q.order {
		ent := q.tickets[id]
		if ent != nil && isGrabTicketActive(ent.ticket.Status) && now.Before(ent.ticket.ExpiresAt) {
			activeGPUTiers[ent.ticket.Accelerator] = struct{}{}
		}
	}
	tierDiv := len(activeGPUTiers)
	if tierDiv < 1 {
		tierDiv = 1
	}
	globalCap = grabGlobalProbeLimit
	if throttled && globalCap > 2 {
		globalCap = globalCap / 2
	}
	if globalCap < 1 {
		globalCap = 1
	}
	hedgedTotal := 0
	for _, v := range q.hedgedInFlight {
		hedgedTotal += v
	}
	inUse := totalInFlight
	if hedgedTotal > inUse {
		inUse = hedgedTotal
	}
	budget := globalCap - inUse
	if budget < 2 {
		q.mu.Unlock()
		return nil, 0, 0
	}
	// Divide global probe budget by distinct active GPU tiers (e.g. A100 + G4 = 2) rather than
	// raw ticket count (e.g. 15 A100 tickets), so the highest-priority ticket sweeps ALL ready
	// accounts at full width and hands any simultaneous bonus wins to waiting tickets in 0ms!
	perTierCap := globalCap / tierDiv
	if perTierCap < 2 {
		perTierCap = 2
	}
	windowCap = grabHedgeWidth
	if throttled && windowCap > 2 {
		windowCap = windowCap / 2
	}
	if windowCap > perTierCap {
		windowCap = perTierCap
	}
	if windowCap > budget {
		windowCap = budget
	}
	if windowCap < 2 {
		q.mu.Unlock()
		return nil, 0, 0
	}

	allowedGroups := make(map[string]bool, len(req.AllowedGroups))
	for _, g := range req.AllowedGroups {
		if t := strings.ToLower(strings.TrimSpace(g)); t != "" {
			allowedGroups[t] = true
		}
	}

	// Yield accounts explicitly pinned by active consumer Agent tickets when at least one other
	// enabled Colab account exists, so speculative SharedPool sweeps never starve pinned Agents
	// behind `grab probe already in flight` collisions (even across rotation/proxy interleaving).
	var yieldedPinned map[string]bool
	if req.SharedPool {
		selectors := collectConsumerPinnedSelectorsLocked(q, req.Accelerator, now)
		yieldedPinned = matchConsumerPinnedAccounts(accs, selectors)
	}

	idleCands := make([]scoredGrabCandidate, 0, len(accs))
	occupiedCands := make([]scoredGrabCandidate, 0, len(accs))
	for _, acc := range accs {
		if acc == nil || !acc.Enabled || acc.ID == "" {
			continue
		}
		if yieldedPinned[acc.ID] {
			continue
		}
		if acc.EffectiveProvider() != models.ProviderColab {
			continue
		}
		if e.isDemoSession(acc, nil) {
			continue
		}
		if inFlight[acc.ID] > 0 || q.hedgedInFlight[acc.ID] > 0 {
			continue
		}
		occupied := highTierOccupied[acc.ID] > 0
		idleReady, neverCool, _ := evaluateGrabAccountEligibilityAcrossTiersWithOccupancy(acc, tiers, allowedGroups, now, occupied)
		rawReady := idleReady
		if !idleReady && occupied {
			rawReady, neverCool, _ = evaluateGrabAccountEligibilityAcrossTiersWithOccupancy(acc, tiers, allowedGroups, now, false)
		}
		if !idleReady && !rawReady {
			continue
		}
		freeSlots := computeAccountFreeSlots(acc)
		if freeSlots <= 0 {
			freeSlots = 1
		}
		tierWeight := 1
		if acc.SubscriptionTier == models.TierAIUltra {
			tierWeight = 3
		} else if acc.SubscriptionTier == models.TierProPlus {
			tierWeight = 2
		}
		proxyKey := strings.TrimSpace(acc.ProxyID)
		if proxyKey == "" && acc.Proxy != nil {
			proxyKey = strings.TrimSpace(acc.Proxy.URL)
		}
		if proxyKey == "" {
			proxyKey = "direct"
		}
		prefMatch := strings.TrimSpace(req.PreferredAccount) != "" && accountMatchesGrabSelector(acc, req.PreferredAccount)
		wasMaxConc := acc.Health == models.HealthMaxConcurrency ||
			strings.Contains(strings.ToLower(acc.HealthReason), "412") ||
			strings.Contains(strings.ToLower(acc.HealthReason), "toomanyassignments")
		browserConn := false
		if e.opts.BrowserAllocator != nil && e.opts.BrowserAllocator.Connected(acc.ID) {
			for _, t := range tiers {
				if isBrowserBridgeTier(t) {
					browserConn = true
					break
				}
			}
		}
		cand := scoredGrabCandidate{
			id:          acc.ID,
			proxyKey:    proxyKey,
			freeSlots:   freeSlots,
			activeVMs:   acc.ActiveAssignments,
			wasMaxConc:  wasMaxConc,
			cu:          acc.SchedulableCU,
			neverCool:   neverCool,
			tierWeight:  tierWeight,
			preferred:   prefMatch,
			browserConn: browserConn,
			publicAPI:   acc.PublicAPISupported || effectiveQuotaProject(acc) != "",
		}
		if idleReady {
			idleCands = append(idleCands, cand)
		} else {
			occupiedCands = append(occupiedCands, cand)
		}
	}
	q.mu.Unlock()

	// Idle-first soft deprioritization: while ANY non-high-tier-occupied account is ready,
	// sweep ONLY those accounts so we never waste peak-hour probes on already-occupied accounts.
	// On real Colab endpoints under strict OAuth safety, NEVER fall back to occupied high-tier
	// accounts (Google caps flagship GPUs at 1/account at peak and repeated 412/503 probes risk
	// anti-abuse denylisting).
	cands := idleCands
	if len(cands) == 0 {
		if e.strictOAuthSafetyEnabled() && isHighTierGPUAccelerator(req.Accelerator) {
			return nil, 0, 0
		}
		cands = occupiedCands
	}
	if len(cands) < 2 {
		return nil, 0, 0
	}

	// Under strict OAuth safety on high-tier GPUs:
	//   - Browser-Bridge-connected accounts run in real signed-in browsers and remain prioritized.
	//   - Official VS Code v2 Public API accounts (`colaboratory.googleapis.com` + per-account
	//     `x-goog-user-project`) allow a gentle 2-way staggered sweep so a 10-account pool doesn't
	//     take 7.5 minutes per pass, while still capping concurrency strictly at <=2.
	//   - Deprecated pure-OAuth `/tun/m/assign` accounts stay strictly serialized (1 leg per turn)
	//     to prevent IP-correlated 503/denylist bursts.
	if e.strictOAuthSafetyEnabled() && isHighTierGPUAccelerator(req.Accelerator) {
		seenOAuthEgress := make(map[string]bool, len(cands))
		filtered := make([]scoredGrabCandidate, 0, len(cands))
		browserCount := 0
		publicAPICount := 0
		for _, c := range cands {
			if c.browserConn {
				browserCount++
				filtered = append(filtered, c)
				continue
			}
			if c.publicAPI {
				publicAPICount++
				filtered = append(filtered, c)
				continue
			}
			if seenOAuthEgress[c.proxyKey] {
				continue
			}
			seenOAuthEgress[c.proxyKey] = true
			filtered = append(filtered, c)
		}
		cands = filtered
		if browserCount == 0 {
			if publicAPICount >= 2 {
				if windowCap > 2 {
					windowCap = 2
				}
			} else if windowCap > 1 {
				// Serialize pure-OAuth `/tun/m/assign` high-tier sweeps (1 account per turn).
				return nil, 0, 0
			}
		}
		if len(cands) < 2 {
			return nil, 0, 0
		}
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].preferred != cands[j].preferred {
			return cands[i].preferred
		}
		if cands[i].wasMaxConc != cands[j].wasMaxConc {
			return !cands[i].wasMaxConc
		}
		idleI := cands[i].activeVMs == 0
		idleJ := cands[j].activeVMs == 0
		if idleI != idleJ {
			return idleI
		}
		if cands[i].browserConn != cands[j].browserConn {
			return cands[i].browserConn
		}
		if cands[i].publicAPI != cands[j].publicAPI {
			return cands[i].publicAPI
		}
		if cands[i].neverCool != cands[j].neverCool {
			return cands[i].neverCool
		}
		if cands[i].tierWeight != cands[j].tierWeight {
			return cands[i].tierWeight > cands[j].tierWeight
		}
		if cands[i].freeSlots != cands[j].freeSlots {
			return cands[i].freeSlots > cands[j].freeSlots
		}
		if cands[i].cu != cands[j].cu {
			return cands[i].cu > cands[j].cu
		}
		return cands[i].id < cands[j].id
	})

	// Spread probes across distinct proxy/regional POPs first, then rotate by attempt so every
	// idle account in the pool gets fair coverage across consecutive sweeps. Keep soft PreferredAccount
	// and live Browser-Bridge-connected idle accounts at the front (exempt from rotation, because the
	// real browser gRPC channel succeeds far more reliably than OAuth), and keep already-busy /
	// recently-412 accounts strictly behind 0-VM idle accounts!
	cands = interleaveGrabCandidatesByProxy(cands)
	offset := 0
	if attempt > 1 && len(cands) > 1 {
		offset = ((attempt - 1) * windowCap) % len(cands)
	}
	candIDs = make([]string, 0, len(cands))
	var prefIDs []string
	var browserIdleIDs []string
	var publicAPIIdleIDs []string
	var idleIDs []string
	var busyOr412IDs []string
	for i := 0; i < len(cands); i++ {
		c := cands[(offset+i)%len(cands)]
		switch {
		case c.preferred:
			prefIDs = append(prefIDs, c.id)
		case c.activeVMs > 0 || c.wasMaxConc:
			busyOr412IDs = append(busyOr412IDs, c.id)
		case c.browserConn:
			browserIdleIDs = append(browserIdleIDs, c.id)
		case c.publicAPI:
			publicAPIIdleIDs = append(publicAPIIdleIDs, c.id)
		default:
			idleIDs = append(idleIDs, c.id)
		}
	}
	candIDs = append(candIDs, prefIDs...)
	candIDs = append(candIDs, browserIdleIDs...)
	candIDs = append(candIDs, publicAPIIdleIDs...)
	candIDs = append(candIDs, idleIDs...)
	candIDs = append(candIDs, busyOr412IDs...)
	if windowCap > len(candIDs) {
		windowCap = len(candIDs)
	}
	return candIDs, windowCap, globalCap
}

// adoptOrDestroyBonusGrabSession rescues a simultaneous bonus GPU won by a sibling hedged leg:
// if another compatible grab ticket is waiting right now, place the GPU in warm pool and hand it
// off in 0ms; otherwise immediately destroy it so zero orphan VMs ever leak.
func (e *Engine) adoptOrDestroyBonusGrabSession(sess *models.RuntimeSession) {
	if sess == nil {
		return
	}
	acc := e.lookupAccountBestEffort(context.Background(), sess.AccountID)
	if e.hasCompatibleActiveGrabTicketForSessionWithOptions(sess, acc, true) {
		now := grabQueueNow()
		until := now.Add(2 * time.Minute)
		expectedLeaseID := sess.LeaseID
		e.warmPoolMu.Lock()
		warmed, err := e.mutateSessionState(context.Background(), sess, false, func(cur *models.RuntimeSession) bool {
			if cur.Status != models.SessionIdle || cur.LeaseID != expectedLeaseID {
				return false
			}
			cur.WarmPoolHeld = true
			cur.WarmPoolUntil = &until
			cur.LeaseID = ""
			cur.LeaseHolder = ""
			cur.LeaseTask = ""
			cur.LeaseAcquiredAt = nil
			cur.LeaseExpiresAt = nil
			cur.LeaseState = models.LeaseStateWarmAvailable
			cur.StatusMessage = fmt.Sprintf("Bonus hedged %s ready for 0ms queue handoff", cur.Accelerator)
			cur.UpdatedAt = now
			return true
		})
		e.warmPoolMu.Unlock()
		if err == nil && warmed != nil {
			if _, _, handed := e.handoffWarmSessionToGrabQueueInternal(context.Background(), warmed, true); handed {
				return
			}
			// If a compatible consumer ticket is currently mid-PROBING (not QUEUED yet), keep the
			// freshly won bonus GPU staged in the warm pool (bounded 2m TTL) and wake the queue so
			// it gets claimed in 0ms instead of being destroyed immediately!
			if e.hasCompatibleActiveGrabTicketForSessionWithOptions(warmed, acc, false) {
				e.publishEvent(models.WSEventSessionUpdated, warmed)
				e.notifyGrabQueueWarmPoolReady()
				return
			}
			// No active consumer ticket remains (e.g. cancelled in the meantime): destroy cleanly.
			e.destroyCanceledGrabSession(warmed, "")
			return
		}
	}
	e.destroyCanceledGrabSession(sess, sess.LeaseID)
}

// probeGrabWithHedging runs a zero-head-of-line-blocking sliding-window concurrent sweep across
// ALL eligible uncooled Colab accounts (proxy-interleaved to hit multiple Google regions at once).
// Whenever any leg returns a fast stockout (e.g. 300ms HTTP 503), its concurrency slot immediately
// launches the next unprobed account instead of stalling behind slow hanging connections!
// The first winning account returns in 0ms while sibling legs are cancelled (with any simultaneous
// bonus wins handed off in 0ms to other queued tickets or cleanly destroyed).
func (e *Engine) probeGrabWithHedging(
	ctx context.Context,
	q *gpuGrabQueue,
	req models.GPUGrabRequest,
	allocReq models.SessionAllocRequest,
	attempt int,
	now time.Time,
) (*models.RuntimeSession, error) {
	// 1. Always check 0ms Warm Pool claim first before dispatching any Google API probes.
	sessName := strings.TrimSpace(allocReq.Name)
	if sessName != "" {
		sessName = sanitizeFileComponent(sessName, "")
	}
	if sessName == "" {
		sessName = "ch-grab"
	}
	for _, warmTier := range e.grabCandidateTiers(ctx, req) {
		if claimed, ok, claimErr := e.tryClaimWarmPoolSession(ctx, allocReq, warmTier, sessName); claimErr == nil && ok && claimed != nil {
			return claimed, nil
		}
	}

	// 2. Plan a proxy-interleaved sliding-window sweep across eligible uncooled Colab accounts.
	// If fewer than 2 ready (or pinned/demo/SSH), fall straight back to single-leg CreateSession.
	candIDs, windowCap, globalCap := e.planSlidingGrabSweep(ctx, q, req, now, attempt)
	if len(candIDs) < 2 || windowCap < 2 {
		return e.CreateSession(ctx, allocReq)
	}

	raceCtx, raceCancel := context.WithCancel(ctx)
	type hedgeRes struct {
		sess *models.RuntimeSession
		err  error
	}
	resCh := make(chan hedgeRes, len(candIDs))
	var wg sync.WaitGroup
	stagger := grabHedgeStagger
	if stagger < 0 {
		stagger = 0
	}
	if e.strictOAuthSafetyEnabled() && isHighTierGPUAccelerator(req.Accelerator) &&
		!strings.Contains(e.opts.PublicAPIBaseURL, "127.0.0.1") && !strings.Contains(e.opts.PublicAPIBaseURL, "localhost") &&
		stagger < 4*time.Second {
		stagger = 4 * time.Second
	}

	nextIdx := 0
	inFlight := 0

	tryLaunchNext := func(delay time.Duration) bool {
		if raceCtx.Err() != nil {
			return false
		}
		for nextIdx < len(candIDs) {
			accID := candIDs[nextIdx]
			nextIdx++

			q.mu.Lock()
			if q.hedgedInFlight[accID] > 0 {
				q.mu.Unlock()
				continue
			}
			hedgedTotal := 0
			for _, v := range q.hedgedInFlight {
				hedgedTotal += v
			}
			if hedgedTotal >= globalCap {
				q.mu.Unlock()
				// Put accID back so it can be retried once a slot frees.
				nextIdx--
				return false
			}
			q.hedgedInFlight[accID]++
			q.mu.Unlock()

			wg.Add(1)
			inFlight++

			legReq := allocReq
			legReq.AccountSelector = "id:" + accID
			if legReq.MaxSlowAttempts < 1 {
				legReq.MaxSlowAttempts = 1
			}
			// Deep-copy mutable exclusion slices so concurrent hedged legs never race on shared backing arrays.
			legReq.ExcludedAccountIDs = append([]string(nil), allocReq.ExcludedAccountIDs...)
			legReq.ExcludedAccountTiers = append([]string(nil), allocReq.ExcludedAccountTiers...)
			legReq.HighTierOccupiedAccountIDs = append([]string(nil), allocReq.HighTierOccupiedAccountIDs...)
			legReq.AllowedGroups = append([]string(nil), allocReq.AllowedGroups...)
			legReq.GPUIndices = append([]int(nil), allocReq.GPUIndices...)

			go func(id string, r models.SessionAllocRequest, d time.Duration) {
				defer wg.Done()
				var relOnce sync.Once
				releaseSlot := func() {
					relOnce.Do(func() {
						q.mu.Lock()
						if q.hedgedInFlight[id] <= 1 {
							delete(q.hedgedInFlight, id)
						} else {
							q.hedgedInFlight[id]--
						}
						q.mu.Unlock()
						// Immediately wake cross-GPU tickets (e.g. G4/H100) waiting for this account!
						e.wakeInFlightWaiters(q, req.Accelerator, false)
					})
				}
				defer releaseSlot()

				if d > 0 {
					t := time.NewTimer(d)
					select {
					case <-raceCtx.Done():
						t.Stop()
						releaseSlot()
						resCh <- hedgeRes{err: raceCtx.Err()}
						return
					case <-t.C:
					}
				}
				if raceCtx.Err() != nil {
					releaseSlot()
					resCh <- hedgeRes{err: raceCtx.Err()}
					return
				}
				s, err := e.CreateSession(raceCtx, r)
				// Release global hedge slot BEFORE delivering resCh so dispatcher can immediately
				// reuse the freed slot to launch the next eligible account with 0ms delay.
				releaseSlot()
				resCh <- hedgeRes{sess: s, err: err}
			}(accID, legReq, delay)
			return true
		}
		return false
	}

	// Seed the initial sliding window (gently staggered to avoid burst spikes).
	for inFlight < windowCap {
		if !tryLaunchNext(time.Duration(inFlight) * stagger) {
			break
		}
	}
	if inFlight == 0 {
		raceCancel()
		return e.CreateSession(ctx, allocReq)
	}

	var winner *models.RuntimeSession
	var transientErr error
	var fallbackErr error
	for inFlight > 0 {
		res := <-resCh
		inFlight--
		if res.err == nil && res.sess != nil {
			winner = res.sess
			raceCancel()
			break
		}
		if res.err != nil && !errors.Is(res.err, context.Canceled) {
			if !isPermanentGrabError(res.err) {
				// Prefer genuine capacity/503 errors over full-account HTTP 412 noise so a 412 sibling leg
				// never masks a 503 error or disrupts A100 dual-pool alternation.
				if transientErr == nil || !isConcurrencyLimitGrabErr(res.err) || isConcurrencyLimitGrabErr(transientErr) {
					transientErr = res.err
				}
			} else if fallbackErr == nil {
				fallbackErr = res.err
			}
		}
		// Immediately slide window forward into the next unprobed account (zero head-of-line blocking!).
		if raceCtx.Err() == nil && inFlight < windowCap {
			tryLaunchNext(0)
		}
	}

	if winner != nil {
		// Reap remaining sibling legs asynchronously so the winner returns in 0ms while
		// rescuing any bonus simultaneous win for another queued ticket (or destroying cleanly).
		remaining := inFlight
		go func() {
			defer raceCancel()
			for i := 0; i < remaining; i++ {
				res := <-resCh
				if res.err == nil && res.sess != nil {
					e.adoptOrDestroyBonusGrabSession(res.sess)
				}
			}
			wg.Wait()
			e.wakeInFlightWaiters(q, req.Accelerator, true)
		}()
		return winner, nil
	}

	raceCancel()
	wg.Wait()
	if transientErr != nil {
		return nil, transientErr
	}
	if fallbackErr != nil {
		return nil, fallbackErr
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, errors.New("no eligible pooled account available for requested accelerator")
}
