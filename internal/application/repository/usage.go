package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Tencent/WeKnora/internal/usage"
	"gorm.io/gorm"
)

type usageRepository struct {
	db *gorm.DB
}

func NewUsageRepository(db *gorm.DB) usage.Repository {
	return &usageRepository{db: db}
}

func (r *usageRepository) Create(ctx context.Context, event *usage.Event) error {
	if event == nil || event.TenantID == 0 || event.EventID == "" {
		return errors.New("invalid model usage event")
	}
	return r.db.WithContext(ctx).Create(event).Error
}

func (r *usageRepository) Finalize(
	ctx context.Context, tenantID uint64, eventID string, update usage.FinalUpdate,
) error {
	if tenantID == 0 || eventID == "" || update.FinishedAt.IsZero() {
		return errors.New("invalid model usage finalization")
	}
	switch update.Status {
	case usage.StatusCompleted, usage.StatusFailed, usage.StatusUsageMissing:
	default:
		return fmt.Errorf("invalid model usage terminal status %q", update.Status)
	}
	result := r.db.WithContext(ctx).Model(&usage.Event{}).
		Where("tenant_id = ? AND event_id = ? AND status = ?", tenantID, eventID, usage.StatusStarted).
		Updates(map[string]any{
			"status":         update.Status,
			"usage_reported": update.UsageReported,
			"usage":          update.Usage,
			"metrics":        update.Metrics,
			"error_code":     update.ErrorCode,
			"finished_at":    update.FinishedAt,
			"updated_at":     time.Now().UTC(),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		// EOF and Close can race. An already finalized row is success; a
		// missing row or cross-tenant ID is not.
		var count int64
		if err := r.db.WithContext(ctx).Model(&usage.Event{}).
			Where("tenant_id = ? AND event_id = ?", tenantID, eventID).
			Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return gorm.ErrRecordNotFound
		}
	}
	return nil
}

func (r *usageRepository) ListFinal(
	ctx context.Context, tenantID uint64, after time.Time, afterEventID string, limit int,
) ([]*usage.Event, error) {
	if limit <= 0 || limit > 1001 {
		limit = 501
	}
	query := r.db.WithContext(ctx).
		Where("tenant_id = ? AND status <> ? AND finished_at IS NOT NULL", tenantID, usage.StatusStarted)
	if !after.IsZero() {
		query = query.Where("(finished_at > ? OR (finished_at = ? AND event_id > ?))", after, after, afterEventID)
	}
	var events []*usage.Event
	if err := query.Order("finished_at ASC").Order("event_id ASC").Limit(limit).Find(&events).Error; err != nil {
		return nil, err
	}
	return events, nil
}

func (r *usageRepository) ListStaleStarted(
	ctx context.Context, tenantID uint64, startedBefore time.Time, limit int,
) ([]*usage.Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	var events []*usage.Event
	if err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND status = ? AND started_at < ?", tenantID, usage.StatusStarted, startedBefore).
		Order("started_at ASC").Limit(limit).Find(&events).Error; err != nil {
		return nil, err
	}
	return events, nil
}
