package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/pool"
	"github.com/colabhive/colabhive/internal/runtime"
	"github.com/colabhive/colabhive/internal/server"
	"github.com/colabhive/colabhive/internal/store"
	"github.com/colabhive/colabhive/internal/vault"
)

// isolateMCPDiscovery points daemon discovery at a private daemon.json and disables the implicit
// `127.0.0.1:7860` fallback so tests never touch a real ColabHive Desktop on this machine.
func isolateMCPDiscovery(t *testing.T, dir string) string {
	t.Helper()
	daemonPath := filepath.Join(dir, "daemon.json")
	t.Setenv("COLABHIVE_DAEMON_INFO_PATH", daemonPath)
	t.Setenv("COLABHIVE_FALLBACK_DAEMON_URL", "")
	t.Setenv("COLABHIVE_URL", "")
	t.Setenv("COLABHIVE_DB_PATH", "")
	t.Setenv("COLABHIVE_DEMO", "")
	t.Setenv("COLABHIVE_MCP_DAEMON_WAIT_SEC", "")
	return daemonPath
}

func withMCPLiveDaemonWait(t *testing.T, d time.Duration) {
	t.Helper()
	prev := mcpLiveDaemonWaitOverride
	mcpLiveDaemonWaitOverride = d
	t.Cleanup(func() { mcpLiveDaemonWaitOverride = prev })
}

