package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBatch1KeylessModeRejectsNonLoopbackTCPPeer(t *testing.T) {
	srv := New(newSrvMemStore(), nil, nil, nil, newSrvTestHub(), nil, Config{Mode: "local"})
	h := srv.Handler()

	// Non-loopback peer spoofing Host: 127.0.0.1:7860 MUST be blocked with 403!
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7860/api/v1/accounts", nil)
	req.Host = "127.0.0.1:7860"
	req.RemoteAddr = "10.0.0.42:54321"
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback peer in keyless mode, got %d (%s)", rr.Code, rr.Body.String())
	}

	// Real loopback peer succeeds.
	reqOK := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7860/api/v1/health", nil)
	reqOK.Host = "127.0.0.1:7860"
	reqOK.RemoteAddr = "127.0.0.1:54321"
	rrOK := httptest.NewRecorder()
	h.ServeHTTP(rrOK, reqOK)
	if rrOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for loopback peer, got %d (%s)", rrOK.Code, rrOK.Body.String())
	}
}
