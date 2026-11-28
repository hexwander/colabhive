package pool_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/events"
	"github.com/colabhive/colabhive/internal/models"
	"github.com/colabhive/colabhive/internal/pool"
	"github.com/colabhive/colabhive/internal/store"
)

// wipeEventLog records the ordering of maintenance-fence, drain, and remote-wipe events.
type wipeEventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *wipeEventLog) add(ev string) {
	l.mu.Lock()
	l.events = append(l.events, ev)
	l.mu.Unlock()
}

func (l *wipeEventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func newWipeTestService(t *testing.T) (*pool.Service, models.Store) {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	svc := pool.NewConcreteService(st, events.NewHub(), pool.Config{
		MasterSecret: "wipe-fence-test-master-secret",
	})
	return svc, st
}

func TestWipeAccountWorkspaceUnsupportedProviderNeverDrains(t *testing.T) {
	ctx := context.Background()
	svc, st := newWipeTestService(t)

	if err := st.SaveAccount(ctx, &models.Account{
		ID:       "acc_legacy_vast",
		Email:    "legacy@example.com",
		Provider: models.ProviderType("vastai_legacy"),
		Enabled:  true,
	}); err != nil {
		t.Fatalf("SaveAccount: %v", err)
	}

	drainCalls := 0
	guardCalls := 0
	svc.SetSessionDrainer(func(context.Context, string) error {
		drainCalls++
		return nil
	})
	svc.SetAccountMaintenanceGuard(func(string) func() {
		guardCalls++
		return func() {}
	})

	res, err := svc.WipeAccountWorkspace(ctx, "acc_legacy_vast")
	if !errors.Is(err, models.ErrUnsupportedProvider) {
		t.Fatalf("expected ErrUnsupportedProvider, got res=%+v err=%v", res, err)
	}
	if drainCalls != 0 || guardCalls != 0 {
		t.Fatalf("unsupported provider MUST NOT drain or fence the account: drain=%d guard=%d", drainCalls, guardCalls)
	}
}

func TestWipeAccountWorkspaceSSHPreValidationRunsBeforeDrain(t *testing.T) {
	ctx := context.Background()
	svc, st := newWipeTestService(t)

	cases := []struct {
		name string
		meta *models.ProviderAccountMeta
	}{
		{"missing-meta", nil},
		{"missing-host", &models.ProviderAccountMeta{SSHUser: "root", SSHWorkDir: "~/.colabhive_work"}},
		{"imds-host-blocked", &models.ProviderAccountMeta{SSHHost: "169.254.169.254", SSHPort: 22, SSHUser: "root", SSHWorkDir: "~/.colabhive_work"}},
		{"unsafe-workdir", &models.ProviderAccountMeta{SSHHost: "127.0.0.1", SSHPort: 22, SSHUser: "root", SSHWorkDir: "/"}},
	}
	for i, tc := range cases {
		id := fmt.Sprintf("acc_ssh_prevalidate_%d", i)
		if err := st.SaveAccount(ctx, &models.Account{
			ID:           id,
			Email:        id + "@ssh.local",
			Provider:     models.ProviderSSH,
			ProviderMeta: tc.meta,
			Enabled:      true,
		}); err != nil {
			t.Fatalf("%s: SaveAccount: %v", tc.name, err)
		}
		drained := false
		svc.SetSessionDrainer(func(context.Context, string) error {
			drained = true
			return nil
		})
		res, err := svc.WipeAccountWorkspace(ctx, id)
		if err == nil {
			t.Fatalf("%s: expected pre-validation error, got success %+v", tc.name, res)
		}
		if drained {
			t.Fatalf("%s: SSH pre-validation failure MUST NOT drain sessions (err=%v)", tc.name, err)
		}
		if res == nil || res.Success || res.Error == "" {
			t.Fatalf("%s: expected failed wipe result with error, got %+v", tc.name, res)
		}
	}
}

func TestWipeAccountWorkspaceDrainFailureAbortsBeforeRemoteWipe(t *testing.T) {
	ctx := context.Background()
	const sshPassword = "wipe-fence-ssh-pw"
	mockSSH := newPoolMockSSHServer(t, sshPassword, nil, "0, NVIDIA A100-SXM4-80GB, 81920, 400, 0, 34")
	host, port := mockSSH.addr()

	svc, _ := newWipeTestService(t)
	acc, err := svc.ConnectSSHNode(ctx, models.SSHConnectRequest{
		SSHCommand: fmt.Sprintf("ssh -p %d root@%s", port, host),
		Password:   sshPassword,
		Alias:      "wipe-fence-node",
	})
	if err != nil {
		t.Fatalf("ConnectSSHNode: %v", err)
	}

	var log wipeEventLog
	svc.SetAccountMaintenanceGuard(func(id string) func() {
		log.add("fence:acquire:" + id)
		return func() { log.add("fence:release:" + id) }
	})
	drainErr := errors.New("runtime refused to stop session sess_busy")
	svc.SetSessionDrainer(func(_ context.Context, id string) error {
		log.add("drain:" + id)
		return drainErr
	})

	res, err := svc.WipeAccountWorkspace(ctx, acc.ID)
	if err == nil || !errors.Is(err, pool.ErrWorkspaceDrainFailed) || !errors.Is(err, drainErr) {
		t.Fatalf("expected ErrWorkspaceDrainFailed wrapping drain error, got %v", err)
	}
	if res == nil || res.Success || !strings.Contains(res.Error, "sess_busy") {
		t.Fatalf("expected failed wipe result carrying drain error, got %+v", res)
	}
	if got := mockSSH.wipedCommands(); len(got) != 0 {
		t.Fatalf("drain failure MUST abort before any remote wipe, got remote commands %v", got)
	}
	want := []string{"fence:acquire:" + acc.ID, "drain:" + acc.ID, "fence:release:" + acc.ID}
	if got := log.snapshot(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected fence/drain ordering: got %v want %v", got, want)
	}

	// Colab: a failed drain must NOT claim the VMs were drained.
	colabSvc, colabSt := newWipeTestService(t)
	if err := colabSt.SaveAccount(ctx, &models.Account{ID: "acc_colab_wipe", Email: "c@example.com", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	colabSvc.SetSessionDrainer(func(context.Context, string) error { return drainErr })
	cRes, cErr := colabSvc.WipeAccountWorkspace(ctx, "acc_colab_wipe")
	if !errors.Is(cErr, pool.ErrWorkspaceDrainFailed) || cRes == nil || cRes.Success {
		t.Fatalf("expected Colab wipe to fail on drain error, got res=%+v err=%v", cRes, cErr)
	}
	for _, w := range cRes.Warnings {
		if strings.Contains(w, "drained") {
			t.Fatalf("failed Colab wipe must not claim sessions were drained: %v", cRes.Warnings)
		}
	}
}

func TestWipeAccountWorkspaceMaintenanceFenceSpansDrainAndRemoteWipe(t *testing.T) {
	ctx := context.Background()
	const sshPassword = "wipe-fence-ssh-pw-2"
	mockSSH := newPoolMockSSHServer(t, sshPassword, nil, "0, NVIDIA A100-SXM4-80GB, 81920, 400, 0, 34")
	host, port := mockSSH.addr()

	svc, _ := newWipeTestService(t)
	acc, err := svc.ConnectSSHNode(ctx, models.SSHConnectRequest{
		SSHCommand: fmt.Sprintf("ssh -p %d root@%s", port, host),
		Password:   sshPassword,
		Alias:      "wipe-fence-node-2",
	})
	if err != nil {
		t.Fatalf("ConnectSSHNode: %v", err)
	}

	var (
		log            wipeEventLog
		fenceMu        sync.Mutex
		fenceHeld      bool
		wipesAtRelease = -1
	)
	svc.SetAccountMaintenanceGuard(func(id string) func() {
		fenceMu.Lock()
		fenceHeld = true
		fenceMu.Unlock()
		log.add("fence:acquire")
		return func() {
			fenceMu.Lock()
			fenceHeld = false
			wipesAtRelease = len(mockSSH.wipedCommands())
			fenceMu.Unlock()
			log.add("fence:release")
		}
	})
	svc.SetSessionDrainer(func(_ context.Context, id string) error {
		fenceMu.Lock()
		held := fenceHeld
		fenceMu.Unlock()
		if !held {
			t.Errorf("drainer invoked without the maintenance fence held")
		}
		// Simulate a slow drain so a fence released early would be observable.
		time.Sleep(20 * time.Millisecond)
		log.add("drain")
		return nil
	})

	res, err := svc.WipeAccountWorkspace(ctx, acc.ID)
	if err != nil || res == nil || !res.Success {
		t.Fatalf("expected successful SSH wipe, got res=%+v err=%v", res, err)
	}
	if got := mockSSH.wipedCommands(); len(got) != 1 {
		t.Fatalf("expected exactly one remote wipe, got %v", got)
	}
	fenceMu.Lock()
	defer fenceMu.Unlock()
	if fenceHeld {
		t.Fatalf("maintenance fence must be released after the wipe completes")
	}
	if wipesAtRelease != 1 {
		t.Fatalf("maintenance fence was released before the remote wipe completed (wipes at release=%d)", wipesAtRelease)
	}
	want := []string{"fence:acquire", "drain", "fence:release"}
	if got := log.snapshot(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected fence ordering: got %v want %v", got, want)
	}
}
