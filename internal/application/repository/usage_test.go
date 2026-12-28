package repository

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/usage"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestUsageRepositoryTerminalImmutabilityAndFinalCursor(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "usage.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&usage.Event{}); err != nil {
		t.Fatal(err)
	}
	repo := NewUsageRepository(db)
	ctx := context.Background()
	started := time.Now().UTC().Add(-time.Hour)
	event := &usage.Event{
		EventID: "event-late", TenantID: 7, Service: "chat", Status: usage.StatusStarted,
		Metrics: types.JSONMap{"calls": 1}, StartedAt: started,
	}
	if err := repo.Create(ctx, event); err != nil {
		t.Fatal(err)
	}
	// A started row is not yet a settlement fact and is never exported under
	// another tenant's cursor.
	if events, err := repo.ListFinal(ctx, 7, time.Time{}, "", 10); err != nil || len(events) != 0 {
		t.Fatalf("started event leaked into final feed: events=%v err=%v", events, err)
	}
	finished := time.Now().UTC()
	update := usage.FinalUpdate{
		Status: usage.StatusCompleted, UsageReported: true,
		Usage:   &types.TokenUsage{PromptTokens: 5, CompletionTokens: 3, TotalTokens: 8},
		Metrics: types.JSONMap{"calls": 1}, FinishedAt: finished,
	}
	if err := repo.Finalize(ctx, 7, event.EventID, update); err != nil {
		t.Fatal(err)
	}
	// A duplicate/contradictory terminal write cannot rewrite the first fact.
	update.Usage.PromptTokens = 999
	update.Status = usage.StatusFailed
	if err := repo.Finalize(ctx, 7, event.EventID, update); err != nil {
		t.Fatal(err)
	}
	events, err := repo.ListFinal(ctx, 7, time.Time{}, "", 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("final event missing: events=%v err=%v", events, err)
	}
	if events[0].Usage == nil || events[0].Usage.PromptTokens != 5 || events[0].Status != usage.StatusCompleted {
		t.Fatalf("terminal event was rewritten: %#v", events[0])
	}
	if events, err := repo.ListFinal(ctx, 8, time.Time{}, "", 10); err != nil || len(events) != 0 {
		t.Fatalf("cross-tenant usage leaked: events=%v err=%v", events, err)
	}
	// The late final is discoverable by its fresh finalization cursor even
	// though its started_at and local ID are old.
	events, err = repo.ListFinal(ctx, 7, finished.Add(-time.Second), "", 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("late final was skipped by cursor: events=%v err=%v", events, err)
	}
	// Use the exact returned database timestamp for the tie-break assertion.
	last := events[0]
	final, err := repo.ListFinal(ctx, 7, last.FinishedAt.UTC(), last.EventID, 10)
	if err != nil || len(final) != 0 {
		t.Fatalf("exact cursor did not exclude its last row: events=%v err=%v", final, err)
	}
}
