package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/colabhive/colabhive/internal/models"
)

func TestSQLiteListSessionsFiltered(t *testing.T) {
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	sqlStore, ok := st.(*SQLiteStore)
	if !ok {
		t.Fatalf("expected *SQLiteStore")
	}
	defer sqlStore.Close()

	ctx := context.Background()
	base := time.Now().UTC().Add(-2 * time.Hour)

	// Insert 3 active sessions and 12 historical (STOPPED/LOST) sessions across 2 experiments.
	for i := 0; i < 3; i++ {
		expID := "exp_alpha"
		if i == 2 {
			expID = "exp_beta"
		}
		if err := sqlStore.SaveSession(ctx, &models.RuntimeSession{
			ID:           fmt.Sprintf("sess_active_%d", i),
			Name:         fmt.Sprintf("active-%d", i),
			AccountID:    "acc_1",
			ExperimentID: expID,
			Status:       models.SessionBusy,
			CreatedAt:    base.Add(time.Duration(i) * time.Minute),
			UpdatedAt:    base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatalf("save active session %d: %v", i, err)
		}
	}
	for i := 0; i < 12; i++ {
		stVal := models.SessionStopped
		if i%3 == 0 {
			stVal = models.SessionLost
		}
		expID := "exp_alpha"
		if i%2 == 1 {
			expID = "exp_beta"
		}
		if err := sqlStore.SaveSession(ctx, &models.RuntimeSession{
			ID:           fmt.Sprintf("sess_hist_%02d", i),
			Name:         fmt.Sprintf("hist-%02d", i),
			AccountID:    "acc_1",
			ExperimentID: expID,
			Status:       stVal,
			CreatedAt:    base.Add(time.Duration(10+i) * time.Minute),
			UpdatedAt:    base.Add(time.Duration(10+i) * time.Minute),
		}); err != nil {
			t.Fatalf("save hist session %d: %v", i, err)
		}
	}

	// 1. ActiveOnly returns ONLY the 3 active sessions.
	activeOnly, err := sqlStore.ListSessionsFiltered(ctx, models.SessionFilter{ActiveOnly: true})
	if err != nil {
		t.Fatalf("ActiveOnly: %v", err)
	}
	if len(activeOnly) != 3 {
		t.Fatalf("expected 3 active sessions, got %d", len(activeOnly))
	}
	for _, s := range activeOnly {
		if s.Status == models.SessionStopped || s.Status == models.SessionLost {
			t.Fatalf("unexpected historical session %s (%s) in ActiveOnly result", s.ID, s.Status)
		}
	}

	// 2. HistoryLimit=4 returns all 3 active sessions + 4 most recent historical rows (7 total).
	bounded, err := sqlStore.ListSessionsFiltered(ctx, models.SessionFilter{HistoryLimit: 4})
	if err != nil {
		t.Fatalf("HistoryLimit=4: %v", err)
	}
	if len(bounded) != 7 {
		t.Fatalf("expected 3 active + 4 historical = 7 sessions, got %d", len(bounded))
	}
	histIDs := make(map[string]bool)
	for _, s := range bounded {
		if s.Status == models.SessionStopped || s.Status == models.SessionLost {
			histIDs[s.ID] = true
		}
	}
	for _, expected := range []string{"sess_hist_11", "sess_hist_10", "sess_hist_09", "sess_hist_08"} {
		if !histIDs[expected] {
			t.Fatalf("expected newest historical session %s in bounded result, got %v", expected, histIDs)
		}
	}

	// 3. ExperimentID + HistoryLimit=2 returns 2 active + 2 latest hist for exp_alpha (4 total).
	byExp, err := sqlStore.ListSessionsFiltered(ctx, models.SessionFilter{
		ExperimentID: "exp_alpha",
		HistoryLimit: 2,
	})
	if err != nil {
		t.Fatalf("ExperimentID + HistoryLimit: %v", err)
	}
	if len(byExp) != 4 {
		t.Fatalf("expected 2 active + 2 historical = 4 sessions for exp_alpha, got %d", len(byExp))
	}
	for _, s := range byExp {
		if s.ExperimentID != "exp_alpha" {
			t.Fatalf("unexpected experiment_id %q", s.ExperimentID)
		}
	}
}
