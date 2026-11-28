package sshtunnel

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// HostConnKey uniquely identifies a reusable SSH host transport endpoint.
type HostConnKey struct {
	AccountID string
	Host      string
	Port      int
	User      string
}

type managedHostEntry struct {
	key         HostConnKey
	client      *Client
	refs        int
	lastUsed    time.Time
	probeMu     sync.Mutex
	probeInFly  chan struct{}
	lastProbe   *NodeProbeInfo
	lastProbeAt time.Time
}

// HostConnManager pools one persistent *Client per SSH host across concurrent sessions,
// periodic telemetry, and pool operations — dramatically cutting SSH handshakes and providing
// single-flight telemetry probe deduplication.
type HostConnManager struct {
	mu      sync.Mutex
	entries map[HostConnKey]*managedHostEntry
}

// NewHostConnManager constructs an empty HostConnManager.
func NewHostConnManager() *HostConnManager {
	return &HostConnManager{
		entries: make(map[HostConnKey]*managedHostEntry),
	}
}

func makeHostConnKey(accountID string, cfg Config) HostConnKey {
	port := cfg.Port
	if port <= 0 {
		port = defaultSSHPort
	}
	user := strings.TrimSpace(cfg.User)
	if user == "" {
		user = defaultSSHUser
	}
	return HostConnKey{
		AccountID: strings.TrimSpace(accountID),
		Host:      strings.ToLower(strings.TrimSpace(cfg.Host)),
		Port:      port,
		User:      user,
	}
}

// Acquire returns a connected shared *Client for the target host alongside a release callback.
func (m *HostConnManager) Acquire(ctx context.Context, accountID string, cfg Config) (*Client, func(), error) {
	if m == nil {
		c, err := Dial(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		return c, func() { _ = c.Close() }, nil
	}
	key := makeHostConnKey(accountID, cfg)

	m.mu.Lock()
	if ent, ok := m.entries[key]; ok && ent != nil && ent.client != nil {
		ent.refs++
		ent.lastUsed = time.Now()
		client := ent.client
		m.mu.Unlock()
		if err := client.Connect(ctx); err == nil {
			return client, m.releaseFunc(key, ent), nil
		}
		m.releaseFunc(key, ent)()
	} else {
		m.mu.Unlock()
	}

	c, err := Dial(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}

	m.mu.Lock()
	if existing, ok := m.entries[key]; ok && existing != nil && existing.client != nil && existing.client.IsConnected() {
		existing.refs++
		existing.lastUsed = time.Now()
		win := existing.client
		m.mu.Unlock()
		_ = c.Close()
		return win, m.releaseFunc(key, existing), nil
	}
	ent := &managedHostEntry{
		key:      key,
		client:   c,
		refs:     1,
		lastUsed: time.Now(),
	}
	m.entries[key] = ent
	m.mu.Unlock()
	return c, m.releaseFunc(key, ent), nil
}

func (m *HostConnManager) releaseFunc(key HostConnKey, ent *managedHostEntry) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if cur, ok := m.entries[key]; ok && cur == ent {
				if cur.refs > 0 {
					cur.refs--
				}
				cur.lastUsed = time.Now()
			}
			m.mu.Unlock()
		})
	}
}

// ProbeTelemetryCached deduplicates concurrent telemetry probes to the same host and serves
// cached telemetry within ttl, preventing overlapping 20s probes from piling up on slow hosts.
func (m *HostConnManager) ProbeTelemetryCached(
	ctx context.Context,
	accountID string,
	client *Client,
	ttl time.Duration,
) (*NodeProbeInfo, error) {
	if m == nil || client == nil {
		return ProbeNodeTelemetry(ctx, client)
	}
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	key := HostConnKey{
		AccountID: strings.TrimSpace(accountID),
		Host:      strings.ToLower(strings.TrimSpace(client.cfg.Host)),
		Port:      client.cfg.Port,
		User:      strings.TrimSpace(client.cfg.User),
	}

	m.mu.Lock()
	ent, ok := m.entries[key]
	if !ok {
		ent = &managedHostEntry{key: key, client: client, lastUsed: time.Now()}
		m.entries[key] = ent
	}
	m.mu.Unlock()

	ent.probeMu.Lock()
	if ent.lastProbe != nil && time.Since(ent.lastProbeAt) < ttl {
		cached := *ent.lastProbe
		ent.probeMu.Unlock()
		return &cached, nil
	}
	if ent.probeInFly != nil {
		waitCh := ent.probeInFly
		ent.probeMu.Unlock()
		select {
		case <-waitCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		ent.probeMu.Lock()
		defer ent.probeMu.Unlock()
		if ent.lastProbe != nil {
			cached := *ent.lastProbe
			return &cached, nil
		}
		return nil, fmt.Errorf("sshtunnel: coalesced telemetry probe returned no data")
	}
	doneCh := make(chan struct{})
	ent.probeInFly = doneCh
	ent.probeMu.Unlock()

	info, err := ProbeNodeTelemetry(ctx, client)

	ent.probeMu.Lock()
	if err == nil && info != nil {
		cp := *info
		ent.lastProbe = &cp
		ent.lastProbeAt = time.Now()
	}
	ent.probeInFly = nil
	close(doneCh)
	ent.probeMu.Unlock()
	return info, err
}

// CloseAccount closes and removes all pooled connections for accountID (e.g. on credential rotation or delete).
func (m *HostConnManager) CloseAccount(accountID string) {
	if m == nil {
		return
	}
	id := strings.TrimSpace(accountID)
	m.mu.Lock()
	var toClose []*Client
	for k, ent := range m.entries {
		if k.AccountID == id {
			if ent != nil && ent.client != nil {
				toClose = append(toClose, ent.client)
			}
			delete(m.entries, k)
		}
	}
	m.mu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}

// CloseAll closes every pooled SSH connection cleanly on daemon shutdown.
func (m *HostConnManager) CloseAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	toClose := make([]*Client, 0, len(m.entries))
	for k, ent := range m.entries {
		if ent != nil && ent.client != nil {
			toClose = append(toClose, ent.client)
		}
		delete(m.entries, k)
	}
	m.mu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}
