package vlm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/usage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// WeKnoraCloud VLM talks to the hosted endpoint over a raw HTTP client rather
// than api.Endpoint, so its metering is pinned here: one event per vendor
// request, usage taken from the vendor's own response fields only.

type vlmUsageRepository struct {
	mu        sync.Mutex
	events    []*usage.Event
	updates   map[string]usage.FinalUpdate
	createErr error
}

func newVlmUsageRepository() *vlmUsageRepository {
	return &vlmUsageRepository{updates: make(map[string]usage.FinalUpdate)}
}

func (r *vlmUsageRepository) Create(_ context.Context, event *usage.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.createErr != nil {
		return r.createErr
	}
	copy := *event
	r.events = append(r.events, &copy)
	return nil
}

func (r *vlmUsageRepository) Finalize(_ context.Context, _ uint64, eventID string, update usage.FinalUpdate) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates[eventID] = update
	return nil
}

func (r *vlmUsageRepository) ListFinal(context.Context, uint64, time.Time, string, int) ([]*usage.Event, error) {
	return nil, nil
}

func (r *vlmUsageRepository) ListStaleStarted(context.Context, uint64, time.Time, int) ([]*usage.Event, error) {
	return nil, nil
}

func vlmTenantContext() context.Context {
	return context.WithValue(context.Background(), types.TenantIDContextKey, uint64(7))
}

func TestWeKnoraCloudVLMRecordsVendorUsage(t *testing.T) {
	repo := newVlmUsageRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"a red circle on white"}}],
			"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`)
	}))
	defer server.Close()

	v := newTestWeKnoraCloudVLM(server.URL, server.Client())
	v.modelID = "vlm-row"

	content, err := v.Predict(vlmTenantContext(), [][]byte{[]byte("png-bytes")}, "describe")
	require.NoError(t, err)
	require.Equal(t, "a red circle on white", content)

	require.Len(t, repo.events, 1)
	event := repo.events[0]
	assert.Equal(t, "vlm", event.Service)
	assert.Equal(t, "vlm-row", event.ModelID)
	assert.Equal(t, "test-model", event.ModelName)
	assert.EqualValues(t, 1, event.Metrics["images"])
	assert.EqualValues(t, 1, event.Metrics["messages"])

	update := repo.updates[event.EventID]
	require.NotNil(t, update.Usage)
	assert.Equal(t, 11, update.Usage.PromptTokens)
	assert.Equal(t, 7, update.Usage.CompletionTokens)
	assert.Equal(t, 18, update.Usage.TotalTokens)
	assert.Equal(t, usage.StatusCompleted, update.Status)
	assert.True(t, update.UsageReported)
}

func TestWeKnoraCloudVLMFailureIsRecorded(t *testing.T) {
	repo := newVlmUsageRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "model overloaded", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	v := newTestWeKnoraCloudVLM(server.URL, server.Client())
	_, err := v.Predict(vlmTenantContext(), nil, "describe")
	require.Error(t, err)

	require.Len(t, repo.events, 1)
	update := repo.updates[repo.events[0].EventID]
	assert.Equal(t, usage.StatusFailed, update.Status)
	assert.Nil(t, update.Usage)
}

func TestWeKnoraCloudVLMRegistrationFailureBlocksRequest(t *testing.T) {
	repo := newVlmUsageRepository()
	repo.createErr = errors.New("database unavailable")
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("paid VLM request must not run when usage registration fails")
	}))
	defer server.Close()

	v := newTestWeKnoraCloudVLM(server.URL, server.Client())
	_, err := v.Predict(vlmTenantContext(), [][]byte{[]byte("png-bytes")}, "describe")
	require.ErrorContains(t, err, "register model usage")
	require.Empty(t, repo.events)
}
