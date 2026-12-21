package browserhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errPageAgentNotReady = errors.New("browserhost: Colab page agent is not ready")

type limitedBuffer struct {
	mu  sync.Mutex
	buf []byte
	cap int
}

func newLimitedBuffer(capBytes int) *limitedBuffer {
	if capBytes <= 0 {
		capBytes = 16 << 10
	}
	return &limitedBuffer{cap: capBytes}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.cap - len(b.buf)
	if remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		b.buf = append(b.buf, p...)
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func BrowserInstalled() bool {
	_, err := findBrowserExecutable("")
	return err == nil
}

// DefaultProfileDir returns a dedicated per-account browser profile directory under
// ~/.colabhive/browser-profiles. Using one profile per ColabHive account prevents a
// second account from silently reusing the first account's signed-in Google session.
// An empty account key keeps the shared "default" profile for generic/manual hosts.
func DefaultProfileDir(accountKey string) string {
	key := strings.ToLower(strings.TrimSpace(accountKey))
	name := "default"
	if key != "" {
		var b strings.Builder
		for _, r := range key {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				b.WriteRune(r)
			} else {
				b.WriteByte('_')
			}
			if b.Len() >= 48 {
				break
			}
		}
		safe := strings.Trim(b.String(), "._-")
		if safe == "" {
			safe = "profile"
		}
		sum := sha256.Sum256([]byte(key))
		name = safe + "-" + hex.EncodeToString(sum[:4])
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return filepath.Join(os.TempDir(), "colabhive-browser-profiles", name)
	}
	return filepath.Join(home, ".colabhive", "browser-profiles", name)
}

func findBrowserExecutable(override string) (string, error) {
	if p := strings.TrimSpace(override); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
		return "", fmt.Errorf("browserhost: browser executable not found at %q", p)
	}
	if env := strings.TrimSpace(os.Getenv("COLABHIVE_BROWSER_PATH")); env != "" {
		if st, err := os.Stat(env); err == nil && !st.IsDir() {
			return env, nil
		}
	}
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		for _, root := range []string{
			os.Getenv("ProgramFiles"),
			os.Getenv("ProgramFiles(x86)"),
			os.Getenv("LocalAppData"),
		} {
			if strings.TrimSpace(root) == "" {
				continue
			}
			candidates = append(candidates,
				filepath.Join(root, "Google", "Chrome", "Application", "chrome.exe"),
				filepath.Join(root, "Microsoft", "Edge", "Application", "msedge.exe"),
			)
		}
		for _, name := range []string{"chrome.exe", "msedge.exe"} {
			if p, err := exec.LookPath(name); err == nil {
				candidates = append(candidates, p)
			}
		}
	case "darwin":
		candidates = append(candidates,
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		)
	default:
		for _, name := range []string{
			"google-chrome", "google-chrome-stable", "chromium",
			"chromium-browser", "microsoft-edge", "microsoft-edge-stable",
		} {
			if p, err := exec.LookPath(name); err == nil {
				candidates = append(candidates, p)
			}
		}
	}
	for _, cand := range candidates {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, nil
		}
	}
	return "", errors.New("browserhost: no Chrome/Edge executable found (set --browser or COLABHIVE_BROWSER_PATH)")
}

func parseDevToolsActivePort(path string) (int, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, "", err
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 {
		return 0, "", errors.New("empty DevToolsActivePort")
	}
	port, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || port <= 0 || port > 65535 {
		return 0, "", fmt.Errorf("invalid DevToolsActivePort port %q", lines[0])
	}
	wsPath := ""
	if len(lines) > 1 {
		wsPath = strings.TrimSpace(lines[1])
	}
	if wsPath == "" {
		return 0, "", errors.New("missing browser websocket path in DevToolsActivePort")
	}
	if !strings.HasPrefix(wsPath, "/") {
		wsPath = "/" + wsPath
	}
	return port, wsPath, nil
}

type browserProcess struct {
	cmd        *exec.Cmd
	profileDir string
	wsURL      string
	port       int
	stderr     *limitedBuffer
	waitCh     chan error
	stopOnce   sync.Once
	exited     chan struct{}
}

func launchBrowser(ctx context.Context, cfg Config) (*browserProcess, error) {
	exe, err := findBrowserExecutable(cfg.BrowserPath)
	if err != nil {
		return nil, err
	}
	profileDir := strings.TrimSpace(cfg.ProfileDir)
	if profileDir == "" {
		accountKey := strings.TrimSpace(cfg.AccountID)
		if accountKey == "" {
			accountKey = strings.TrimSpace(cfg.AccountEmail)
		}
		profileDir = DefaultProfileDir(accountKey)
	}
	absProfile, err := filepath.Abs(profileDir)
	if err != nil {
		return nil, fmt.Errorf("browserhost: resolve profile dir: %w", err)
	}
	profileDir = absProfile
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		return nil, fmt.Errorf("browserhost: create profile dir: %w", err)
	}
	portFile := filepath.Join(profileDir, "DevToolsActivePort")
	_ = os.Remove(portFile)

	args := []string{
		"--user-data-dir=" + profileDir,
		"--remote-debugging-port=0",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-mode",
		"--window-size=1280,900",
	}
	if cfg.Headless {
		args = append(args, "--headless=new", "--disable-gpu")
	}
	args = append(args, "about:blank")

	cmd := exec.Command(exe, args...)
	stderr := newLimitedBuffer(16 << 10)
	cmd.Stdout = io.Discard
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("browserhost: start browser %s: %w", exe, err)
	}
	proc := &browserProcess{
		cmd:        cmd,
		profileDir: profileDir,
		stderr:     stderr,
		waitCh:     make(chan error, 1),
		exited:     make(chan struct{}),
	}
	go func() {
		waitErr := cmd.Wait()
		proc.waitCh <- waitErr
		close(proc.exited)
	}()

	deadline := time.Now().Add(30 * time.Second)
	for {
		if port, wsPath, pErr := parseDevToolsActivePort(portFile); pErr == nil {
			proc.port = port
			proc.wsURL = fmt.Sprintf("ws://127.0.0.1:%d%s", port, wsPath)
			return proc, nil
		}
		select {
		case waitErr := <-proc.waitCh:
			proc.stop()
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				msg = ": " + msg
			}
			return nil, fmt.Errorf("browserhost: browser exited before DevTools became ready (%v); the profile may already be in use%s", waitErr, msg)
		case <-ctx.Done():
			proc.stop()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			proc.stop()
			return nil, fmt.Errorf("browserhost: timed out waiting for DevToolsActivePort in %s", profileDir)
		}
	}
}

