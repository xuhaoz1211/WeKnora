package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/usage"
)

type endpointUsageRepository struct {
	sync.Mutex
	events    []*usage.Event
	updates   map[string]usage.FinalUpdate
	createErr error
}

func newEndpointUsageRepository() *endpointUsageRepository {
	return &endpointUsageRepository{updates: make(map[string]usage.FinalUpdate)}
}
func (r *endpointUsageRepository) Create(_ context.Context, event *usage.Event) error {
	r.Lock()
	defer r.Unlock()
	if r.createErr != nil {
		return r.createErr
	}
	copy := *event
	r.events = append(r.events, &copy)
	return nil
}
func (r *endpointUsageRepository) Finalize(_ context.Context, _ uint64, eventID string, update usage.FinalUpdate) error {
	r.Lock()
	defer r.Unlock()
	r.updates[eventID] = update
	return nil
}
func (r *endpointUsageRepository) ListFinal(context.Context, uint64, time.Time, string, int) ([]*usage.Event, error) {
	return nil, nil
}
func (r *endpointUsageRepository) ListStaleStarted(context.Context, uint64, time.Time, int) ([]*usage.Event, error) {
	return nil, nil
}

func usageTestContext() context.Context {
	return context.WithValue(context.Background(), types.TenantIDContextKey, uint64(42))
}

func TestEndpointMetersActualResponseUsageAndAttribution(t *testing.T) {
	repo := newEndpointUsageRepository()
	restore := usage.SetRepository(repo)
	defer restore()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[],"usage":{"total_tokens":23}}`)
	}))
	defer server.Close()

	now := time.Now().UTC()
	ctx := usage.WithAttribution(usageTestContext(), &usage.Attribution{
		TenantID: 42, TicketID: "ticket", OrganizationID: "org", AccountID: "member",
		OperationID: "op", OperationType: "document_index", IssuedAt: now, ExpiresAt: now.Add(time.Hour),
	})
	endpoint := Endpoint{Client: server.Client(), ModelID: "model-row", Model: "vendor-model"}
	var decoded map[string]any
	err := endpoint.PostJSON(ctx, server.URL+"/v1/embeddings", map[string]any{
		"model": "vendor-model", "input": []any{"private text is not a billing fact"},
	}, &decoded)
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.events) != 1 {
		t.Fatalf("got %d events, want 1", len(repo.events))
	}
	event := repo.events[0]
	if event.AccountID != "member" || event.OrganizationID != "org" || event.Service != "embedding" {
		t.Fatalf("attribution or service missing: %#v", event)
	}
	update := repo.updates[event.EventID]
	if update.Status != usage.StatusCompleted || update.Usage == nil || update.Usage.PromptTokens != 23 {
		t.Fatalf("provider usage not preserved: %#v", update)
	}
	if update.Metrics["input_items"] != float64(1) || update.Metrics["calls"] != float64(1) {
		t.Fatalf("request units missing: start=%#v final=%#v", event.Metrics, update.Metrics)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestEndpointRetryCreatesOneEventPerProviderAttempt(t *testing.T) {
	repo := newEndpointUsageRepository()
	restore := usage.SetRepository(repo)
	defer restore()
	var attempts atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if attempts.Add(1) == 1 {
			return nil, errors.New("connection reset")
		}
		return &http.Response{
			StatusCode: 200, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(`{"data":[],"usage":{"total_tokens":9}}`)),
		}, nil
	})}
	endpoint := Endpoint{Client: client, ModelID: "model-row", Model: "vendor-model"}
	var decoded map[string]any
	err := endpoint.PostJSONWithRetry(usageTestContext(), "http://127.0.0.1/v1/embeddings", map[string]any{
		"input": []any{"one"},
	}, &decoded, RetryPolicy{MaxRetries: 1}, "embedding")
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.events) != 2 || len(repo.updates) != 2 {
		t.Fatalf("retry did not produce two independent facts: events=%d finals=%d", len(repo.events), len(repo.updates))
	}
	statuses := map[string]bool{}
	for _, update := range repo.updates {
		statuses[update.Status] = true
	}
	if !statuses[usage.StatusFailed] || !statuses[usage.StatusCompleted] {
		t.Fatalf("unexpected attempt statuses: %#v", statuses)
	}
}

func TestEndpointTruncatedRetryFinalizesEveryProviderAttempt(t *testing.T) {
	repo := newEndpointUsageRepository()
	restore := usage.SetRepository(repo)
	defer restore()
	var attempts atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body io.ReadCloser
		if attempts.Add(1) == 1 {
			body = io.NopCloser(&truncatedReader{})
		} else {
			body = io.NopCloser(strings.NewReader(`{"data":[],"usage":{"total_tokens":11}}`))
		}
		return &http.Response{
			StatusCode: 200, Header: make(http.Header), Request: req, Body: body,
		}, nil
	})}
	endpoint := Endpoint{Client: client, ModelID: "model-row", Model: "vendor-model"}
	var decoded map[string]any
	err := endpoint.PostJSONWithRetry(usageTestContext(), "http://127.0.0.1/v1/embeddings", map[string]any{
		"input": []any{"one"},
	}, &decoded, RetryPolicy{MaxRetries: 1}, "embedding")
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.events) != 2 || len(repo.updates) != 2 {
		t.Fatalf("truncated retry left an unfinished event: events=%d finals=%d", len(repo.events), len(repo.updates))
	}
	first := repo.updates[repo.events[0].EventID]
	second := repo.updates[repo.events[1].EventID]
	if first.Status != usage.StatusFailed || first.ErrorCode != "read_response" {
		t.Fatalf("truncated attempt was not finalized as a read failure: %#v", first)
	}
	if second.Status != usage.StatusCompleted || second.Usage == nil || second.Usage.TotalTokens != 11 {
		t.Fatalf("successful retry was not finalized with provider usage: %#v", second)
	}
}

type truncatedReader struct{}

func (*truncatedReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestEndpointRefusesProviderCallWhenUsageCannotBeRegistered(t *testing.T) {
	repo := newEndpointUsageRepository()
	repo.createErr = errors.New("database unavailable")
	restore := usage.SetRepository(repo)
	defer restore()
	var providerCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		providerCalls.Add(1)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()
	endpoint := Endpoint{Client: server.Client(), Model: "vendor-model"}
	var decoded map[string]any
	if err := endpoint.PostJSON(usageTestContext(), server.URL+"/v1/embeddings", map[string]any{}, &decoded); err == nil {
		t.Fatal("provider call proceeded without a durable usage event")
	}
	if providerCalls.Load() != 0 {
		t.Fatal("paid provider was called before usage registration")
	}
}
