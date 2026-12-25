package llmgw

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/colabhive/colabhive/internal/models"
)

func TestAuditP1_PassthroughNeverForwardsControlPlaneAPIKey(t *testing.T) {
	var capturedCode string
	rt := &stubLLMExecRuntime{
		execFn: func(_ context.Context, req models.KernelExecRequest) (*models.KernelExecResult, error) {
			capturedCode = req.Code
			if req.OnStdout != nil {
				req.OnStdout(`COLABHIVE_HTTP_META:{"status":200,"content_type":"application/json"}` + "\n")
				req.OnStdout(`COLABHIVE_HTTP_CHUNK:eyJpZCI6Im1zZ18xIn0=` + "\n")
				req.OnStdout(`COLABHIVE_HTTP_END:{"ok":true}` + "\n")
			}
			return &models.KernelExecResult{Status: "ok"}, nil
		},
	}
	svc := NewService(nil, rt, nil, nil, Config{BaseURL: "http://127.0.0.1:7860", DemoMode: false})
	defer svc.Close()

	spec, _ := svc.ResolveModel(DefaultModelID)
	svc.stateMu.Lock()
	svc.activeSpec = spec
	svc.liveOllama = true
	svc.status.Running = true
	svc.status.State = models.LLMStateReady
	svc.status.ActiveModelID = spec.ID
	svc.status.SessionID = "sess_key_leak"
	svc.stateMu.Unlock()

	headers := http.Header{}
	headers.Set("x-api-key", "ch_sk_live_SUPER_SECRET_DO_NOT_LEAK")
	headers.Set("anthropic-version", "2023-06-01")

	rec := httptest.NewRecorder()
	handled, err := svc.ProxyNativeOllamaV1(
		context.Background(),
		"/v1/messages",
		spec.ID,
		[]byte(`{"model":"`+spec.ID+`","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`),
		headers,
		rec,
	)
	if err != nil || !handled {
		t.Fatalf("ProxyNativeOllamaV1 failed: handled=%v err=%v", handled, err)
	}
	if strings.Contains(capturedCode, "ch_sk_live_SUPER_SECRET_DO_NOT_LEAK") {
		t.Fatalf("control-plane x-api-key leaked into remote Ollama/SSH payload!")
	}
	if !strings.Contains(capturedCode, `\"x-api-key\":\"ollama\"`) {
		t.Fatalf("expected dummy x-api-key=ollama in upstream headers, got snippet:\n%s", capturedCode[:min(400, len(capturedCode))])
	}
}