func (p *browserProcess) stop() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		if p.cmd == nil || p.cmd.Process == nil {
			return
		}
		select {
		case <-p.exited:
			return
		default:
		}
		if runtime.GOOS == "windows" {
			kill := exec.Command("taskkill", "/PID", strconv.Itoa(p.cmd.Process.Pid), "/T", "/F")
			_ = kill.Run()
		} else {
			_ = p.cmd.Process.Kill()
		}
		select {
		case <-p.exited:
		case <-time.After(3 * time.Second):
			_ = p.cmd.Process.Kill()
		}
	})
}

type cdpPage struct {
	client    *cdpClient
	sessionID string
	targetID  string
}

func attachColabPage(ctx context.Context, client *cdpClient, initialURL string, agentJS []byte) (*cdpPage, error) {
	if client == nil {
		return nil, errors.New("browserhost: nil CDP client")
	}
	var targets struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			URL      string `json:"url"`
		} `json:"targetInfos"`
	}
	if err := client.Call(ctx, "", "Target.getTargets", nil, &targets); err != nil {
		return nil, err
	}
	targetID := ""
	for _, t := range targets.TargetInfos {
		if t.Type == "page" && strings.Contains(t.URL, "colab.research.google.com") {
			targetID = t.TargetID
			break
		}
	}
	if targetID == "" {
		for _, t := range targets.TargetInfos {
			if t.Type == "page" {
				targetID = t.TargetID
				break
			}
		}
	}
	if targetID == "" {
		var created struct {
			TargetID string `json:"targetId"`
		}
		if err := client.Call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"}, &created); err != nil {
			return nil, err
		}
		if strings.TrimSpace(created.TargetID) == "" {
			return nil, errors.New("browserhost: Target.createTarget returned empty targetId")
		}
		targetID = created.TargetID
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := client.Call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetID,
		"flatten":  true,
	}, &attached); err != nil {
		return nil, err
	}
	if strings.TrimSpace(attached.SessionID) == "" {
		return nil, errors.New("browserhost: Target.attachToTarget returned empty sessionId")
	}
	page := &cdpPage{client: client, sessionID: attached.SessionID, targetID: targetID}
	if err := client.Call(ctx, page.sessionID, "Page.enable", nil, nil); err != nil {
		return nil, err
	}
	if err := client.Call(ctx, page.sessionID, "Runtime.enable", nil, nil); err != nil {
		return nil, err
	}
	if err := client.Call(ctx, page.sessionID, "Runtime.addBinding", map[string]any{"name": "__colabhiveSend"}, nil); err != nil {
		return nil, err
	}
	if err := client.Call(ctx, page.sessionID, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": string(agentJS),
	}, nil); err != nil {
		return nil, err
	}
	if strings.TrimSpace(initialURL) != "" {
		var nav struct {
			FrameID   string `json:"frameId"`
			ErrorText string `json:"errorText"`
		}
		if err := client.Call(ctx, page.sessionID, "Page.navigate", map[string]any{"url": initialURL}, &nav); err != nil {
			return nil, err
		}
		if strings.TrimSpace(nav.ErrorText) != "" {
			return nil, fmt.Errorf("browserhost: navigate to %s failed: %s", initialURL, nav.ErrorText)
		}
	}
	return page, nil
}

func (p *cdpPage) evaluate(ctx context.Context, expression string) (json.RawMessage, error) {
	if p == nil || p.client == nil {
		return nil, errors.New("browserhost: nil CDP page")
	}
	var res struct {
		Result struct {
			Type  string          `json:"type"`
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := p.client.Call(ctx, p.sessionID, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
		"awaitPromise":  false,
	}, &res); err != nil {
		return nil, err
	}
	if res.ExceptionDetails != nil {
		msg := res.ExceptionDetails.Text
		if res.ExceptionDetails.Exception != nil && res.ExceptionDetails.Exception.Description != "" {
			msg = res.ExceptionDetails.Exception.Description
		}
		if msg == "" {
			msg = "page evaluation exception"
		}
		return nil, fmt.Errorf("browserhost: %s", msg)
	}
	return res.Result.Value, nil
}

func (p *cdpPage) sendAgentCommand(ctx context.Context, cmd map[string]any) error {
	raw, err := json.Marshal(cmd)
	if err != nil {
		return fmt.Errorf("browserhost: marshal agent command: %w", err)
	}
	quoted, err := json.Marshal(string(raw))
	if err != nil {
		return err
	}
	expr := fmt.Sprintf(
		"(function(){try{var a=window.__colabhiveAgent;if(!a||typeof a.receive!=='function')return false;a.receive(JSON.parse(%s));return true;}catch(e){return false;}})()",
		string(quoted),
	)
	val, err := p.evaluate(ctx, expr)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(val)) != "true" {
		return errPageAgentNotReady
	}
	return nil
}
