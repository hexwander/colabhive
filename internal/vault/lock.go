package vault

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"time"
)

// VaultLockFileName is the single-writer control-plane lock file created next to the SQLite vault.
const VaultLockFileName = ".colabhive.lock"

// vaultLockFormatVersion marks lock files written by holders that ALSO keep an OS-level
// exclusive file lock for their whole lifetime. Legacy (version 0/1) lock files were written
// by older binaries that only used O_EXCL + PID, so their liveness must be judged by PID.
const vaultLockFormatVersion = 2

// ErrVaultLocked reports that another live ColabHive control plane already owns the vault.
var ErrVaultLocked = errors.New("vault: another ColabHive control plane holds the vault lock")

// errOSLockUnsupported is returned by tryLockFile on platforms without advisory file locks;
// callers then fall back to PID + process-liveness semantics.
var errOSLockUnsupported = errors.New("vault: OS file locking unsupported on this platform")

// VaultLockInfo is the JSON payload stored inside `.colabhive.lock`.
type VaultLockInfo struct {
	Version    int       `json:"version,omitempty"`
	PID        int       `json:"pid"`
	DBPath     string    `json:"db_path"`
	BaseURL    string    `json:"base_url,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	Generation string    `json:"generation,omitempty"`
}

// VaultLockedError describes a refused acquisition because another live process holds the lock.
type VaultLockedError struct {
	LockPath  string
	HolderPID int
	Info      *VaultLockInfo
}

func (e *VaultLockedError) Error() string {
	if e == nil {
		return ErrVaultLocked.Error()
	}
	if e.HolderPID > 0 {
		return fmt.Sprintf("another ColabHive control plane (pid=%d) already holds vault lock %s", e.HolderPID, e.LockPath)
	}
	return fmt.Sprintf("another ColabHive control plane already holds (or is starting up on) vault lock %s", e.LockPath)
}

// Unwrap lets callers use errors.Is(err, ErrVaultLocked).
func (e *VaultLockedError) Unwrap() error { return ErrVaultLocked }

// VaultLock is a held single-writer control-plane lock. The holder keeps the lock file open
// with an OS-level exclusive lock (LockFileEx / flock) so the lock is released by the kernel
// even if the process crashes, and a concurrent process can never blindly delete an active lock.
type VaultLock struct {
	mu       sync.Mutex
	path     string
	f        *os.File
	info     VaultLockInfo
	osLocked bool
	released bool
}

// VaultLockPath returns the `.colabhive.lock` path inside dataDir.
func VaultLockPath(dataDir string) string {
	return filepath.Join(strings.TrimSpace(dataDir), VaultLockFileName)
}

// VaultLockDirForDB returns the directory guarded by the single-writer lock for a SQLite DB path,
// or "" ONLY for genuinely in-memory databases (`:memory:`, `file::memory:...`, or `mode=memory`).
// Disk-backed `file:` SQLite URIs are canonicalized to their filesystem directory so they share the
// exact same `.colabhive.lock` as plain paths.
func VaultLockDirForDB(dbPath string) string {
	trimmed := strings.TrimSpace(dbPath)
	if trimmed == "" || trimmed == ":memory:" {
		return ""
	}
	if strings.HasPrefix(trimmed, "file:") {
		rest := strings.TrimPrefix(trimmed, "file:")
		pathPart := rest
		queryPart := ""
		if idx := strings.IndexByte(rest, '?'); idx >= 0 {
			pathPart = rest[:idx]
			queryPart = rest[idx+1:]
		}
		lowerQuery := strings.ToLower(queryPart)
		if pathPart == "" || pathPart == ":memory:" || strings.Contains(lowerQuery, "mode=memory") {
			return ""
		}
		// Handle `file:///C:/...` or `file://localhost/path` URI prefixes cleanly.
		if strings.HasPrefix(pathPart, "//") {
			pathPart = strings.TrimPrefix(pathPart, "//localhost")
			if strings.HasPrefix(pathPart, "//") {
				pathPart = strings.TrimPrefix(pathPart, "//")
			}
			// Windows drive URI `/C:/path` -> `C:/path`
			if len(pathPart) >= 3 && pathPart[0] == '/' && pathPart[2] == ':' {
				pathPart = pathPart[1:]
			}
		}
		trimmed = filepath.FromSlash(pathPart)
	}
	dir := filepath.Dir(trimmed)
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return dir
}

