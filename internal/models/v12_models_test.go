package models

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"
)

func TestV12ProviderTypeNormalization(t *testing.T) {
	if ProviderColab != "colab" || ProviderSSH != "ssh" {
		t.Fatalf("unexpected canonical provider constants: colab=%q ssh=%q",
			ProviderColab, ProviderSSH)
	}

	cases := map[string]ProviderType{
		"":              ProviderColab,
		"   ":           ProviderColab,
		"colab":         ProviderColab,
		"GOOGLE":        ProviderColab,
		"google-colab":  ProviderColab,
		"google_colab":  ProviderColab,
		"ssh":           ProviderSSH,
		"SSH":           ProviderSSH,
		"byo-ssh":       ProviderSSH,
		"byo_ssh":       ProviderSSH,
		"byo":           ProviderSSH,
		"generic-ssh":   ProviderSSH,
		"generic_ssh":   ProviderSSH,
		"remote-ssh":    ProviderSSH,
		"custom-ssh":    ProviderSSH,
		"autodl":        ProviderSSH,
		"AutoDL":        ProviderSSH,
		"autodl.com":    ProviderSSH,
		"xianyu":        ProviderSSH,
		"legacy_ext":    ProviderType("legacy_ext"),
		"  CustomProv ": ProviderType("customprov"),
	}

	for raw, want := range cases {
		if got := NormalizeProviderType(raw); got != want {
			t.Errorf("NormalizeProviderType(%q) = %q, want %q", raw, got, want)
		}
	}

	// Non-Colab accounts must never be misclassified as $0 Free Colab quota.
	for _, prov := range []ProviderType{ProviderSSH, ProviderType("legacy_ext")} {
		acc := &Account{
			ID:               "acc_ext",
			Provider:         prov,
			SubscriptionTier: TierFree,
			Health:           HealthHealthy,
			Enabled:          true,
		}
		if acc.EffectiveProvider() != prov {
			t.Errorf("EffectiveProvider() = %q, want %q", acc.EffectiveProvider(), prov)
		}
		if acc.IsZeroCostFreeAvailable() {
			t.Errorf("expected IsZeroCostFreeAvailable() == false for provider %q", prov)
		}
	}
}

