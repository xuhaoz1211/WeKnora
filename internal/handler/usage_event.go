package handler

import (
	"net/http"
	"strconv"
	"time"

	"github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/usage"
	"github.com/gin-gonic/gin"
)

// UsageEventHandler exposes only the tenant-scoped integration feed. It is not
// a browser billing API: HomeClaw pulls these facts with its full-access key
// and performs its own model-price lookup and organization settlement.
type UsageEventHandler struct {
	repo usage.Repository
}

func NewUsageEventHandler(repo usage.Repository) *UsageEventHandler {
	return &UsageEventHandler{repo: repo}
}

type usageCursor struct {
	FinishedAt time.Time `json:"finished_at"`
	EventID    string    `json:"event_id"`
}

type usageEventListResponse struct {
	Success    bool           `json:"success"`
	Data       []*usage.Event `json:"data"`
	NextCursor *usageCursor   `json:"next_cursor,omitempty"`
	HasMore    bool           `json:"has_more"`
}

func (h *UsageEventHandler) requireIntegration(c *gin.Context) (uint64, bool) {
	ctx := c.Request.Context()
	tenantID, ok := types.TenantIDFromContext(ctx)
	scope, scoped := types.TenantAPIKeyScopeFromContext(ctx)
	if !ok || tenantID == 0 || !scoped || scope.IsPlatform() || !scope.FullAccess {
		_ = c.Error(errors.NewForbiddenError("usage export requires a full-access tenant API key"))
		return 0, false
	}
	return tenantID, true
}

// List returns terminal facts ordered by their finalization cursor. Started
// rows are deliberately absent so a slow old request cannot be skipped by a
// creation-sequence cursor; it appears here with a fresh FinishedAt when done.
func (h *UsageEventHandler) List(c *gin.Context) {
	tenantID, ok := h.requireIntegration(c)
	if !ok {
		return
	}
	var after time.Time
	if raw := c.Query("after_time"); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			_ = c.Error(errors.NewBadRequestError("after_time must be RFC3339"))
			return
		}
		after = parsed.UTC()
	}
	afterEventID := c.Query("after_event_id")
	if !after.IsZero() && len(afterEventID) > 64 {
		_ = c.Error(errors.NewBadRequestError("invalid after_event_id"))
		return
	}
	limit := 500
	if raw := c.Query("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 1000 {
			_ = c.Error(errors.NewBadRequestError("limit must be between 1 and 1000"))
			return
		}
		limit = parsed
	}
	events, err := h.repo.ListFinal(c.Request.Context(), tenantID, after, afterEventID, limit+1)
	if err != nil {
		logger.ErrorWithFields(c.Request.Context(), err, map[string]any{"tenant_id": tenantID})
		_ = c.Error(errors.NewInternalServerError("failed to list model usage events"))
		return
	}
	hasMore := len(events) > limit
	if hasMore {
		events = events[:limit]
	}
	response := usageEventListResponse{Success: true, Data: events, HasMore: hasMore}
	if len(events) > 0 {
		last := events[len(events)-1]
		response.NextCursor = &usageCursor{FinishedAt: last.FinishedAt.UTC(), EventID: last.EventID}
	}
	c.JSON(http.StatusOK, response)
}

// Stale returns requests whose finalization write did not arrive. They remain
// unsettled, never silently converted into successful zero-usage rows.
func (h *UsageEventHandler) Stale(c *gin.Context) {
	tenantID, ok := h.requireIntegration(c)
	if !ok {
		return
	}
	olderThanSeconds := 300
	if raw := c.Query("older_than_seconds"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 60 || parsed > 86400 {
			_ = c.Error(errors.NewBadRequestError("older_than_seconds must be between 60 and 86400"))
			return
		}
		olderThanSeconds = parsed
	}
	events, err := h.repo.ListStaleStarted(
		c.Request.Context(), tenantID, time.Now().UTC().Add(-time.Duration(olderThanSeconds)*time.Second), 200,
	)
	if err != nil {
		logger.ErrorWithFields(c.Request.Context(), err, map[string]any{"tenant_id": tenantID})
		_ = c.Error(errors.NewInternalServerError("failed to list incomplete model usage events"))
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": events})
}
