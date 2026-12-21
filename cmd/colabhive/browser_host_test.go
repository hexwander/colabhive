package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRunBrowserHostFlagValidation(t *testing.T) {
	ctx := context.Background()
	var out, errOut bytes.Buffer
	if code := runBrowserHost(ctx, []string{"--help"}, &out, &errOut); code != 0 {
		t.Fatalf("expected --help exit 0, got %d", code)
	}
	errOut.Reset()
	if code := runBrowserHost(ctx, []string{"--account-id", "acc_1", "--account-email", "one@example.com"}, &out, &errOut); code != 2 {
		t.Fatalf("expected conflicting account flags exit 2, got %d", code)
	}
	errOut.Reset()
	if code := runBrowserHost(ctx, []string{"--server", "", "--pair-code", "bbp_test"}, &out, &errOut); code != 2 {
		t.Fatalf("expected pair-code without server/ws-url exit 2, got %d", code)
	}
	errOut.Reset()
	if code := runBrowserPair(ctx, []string{"--connector", "bogus"}, &out, &errOut); code != 2 {
		t.Fatalf("expected invalid connector exit 2, got %d", code)
	}
	if code := runBrowserPair(ctx, []string{"--help"}, &out, &errOut); code != 0 {
		t.Fatalf("expected browser-pair --help exit 0, got %d", code)
	}
}

func TestRunBrowserPairDefaultConnectorIsAny(t *testing.T) {
	var gotPath, gotMethod, gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		gotBody = string(buf[:n])
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":"bbp_test_code","ws_url":"ws://127.0.0.1:7860/api/v1/browser-bridge/ws","pairing_url":"http://127.0.0.1:7860/connect/browser?code=bbp_test_code","expires_at":"` + time.Now().Add(5*time.Minute).UTC().Format(time.RFC3339) + `","expires_in_sec":300}`))
	}))
	defer ts.Close()
	var out, errOut bytes.Buffer
	code := runBrowserPair(context.Background(), []string{"--server", ts.URL, "--account-email", "you@example.com"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("browser-pair failed code=%d stderr=%q", code, errOut.String())
	}
	if gotPath != "/api/v1/browser-bridge/pairing" || gotMethod != http.MethodPost {
		t.Fatalf("unexpected pairing request %s %s", gotMethod, gotPath)
	}
	if strings.Contains(gotBody, `"connector":"extension"`) || strings.Contains(gotBody, `"connector":"desktop_cdp"`) {
		t.Fatalf("default browser-pair should allow any connector, got body %s", gotBody)
	}
	if !strings.Contains(gotBody, `"account_email":"you@example.com"`) {
		t.Fatalf("pairing request missing account email: %s", gotBody)
	}
	if !strings.Contains(out.String(), "Pairing code: bbp_test_code") || !strings.Contains(out.String(), "Pairing page:") {
		t.Fatalf("unexpected browser-pair output: %q", out.String())
	}
}
