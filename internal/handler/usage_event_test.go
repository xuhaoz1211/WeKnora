package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/usage"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type usageFeedRepository struct {
	events      []*usage.Event
	stale       []*usage.Event
	tenantID    uint64
	after       time.Time
	afterID     string
	limit       int
	staleBefore time.Time
}

func (r *usageFeedRepository) Create(context.Context, *usage.Event) error { return nil }
func (r *usageFeedRepository) Finalize(context.Context, uint64, string, usage.FinalUpdate) error {
	return nil
}
func (r *usageFeedRepository) ListFinal(_ context.Context, tenantID uint64, after time.Time,
	afterID string, limit int) ([]*usage.Event, error) {
	r.tenantID, r.after, r.afterID, r.limit = tenantID, after, afterID, limit
	return r.events, nil
}
func (r *usageFeedRepository) ListStaleStarted(_ context.Context, tenantID uint64,
	before time.Time, limit int) ([]*usage.Event, error) {
	r.tenantID, r.staleBefore, r.limit = tenantID, before, limit
	return r.stale, nil
}

func TestUsageEventFeedRequiresFullAccessTenantIntegration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	finished := time.Now().UTC()
	for _, tc := range []struct {
		name  string
		scope *types.TenantAPIKeyScope
		want  int
	}{
		{name: "full access", scope: &types.TenantAPIKeyScope{FullAccess: true}, want: http.StatusOK},
		{name: "scoped key", scope: &types.TenantAPIKeyScope{}, want: http.StatusForbidden},
		{name: "JWT browser", want: http.StatusForbidden},
		{name: "platform key", scope: &types.TenantAPIKeyScope{FullAccess: true,
			ScopeType: types.APIKeyScopePlatform}, want: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &usageFeedRepository{events: []*usage.Event{{EventID: "event-1", TenantID: 7,
				Service: "chat", Status: usage.StatusCompleted, FinishedAt: &finished}}}
			router := usageFeedRouter(repo, tc.scope)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/events?limit=1", nil))
			assert.Equal(t, tc.want, response.Code)
			if tc.want == http.StatusOK {
				assert.Equal(t, uint64(7), repo.tenantID)
				assert.Equal(t, 2, repo.limit, "handler asks for limit+1 to determine has_more")
				var body struct {
					Success bool  `json:"success"`
					HasMore bool  `json:"has_more"`
					Data    []any `json:"data"`
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
				assert.True(t, body.Success)
				assert.Len(t, body.Data, 1)
			}
		})
	}
}

func TestUsageEventFeedCursorPaginationAndStale(t *testing.T) {
	gin.SetMode(gin.TestMode)
	finished := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	repo := &usageFeedRepository{events: []*usage.Event{
		{EventID: "event-1", TenantID: 7, Service: "chat", Status: usage.StatusCompleted, FinishedAt: &finished},
		{EventID: "event-2", TenantID: 7, Service: "chat", Status: usage.StatusCompleted, FinishedAt: &finished},
	}, stale: []*usage.Event{{EventID: "event-stale", TenantID: 7, Status: usage.StatusStarted}}}
	router := usageFeedRouter(repo, &types.TenantAPIKeyScope{FullAccess: true})
	after := url.QueryEscape(finished.Add(-time.Second).Format(time.RFC3339Nano))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/events?limit=1&after_time="+after+"&after_event_id=previous", nil))
	require.Equal(t, http.StatusOK, response.Code)
	assert.Equal(t, "previous", repo.afterID)
	var body struct {
		HasMore    bool           `json:"has_more"`
		Data       []*usage.Event `json:"data"`
		NextCursor struct {
			EventID string `json:"event_id"`
		} `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	assert.True(t, body.HasMore)
	require.Len(t, body.Data, 1)
	assert.Equal(t, "event-1", body.NextCursor.EventID)

	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/stale?older_than_seconds=300", nil))
	assert.Equal(t, http.StatusOK, response.Code)
	assert.Equal(t, 200, repo.limit)
	assert.Contains(t, response.Body.String(), "event-stale")
}

func usageFeedRouter(repo usage.Repository, scope *types.TenantAPIKeyScope) *gin.Engine {
	router := gin.New()
	router.Use(middleware.ErrorHandler(), func(c *gin.Context) {
		ctx := context.WithValue(c.Request.Context(), types.TenantIDContextKey, uint64(7))
		if scope != nil {
			ctx = types.WithTenantAPIKeyScope(ctx, *scope)
		}
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	h := handler.NewUsageEventHandler(repo)
	router.GET("/events", h.List)
	router.GET("/stale", h.Stale)
	return router
}
