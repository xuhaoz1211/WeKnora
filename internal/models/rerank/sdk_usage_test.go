package rerank

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	modelruntime "github.com/Tencent/WeKnora/internal/models/runtime"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/usage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The SDK-backed rerank vendors do not route through api.Endpoint, so their
// metering is pinned here: one event per real SDK request carrying only the
// vendor-reported usage and the real document/query units.

type sdkUsageRepository struct {
	mu        sync.Mutex
	events    []*usage.Event
	updates   map[string]usage.FinalUpdate
	createErr error
}

func newSdkUsageRepository() *sdkUsageRepository {
	return &sdkUsageRepository{updates: make(map[string]usage.FinalUpdate)}
}

func (r *sdkUsageRepository) Create(_ context.Context, event *usage.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.createErr != nil {
		return r.createErr
	}
	copy := *event
	r.events = append(r.events, &copy)
	return nil
}

func (r *sdkUsageRepository) Finalize(_ context.Context, _ uint64, eventID string, update usage.FinalUpdate) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates[eventID] = update
	return nil
}

func (r *sdkUsageRepository) ListFinal(context.Context, uint64, time.Time, string, int) ([]*usage.Event, error) {
	return nil, nil
}

func (r *sdkUsageRepository) ListStaleStarted(context.Context, uint64, time.Time, int) ([]*usage.Event, error) {
	return nil, nil
}

func sdkTenantContext() context.Context {
	return context.WithValue(context.Background(), types.TenantIDContextKey, uint64(7))
}

func TestLKEAPClientRecordsVendorUsage(t *testing.T) {
	repo := newSdkUsageRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "RunRerank", r.Header.Get("X-TC-Action"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Response":{"ScoreList":[0.9,0.1],"Usage":{"InputTokens":30,"OutputTokens":3,"TotalTokens":33},"RequestId":"r"}}`))
	}))
	defer server.Close()
	savedEndpoint, savedScheme := lkeapEndpoint, lkeapScheme
	lkeapEndpoint, lkeapScheme = strings.TrimPrefix(server.URL, "http://"), "HTTP"
	t.Cleanup(func() { lkeapEndpoint, lkeapScheme = savedEndpoint, savedScheme })

	client, err := newLKEAPClient(
		&RerankerConfig{APIKey: "AKIDxxx", AppSecret: "sk", ModelID: "rerank-row"},
		&modelruntime.Resolved{RemoteModel: "lke-reranker-base"},
	)
	require.NoError(t, err)

	got, err := client.Rerank(sdkTenantContext(), "q", []string{"d0", "d1"})
	require.NoError(t, err)
	require.Len(t, got, 2)

	require.Len(t, repo.events, 1)
	event := repo.events[0]
	assert.Equal(t, "rerank", event.Service)
	assert.Equal(t, "rerank-row", event.ModelID)
	assert.Equal(t, "lke-reranker-base", event.ModelName)
	assert.EqualValues(t, 2, event.Metrics["documents"])
	assert.EqualValues(t, 1, event.Metrics["queries"])

	update := repo.updates[event.EventID]
	require.NotNil(t, update.Usage)
	assert.Equal(t, 33, update.Usage.TotalTokens, "only the vendor-reported TotalToken is recorded")
	assert.Equal(t, 30, update.Usage.PromptTokens)
	assert.Equal(t, 3, update.Usage.CompletionTokens)
	assert.Equal(t, usage.StatusCompleted, update.Status)
	assert.True(t, update.UsageReported)
}

