package pluginhost

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAuditP0_AssetVaultBlocksSameOriginHTMLInjection(t *testing.T) {
	vault := NewAssetVault(t.TempDir())

	// Attacker uploads `.mp4` claiming `text/html` MIME type.
	asset, err := vault.Save(MediaAsset{
		MimeType: "text/html",
	}, "poc.mp4", bytes.NewReader([]byte("<script>alert(localStorage.admin_token)</script>")))
	if err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	if asset.MimeType != "video/mp4" {
		t.Fatalf("expected canonical video/mp4 MIME, got %q", asset.MimeType)
	}

	// Attacker uploads unknown extension claiming `image/svg+xml`.
	svgAsset, err := vault.Save(MediaAsset{
		MimeType: "image/svg+xml",
	}, "poc.svg", bytes.NewReader([]byte("<svg onload=alert(1)/>")))
	if err != nil {
		t.Fatalf("Save svg failed: %v", err)
	}
	if svgAsset.MimeType != "image/png" {
		t.Fatalf("expected safe image/png fallback instead of SVG, got %q", svgAsset.MimeType)
	}

	// Even if a pre-existing tampered record in index has `text/html`, ServeFile MUST neutralize it.
	vault.mu.Lock()
	vault.index[asset.ID].MimeType = "text/html"
	vault.mu.Unlock()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sdk/v1/assets/"+asset.ID+"/file", nil)
	vault.ServeFile(rec, req, asset.ID)

	if gotCT := rec.Header().Get("Content-Type"); !strings.HasPrefix(gotCT, "application/octet-stream") {
		t.Fatalf("expected neutralized application/octet-stream for tampered MIME, got %q", gotCT)
	}
	if gotCSP := rec.Header().Get("Content-Security-Policy"); !strings.Contains(gotCSP, "sandbox") {
		t.Fatalf("expected sandbox CSP header on ServeFile, got %q", gotCSP)
	}
	if gotCD := rec.Header().Get("Content-Disposition"); !strings.Contains(gotCD, "attachment") {
		t.Fatalf("expected attachment Content-Disposition for non-inline MIME, got %q", gotCD)
	}
	if gotNoSniff := rec.Header().Get("X-Content-Type-Options"); gotNoSniff != "nosniff" {
		t.Fatalf("expected X-Content-Type-Options: nosniff, got %q", gotNoSniff)
	}
}
