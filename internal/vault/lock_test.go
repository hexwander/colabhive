package vault

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"
)

const vaultLockHelperEnv = "COLABHIVE_VAULT_LOCK_HELPER_DIR"

// TestVaultLockHelperProcess is not a real test: it is re-executed as a child process by
// TestVaultLockCrossProcessRefusalAndCrashReclaim to hold the vault lock from another PID.
func TestVaultLockHelperProcess(t *testing.T) {
	dir := os.Getenv(vaultLockHelperEnv)
	if dir == "" {
		t.Skip("helper process only")
	}
	l, err := AcquireVaultLock(dir)
	if err != nil {
		_, _ = os.Stdout.WriteString("ERR " + err.Error() + "\n")
		os.Exit(3)
	}
	_ = l.SetBaseURL("http://127.0.0.1:65530")
	_, _ = os.Stdout.WriteString("LOCKED\n")
	// Block until the parent kills us (simulated crash) or closes stdin.
	_, _ = io.Copy(io.Discard, os.Stdin)
	_ = l.Release()
	os.Exit(0)
}

func TestVaultLockAcquireInspectReleaseAndSameProcessExclusivity(t *testing.T) {
	dir := t.TempDir()
	lockPath := VaultLockPath(dir)

	if pid, alive := InspectVaultLock(dir); alive || pid != 0 {
		t.Fatalf("expected no holder on empty dir, got pid=%d alive=%v", pid, alive)
	}

	l, err := AcquireVaultLock(dir)
	if err != nil {
		t.Fatalf("AcquireVaultLock: %v", err)
	}
	if l.Path() != lockPath {
		t.Fatalf("unexpected lock path %q (want %q)", l.Path(), lockPath)
	}
	if info := l.Info(); info.PID != os.Getpid() || info.Version != vaultLockFormatVersion || info.Generation == "" {
		t.Fatalf("unexpected lock payload: %+v", info)
	}

	pid, alive := InspectVaultLock(dir)
	if !alive || pid != os.Getpid() {
		t.Fatalf("expected live holder pid=%d, got pid=%d alive=%v", os.Getpid(), pid, alive)
	}

	// A second acquisition (even from the same process) MUST be refused while the lock is held,
	// and MUST NOT remove or rewrite the active lock file.
	before, _ := os.ReadFile(lockPath)
	if _, err2 := AcquireVaultLock(dir); err2 == nil || !errors.Is(err2, ErrVaultLocked) {
		t.Fatalf("expected ErrVaultLocked on double acquire, got %v", err2)
	}
	after, _ := os.ReadFile(lockPath)
	if string(before) != string(after) {
		t.Fatalf("refused acquire mutated the active lock file:\nbefore=%s\nafter=%s", before, after)
	}

	if err := l.SetBaseURL("http://127.0.0.1:7861/"); err != nil {
		t.Fatalf("SetBaseURL: %v", err)
	}
	info, alive := InspectVaultLockInfo(dir)
	if !alive || info == nil || info.BaseURL != "http://127.0.0.1:7861" {
		t.Fatalf("expected base_url recorded in live lock, got info=%+v alive=%v", info, alive)
	}

	if err := l.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("second Release must be a no-op, got %v", err)
	}
	if _, statErr := os.Stat(lockPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected Release to remove lock file, stat err=%v", statErr)
	}
	if _, alive := InspectVaultLock(dir); alive {
		t.Fatalf("expected no live holder after release")
	}

	// Re-acquire after release works.
	l2, err := AcquireVaultLock(dir)
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	_ = l2.Release()
}

func TestVaultLockForDBSkipsMemoryAndUsesDBDirectory(t *testing.T) {
	for _, db := range []string{"", ":memory:", "file:memdb1?mode=memory&cache=shared"} {
		l, err := AcquireVaultLockForDB(db)
		if err != nil || l != nil {
			t.Fatalf("expected (nil, nil) for %q, got lock=%v err=%v", db, l, err)
		}
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "colabhive_prod.db")
	l, err := AcquireVaultLockForDB(dbPath)
	if err != nil || l == nil {
		t.Fatalf("AcquireVaultLockForDB: lock=%v err=%v", l, err)
	}
	defer l.Release()
	if !strings.EqualFold(filepath.Dir(l.Path()), dir) {
		t.Fatalf("expected lock inside DB directory %s, got %s", dir, l.Path())
	}
	if got := l.Info().DBPath; got != dbPath {
		t.Fatalf("expected db_path=%s in payload, got %s", dbPath, got)
	}
}