// newFakeDaemon serves a healthy /api/v1/health and a JSON-RPC /mcp endpoint that tags responses.
func newFakeDaemon(t *testing.T, tag string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"healthy":true,"status":"ok","version":"test"}`))
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(raw, &req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"bridged_to":"` + tag + `"}}`))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func TestMCPRefusesEmbeddedFallbackWhileLiveControlPlaneHoldsVaultLock(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	daemonPath := isolateMCPDiscovery(t, tmpDir)
	dbPath := filepath.Join(tmpDir, "colabhive_prod.db")

	// A live control plane owns the vault (lock held by this process) but its HTTP endpoint is down.
	lock, err := vault.AcquireVaultLockForDB(dbPath)
	if err != nil || lock == nil {
		t.Fatalf("AcquireVaultLockForDB: lock=%v err=%v", lock, err)
	}
	defer lock.Release()
	if err := server.WriteDaemonInfoTo(daemonPath, server.DaemonInfo{URL: "http://127.0.0.1:1", DBPath: dbPath}); err != nil {
		t.Fatal(err)
	}
	withMCPLiveDaemonWait(t, 700*time.Millisecond)

	var out, errOut bytes.Buffer
	start := time.Now()
	code := runMain(ctx, "colabhive", []string{"mcp"},
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"), &out, &errOut)
	elapsed := time.Since(start)
	if code == 0 || out.Len() != 0 {
		t.Fatalf("expected fail-closed exit with empty stdout, got code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "refusing embedded fallback") {
		t.Fatalf("expected explicit split-brain refusal, got stderr=%q", errOut.String())
	}
	if elapsed < 600*time.Millisecond {
		t.Fatalf("expected bounded rediscovery retries before failing closed, returned after %s", elapsed)
	}
	// The production vault must not have been opened/created by a second engine.
	for _, p := range []string{dbPath, filepath.Join(tmpDir, ".master.key")} {
		if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
			t.Fatalf("fail-closed MCP must not touch %s (stat err=%v)", p, statErr)
		}
	}

	// Explicit `--embedded --db <live vault>` is refused immediately (no waiting, no DB open).
	out.Reset()
	errOut.Reset()
	start = time.Now()
	code = runMain(ctx, "colabhive", []string{"mcp", "--embedded", "--db", dbPath},
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"), &out, &errOut)
	if code == 0 || !strings.Contains(errOut.String(), "refusing embedded fallback") {
		t.Fatalf("expected explicit --embedded on live vault to fail closed, got code=%d err=%q", code, errOut.String())
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("explicit --embedded refusal should be immediate, took %s", time.Since(start))
	}
	if _, statErr := os.Stat(dbPath); !os.IsNotExist(statErr) {
		t.Fatalf("explicit --embedded refusal must not create %s", dbPath)
	}
}

func TestMCPRefusesEmbeddedFallbackWhenDaemonJSONRecordsLivePID(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	daemonPath := isolateMCPDiscovery(t, tmpDir)
	dbPath := filepath.Join(tmpDir, "colabhive.db")

	// No lock file (e.g. an older daemon binary), but daemon.json records a live foreign PID for this vault.
	livePID := os.Getppid()
	if !vault.IsProcessAlive(livePID) {
		t.Skipf("parent process %d not observable on this platform", livePID)
	}
	if err := server.WriteDaemonInfoTo(daemonPath, server.DaemonInfo{
		URL:       "http://127.0.0.1:1",
		PID:       livePID,
		DBPath:    dbPath,
		StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	withMCPLiveDaemonWait(t, 300*time.Millisecond)

	var out, errOut bytes.Buffer
	code := runMain(ctx, "colabhive", []string{"mcp"},
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"), &out, &errOut)
	if code == 0 || !strings.Contains(errOut.String(), "daemon.json") {
		t.Fatalf("expected fail-closed refusal citing daemon.json live PID, got code=%d err=%q", code, errOut.String())
	}
	if _, statErr := os.Stat(dbPath); !os.IsNotExist(statErr) {
		t.Fatalf("fail-closed MCP must not create %s", dbPath)
	}
}

func TestMCPRetriesDiscoveryThenBridgesToRestartedDaemon(t *testing.T) {
	ctx := context.Background()

	t.Run("daemon.json updated after restart", func(t *testing.T) {
		tmpDir := t.TempDir()
		daemonPath := isolateMCPDiscovery(t, tmpDir)
		dbPath := filepath.Join(tmpDir, "colabhive_prod.db")
		lock, err := vault.AcquireVaultLockForDB(dbPath)
		if err != nil || lock == nil {
			t.Fatalf("AcquireVaultLockForDB: %v", err)
		}
		defer lock.Release()
		if err := server.WriteDaemonInfoTo(daemonPath, server.DaemonInfo{URL: "http://127.0.0.1:1", DBPath: dbPath}); err != nil {
			t.Fatal(err)
		}
		withMCPLiveDaemonWait(t, 8*time.Second)

		fake := newFakeDaemon(t, "restarted-desktop")
		go func() {
			time.Sleep(500 * time.Millisecond)
			_ = server.WriteDaemonInfoTo(daemonPath, server.DaemonInfo{URL: fake.URL, DBPath: dbPath})
		}()

		var out, errOut bytes.Buffer
		code := runMain(ctx, "colabhive", []string{"mcp"},
			strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"ping"}`+"\n"), &out, &errOut)
		if code != 0 || !strings.Contains(out.String(), "restarted-desktop") {
			t.Fatalf("expected retry-then-bridge to restarted daemon, got code=%d out=%q err=%q", code, out.String(), errOut.String())
		}
		if _, statErr := os.Stat(dbPath); !os.IsNotExist(statErr) {
			t.Fatalf("bridged MCP must not open the vault locally (%s exists)", dbPath)
		}
	})

	t.Run("base_url advertised in vault lock", func(t *testing.T) {
		tmpDir := t.TempDir()
		daemonPath := isolateMCPDiscovery(t, tmpDir)
		dbPath := filepath.Join(tmpDir, "colabhive_prod.db")
		lock, err := vault.AcquireVaultLockForDB(dbPath)
		if err != nil || lock == nil {
			t.Fatalf("AcquireVaultLockForDB: %v", err)
		}
		defer lock.Release()
		// daemon.json stays stale (dead URL) — discovery must use the lock's advertised base_url.
		if err := server.WriteDaemonInfoTo(daemonPath, server.DaemonInfo{URL: "http://127.0.0.1:1", DBPath: dbPath}); err != nil {
			t.Fatal(err)
		}
		withMCPLiveDaemonWait(t, 8*time.Second)

		fake := newFakeDaemon(t, "lock-advertised")
		go func() {
			time.Sleep(400 * time.Millisecond)
			_ = lock.SetBaseURL(fake.URL)
		}()

		var out, errOut bytes.Buffer
		code := runMain(ctx, "colabhive", []string{"mcp"},
			strings.NewReader(`{"jsonrpc":"2.0","id":8,"method":"ping"}`+"\n"), &out, &errOut)
		if code != 0 || !strings.Contains(out.String(), "lock-advertised") {
			t.Fatalf("expected bridge via lock base_url, got code=%d out=%q err=%q", code, out.String(), errOut.String())
		}
	})
}

func TestMCPOfflineEmbeddedFallbackIsSafeAndLockFree(t *testing.T) {
	// Embedded engine options: no background loops, no DataDir (no grab_queue.json resume, no lock).
	opts := embeddedMCPRuntimeOptions("https://tunnel.example")
	if !opts.DisableBackgroundLoops || opts.DataDir != "" {
		t.Fatalf("embedded MCP runtime must disable background loops and use empty DataDir, got %+v", opts)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tmpDir := t.TempDir()
	daemonPath := isolateMCPDiscovery(t, tmpDir)
	dbPath := filepath.Join(tmpDir, "colabhive_prod.db")

	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SaveAccount(ctx, &models.Account{
		ID:               "acc_offline",
		Email:            "offline@colabhive.dev",
		SubscriptionTier: models.TierAIUltra,
		Health:           models.HealthHealthy,
		Enabled:          true,
		PaidCUBalance:    424.0,
		SchedulableCU:    424.0,
	})
	_ = st.Close()

	// Stale artifacts from a crashed control plane: dead-PID lock + dead-PID daemon.json.
	staleLock, _ := json.Marshal(vault.VaultLockInfo{PID: 99999999, DBPath: dbPath, StartedAt: time.Now().UTC().Add(-time.Hour)})
	if err := os.WriteFile(vault.VaultLockPath(tmpDir), staleLock, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := server.WriteDaemonInfoTo(daemonPath, server.DaemonInfo{
		URL:       "http://127.0.0.1:1",
		PID:       99999999,
		DBPath:    dbPath,
		StartedAt: time.Now().UTC().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	withMCPLiveDaemonWait(t, 10*time.Second) // must NOT be consumed: offline mode is immediate

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var errOut lockedBuffer
	done := make(chan int, 1)
	start := time.Now()
	go func() {
		done <- runMain(ctx, "colabhive", []string{"mcp"}, inR, outW, &errOut)
		_ = outW.Close()
	}()

	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"pool_quota_summary","arguments":{}}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	lineCh := make(chan string, 1)
	go func() {
		buf := make([]byte, 0, 64<<10)
		tmp := make([]byte, 4096)
		for {
			n, rErr := outR.Read(tmp)
			buf = append(buf, tmp[:n]...)
			if idx := bytes.IndexByte(buf, '\n'); idx >= 0 {
				lineCh <- string(buf[:idx])
				_, _ = io.Copy(io.Discard, outR)
				return
			}
			if rErr != nil {
				lineCh <- string(buf)
				return
			}
		}
	}()
	var line string
	select {
	case line = <-lineCh:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for embedded MCP response; stderr=%s", errOut.String())
	}
	if !strings.Contains(line, "424") {
		t.Fatalf("expected offline embedded fallback to serve the vault (424 CU), got %q stderr=%s", line, errOut.String())
	}
	if time.Since(start) > 8*time.Second {
		t.Fatalf("offline embedded fallback must not wait for a dead daemon (took %s)", time.Since(start))
	}

	// While the embedded MCP engine is running, it must NOT hold `.colabhive.lock`:
	// ColabHive Desktop / `colabhive serve` can still start and become the single writer.
	lock, lockErr := vault.AcquireVaultLockForDB(dbPath)
	if lockErr != nil || lock == nil {
		t.Fatalf("embedded MCP must not hold the vault lock, AcquireVaultLockForDB err=%v", lockErr)
	}
	_ = lock.Release()

	_ = inW.Close()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("expected clean embedded MCP exit, got %d stderr=%s", code, errOut.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("embedded MCP did not exit after stdin EOF")
	}
}

func TestServeRefusesToStartWhileVaultLockHeld(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	isolateMCPDiscovery(t, tmpDir)
	t.Setenv("COLABHIVE_ADMIN_TOKEN", "")
	t.Setenv("COLABHIVE_MASTER_KEY", "")
	dbPath := filepath.Join(tmpDir, "colabhive.db")

	lock, err := vault.AcquireVaultLockForDB(dbPath)
	if err != nil || lock == nil {
		t.Fatalf("AcquireVaultLockForDB: %v", err)
	}
	var errOut bytes.Buffer
	code := runServe(ctx, []string{"--host", "127.0.0.1", "--port", "0", "--db", dbPath}, &errOut)
	if code == 0 || !strings.Contains(errOut.String(), "Refusing to start") {
		t.Fatalf("expected serve to refuse a held vault lock, got code=%d stderr=%q", code, errOut.String())
	}
	_ = lock.Release()

	// Once released, serve acquires the lock, advertises its URL in it, and releases it on shutdown.
	serveCtx, cancelServe := context.WithCancel(ctx)
	var banner lockedBuffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- runServe(serveCtx, []string{"--host", "127.0.0.1", "--port", "0", "--db", dbPath, "--keepalive-sec", "60"}, &banner)
	}()
	deadline := time.Now().Add(10 * time.Second)
	var advertised atomic.Value
	for time.Now().Before(deadline) {
		if info, alive := vault.InspectVaultLockInfo(tmpDir); alive && info != nil && info.BaseURL != "" {
			advertised.Store(info.BaseURL)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancelServe()
	if exit := <-doneCh; exit != 0 {
		t.Fatalf("expected clean serve exit, got %d: %s", exit, banner.String())
	}
	if v, _ := advertised.Load().(string); !strings.HasPrefix(v, "http://127.0.0.1:") {
		t.Fatalf("expected serve to advertise its loopback URL in the vault lock, got %q (banner=%s)", v, banner.String())
	}
	if _, alive := vault.InspectVaultLock(tmpDir); alive {
		t.Fatalf("expected serve to release the vault lock on shutdown")
	}
}

// TestRealRuntimeWiresAccountMaintenanceFenceIntoPoolWipe guards against signature drift silently
// disabling the M-P0-08 maintenance fence: the real *runtime.Engine and *pool.Service must satisfy the
// narrow interfaces used for wiring, and a real wipe must run through the engine's drainer + fence.
func TestRealRuntimeWiresAccountMaintenanceFenceIntoPoolWipe(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	poolSvc := pool.NewConcreteService(st, nil, pool.Config{MasterSecret: "wave3b-wiring-test"})
	eng := runtime.NewConcreteEngine(st, poolSvc, nil, nil, runtime.Options{DemoMode: true, DisableBackgroundLoops: true})
	defer eng.Close()

	if _, ok := any(eng).(interface{ BeginAccountMaintenance(string) func() }); !ok {
		t.Fatalf("*runtime.Engine no longer exposes BeginAccountMaintenance(string) func(); maintenance fence wiring would be skipped")
	}
	if _, ok := any(poolSvc).(interface {
		SetAccountMaintenanceGuard(func(accountID string) func())
	}); !ok {
		t.Fatalf("*pool.Service must expose SetAccountMaintenanceGuard")
	}
	wirePoolSessionDrainer(poolSvc, eng)

	if err := st.SaveAccount(ctx, &models.Account{ID: "acc_wire_colab", Email: "wire@example.com", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	res, err := poolSvc.WipeAccountWorkspace(ctx, "acc_wire_colab")
	if err != nil || res == nil || !res.Success {
		t.Fatalf("expected real-engine Colab wipe to succeed through drainer + fence, got res=%+v err=%v", res, err)
	}
}
