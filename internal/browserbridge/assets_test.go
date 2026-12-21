package browserbridge

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPageAgentAssetEmbeddedAndValidJS(t *testing.T) {
	raw := PageAgentJS()
	if len(raw) < 5000 {
		t.Fatalf("page agent asset unexpectedly small: %d bytes", len(raw))
	}
	for _, marker := range []string{
		"colabhivePageAgentV1",
		"SAPISIDHASH",
		"RuntimeService/DeleteAssignment",
		"CreateAssignment",
		"colabhive_agent_res",
	} {
		if !bytes.Contains(raw, []byte(marker)) {
			t.Fatalf("page agent asset missing marker %q", marker)
		}
	}
	// Returned slice must be a copy so callers cannot mutate the embedded source.
	raw[0] = 'X'
	if bytes.Equal(raw, PageAgentJS()) {
		t.Fatal("PageAgentJS must return a defensive copy")
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available; skipping JS syntax check")
	}
	tmp := filepath.Join(t.TempDir(), "colab-page-agent.js")
	if err := os.WriteFile(tmp, PageAgentJS(), 0o600); err != nil {
		t.Fatalf("write temp js: %v", err)
	}
	out, err := exec.Command(nodePath, "--check", tmp).CombinedOutput()
	if err != nil {
		t.Fatalf("node --check failed: %v\n%s", err, string(out))
	}
	out, err = exec.Command(nodePath, "--test", filepath.Join("assets", "colab-page-agent.test.js")).CombinedOutput()
	if err != nil {
		t.Fatalf("page agent node tests failed: %v\n%s", err, string(out))
	}
}

func TestCompanionExtensionAgentCopyAndAssets(t *testing.T) {
	extDir := filepath.Join("..", "..", "browser-extension")
	extAgent, err := os.ReadFile(filepath.Join(extDir, "agent.js"))
	if err != nil {
		t.Fatalf("read browser-extension/agent.js: %v", err)
	}
	if !bytes.Equal(extAgent, PageAgentJS()) {
		t.Fatal("browser-extension/agent.js is out of sync with internal/browserbridge/assets/colab-page-agent.js")
	}

	manifestRaw, err := os.ReadFile(filepath.Join(extDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read extension manifest: %v", err)
	}
	var manifest struct {
		ManifestVersion int      `json:"manifest_version"`
		Permissions     []string `json:"permissions"`
		ContentScripts  []struct {
			Js    []string `json:"js"`
			World string   `json:"world"`
		} `json:"content_scripts"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatalf("invalid extension manifest JSON: %v", err)
	}
	if manifest.ManifestVersion != 3 {
		t.Fatalf("expected MV3 manifest, got %d", manifest.ManifestVersion)
	}
	perms := strings.Join(manifest.Permissions, ",")
	if !strings.Contains(perms, "offscreen") || !strings.Contains(perms, "storage") || !strings.Contains(perms, "scripting") {
		t.Fatalf("manifest missing required permissions: %v", manifest.Permissions)
	}
	hasMainAgent := false
	hasContentRelay := false
	for _, cs := range manifest.ContentScripts {
		if cs.World == "MAIN" && len(cs.Js) == 1 && cs.Js[0] == "agent.js" {
			hasMainAgent = true
		}
		if len(cs.Js) == 1 && cs.Js[0] == "content.js" {
			hasContentRelay = true
		}
	}
	if !hasMainAgent || !hasContentRelay {
		t.Fatalf("manifest must inject agent.js in MAIN world and content.js relay: %+v", manifest.ContentScripts)
	}

	offscreenJS, err := os.ReadFile(filepath.Join(extDir, "offscreen.js"))
	if err != nil {
		t.Fatalf("read extension offscreen.js: %v", err)
	}
	offscreenSrc := string(offscreenJS)
	for _, forbidden := range []string{"chrome.storage", "chrome.runtime.getManifest"} {
		if strings.Contains(offscreenSrc, forbidden) {
			t.Fatalf("offscreen.js must not use %s (offscreen documents only expose restricted chrome.runtime APIs)", forbidden)
		}
	}
	if !strings.Contains(offscreenSrc, "offscreen_ready") {
		t.Fatal("offscreen.js must request its config from the service worker via offscreen_ready")
	}
	backgroundJS, err := os.ReadFile(filepath.Join(extDir, "background.js"))
	if err != nil {
		t.Fatalf("read extension background.js: %v", err)
	}
	if !strings.Contains(string(backgroundJS), `case "offscreen_ready"`) {
		t.Fatal("background.js must handle offscreen_ready by sending the stored bridge config")
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available; skipping extension JS syntax check")
	}
	for _, name := range []string{"agent.js", "content.js", "background.js", "offscreen.js", "popup.js"} {
		out, checkErr := exec.Command(nodePath, "--check", filepath.Join(extDir, name)).CombinedOutput()
		if checkErr != nil {
			t.Fatalf("node --check %s failed: %v\n%s", name, checkErr, string(out))
		}
	}
}