// AcquireVaultLockForDB acquires the single-writer lock guarding dbPath's directory.
// It returns (nil, nil) for in-memory / URI databases.
func AcquireVaultLockForDB(dbPath string) (*VaultLock, error) {
	dir := VaultLockDirForDB(dbPath)
	if dir == "" {
		return nil, nil
	}
	return acquireVaultLock(dir, strings.TrimSpace(dbPath))
}

// AcquireVaultLock acquires the cross-process single-writer lock for dataDir.
//
// Safety properties:
//   - An OS-level exclusive lock is held on the lock file for the holder's lifetime, so a crashed
//     holder is reclaimed automatically while a live holder can never be stolen or deleted.
//   - Legacy lock files (written by older binaries without OS locks) are honoured while their PID
//     is alive (with PID-reuse detection where the platform supports process creation times).
//   - Same-path verification after locking guards against unlink/recreate races.
func AcquireVaultLock(dataDir string) (*VaultLock, error) {
	return acquireVaultLock(dataDir, "")
}

func acquireVaultLock(dataDir string, dbPath string) (*VaultLock, error) {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return nil, errors.New("vault: empty data directory for vault lock")
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, VaultLockFileName)
	gen := randomLockGeneration()

	var lastErr error
	const maxAttempts = 6
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 40 * time.Millisecond)
		}
		f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			// Windows reports ERROR_ACCESS_DENIED while a previous holder's delete is pending.
			lastErr = err
			continue
		}

		locked, lkErr := tryLockFile(f)
		osLocked := locked && lkErr == nil
		if lkErr != nil && !errors.Is(lkErr, errOSLockUnsupported) {
			_ = f.Close()
			lastErr = lkErr
			continue
		}
		if lkErr == nil && !locked {
			// Contended by a live process holding the OS lock (or a momentary Inspect probe): retry briefly.
			existing := readLockInfoFromFile(f)
			_ = f.Close()
			lockedErr := &VaultLockedError{LockPath: lockPath, Info: existing}
			if existing != nil {
				lockedErr.HolderPID = existing.PID
			}
			lastErr = lockedErr
			continue
		}

		// Guard against unlink/recreate races: the path must still refer to the file we locked.
		if !sameFileAsPath(f, lockPath) {
			releaseOSLock(f, osLocked)
			_ = f.Close()
			lastErr = fmt.Errorf("vault: lock file %s was replaced concurrently", lockPath)
			continue
		}

		existing := readLockInfoFromFile(f)
		if existing != nil && existing.PID > 0 && existing.PID != os.Getpid() {
			// A version-2 holder keeps the OS lock while alive; since we obtained it, that holder is gone.
			// Legacy holders (or platforms without OS locks) are judged by PID liveness instead.
			if (existing.Version < vaultLockFormatVersion || !osLocked) && isLockHolderAlive(existing) {
				releaseOSLock(f, osLocked)
				_ = f.Close()
				return nil, &VaultLockedError{LockPath: lockPath, HolderPID: existing.PID, Info: existing}
			}
		} else if existing == nil && !osLocked {
			// No OS locks: an unparseable/empty legacy file that was touched very recently may belong
			// to a peer that is in the middle of writing its lock payload.
			if fi, stErr := f.Stat(); stErr == nil && fi.Size() > 0 && time.Since(fi.ModTime()) < 15*time.Second {
				_ = f.Close()
				lastErr = &VaultLockedError{LockPath: lockPath}
				continue
			}
		}

		info := VaultLockInfo{
			Version:    vaultLockFormatVersion,
			PID:        os.Getpid(),
			DBPath:     strings.TrimSpace(dbPath),
			StartedAt:  time.Now().UTC(),
			Generation: gen,
		}
		if err := writeLockInfo(f, info); err != nil {
			releaseOSLock(f, osLocked)
			_ = f.Close()
			return nil, fmt.Errorf("vault: write lock payload %s: %w", lockPath, err)
		}
		return &VaultLock{
			path:     lockPath,
			f:        f,
			info:     info,
			osLocked: osLocked,
		}, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("vault: failed to acquire vault lock %s", lockPath)
	}
	return nil, lastErr
}