func TestV12NormalizeExternalGPUName(t *testing.T) {
	// Ensure existing Colab AcceleratorType catalog remains untouched.
	if len(AllAccelerators) != 8 || len(HardwareCatalog) != 8 {
		t.Fatalf("existing Colab hardware catalog altered: AllAccelerators=%d HardwareCatalog=%d",
			len(AllAccelerators), len(HardwareCatalog))
	}

	tests := []struct {
		name     string
		rawName  string
		vramMB   int
		wantTier AcceleratorType
		wantVRAM int
	}{
		{"RTX PRO 6000 Blackwell nvidia-smi", "NVIDIA RTX PRO 6000 Blackwell Server Edition", 97887, AcceleratorG4, 96},
		{"RTX PRO 6000 default VRAM", "NVIDIA RTX PRO 6000", 0, AcceleratorG4, 96},
		{"Generic Blackwell", "NVIDIA Blackwell Workstation", 0, AcceleratorG4, 96},
		{"H200 141GB exact MiB", "NVIDIA H200", 144384, AcceleratorH100, 141},
		{"H200 SXM default VRAM", "NVIDIA H200 SXM", 0, AcceleratorH100, 141},
		{"B200 180GB", "NVIDIA B200", 184320, AcceleratorH100, 180},
		{"B200 default VRAM", "NVIDIA HGX B200", 0, AcceleratorH100, 180},
		{"GB200 default VRAM", "NVIDIA GB200", 0, AcceleratorH100, 192},
		{"H20 96GB must not collide with H200", "NVIDIA H20", 97887, AcceleratorG4, 96},
		{"H20-3e 141GB from name", "NVIDIA H20-3e 141GB", 0, AcceleratorG4, 141},
		{"H100 80GB HBM3", "NVIDIA H100 80GB HBM3", 81559, AcceleratorH100, 80},
		{"H100 PCIe default", "NVIDIA H100 PCIe", 0, AcceleratorH100, 80},
		{"H800 80GB", "NVIDIA H800", 81920, AcceleratorH100, 80},
		{"A100 SXM4 80GB", "NVIDIA A100-SXM4-80GB", 81920, AcceleratorA100, 80},
		{"A100 PCIe 40GB", "NVIDIA A100-PCIE-40GB", 40960, AcceleratorA100, 40},
		{"A100 40GB name fallback", "NVIDIA A100-PCIE-40GB", 0, AcceleratorA100, 40},
		{"A800 80GB PCIe", "NVIDIA A800 80GB PCIe", 81920, AcceleratorA100, 80},
		{"L40S 48GB", "NVIDIA L40S", 49152, AcceleratorL4, 48},
		{"L40 default 48GB", "NVIDIA L40", 0, AcceleratorL4, 48},
		{"A6000 48GB", "NVIDIA RTX A6000", 49140, AcceleratorL4, 48},
		{"RTX 6000 Ada must not collide with PRO 6000", "NVIDIA RTX 6000 Ada Generation", 0, AcceleratorL4, 48},
		{"RTX 5090 32GB", "NVIDIA GeForce RTX 5090", 32607, AcceleratorL4, 32},
		{"RTX 5090 Blackwell must not match generic Blackwell G4", "NVIDIA GeForce RTX 5090 Blackwell", 0, AcceleratorL4, 32},
		{"RTX 4090 24GB", "NVIDIA GeForce RTX 4090", 24564, AcceleratorL4, 24},
		{"RTX 4090D modded 48GB", "NVIDIA GeForce RTX 4090D 48GB", 49152, AcceleratorL4, 48},
		{"RTX 4090 default", "RTX 4090", 0, AcceleratorL4, 24},
		{"RTX 3090 24GB", "NVIDIA GeForce RTX 3090", 24576, AcceleratorL4, 24},
		{"L4 24GB", "NVIDIA L4", 24576, AcceleratorL4, 24},
		{"L4 default 24GB", "NVIDIA L4", 0, AcceleratorL4, 24},
		{"Tesla T4 16GB", "Tesla T4", 16384, AcceleratorT4, 16},
		{"Tesla T4 default 16GB", "NVIDIA Tesla T4", 0, AcceleratorT4, 16},
		{"V100 32GB -> L4", "Tesla V100-SXM2-32GB", 32768, AcceleratorL4, 32},
		{"V100 16GB -> T4", "Tesla V100-PCIE-16GB", 16384, AcceleratorT4, 16},
		{"RTX 4080 16GB -> T4", "NVIDIA GeForce RTX 4080", 16384, AcceleratorT4, 16},
		{"Unknown 96GB fallback -> G4", "Custom Accelerator X", 98304, AcceleratorG4, 96},
		{"Unknown 80GB fallback -> A100", "Custom Accelerator Y", 81920, AcceleratorA100, 80},
		{"Unknown 24GB fallback -> L4", "Custom Accelerator Z", 24576, AcceleratorL4, 24},
		{"Unknown 12GB fallback -> T4", "Custom Accelerator W", 12288, AcceleratorT4, 12},
		{"Empty -> CPU", "", 0, AcceleratorCPU, 0},
		{"CPU -> CPU", "CPU", 0, AcceleratorCPU, 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotTier, gotVRAM := NormalizeExternalGPUName(tc.rawName, tc.vramMB)
			if gotTier != tc.wantTier || gotVRAM != tc.wantVRAM {
				t.Errorf("NormalizeExternalGPUName(%q, %d) = (%q, %d), want (%q, %d)",
					tc.rawName, tc.vramMB, gotTier, gotVRAM, tc.wantTier, tc.wantVRAM)
			}
		})
	}
}

