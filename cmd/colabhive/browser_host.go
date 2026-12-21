package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/colabhive/colabhive/internal/browserhost"
)

const defaultBrowserHostURL = "https://colab.research.google.com/notebooks/empty.ipynb"

func runBrowserPair(ctx context.Context, args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("colabhive browser-pair", flag.ContinueOnError)
	fs.SetOutput(errOut)

	var serverURL, adminToken, accountID, accountEmail, connector string
	fs.StringVar(&serverURL, "server", envStr("COLABHIVE_URL", "http://127.0.0.1:7860"), "ColabHive control-plane URL")
	fs.StringVar(&adminToken, "admin-token", envStr("COLABHIVE_ADMIN_TOKEN", ""), "Admin token when the server requires auth")
	fs.StringVar(&accountID, "account-id", "", "Account ID to bind this pairing to")
	fs.StringVar(&accountEmail, "account-email", "", "Account email to bind this pairing to (recommended)")
	fs.StringVar(&connector, "connector", "any", "Connector type allowed to redeem the code: any (default, works with extension and CLI), extension, or desktop_cdp")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(accountID) != "" && strings.TrimSpace(accountEmail) != "" {
		_, _ = fmt.Fprintln(errOut, "browser-pair: pass only one of --account-id / --account-email")
		return 2
	}
	switch strings.ToLower(strings.TrimSpace(connector)) {
	case "", "any", "extension", "desktop_cdp":
	default:
		_, _ = fmt.Fprintln(errOut, "browser-pair: --connector must be extension, desktop_cdp, or any")
		return 2
	}
	info, err := browserhost.RequestPairing(ctx, serverURL, adminToken, accountID, accountEmail, connector)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "browser-pair: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(out, "Pairing code: %s\nWebSocket URL: %s\n", info.Code, info.WSURL)
	if info.PairingURL != "" {
		_, _ = fmt.Fprintf(out, "Pairing page: %s\n", info.PairingURL)
	}
	_, _ = fmt.Fprintf(out, "Expires in: %ds\n", info.ExpiresInSec)
	return 0
}

func runBrowserHost(ctx context.Context, args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("colabhive browser-host", flag.ContinueOnError)
	fs.SetOutput(errOut)

	var cfg browserhost.Config
	var account string
	var loginTimeoutSec int

	fs.StringVar(&cfg.ServerURL, "server", envStr("COLABHIVE_URL", "http://127.0.0.1:7860"), "ColabHive control-plane URL")
	fs.StringVar(&cfg.AdminToken, "admin-token", envStr("COLABHIVE_ADMIN_TOKEN", ""), "Admin token when the server requires auth (optional in keyless local mode)")
	fs.StringVar(&account, "account", "", "Account ID or email to bind this browser to (recommended; omit for generic email-matched pairing)")
	fs.StringVar(&cfg.AccountID, "account-id", "", "Explicit ColabHive account ID")
	fs.StringVar(&cfg.AccountEmail, "account-email", "", "Explicit ColabHive account email")
	fs.StringVar(&cfg.PairCode, "pair-code", "", "Use an existing one-time pairing code instead of requesting one via REST")
	fs.StringVar(&cfg.WSURL, "ws-url", "", "Override Browser Bridge WebSocket URL (defaults to the server's pairing response)")
	fs.StringVar(&cfg.BrowserPath, "browser", "", "Path to Chrome/Edge executable (or COLABHIVE_BROWSER_PATH)")
	fs.StringVar(&cfg.ProfileDir, "profile-dir", "", "Dedicated browser profile directory (defaults to a per-account directory under ~/.colabhive/browser-profiles)")
	fs.StringVar(&cfg.InitialURL, "url", defaultBrowserHostURL, "Colab notebook URL opened after Google sign-in")
	fs.BoolVar(&cfg.Headless, "headless", false, "Run browser headless (only for local test pages; Google sign-in normally needs a visible browser)")
	fs.BoolVar(&cfg.KeepBrowserOpen, "keep-browser-open", false, "Leave the launched browser open when this host exits")
	fs.IntVar(&loginTimeoutSec, "login-timeout-sec", 900, "How long to wait for Google sign-in / Colab page readiness")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	account = strings.TrimSpace(account)
	if account != "" {
		if strings.Contains(account, "@") {
			if strings.TrimSpace(cfg.AccountEmail) == "" {
				cfg.AccountEmail = account
			}
		} else if strings.TrimSpace(cfg.AccountID) == "" {
			cfg.AccountID = account
		}
	}
	if strings.TrimSpace(cfg.AccountID) != "" && strings.TrimSpace(cfg.AccountEmail) != "" {
		fmt.Fprintln(errOut, "browser-host: pass only one of --account-id / --account-email")
		return 2
	}
	if strings.TrimSpace(cfg.PairCode) != "" && strings.TrimSpace(cfg.ServerURL) == "" && strings.TrimSpace(cfg.WSURL) == "" {
		fmt.Fprintln(errOut, "browser-host: --pair-code requires --ws-url or --server")
		return 2
	}
	if loginTimeoutSec <= 0 {
		loginTimeoutSec = 900
	}
	cfg.LoginTimeout = time.Duration(loginTimeoutSec) * time.Second
	cfg.Version = version
	cfg.Logf = func(format string, args ...any) {
		_, _ = fmt.Fprintf(errOut, format+"\n", args...)
	}

	if err := browserhost.Run(ctx, cfg); err != nil {
		if errors.Is(err, context.Canceled) {
			return 0
		}
		_, _ = fmt.Fprintf(errOut, "browser-host: %v\n", err)
		return 1
	}
	return 0
}
