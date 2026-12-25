package browserhost

import (
	"encoding/json"
	"testing"

	"github.com/colabhive/colabhive/internal/browserbridge"
)

func TestAuditP0_AgentStatusCamelCaseAndDecimalVRAMDecode(t *testing.T) {
	// Matches exact camelCase payload emitted by `colab-page-agent.js` `buildStatus()`.
	rawStatus := `{
		"url": "https://colab.research.google.com/notebooks/empty.ipynb",
		"ready": true,
		"loggedIn": true,
		"email": "user@example.com",
		"connectState": "connected",
		"currentModel": "G4",
		"currentManagedId": "gpu-g4-s-123",
		"activeHighTierCount": 2,
		"version": "1.5.0"
	}`
	var st agentStatus
	if err := json.Unmarshal([]byte(rawStatus), &st); err != nil {
		t.Fatalf("unmarshal camelCase agentStatus failed: %v", err)
	}
	if st.LoggedIn == nil || !*st.LoggedIn {
		t.Fatalf("expected LoggedIn=true from camelCase loggedIn, got %v", st.LoggedIn)
	}
	if st.ConnectState != "connected" || st.CurrentModel != "G4" || st.CurrentManagedID != "gpu-g4-s-123" || st.ActiveHighTierCount != 2 {
		t.Fatalf("unexpected decoded camelCase status: %+v", st)
	}

	// Decimal VRAM (79.6 / 95.6 GiB) MUST decode cleanly into rounded int GB.
	rawGrab := `{"status":"ready","endpoint":"gpu-h100-1","accelerator":"H100","shape":"high_ram","vram_gb":79.6}`
	var gr agentGrabResult
	if err := json.Unmarshal([]byte(rawGrab), &gr); err != nil {
		t.Fatalf("unmarshal decimal vram_gb into agentGrabResult failed: %v", err)
	}
	if gr.VRAMGB != 80 {
		t.Fatalf("expected rounded VRAMGB=80, got %d", gr.VRAMGB)
	}

	var bgr browserbridge.GrabResult
	if err := json.Unmarshal([]byte(`{"type":"grab_result","job_id":"j1","status":"ready","endpoint":"gpu-g4-1","accelerator":"G4","vram_gb":95.6}`), &bgr); err != nil {
		t.Fatalf("unmarshal decimal vram_gb into browserbridge.GrabResult failed: %v", err)
	}
	if bgr.VRAMGB != 96 {
		t.Fatalf("expected rounded browserbridge.GrabResult VRAMGB=96, got %d", bgr.VRAMGB)
	}
}