func TestV12ProviderAccountMetaBackwardCompatAndRoundTrip(t *testing.T) {
	// Empty/Colab metadata omits all v1.2 SSH/Cloud JSON keys.
	legacy := ProviderAccountMeta{
		Username:        "alice",
		PreferredRegion: "us-central1",
	}
	b, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, omitted := range []string{
		"ssh_host", "ssh_port", "ssh_user", "ssh_auth_mode", "ssh_host_key_fp",
		"ssh_work_dir", "gpu_count", "free_gpu_count", "gpu_slots",
		"rental_expires_at", "currency", "auto_terminate_idle", "remote_vendor",
	} {
		if strings.Contains(s, `"`+omitted+`"`) {
			t.Errorf("legacy ProviderAccountMeta should omit %q, got: %s", omitted, s)
		}
	}

	// Populated SSH node metadata round-trips all fields including GPU index 0.
	exp := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	sshMeta := ProviderAccountMeta{
		CostUSDPerHr:      0.35,
		SSHHost:           "connect.bjb1.seetacloud.com",
		SSHPort:           34567,
		SSHUser:           "root",
		SSHAuthMode:       "password",
		SSHHostKeyFP:      "SHA256:abc123fingerprint",
		SSHWorkDir:        "/root/autodl-tmp",
		GPUCount:          2,
		FreeGPUCount:      1,
		RentalExpiresAt:   &exp,
		Currency:          "CNY",
		AutoTerminateIdle: true,
		RemoteVendor:      "AutoDL",
		GPUSlots: []RemoteGPUSlot{
			{
				Index:          0,
				Name:           "NVIDIA GeForce RTX 4090",
				Tier:           AcceleratorL4,
				VRAMTotalMB:    24564,
				VRAMUsedMB:     0,
				UtilizationPct: 0,
				TempC:          34,
				Idle:           true,
			},
			{
				Index:          1,
				Name:           "NVIDIA GeForce RTX 4090",
				Tier:           AcceleratorL4,
				VRAMTotalMB:    24564,
				VRAMUsedMB:     18400,
				UtilizationPct: 92,
				TempC:          71,
				Idle:           false,
			},
		},
	}

	raw, err := json.Marshal(sshMeta)
	if err != nil {
		t.Fatal(err)
	}
	// Verify zero-value RemoteGPUSlot fields are explicitly serialized.
	if !strings.Contains(string(raw), `"index":0`) || !strings.Contains(string(raw), `"vram_used_mb":0`) || !strings.Contains(string(raw), `"idle":true`) {
		t.Fatalf("RemoteGPUSlot zero fields missing in JSON: %s", string(raw))
	}

	var decoded ProviderAccountMeta
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.SSHHost != sshMeta.SSHHost ||
		decoded.SSHPort != sshMeta.SSHPort ||
		decoded.SSHUser != sshMeta.SSHUser ||
		decoded.SSHAuthMode != "password" ||
		decoded.SSHHostKeyFP != sshMeta.SSHHostKeyFP ||
		decoded.SSHWorkDir != sshMeta.SSHWorkDir ||
		decoded.GPUCount != 2 ||
		decoded.FreeGPUCount != 1 ||
		decoded.Currency != "CNY" ||
		!decoded.AutoTerminateIdle ||
		decoded.RemoteVendor != "AutoDL" ||
		decoded.RentalExpiresAt == nil || !decoded.RentalExpiresAt.Equal(exp) ||
		len(decoded.GPUSlots) != 2 ||
		decoded.GPUSlots[0].Tier != AcceleratorL4 || !decoded.GPUSlots[0].Idle ||
		decoded.GPUSlots[1].Index != 1 || decoded.GPUSlots[1].TempC != 71 {
		t.Fatalf("ProviderAccountMeta round-trip mismatch: %+v", decoded)
	}
}

