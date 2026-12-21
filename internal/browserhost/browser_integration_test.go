package browserhost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/browserbridge"
)

func TestCDPHostLaunchesBrowserInjectsAgentAndRoundTripsBinding(t *testing.T) {
	if _, err := findBrowserExecutable(""); err != nil {
		t.Skipf("no Chrome/Edge executable available: %v", err)
	}
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>ColabHive Bridge Test</title></head><body><colab-connect-button></colab-connect-button></body></html>`))
	}))
	defer pageSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg := Config{
		BrowserPath: "",
		ProfileDir:  t.TempDir(),
		Headless:    true,
		InitialURL:  pageSrv.URL,
	}
	browser, err := launchBrowser(ctx, cfg)
	if err != nil {
		t.Fatalf("launchBrowser: %v", err)
	}
	defer browser.stop()

	client, err := dialCDP(ctx, browser.wsURL)
	if err != nil {
		t.Fatalf("dialCDP: %v", err)
	}
	defer func() { _ = client.Close() }()

	page, err := attachColabPage(ctx, client, cfg.InitialURL, browserbridge.PageAgentJS())
	if err != nil {
		t.Fatalf("attachColabPage: %v", err)
	}
	agent, err := newCDPAgentClient(page)
	if err != nil {
		t.Fatalf("newCDPAgentClient: %v", err)
	}
	defer func() { _ = agent.Close() }()

	// The page agent is injected at document start; poll ping until its binding responds.
	var lastErr error
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(150 * time.Millisecond) {
		callCtx, callCancel := context.WithTimeout(ctx, 2*time.Second)
		resp, callErr := agent.Call(callCtx, map[string]any{"cmd": "ping"})
		callCancel()
		if callErr != nil {
			lastErr = callErr
			continue
		}
		if !resp.OK || !strings.Contains(string(resp.Data), `"pong":true`) {
			t.Fatalf("unexpected ping response: ok=%v data=%s err=%+v", resp.OK, string(resp.Data), resp.Error)
		}
		// Safety: releasing an endpoint the agent did not create must be refused.
		relCtx, relCancel := context.WithTimeout(ctx, 2*time.Second)
		relResp, relErr := agent.Call(relCtx, map[string]any{"cmd": "release", "endpoint": "gpu-a100-s-not-created"})
		relCancel()
		if relErr != nil {
			t.Fatalf("release call failed: %v", relErr)
		}
		if relResp.OK {
			t.Fatal("page agent must refuse to release an endpoint it did not create")
		}
		return
	}
	t.Fatalf("page agent did not respond to ping: %v", lastErr)
}
