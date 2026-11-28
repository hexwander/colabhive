package store

import (
	"context"
	"strings"
	"testing"

	"github.com/colabhive/colabhive/internal/models"
)

func TestSSHGPUReservationLedger(t *testing.T) {
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite failed: %v", err)
	}
	defer st.Close()

	sqlSt, ok := st.(*SQLiteStore)
	if !ok {
		t.Fatalf("expected *SQLiteStore")
	}
	ctx := context.Background()

	// Session 1 reserves GPUs 0 and 1.
	if err := sqlSt.ReserveSSHGPUs(ctx, "acc_ssh_1", "sess_1", []int{0, 1}); err != nil {
		t.Fatalf("ReserveSSHGPUs sess_1 failed: %v", err)
	}

	// Session 2 tries to reserve overlapping GPU 1 -> MUST fail atomically without reserving GPU 2 either!
	err = sqlSt.ReserveSSHGPUs(ctx, "acc_ssh_1", "sess_2", []int{2, 1})
	if err == nil {
		t.Fatal("expected overlapping GPU reservation to fail")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "reserved") {
		t.Fatalf("expected reservation conflict error, got: %v", err)
	}

	// Verify GPU 2 was rolled back cleanly.
	reserved, err := sqlSt.ListReservedSSHGPUs(ctx, "acc_ssh_1")
	if err != nil {
		t.Fatalf("ListReservedSSHGPUs failed: %v", err)
	}
	if len(reserved) != 2 || reserved[0] != "sess_1" || reserved[1] != "sess_1" {
		t.Fatalf("expected only GPUs 0,1 reserved by sess_1, got: %#v", reserved)
	}

	// Session 2 can reserve non-overlapping GPU 2.
	if err := sqlSt.ReserveSSHGPUs(ctx, "acc_ssh_1", "sess_2", []int{2}); err != nil {
		t.Fatalf("ReserveSSHGPUs sess_2 on GPU 2 failed: %v", err)
	}

	// Releasing session 1 frees GPUs 0 and 1 while preserving session 2's GPU 2.
	if err := sqlSt.ReleaseSSHGPUs(ctx, "sess_1"); err != nil {
		t.Fatalf("ReleaseSSHGPUs sess_1 failed: %v", err)
	}
	reserved, err = sqlSt.ListReservedSSHGPUs(ctx, "acc_ssh_1")
	if err != nil {
		t.Fatalf("ListReservedSSHGPUs after release failed: %v", err)
	}
	if len(reserved) != 1 || reserved[2] != "sess_2" {
		t.Fatalf("expected only GPU 2 reserved by sess_2, got: %#v", reserved)
	}
}

func TestSaveSSHSessionWithReservationsIsAtomic(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ledger := st.(*SQLiteStore)
	first := &models.RuntimeSession{ID: "sess_first", AccountID: "ssh", Status: models.SessionIdle, GPUIndices: []int{1}}
	if err := ledger.SaveSSHSessionWithReservations(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := &models.RuntimeSession{ID: "sess_second", AccountID: "ssh", Status: models.SessionIdle, GPUIndices: []int{2, 1}}
	if err := ledger.SaveSSHSessionWithReservations(ctx, second); err == nil {
		t.Fatal("overlapping reservation succeeded")
	}
	if _, err := st.GetSession(ctx, second.ID); err == nil {
		t.Fatal("session committed without all GPU reservations")
	}
	reserved, err := ledger.ListReservedSSHGPUs(ctx, "ssh")
	if err != nil || len(reserved) != 1 || reserved[1] != first.ID {
		t.Fatalf("partial transaction: %+v, %v", reserved, err)
	}
	first.Status = models.SessionLost
	if err := st.SaveSession(ctx, first); err != nil {
		t.Fatal(err)
	}
	reserved, err = ledger.ListReservedSSHGPUs(ctx, "ssh")
	if err != nil || reserved[1] != first.ID {
		t.Fatalf("unverified LOST cleanup released a reservation: %+v, %v", reserved, err)
	}
}