func TestVolcengineClientRecordsVendorUsage(t *testing.T) {
	withRerankSSRFWhitelist(t, "127.0.0.1")
	repo := newSdkUsageRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"scores":[0.9,0.1],"token_usage":41}}`))
	}))
	defer server.Close()

	client, err := newVolcengineClient(
		&RerankerConfig{APIKey: "AKLT-test", AppSecret: "secret-test", ModelID: "rerank-row"},
		&modelruntime.Resolved{BaseURL: server.URL, RemoteModel: "doubao-seed-rerank"},
	)
	require.NoError(t, err)

	got, err := client.Rerank(sdkTenantContext(), "q", []string{"d0", "d1"})
	require.NoError(t, err)
	require.Len(t, got, 2)

	require.Len(t, repo.events, 1)
	event := repo.events[0]
	assert.Equal(t, "rerank", event.Service)
	assert.Equal(t, "rerank-row", event.ModelID)
	assert.EqualValues(t, 2, event.Metrics["documents"])

	update := repo.updates[event.EventID]
	require.NotNil(t, update.Usage)
	assert.Equal(t, 41, update.Usage.TotalTokens)
	assert.Equal(t, usage.StatusCompleted, update.Status)
}

func TestVolcengineSDKRetryRecordsEachPhysicalAttempt(t *testing.T) {
	withRerankSSRFWhitelist(t, "127.0.0.1")
	repo := newSdkUsageRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":500,"message":"temporary"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"scores":[0.9],"token_usage":41}}`))
	}))
	defer server.Close()

	client, err := newVolcengineClient(
		&RerankerConfig{APIKey: "AKLT-test", AppSecret: "secret-test", ModelID: "rerank-row"},
		&modelruntime.Resolved{BaseURL: server.URL, RemoteModel: "doubao-seed-rerank"},
	)
	require.NoError(t, err)
	got, err := client.Rerank(sdkTenantContext(), "q", []string{"d0"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, 2, attempts, "the fixture must trigger the SDK's real retry path")
	require.Len(t, repo.events, 2, "one logical Rerank with two physical requests needs two events")

	first := repo.updates[repo.events[0].EventID]
	second := repo.updates[repo.events[1].EventID]
	assert.Equal(t, usage.StatusFailed, first.Status)
	assert.Equal(t, "http_500", first.ErrorCode)
	assert.Equal(t, usage.StatusCompleted, second.Status)
	require.NotNil(t, second.Usage)
	assert.Equal(t, 41, second.Usage.TotalTokens)
}

func TestLKEAPClientFailureIsRecordedWithoutUsage(t *testing.T) {
	repo := newSdkUsageRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"Response":{"Error":{"Code":"InternalError","Message":"boom"}}}`))
	}))
	defer server.Close()
	savedEndpoint, savedScheme := lkeapEndpoint, lkeapScheme
	lkeapEndpoint, lkeapScheme = strings.TrimPrefix(server.URL, "http://"), "HTTP"
	t.Cleanup(func() { lkeapEndpoint, lkeapScheme = savedEndpoint, savedScheme })

	client, err := newLKEAPClient(
		&RerankerConfig{APIKey: "AKIDxxx", AppSecret: "sk", ModelID: "rerank-row"},
		&modelruntime.Resolved{RemoteModel: "lke-reranker-base"},
	)
	require.NoError(t, err)

	_, err = client.Rerank(sdkTenantContext(), "q", []string{"d0"})
	require.Error(t, err)

	require.Len(t, repo.events, 1)
	update := repo.updates[repo.events[0].EventID]
	assert.Equal(t, usage.StatusFailed, update.Status)
	assert.Nil(t, update.Usage)
}

func TestSDKRerankRegistrationFailureBlocksProvider(t *testing.T) {
	repo := newSdkUsageRepository()
	repo.createErr = errors.New("database unavailable")
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("paid rerank must not run when usage registration fails")
	}))
	defer server.Close()
	savedEndpoint, savedScheme := lkeapEndpoint, lkeapScheme
	lkeapEndpoint, lkeapScheme = strings.TrimPrefix(server.URL, "http://"), "HTTP"
	t.Cleanup(func() { lkeapEndpoint, lkeapScheme = savedEndpoint, savedScheme })

	client, err := newLKEAPClient(
		&RerankerConfig{APIKey: "AKIDxxx", AppSecret: "sk", ModelID: "rerank-row"},
		&modelruntime.Resolved{RemoteModel: "lke-reranker-base"},
	)
	require.NoError(t, err)

	_, err = client.Rerank(sdkTenantContext(), "q", []string{"d0"})
	require.ErrorContains(t, err, "register model usage")
	require.Empty(t, repo.events)
}
