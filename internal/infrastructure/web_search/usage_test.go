package web_search

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/usage"
	"github.com/stretchr/testify/require"
)

type usageMemoryRepository struct {
	mu        sync.Mutex
	events    []*usage.Event
	updates   map[string]usage.FinalUpdate
	createErr error
}

func newUsageMemoryRepository() *usageMemoryRepository {
	return &usageMemoryRepository{updates: make(map[string]usage.FinalUpdate)}
}

func (r *usageMemoryRepository) Create(_ context.Context, event *usage.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.createErr != nil {
		return r.createErr
	}
	copy := *event
	r.events = append(r.events, &copy)
	return nil
}

func (r *usageMemoryRepository) Finalize(_ context.Context, _ uint64, eventID string, update usage.FinalUpdate) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates[eventID] = update
	return nil
}

func (r *usageMemoryRepository) ListFinal(context.Context, uint64, time.Time, string, int) ([]*usage.Event, error) {
	return nil, nil
}

func (r *usageMemoryRepository) ListStaleStarted(context.Context, uint64, time.Time, int) ([]*usage.Event, error) {
	return nil, nil
}

func meteredContext() context.Context {
	return context.WithValue(context.Background(), types.TenantIDContextKey, uint64(7))
}

func TestBraveSearchRecordsOneEventPerProviderRequest(t *testing.T) {
	repo := newUsageMemoryRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	p := &BraveProvider{apiKey: "test-subscription", client: &http.Client{Transport: braveTransport(
		func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
				`{"web":{"results":[{"title":"One","url":"https://example.com/one","description":"Snippet"}]}}`))}, nil
		},
	)}}
	results, err := p.Search(meteredContext(), types.WebSearchRequest{Query: "rust & go", MaxResults: 5})
	require.NoError(t, err)
	require.Len(t, results, 1)

	require.Len(t, repo.events, 1)
	event := repo.events[0]
	require.Equal(t, "web_search", event.Service)
	require.Equal(t, "brave", event.ModelName)
	require.Equal(t, uint64(7), event.TenantID)
	require.EqualValues(t, 1, event.Metrics["queries"])
	require.EqualValues(t, 5, event.Metrics["max_results"])

	update := repo.updates[event.EventID]
	require.Equal(t, usage.StatusCompleted, update.Status)
	require.EqualValues(t, 1, update.Metrics["results"], "returned result count is the real unit")
}

func TestBraveSearchFailureIsRecorded(t *testing.T) {
	repo := newUsageMemoryRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	p := &BraveProvider{apiKey: "test-subscription", client: &http.Client{Transport: braveTransport(
		func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader("quota"))}, nil
		},
	)}}
	_, err := p.Search(meteredContext(), types.WebSearchRequest{Query: "q"})
	require.Error(t, err)

	require.Len(t, repo.events, 1)
	update := repo.updates[repo.events[0].EventID]
	require.Equal(t, usage.StatusFailed, update.Status)
	require.Equal(t, "http_429", update.ErrorCode)
}

func TestMeteredSearchRegistrationFailureBlocksProvider(t *testing.T) {
	repo := newUsageMemoryRepository()
	repo.createErr = errors.New("database unavailable")
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	p := &BraveProvider{apiKey: "test-subscription", client: &http.Client{Transport: braveTransport(
		func(r *http.Request) (*http.Response, error) {
			t.Error("paid search must not run when usage registration fails")
			return nil, errors.New("unexpected")
		},
	)}}
	_, err := p.Search(meteredContext(), types.WebSearchRequest{Query: "q"})
	require.ErrorContains(t, err, "register web search usage")
	require.Empty(t, repo.events)
}

func TestDeepSeekFetchRecordsOneEventPerRequest(t *testing.T) {
	repo := newUsageMemoryRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	p := &DeepSeekProvider{
		apiKey:      "key",
		baseURL:     "http://deepseek.local",
		checkTarget: func(string) error { return nil },
		client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
				`{"title":"Page","content":"readable text"}`))}, nil
		})},
	}
	page, err := p.Fetch(meteredContext(), "https://example.com/article")
	require.NoError(t, err)
	require.Equal(t, "readable text", page.Content)

	require.Len(t, repo.events, 1)
	event := repo.events[0]
	require.Equal(t, "web_fetch", event.Service)
	require.Equal(t, "deepseek", event.ModelName)
	update := repo.updates[event.EventID]
	require.Equal(t, usage.StatusCompleted, update.Status)
	require.EqualValues(t, len("readable text"), update.Metrics["content_chars"])
}

func TestDeepSeekSearchRecordsVendorRequest(t *testing.T) {
	repo := newUsageMemoryRepository()
	restore := usage.SetRepository(repo)
	t.Cleanup(restore)

	p := &DeepSeekProvider{
		apiKey:  "key",
		baseURL: "http://deepseek.local",
		client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
				`{"results":[{"title":"R","url":"https://example.com","summary":"S"}]}`))}, nil
		})},
	}
	results, err := p.Search(meteredContext(), types.WebSearchRequest{Query: "q", MaxResults: 3})
	require.NoError(t, err)
	require.Len(t, results, 1)

	require.Len(t, repo.events, 1)
	event := repo.events[0]
	require.Equal(t, "web_search", event.Service)
	update := repo.updates[event.EventID]
	require.Equal(t, usage.StatusCompleted, update.Status)
	require.EqualValues(t, 1, update.Metrics["results"])
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