func TestVaultLockLegacyAndStaleLockHandling(t *testing.T) {
	writeLegacy := func(t *testing.T, dir string, info VaultLockInfo) string {
		t.Helper()
		raw, _ := json.Marshal(info)
		p := VaultLockPath(dir)
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatalf("write lock: %v", err)
		}
		return p
	}

	// 1. Legacy lock from a dead PID is reclaimed.
	deadDir := t.TempDir()
	writeLegacy(t, deadDir, VaultLockInfo{PID: 99999999, StartedAt: time.Now().UTC().Add(-time.Hour)})
	if _, alive := InspectVaultLock(deadDir); alive {
		t.Fatalf("expected dead-PID legacy lock to be reported stale")
	}
	l, err := AcquireVaultLock(deadDir)
	if err != nil {
		t.Fatalf("expected dead-PID legacy lock reclaimed, got %v", err)
	}
	_ = l.Release()

	// 2. Legacy lock (older binary without OS locks) held by a LIVE foreign PID is honoured: refused, never deleted.
	liveDir := t.TempDir()
	ppid := os.Getppid()
	if !IsProcessAlive(ppid) {
		t.Skipf("parent process %d not observable on this platform", ppid)
	}
	livePath := writeLegacy(t, liveDir, VaultLockInfo{PID: ppid, DBPath: "x.db", StartedAt: time.Now().UTC()})
	if pid, alive := InspectVaultLock(liveDir); !alive || pid != ppid {
		t.Fatalf("expected live legacy holder pid=%d, got pid=%d alive=%v", ppid, pid, alive)
	}
	if _, err := AcquireVaultLock(liveDir); err == nil || !errors.Is(err, ErrVaultLocked) {
		t.Fatalf("expected live legacy lock to refuse acquisition, got %v", err)
	}
	var lockedErr *VaultLockedError
	if _, err := AcquireVaultLock(liveDir); !errors.As(err, &lockedErr) || lockedErr.HolderPID != ppid {
		t.Fatalf("expected VaultLockedError naming pid %d, got %v", ppid, err)
	}
	if raw, rErr := os.ReadFile(livePath); rErr != nil || !strings.Contains(string(raw), "x.db") {
		t.Fatalf("live legacy lock must remain untouched, got raw=%q err=%v", raw, rErr)
	}

	// 3. A version-2 lock file whose holder no longer holds the OS lock is stale even if its PID
	//    was recycled by a live process (v2 holders always keep the OS lock while alive).
	if goruntime.GOOS == "windows" || goruntime.GOOS == "linux" || goruntime.GOOS == "darwin" {
		v2Dir := t.TempDir()
		writeLegacy(t, v2Dir, VaultLockInfo{Version: vaultLockFormatVersion, PID: ppid, StartedAt: time.Now().UTC(), Generation: "old"})
		if _, alive := InspectVaultLock(v2Dir); alive {
			t.Fatalf("expected unlocked v2 lock file to be reported stale")
		}
		l3, err := AcquireVaultLock(v2Dir)
		if err != nil {
			t.Fatalf("expected unlocked v2 lock to be reclaimed, got %v", err)
		}
		_ = l3.Release()
	}

	// 4. PID-reuse detection: a legacy lock whose recorded start predates the live process's
	//    creation time belongs to a recycled PID and is reclaimed (platforms exposing creation time).
	if _, ok := processCreateTime(ppid); ok {
		reuseDir := t.TempDir()
		writeLegacy(t, reuseDir, VaultLockInfo{PID: ppid, StartedAt: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)})
		if _, alive := InspectVaultLock(reuseDir); alive {
			t.Fatalf("expected recycled-PID legacy lock to be reported stale")
		}
		l4, err := AcquireVaultLock(reuseDir)
		if err != nil {
			t.Fatalf("expected recycled-PID legacy lock reclaimed, got %v", err)
		}
		_ = l4.Release()
	}
}

func TestVaultLockCrossProcessRefusalAndCrashReclaim(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a helper process")
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestVaultLockHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), vaultLockHelperEnv+"="+dir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	lineCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			txt := strings.TrimSpace(sc.Text())
			if txt == "LOCKED" || strings.HasPrefix(txt, "ERR ") {
				lineCh <- txt
				return
			}
		}
		lineCh <- "EOF"
	}()
	select {
	case line := <-lineCh:
		if line != "LOCKED" {
			t.Fatalf("helper failed to acquire lock: %s", line)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for helper to acquire lock")
	}

	childPID := cmd.Process.Pid
	info, alive := InspectVaultLockInfo(dir)
	if !alive || info == nil || info.PID != childPID || info.BaseURL != "http://127.0.0.1:65530" {
		t.Fatalf("expected live child holder pid=%d with base_url, got info=%+v alive=%v", childPID, info, alive)
	}
	if _, err := AcquireVaultLock(dir); err == nil || !errors.Is(err, ErrVaultLocked) {
		t.Fatalf("expected cross-process acquisition refused, got %v", err)
	}

	// Simulate a crash: the kernel drops the OS lock even though the lock file (with the dead PID) remains.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	deadline := time.Now().Add(5 * time.Second)
	var l *VaultLock
	for time.Now().Before(deadline) {
		l, err = AcquireVaultLock(dir)
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil || l == nil {
		t.Fatalf("expected crashed holder's lock to be reclaimed, got %v", err)
	}
	if got := l.Info().PID; got != os.Getpid() {
		t.Fatalf("expected reclaimed lock to record our pid, got %d", got)
	}
	_ = l.Release()
}
