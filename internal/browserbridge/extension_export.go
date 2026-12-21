package browserbridge

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	colabhiveassets "github.com/colabhive/colabhive"
)

// ExtensionExportResult describes a locally extracted companion Chrome/Edge MV3 extension directory.
type ExtensionExportResult struct {
	Path       string   `json:"path"`
	Version    string   `json:"version"`
	Files      []string `json:"files"`
	TotalBytes int64    `json:"total_bytes"`
	Opened     bool     `json:"opened"`
}

// DefaultExtensionExportDir returns the default writable directory where standalone
// ColabHive desktop/CLI binaries extract the embedded Chrome/Edge extension:
// ~/.colabhive/browser-extension.
func DefaultExtensionExportDir() (string, error) {
	home, err := os.UserHomeDir()
	if err == nil && strings.TrimSpace(home) != "" {
		return filepath.Abs(filepath.Join(home, ".colabhive", "browser-extension"))
	}
	return filepath.Abs(filepath.Join(os.TempDir(), "colabhive-browser-extension"))
}

// ExportExtensionToDir writes the build-time embedded browser-extension/ files into destDir
// atomically (temp file + rename per file) so Chrome/Edge can immediately load or reload it
// via chrome://extensions -> Load unpacked.
func ExportExtensionToDir(destDir string) (ExtensionExportResult, error) {
	if strings.TrimSpace(destDir) == "" {
		var err error
		destDir, err = DefaultExtensionExportDir()
		if err != nil {
			return ExtensionExportResult{}, fmt.Errorf("browser bridge: resolve default extension dir: %w", err)
		}
	}
	absDir, err := filepath.Abs(destDir)
	if err != nil {
		return ExtensionExportResult{}, fmt.Errorf("browser bridge: resolve extension dir: %w", err)
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return ExtensionExportResult{}, fmt.Errorf("browser bridge: create extension dir %q: %w", absDir, err)
	}

	extFS := colabhiveassets.BrowserExtensionFS()
	res := ExtensionExportResult{
		Path: absDir,
	}

	walkErr := fs.WalkDir(extFS, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		cleanRel := path.Clean(rel)
		if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || strings.HasPrefix(cleanRel, "/") {
			return fmt.Errorf("browser bridge: unsafe embedded extension path %q", rel)
		}
		target := filepath.Join(absDir, filepath.FromSlash(cleanRel))
		// Verify containment within absDir.
		relCheck, rErr := filepath.Rel(absDir, target)
		if rErr != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
			return fmt.Errorf("browser bridge: embedded path escapes target dir: %q", rel)
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, rErr := fs.ReadFile(extFS, rel)
		if rErr != nil {
			return fmt.Errorf("browser bridge: read embedded %q: %w", rel, rErr)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := writeFileAtomic(target, data, 0o644); err != nil {
			return fmt.Errorf("browser bridge: write %q: %w", target, err)
		}
		res.Files = append(res.Files, cleanRel)
		res.TotalBytes += int64(len(data))
		if cleanRel == "manifest.json" {
			var mf struct {
				Version string `json:"version"`
			}
			if json.Unmarshal(data, &mf) == nil {
				res.Version = strings.TrimSpace(mf.Version)
			}
		}
		return nil
	})
	if walkErr != nil {
		return ExtensionExportResult{}, walkErr
	}
	sort.Strings(res.Files)
	if len(res.Files) == 0 {
		return ExtensionExportResult{}, errors.New("browser bridge: embedded extension contains no files")
	}
	return res, nil
}

// SyncExistingExportedExtension refreshes the default exported extension directory
// (~/.colabhive/browser-extension) ONLY IF the user has previously exported it (manifest.json
// already exists there) and at least one file differs from the current binary's embedded copy.
// This keeps unpacked Chrome/Edge extensions automatically synchronized across app upgrades
// without creating unwanted directories for users who never exported the extension.
func SyncExistingExportedExtension() (ExtensionExportResult, bool, error) {
	dir, err := DefaultExtensionExportDir()
	if err != nil {
		return ExtensionExportResult{}, false, err
	}
	return SyncExistingExportedExtensionInDir(dir)
}

// SyncExistingExportedExtensionInDir is the testable directory-scoped implementation of
// SyncExistingExportedExtension.
func SyncExistingExportedExtensionInDir(dir string) (ExtensionExportResult, bool, error) {
	absDir, err := filepath.Abs(strings.TrimSpace(dir))
	if err != nil {
		return ExtensionExportResult{}, false, err
	}
	if _, err := os.Stat(filepath.Join(absDir, "manifest.json")); err != nil {
		return ExtensionExportResult{}, false, nil
	}
	extFS := colabhiveassets.BrowserExtensionFS()
	needsSync := false
	_ = fs.WalkDir(extFS, ".", func(rel string, d fs.DirEntry, wErr error) error {
		if wErr != nil || rel == "." || d.IsDir() || needsSync {
			return nil
		}
		want, rErr := fs.ReadFile(extFS, rel)
		if rErr != nil {
			needsSync = true
			return nil
		}
		have, hErr := os.ReadFile(filepath.Join(absDir, filepath.FromSlash(path.Clean(rel))))
		if hErr != nil || !bytes.Equal(have, want) {
			needsSync = true
		}
		return nil
	})
	if !needsSync {
		return ExtensionExportResult{Path: absDir}, false, nil
	}
	res, err := ExportExtensionToDir(absDir)
	return res, err == nil, err
}

// BuildExtensionZip builds an in-memory zip archive of the embedded browser-extension/ directory
// along with the manifest version string.
func BuildExtensionZip() ([]byte, string, error) {
	extFS := colabhiveassets.BrowserExtensionFS()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	version := ""

	err := fs.WalkDir(extFS, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if rel == "." || d.IsDir() {
			return nil
		}
		cleanRel := path.Clean(rel)
		if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || strings.HasPrefix(cleanRel, "/") {
			return fmt.Errorf("browser bridge: unsafe embedded extension path %q", rel)
		}
		data, rErr := fs.ReadFile(extFS, rel)
		if rErr != nil {
			return rErr
		}
		if cleanRel == "manifest.json" {
			var mf struct {
				Version string `json:"version"`
			}
			if json.Unmarshal(data, &mf) == nil {
				version = strings.TrimSpace(mf.Version)
			}
		}
		fw, cErr := zw.Create("colabhive-browser-extension/" + cleanRel)
		if cErr != nil {
			return cErr
		}
		_, wErr := fw.Write(data)
		return wErr
	})
	if err != nil {
		_ = zw.Close()
		return nil, "", err
	}
	if err := zw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), version, nil
}

// OpenDirectoryInFileManager opens dir in the host OS file manager (Windows Explorer,
// macOS Finder, or Linux xdg-open) without blocking.
func OpenDirectoryInFileManager(dir string) error {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return errors.New("browser bridge: empty directory path")
	}
	absDir, err := filepath.Abs(trimmed)
	if err != nil {
		return err
	}
	st, err := os.Stat(absDir)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("browser bridge: directory %q does not exist", absDir)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer.exe", absDir)
	case "darwin":
		cmd = exec.Command("open", absDir)
	default:
		cmd = exec.Command("xdg-open", absDir)
	}
	return cmd.Start()
}

func writeFileAtomic(dest string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dest)
	tmp, err := os.CreateTemp(dir, ".colabhive-ext-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil && runtime.GOOS != "windows" {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		// On Windows, Rename may fail transiently if a file is briefly held open; fallback to direct write.
		if wErr := os.WriteFile(dest, data, perm); wErr != nil {
			return err
		}
		return nil
	}
	cleanup = false
	return nil
}
