package browserbridge

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestExportExtensionToDirMatchesSourceAndZip(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "browser-extension")
	res, err := ExportExtensionToDir(dest)
	if err != nil {
		t.Fatalf("ExportExtensionToDir: %v", err)
	}
	if res.Path == "" || res.Version == "" || len(res.Files) < 9 || res.TotalBytes < 50000 {
		t.Fatalf("unexpected export result: %+v", res)
	}

	// Verify exported files match browser-extension/ source byte-for-byte, including agent.js == PageAgentJS().
	for _, name := range []string{"manifest.json", "agent.js", "background.js", "offscreen.js", "popup.js", "content.js"} {
		exported, err := os.ReadFile(filepath.Join(res.Path, name))
		if err != nil {
			t.Fatalf("read exported %s: %v", name, err)
		}
		source, err := os.ReadFile(filepath.Join("..", "..", "browser-extension", name))
		if err != nil {
			t.Fatalf("read source %s: %v", name, err)
		}
		if !bytes.Equal(exported, source) {
			t.Fatalf("exported %s does not match browser-extension/%s", name, name)
		}
	}
	exportedAgent, _ := os.ReadFile(filepath.Join(res.Path, "agent.js"))
	if !bytes.Equal(exportedAgent, PageAgentJS()) {
		t.Fatal("exported agent.js does not match embedded PageAgentJS()")
	}

	// Re-exporting over an existing folder succeeds cleanly (auto-update path).
	res2, err := ExportExtensionToDir(dest)
	if err != nil || len(res2.Files) != len(res.Files) {
		t.Fatalf("second ExportExtensionToDir failed: res=%+v err=%v", res2, err)
	}

	// BuildExtensionZip produces a valid zip with manifest.json and agent.js.
	zipBytes, ver, err := BuildExtensionZip()
	if err != nil {
		t.Fatalf("BuildExtensionZip: %v", err)
	}
	if ver != res.Version || len(zipBytes) < 10000 {
		t.Fatalf("unexpected zip output: version=%q len=%d", ver, len(zipBytes))
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	seen := map[string]bool{}
	for _, f := range zr.File {
		seen[f.Name] = true
	}
	for _, want := range []string{
		"colabhive-browser-extension/manifest.json",
		"colabhive-browser-extension/agent.js",
		"colabhive-browser-extension/background.js",
	} {
		if !seen[want] {
			t.Fatalf("zip missing %q (got %v)", want, seen)
		}
	}

	// SyncExistingExportedExtensionInDir skips never-exported dirs, skips up-to-date dirs,
	// and auto-refreshes stale/older exported dirs.
	emptyDir := filepath.Join(t.TempDir(), "never-exported")
	if _, synced, err := SyncExistingExportedExtensionInDir(emptyDir); err != nil || synced {
		t.Fatalf("expected no-op on never-exported dir, synced=%v err=%v", synced, err)
	}
	if _, synced, err := SyncExistingExportedExtensionInDir(dest); err != nil || synced {
		t.Fatalf("expected no-op when already up to date, synced=%v err=%v", synced, err)
	}
	if err := os.WriteFile(filepath.Join(dest, "background.js"), []byte("// outdated"), 0o644); err != nil {
		t.Fatalf("corrupt background.js: %v", err)
	}
	if resSync, synced, err := SyncExistingExportedExtensionInDir(dest); err != nil || !synced || len(resSync.Files) < 9 {
		t.Fatalf("expected stale dir to auto-sync, synced=%v res=%+v err=%v", synced, resSync, err)
	}
	refreshed, _ := os.ReadFile(filepath.Join(dest, "background.js"))
	sourceBG, _ := os.ReadFile(filepath.Join("..", "..", "browser-extension", "background.js"))
	if !bytes.Equal(refreshed, sourceBG) {
		t.Fatal("auto-synced background.js does not match embedded source")
	}
}