func TestV12RuntimeSessionAndAllocRequestBackwardCompat(t *testing.T) {
	// Legacy Colab RuntimeSession omits all v1.2 fields.
	colabSess := RuntimeSession{
		ID:          "sess_colab_1",
		Name:        "colab-g4",
		AccountID:   "acc_1",
		Backend:     BackendTunnelAPI,
		Accelerator: AcceleratorG4,
		Status:      SessionIdle,
	}
	b, err := json.Marshal(colabSess)
	if err != nil {
		t.Fatal(err)
	}
	for _, omitted := range []string{
		"provider", "external_instance_id", "gpu_indices",
		"ssh_host", "ssh_port", "remote_work_dir", "hourly_cost_usd", "remote_gpu_name",
	} {
		if strings.Contains(string(b), `"`+omitted+`"`) {
			t.Errorf("legacy RuntimeSession should omit %q, got: %s", omitted, string(b))
		}
	}

	// v1.2 SSH/Cloud RuntimeSession round-trips cleanly.
	extSess := RuntimeSession{
		ID:                 "sess_ssh_1",
		Name:               "autodl-4090",
		AccountID:          "acc_ssh_1",
		Accelerator:        AcceleratorL4,
		Status:             SessionBusy,
		Provider:           ProviderSSH,
		ExternalInstanceID: "pod_9981",
		GPUIndices:         []int{0, 1},
		SSHHost:            "connect.bjb1.seetacloud.com",
		SSHPort:            34567,
		RemoteWorkDir:      "/root/autodl-tmp",
		HourlyCostUSD:      0.42,
		RemoteGPUName:      "NVIDIA GeForce RTX 4090",
	}
	eb, err := json.Marshal(extSess)
	if err != nil {
		t.Fatal(err)
	}
	var decodedSess RuntimeSession
	if err := json.Unmarshal(eb, &decodedSess); err != nil {
		t.Fatal(err)
	}
	if decodedSess.Provider != ProviderSSH ||
		decodedSess.ExternalInstanceID != "pod_9981" ||
		len(decodedSess.GPUIndices) != 2 || decodedSess.GPUIndices[0] != 0 || decodedSess.GPUIndices[1] != 1 ||
		decodedSess.SSHHost != extSess.SSHHost ||
		decodedSess.SSHPort != 34567 ||
		decodedSess.RemoteWorkDir != "/root/autodl-tmp" ||
		decodedSess.HourlyCostUSD != 0.42 ||
		decodedSess.RemoteGPUName != "NVIDIA GeForce RTX 4090" {
		t.Fatalf("v1.2 RuntimeSession round-trip mismatch: %+v", decodedSess)
	}

	// Legacy SessionAllocRequest omits all v1.2 fields.
	legacyReq := SessionAllocRequest{
		Accelerator: AcceleratorT4,
	}
	rb, err := json.Marshal(legacyReq)
	if err != nil {
		t.Fatal(err)
	}
	for _, omitted := range []string{
		"provider", "gpu_count", "gpu_indices", "max_price_usd_hr", "allow_external_fallback",
	} {
		if strings.Contains(string(rb), `"`+omitted+`"`) {
			t.Errorf("legacy SessionAllocRequest should omit %q, got: %s", omitted, string(rb))
		}
	}

	// v1.2 SessionAllocRequest round-trips cleanly.
	extReq := SessionAllocRequest{
		Accelerator:           AcceleratorH100,
		Provider:              ProviderSSH,
		GPUCount:              2,
		GPUIndices:            []int{0, 2},
		MaxPriceUSDHr:         2.75,
		AllowExternalFallback: true,
	}
	erb, err := json.Marshal(extReq)
	if err != nil {
		t.Fatal(err)
	}
	var decodedReq SessionAllocRequest
	if err := json.Unmarshal(erb, &decodedReq); err != nil {
		t.Fatal(err)
	}
	if decodedReq.Provider != ProviderSSH ||
		decodedReq.GPUCount != 2 ||
		len(decodedReq.GPUIndices) != 2 || decodedReq.GPUIndices[1] != 2 ||
		decodedReq.MaxPriceUSDHr != 2.75 ||
		!decodedReq.AllowExternalFallback {
		t.Fatalf("v1.2 SessionAllocRequest round-trip mismatch: %+v", decodedReq)
	}
}

type mockTunnelDialer struct {
	closed bool
}

func (m *mockTunnelDialer) DialContext(_ context.Context, _, _ string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return c1, nil
}

func (m *mockTunnelDialer) Close() error {
	m.closed = true
	return nil
}

