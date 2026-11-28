package pool_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/events"
	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/pool"
	"github.com/colabhive/colabhive/internal/sshtunnel"
	"github.com/colabhive/colabhive/internal/store"
)

func TestSSH_EditKeepSecret_Verify_HostKeyReTrust_AndCloudLocalKeyBlock(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	svc := pool.NewConcreteService(st, events.NewHub(), pool.Config{
		MasterSecret: "ssh-enhanced-test-master-secret",
		NowFunc:      func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) },
	})

	const pw = "top-secret-ssh-pw-42"
	gpuLines := "0, NVIDIA RTX 4090, 24564, 512, 2, 36, 45.2, 560.35.03"
	mockSSH := newPoolMockSSHServer(t, pw, nil, gpuLines)
	host, port := mockSSH.addr()

	// 1. Connect initially with Password
	acc, err := svc.ConnectSSHNode(ctx, models.SSHConnectRequest{
		Host:         host,
		Port:         port,
		User:         "root",
		AuthMode:     "password",
		Password:     pw,
		Alias:        "AutoDL RTX 4090",
		RemoteVendor: "AutoDL",
		WorkDir:      "~/.colabhive_work",
	})
	if err != nil {
		t.Fatalf("ConnectSSHNode failed: %v", err)
	}
	if acc.ProviderMeta == nil || acc.ProviderMeta.SSHAuthMode != "password" || acc.ProviderMeta.DiskFreeGB != 500 {
		t.Fatalf("unexpected initial ProviderMeta: %+v", acc.ProviderMeta)
	}
	if len(acc.ProviderMeta.GPUSlots) != 1 || acc.ProviderMeta.GPUSlots[0].PowerWatts != 45 {
		t.Fatalf("expected GPU power_watts=45, got %+v", acc.ProviderMeta.GPUSlots)
	}

	// 2. Edit existing node by AccountID with KeepExistingSecret=true (change WorkDir & Alias without re-entering password)
	updated, err := svc.ConnectSSHNode(ctx, models.SSHConnectRequest{
		AccountID:          acc.ID,
		Host:               host,
		Port:               port,
		User:               "root",
		KeepExistingSecret: true,
		Alias:              "AutoDL RTX 4090 (DataDisk)",
		WorkDir:            "/root/autodl-tmp/.colabhive_work",
	})
	if err != nil {
		t.Fatalf("Edit SSH node with KeepExistingSecret failed: %v", err)
	}
	if updated.ID != acc.ID {
		t.Fatalf("expected same account ID %s, got %s", acc.ID, updated.ID)
	}
	if updated.Alias != "AutoDL RTX 4090 (DataDisk)" || updated.ProviderMeta.SSHWorkDir != "/root/autodl-tmp/.colabhive_work" {
		t.Fatalf("expected updated alias and workdir, got alias=%q workdir=%q", updated.Alias, updated.ProviderMeta.SSHWorkDir)
	}

	// 3. VerifySSHAccount executes 4-step live SSH check (including optional smoke)
	verRes, err := svc.VerifySSHAccount(ctx, acc.ID, true)
	if err != nil {
		t.Fatalf("VerifySSHAccount failed: %v", err)
	}
	if !verRes.OverallOK || len(verRes.Steps) != 4 {
		t.Fatalf("expected OverallOK=true with 4 steps, got %+v", verRes)
	}
	for _, step := range verRes.Steps {
		if step.Status != models.VerifyStepOK {
			t.Fatalf("expected step %s OK, got %+v", step.ID, step)
		}
	}

	// 4. Rotate server host key -> Refresh MUST fail closed with ErrHostKeyMismatch (TOFU protection!)
	newFP := mockSSH.rotateHostKey()
	if _, err := svc.RefreshAccountQuota(ctx, acc.ID); !errors.Is(err, sshtunnel.ErrHostKeyMismatch) {
		t.Fatalf("expected ErrHostKeyMismatch after host key rotation, got %v", err)
	}

	// 5. Explicit user opt-in TrustNewHostKey=true re-pins the new fingerprint cleanly
	reTrusted, err := svc.ConnectSSHNode(ctx, models.SSHConnectRequest{
		AccountID:          acc.ID,
		Host:               host,
		Port:               port,
		User:               "root",
		KeepExistingSecret: true,
		TrustNewHostKey:    true,
	})
	if err != nil {
		t.Fatalf("ConnectSSHNode with TrustNewHostKey=true failed: %v", err)
	}
	if reTrusted.ProviderMeta.SSHHostKeyFP != newFP {
		t.Fatalf("expected newly pinned host key FP %q, got %q", newFP, reTrusted.ProviderMeta.SSHHostKeyFP)
	}

	// 6. Cloud mode MUST block local ~/.ssh discovery and private_key_path!
	svc.SetCloudMode(true)
	if _, err := svc.DiscoverLocalSSH(ctx); !errors.Is(err, sshtunnel.ErrHostAccessDenied) {
		t.Fatalf("expected ErrHostAccessDenied for DiscoverLocalSSH in cloud mode, got %v", err)
	}
	if _, err := svc.ProbeSSHNode(ctx, models.SSHConnectRequest{
		Host:           "203.0.113.10",
		Port:           22,
		User:           "root",
		AuthMode:       "key",
		PrivateKeyPath: "~/.ssh/id_ed25519",
	}); !errors.Is(err, sshtunnel.ErrHostAccessDenied) {
		t.Fatalf("expected ErrHostAccessDenied for private_key_path in cloud mode, got %v", err)
	}
	_ = fmt.Sprintf("verified %s", reTrusted.ID)
}
