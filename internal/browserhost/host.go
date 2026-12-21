package browserhost

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/browserbridge"
)

const defaultInitialColabURL = "https://colab.research.google.com/notebooks/empty.ipynb"

// Config configures one desktop CDP browser host instance.
type Config struct {
	ServerURL    string
	AdminToken   string
	AccountID    string
	AccountEmail string
	PairCode     string
	WSURL        string

	BrowserPath string
	ProfileDir  string
	InitialURL  string
	Headless    bool

	KeepBrowserOpen bool
	LoginTimeout    time.Duration
	Version         string
	Logf            func(format string, args ...any)
}

func (cfg *Config) applyDefaults() {
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	if cfg.ServerURL == "" {
		cfg.ServerURL = "http://127.0.0.1:7860"
	}
	if strings.TrimSpace(cfg.InitialURL) == "" {
		cfg.InitialURL = defaultInitialColabURL
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = "1.4.0"
	}
	if cfg.LoginTimeout <= 0 {
		cfg.LoginTimeout = 15 * time.Minute
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Run launches a dedicated Chrome/Edge profile, waits for the user to sign in to
// Google Colab, injects the shared page agent through CDP, and relays grab jobs from
// the ColabHive Browser Bridge until ctx is canceled or a permanent error occurs.
func Run(ctx context.Context, cfg Config) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg.applyDefaults()

	browser, err := launchBrowser(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		if !cfg.KeepBrowserOpen {
			browser.stop()
		}
	}()

	client, err := dialCDP(ctx, browser.wsURL)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	page, err := attachColabPage(ctx, client, cfg.InitialURL, browserbridge.PageAgentJS())
	if err != nil {
		return err
	}
	agent, err := newCDPAgentClient(page)
	if err != nil {
		return err
	}
	defer func() { _ = agent.Close() }()

	status, err := waitForPageReady(ctx, agent, cfg.Logf, cfg.LoginTimeout)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	cfg.Logf("browserhost: Colab page ready (%s)", firstNonEmptyString(status.Email, status.URL))

	if strings.TrimSpace(cfg.PairCode) != "" {
		wsURL := strings.TrimSpace(cfg.WSURL)
		if wsURL == "" {
			wsURL = deriveWSURL(cfg.ServerURL)
		}
		if wsURL == "" {
			return &connectorError{Code: "bad_request", Message: "cannot derive bridge ws URL", Permanent: true}
		}
		return connectAndServe(ctx, wsURL, cfg.PairCode, agent, status, cfg.Version, cfg.Logf)
	}

	for {
		if ctx.Err() != nil {
			return nil
		}
		info, pErr := requestPairing(ctx, cfg.ServerURL, cfg.AdminToken, cfg.AccountID, cfg.AccountEmail)
		if pErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ce *connectorError
			if errors.As(pErr, &ce) && ce.Permanent {
				return pErr
			}
			cfg.Logf("browserhost: pairing request failed: %v; retrying", pErr)
			if !sleepCtx(ctx, 3*time.Second) {
				return nil
			}
			continue
		}
		wsURL := strings.TrimSpace(info.WSURL)
		if wsURL == "" {
			wsURL = deriveWSURL(cfg.ServerURL)
		}
		if wsURL == "" {
			return &connectorError{Code: "bad_request", Message: "pairing response missing ws_url", Permanent: true}
		}

		pollCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if fresh, sErr := agent.Status(pollCtx); sErr == nil {
			status = fresh
		}
		cancel()

		err = connectAndServe(ctx, wsURL, info.Code, agent, status, cfg.Version, cfg.Logf)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			if errors.Is(err, errAgentClosed) {
				return err
			}
			var ce *connectorError
			if errors.As(err, &ce) && ce.Permanent {
				return err
			}
			cfg.Logf("browserhost: bridge connection ended: %v; reconnecting", err)
		}
		if !sleepCtx(ctx, 2*time.Second) {
			return nil
		}
	}
}