func TestV12ProviderDriverDTOsAndRemoteTunnelDialer(t *testing.T) {
	// Verify RemoteTunnelDialer interface contract.
	var dialer RemoteTunnelDialer = &mockTunnelDialer{}
	conn, err := dialer.DialContext(context.Background(), "tcp", "127.0.0.1:8888")
	if err != nil {
		t.Fatalf("DialContext failed: %v", err)
	}
	_ = conn.Close()
	if err := dialer.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	exp := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	sshReq := SSHConnectRequest{
		SSHCommand:      "ssh -p 34567 root@connect.bjb1.seetacloud.com",
		Password:        "temp-pass",
		Alias:           "AutoDL-4090-BJ",
		RemoteVendor:    "AutoDL",
		RentalExpiresAt: &exp,
		PricePerHr:      2.28,
		Currency:        "CNY",
		WorkDir:         "/root/autodl-tmp",
	}
	raw, err := json.Marshal(sshReq)
	if err != nil {
		t.Fatal(err)
	}
	var decSSH SSHConnectRequest
	if err := json.Unmarshal(raw, &decSSH); err != nil {
		t.Fatal(err)
	}
	if decSSH.SSHCommand != sshReq.SSHCommand || decSSH.RemoteVendor != "AutoDL" ||
		decSSH.Currency != "CNY" || decSSH.WorkDir != "/root/autodl-tmp" ||
		decSSH.RentalExpiresAt == nil || !decSSH.RentalExpiresAt.Equal(exp) {
		t.Fatalf("SSHConnectRequest round-trip mismatch: %+v", decSSH)
	}

	now := time.Now().UTC().Truncate(time.Second)
	probe := SSHProbeResult{
		Reachable:     true,
		Host:          "10.0.0.5",
		Port:          22,
		User:          "ubuntu",
		HostKeyFP:     "SHA256:xyz789",
		Hostname:      "gpu-box-01",
		CUDAVersion:   "12.4",
		DriverVersion: "550.90.07",
		PythonPath:    "/usr/bin/python3",
		HasJupyter:    true,
		WorkDir:       "/workspace",
		GPUCount:      1,
		FreeGPUCount:  1,
		GPUs: []RemoteGPUSlot{
			{Index: 0, Name: "NVIDIA H100 80GB HBM3", Tier: AcceleratorH100, VRAMTotalMB: 81559, Idle: true},
		},
		LatencyMs: 38,
		CheckedAt: now,
	}
	raw, err = json.Marshal(probe)
	if err != nil {
		t.Fatal(err)
	}
	var decProbe SSHProbeResult
	if err := json.Unmarshal(raw, &decProbe); err != nil {
		t.Fatal(err)
	}
	if !decProbe.Reachable || decProbe.HostKeyFP != "SHA256:xyz789" || !decProbe.HasJupyter ||
		len(decProbe.GPUs) != 1 || decProbe.GPUs[0].Tier != AcceleratorH100 {
		t.Fatalf("SSHProbeResult round-trip mismatch: %+v", decProbe)
	}

	wipe := ProviderWipeResult{
		AccountID:          "acc_ssh_1",
		Provider:           ProviderSSH,
		Success:            true,
		TerminatedInstance: false,
		WipedPaths:         []string{"/root/autodl-tmp/colabhive", "/root/.cache/huggingface"},
		KilledProcesses:    2,
		BytesFreed:         104857600,
		DurationMs:         840,
		CompletedAt:        now,
	}
	raw, err = json.Marshal(wipe)
	if err != nil {
		t.Fatal(err)
	}
	var decWipe ProviderWipeResult
	if err := json.Unmarshal(raw, &decWipe); err != nil {
		t.Fatal(err)
	}
	if !decWipe.Success || decWipe.AccountID != "acc_ssh_1" ||
		len(decWipe.WipedPaths) != 2 || decWipe.KilledProcesses != 2 || decWipe.BytesFreed != 104857600 {
		t.Fatalf("ProviderWipeResult round-trip mismatch: %+v", decWipe)
	}
}