// Path returns the lock file path.
func (l *VaultLock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Info returns a copy of the lock payload written by this holder.
func (l *VaultLock) Info() VaultLockInfo {
	if l == nil {
		return VaultLockInfo{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.info
}

// SetBaseURL records the holder's live control-plane URL inside the lock payload so peers
// (e.g. `colabhive mcp`) can discover the daemon even if `daemon.json` is stale.
func (l *VaultLock) SetBaseURL(baseURL string) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released || l.f == nil {
		return errors.New("vault: lock already released")
	}
	l.info.BaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return writeLockInfo(l.f, l.info)
}

// Release drops the lock and removes the lock file if (and only if) it still belongs to this holder.
func (l *VaultLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return nil
	}
	l.released = true
	if l.f == nil {
		return nil
	}

	cur := readLockInfoFromFile(l.f)
	ours := cur != nil && cur.PID == l.info.PID && cur.Generation == l.info.Generation
	isWindows := goruntime.GOOS == "windows"

	if ours && !isWindows && sameFileAsPath(l.f, l.path) {
		// POSIX: unlink while still holding the lock so no peer can lock the orphaned inode.
		_ = os.Remove(l.path)
	}
	if ours {
		_ = l.f.Truncate(0)
	}
	releaseOSLock(l.f, l.osLocked)
	closeErr := l.f.Close()
	l.f = nil

	if ours && isWindows {
		// Windows cannot delete a file we still hold open; remove it only if no peer re-acquired it.
		// A peer that already opened the file blocks deletion (no FILE_SHARE_DELETE), which is safe.
		if fi, err := os.Stat(l.path); err == nil && fi.Size() == 0 {
			_ = os.Remove(l.path)
		}
	}
	return closeErr
}

// InspectVaultLock reports the PID recorded in dataDir's lock file and whether a live control
// plane currently holds it. It never modifies or removes the lock file.
func InspectVaultLock(dataDir string) (holderPID int, alive bool) {
	info, alive := InspectVaultLockInfo(dataDir)
	if info != nil {
		holderPID = info.PID
	}
	return holderPID, alive
}

// InspectVaultLockInfo is like InspectVaultLock but also returns the parsed lock payload (may be nil).
func InspectVaultLockInfo(dataDir string) (*VaultLockInfo, bool) {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		return nil, false
	}
	lockPath := filepath.Join(dir, VaultLockFileName)

	var (
		f   *os.File
		err error
	)
	for attempt := 0; attempt < 3; attempt++ {
		f, err = os.Open(lockPath)
		if err == nil || os.IsNotExist(err) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false
		}
		// Unreadable lock file (permissions / pending delete): fail closed and report it as held.
		return nil, true
	}
	defer f.Close()

	info := readLockInfoFromFile(f)
	locked, lkErr := tryLockFile(f)
	if lkErr == nil && !locked {
		// A live process holds the OS-level lock.
		return info, true
	}
	if locked && lkErr == nil {
		releaseOSLock(f, true)
	}
	if info == nil || info.PID <= 0 {
		return info, false
	}
	if info.Version >= vaultLockFormatVersion && lkErr == nil {
		// Version-2 holders always keep the OS lock while alive: an unlocked v2 file is stale.
		return info, false
	}
	return info, isLockHolderAlive(info)
}

// IsProcessAlive reports whether pid refers to a running process on this machine.
func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if pid == os.Getpid() {
		return true
	}
	return isProcessAlive(pid)
}

// IsProcessAliveSince reports whether pid is alive AND (where the platform exposes process
// creation times) was created no later than startedAt, which filters out recycled PIDs that
// now belong to an unrelated process. A zero startedAt skips the PID-reuse check.
func IsProcessAliveSince(pid int, startedAt time.Time) bool {
	if !IsProcessAlive(pid) {
		return false
	}
	if pid == os.Getpid() || startedAt.IsZero() {
		return true
	}
	if created, ok := processCreateTime(pid); ok && created.After(startedAt.Add(2*time.Second)) {
		return false
	}
	return true
}

func isLockHolderAlive(info *VaultLockInfo) bool {
	if info == nil || info.PID <= 0 {
		return false
	}
	return IsProcessAliveSince(info.PID, info.StartedAt)
}

func readLockInfoFromFile(f *os.File) *VaultLockInfo {
	if f == nil {
		return nil
	}
	raw, err := io.ReadAll(io.NewSectionReader(f, 0, 64<<10))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	var info VaultLockInfo
	if err := json.Unmarshal([]byte(trimmed), &info); err != nil {
		return nil
	}
	return &info
}

func writeLockInfo(f *os.File, info VaultLockInfo) error {
	payload, err := json.Marshal(info)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.WriteAt(payload, 0); err != nil {
		return err
	}
	return f.Sync()
}

func sameFileAsPath(f *os.File, path string) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	pi, err := os.Stat(path)
	if err != nil {
		return false
	}
	return os.SameFile(fi, pi)
}

func releaseOSLock(f *os.File, osLocked bool) {
	if f != nil && osLocked {
		_ = unlockFile(f)
	}
}

func randomLockGeneration() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
