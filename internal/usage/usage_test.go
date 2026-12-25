package usage

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

type memoryRepository struct {
	sync.Mutex
	events map[string]*Event
}

func newMemoryRepository() *memoryRepository {
	return &memoryRepository{events: make(map[string]*Event)}
}

func (r *memoryRepository) Create(_ context.Context, event *Event) error {
	r.Lock()
	defer r.Unlock()
	copy := *event
	r.events[event.EventID] = &copy
	return nil
}

func (r *memoryRepository) Finalize(_ context.Context, tenantID uint64, eventID string, update FinalUpdate) error {
	r.Lock()
	defer r.Unlock()
	event := r.events[eventID]
	if event == nil || event.TenantID != tenantID {
		return nil
	}
	if event.Status == StatusStarted {
		event.Status = update.Status
		event.Usage = update.Usage
		event.UsageReported = update.UsageReported
		event.Metrics = update.Metrics
		event.ErrorCode = update.ErrorCode
		event.FinishedAt = &update.FinishedAt
	}
	return nil
}

func (r *memoryRepository) ListFinal(context.Context, uint64, time.Time, string, int) ([]*Event, error) {
	return nil, nil
}

func (r *memoryRepository) ListStaleStarted(context.Context, uint64, time.Time, int) ([]*Event, error) {
	return nil, nil
}

func TestAttributionRoundTripAndTenantBinding(t *testing.T) {
	now := time.Now().UTC()
	original := &Attribution{
		TenantID: 42, TicketID: "ticket-1", OrganizationID: "org-1", AccountID: "account-1",
		OperationID: "operation-1", OperationType: "agent_turn", RunID: "run-1",
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	ticket, err := SealAttribution(original, "test-only-secret")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(ticket, "org-1") || strings.Contains(ticket, "account-1") {
		t.Fatal("attribution payload is not opaque")
	}
	verified, err := VerifyAttribution(ticket, "test-only-secret", 42, now)
	if err != nil {
		t.Fatal(err)
	}
	if verified.AccountID != "account-1" || verified.OperationID != "operation-1" {
		t.Fatalf("unexpected attribution: %#v", verified)
	}
	if _, err := VerifyAttribution(ticket, "test-only-secret", 43, now); err == nil {
		t.Fatal("cross-tenant attribution was accepted")
	}
	if _, err := VerifyAttribution(ticket, "wrong-secret", 42, now); err == nil {
		t.Fatal("forged attribution was accepted")
	}
	if _, err := VerifyAttribution(ticket, "test-only-secret", 42, now.Add(2*time.Hour)); err == nil {
		t.Fatal("expired attribution was accepted")
	}
}

func TestAttributionFieldWidthsMatchUsageEventStorage(t *testing.T) {
	now := time.Now().UTC()
	identity := strings.Repeat("i", 255)
	original := &Attribution{
		TenantID: 42, TicketID: identity, OrganizationID: identity, AccountID: identity,
		OperationID: identity, OperationType: strings.Repeat("o", 96), RunID: identity,
		AgentID: identity, KnowledgeBaseID: identity, DocumentID: identity,
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}
	ticket, err := SealAttribution(original, "test-only-secret")
	if err != nil {
		t.Fatal(err)
	}
	verified, err := VerifyAttribution(ticket, "test-only-secret", 42, now)
	if err != nil {
		t.Fatal(err)
	}
	if verified.OperationType != original.OperationType || verified.KnowledgeBaseID != identity {
		t.Fatalf("maximum-width attribution changed during round trip: %#v", verified)
	}
	original.OperationType = strings.Repeat("o", 97)
	if _, err := SealAttribution(original, "test-only-secret"); err == nil {
		t.Fatal("operation_type wider than model_usage_events was accepted")
	}
	original.OperationType = "agent_turn"
	original.OrganizationID = identity + "i"
	if _, err := SealAttribution(original, "test-only-secret"); err == nil {
		t.Fatal("identity wider than model_usage_events was accepted")
	}
}
func TestRestoreTaskAttributionUsesTheHTTPFieldContract(t *testing.T) {
	original := &Attribution{
		TenantID: 42, TicketID: "ticket-1", OrganizationID: "org-1",
		OperationID: "operation-1", OperationType: strings.Repeat("o", 96),
	}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := RestoreTaskAttribution(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if AttributionFromContext(ctx).OperationType != original.OperationType {
		t.Fatal("restored operation_type changed")
	}
	original.OperationType = strings.Repeat("o", 97)
	raw, _ = json.Marshal(original)
	if _, err := RestoreTaskAttribution(context.Background(), raw); err == nil {
		t.Fatal("async restore accepted operation_type wider than the HTTP contract")
	}
	original.OperationType = "agent_turn"
	original.TenantID = 0
	raw, _ = json.Marshal(original)
	if _, err := RestoreTaskAttribution(context.Background(), raw); err == nil {
		t.Fatal("async restore accepted an empty tenant")
	}
}
func TestRequestFactsCountsConcreteProtocolSlices(t *testing.T) {
	type imageURL struct {
		URL string `json:"url"`
	}
	type contentPart struct {
		Type     string    `json:"type"`
		ImageURL *imageURL `json:"image_url,omitempty"`
	}
	type message struct {
		Role    string        `json:"role"`
		Content []contentPart `json:"content"`
	}
	facts := RequestFacts(map[string]any{
		"input":     []string{"first", "second"},
		"documents": []struct{ Text string }{{Text: "one"}, {Text: "two"}, {Text: "three"}},
		"messages": []message{{Role: "user", Content: []contentPart{
			{Type: "text"}, {Type: "image_url", ImageURL: &imageURL{URL: "not-retained"}},
		}}},
	})
	if metricNumber(facts, "input_items") != 2 || metricNumber(facts, "documents") != 3 ||
		metricNumber(facts, "messages") != 1 || metricNumber(facts, "images") != 1 {
		t.Fatalf("concrete protocol slices were not counted: %#v", facts)
	}
}

func TestExtractResponseUsesProviderCountsNotTextEstimates(t *testing.T) {
	raw := []byte(`{"data":[{"embedding":[0.1,0.2]}],"usage":{"total_tokens":17}}`)
	usage, _ := ExtractResponse(raw, "embedding")
	if usage == nil || usage.PromptTokens != 17 || usage.TotalTokens != 17 {
		t.Fatalf("unexpected embedding usage: %#v", usage)
	}
	// The original protocol discards usage after decoding vectors. Metering at
	// the transport boundary preserves it without estimating from input text.
}

func TestExtractStreamUsageMergesSnapshotsByMaximum(t *testing.T) {
	raw := []byte("data: {\"choices\":[],\"usage\":null}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":2,\"total_tokens\":13}}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7,\"total_tokens\":18}}\n\n")
	usage, _ := ExtractResponse(raw, "chat")
	if usage == nil || usage.PromptTokens != 11 || usage.CompletionTokens != 7 || usage.TotalTokens != 18 {
		t.Fatalf("unexpected stream usage: %#v", usage)
	}
}

func TestExtractAnthropicCacheAndASRDuration(t *testing.T) {
	raw := []byte(`{"duration":12.5,"usage":{"input_tokens":20,"output_tokens":4,"cache_read_input_tokens":8,"cache_creation_input_tokens":3,"seconds":12.5}}`)
	usage, metrics := ExtractResponse(raw, "asr")
	if usage == nil || usage.PromptTokens != 20 || usage.CompletionTokens != 4 || usage.TotalTokens != 24 {
		t.Fatalf("unexpected usage: %#v", usage)
	}
	if usage.CacheReadTokens != 8 || usage.CacheWriteTokens != 3 || !usage.CacheReported {
		t.Fatalf("cache usage was not preserved: %#v", usage)
	}
	if metricNumber(metrics, "duration_seconds") != 12.5 {
		t.Fatalf("duration was not preserved: %#v", metrics)
	}
}

func TestExtractResponseDistinguishesReportedZeroCacheFromMissing(t *testing.T) {
	reported := []struct {
		name string
		raw  string
	}{
		{"OpenAI nested zero", `{"usage":{"prompt_tokens":46,"completion_tokens":2,"total_tokens":48,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":0}}}`},
		{"OpenAI top-level zero", `{"usage":{"prompt_tokens":46,"completion_tokens":2,"total_tokens":48,"cached_tokens":0}}`},
		{"DeepSeek explicit miss", `{"usage":{"prompt_tokens":46,"completion_tokens":2,"total_tokens":48,"prompt_cache_hit_tokens":0,"prompt_cache_miss_tokens":46}}`},
		{"Anthropic zero", `{"usage":{"input_tokens":20,"output_tokens":4,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}`},
	}
	for _, test := range reported {
		t.Run(test.name, func(t *testing.T) {
			usage, _ := ExtractResponse([]byte(test.raw), "chat")
			if usage == nil || !usage.CacheReported || usage.CacheReadTokens != 0 || usage.CacheWriteTokens != 0 {
				t.Fatalf("explicit zero cache fields were treated as unreported: %#v", usage)
			}
		})
	}
	usage, _ := ExtractResponse([]byte(`{"usage":{"prompt_tokens":46,"completion_tokens":2,"total_tokens":48}}`), "chat")
	if usage == nil || usage.CacheReported {
		t.Fatalf("absent cache fields were guessed as reported zero: %#v", usage)
	}
}

func TestResponseBodyEarlyCloseIsNotSuccessfulZeroUsage(t *testing.T) {
	repo := newMemoryRepository()
	restore := SetRepository(repo)
	defer restore()
	// Exercise Call directly here; the HTTP integration test supplies the real
	// tenant context key. This test focuses on the terminal state machine.
	call := &Call{repo: repo, tenantID: 1, eventID: "event-1", service: "chat"}
	repo.events["event-1"] = &Event{EventID: "event-1", TenantID: 1, Status: StatusStarted}
	body := TrackResponseBody(&partialReadCloser{}, call)
	buffer := make([]byte, 4)
	_, _ = body.Read(buffer)
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	event := repo.events["event-1"]
	if event.Status != StatusFailed || event.ErrorCode != "response_closed_early" || event.UsageReported {
		t.Fatalf("early close was incorrectly settled: %#v", event)
	}
}

func TestResponseBodyCloseAfterSSETerminatorIsCompleted(t *testing.T) {
	repo := newMemoryRepository()
	restore := SetRepository(repo)
	defer restore()
	call := &Call{repo: repo, tenantID: 1, eventID: "event-done", service: "chat"}
	repo.events["event-done"] = &Event{EventID: "event-done", TenantID: 1, Status: StatusStarted}
	body := TrackResponseBody(&terminalSSEReadCloser{}, call)
	buffer := make([]byte, 1024)
	if _, err := body.Read(buffer); err != nil {
		t.Fatal(err)
	}
	// The protocol consumer returns at [DONE] and closes without another Read,
	// so no socket EOF is observed by the tracking wrapper.
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	event := repo.events["event-done"]
	if event.Status != StatusCompleted || event.ErrorCode != "" || !event.UsageReported ||
		event.Usage == nil || event.Usage.PromptTokens != 46 || event.Usage.CompletionTokens != 2 ||
		!event.Usage.CacheReported {
		t.Fatalf("logical SSE completion was treated as an early close: %#v", event)
	}
}

type terminalSSEReadCloser struct{ read bool }

func (r *terminalSSEReadCloser) Read(p []byte) (int, error) {
	if r.read {
		return 0, nil
	}
	r.read = true
	raw := []byte("data: {\"usage\":{\"prompt_tokens\":46,\"completion_tokens\":2,\"total_tokens\":48,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\ndata: [DONE]\n")
	return copy(p, raw), nil
}

func (r *terminalSSEReadCloser) Close() error { return nil }

type partialReadCloser struct{ read bool }

func (r *partialReadCloser) Read(p []byte) (int, error) {
	if r.read {
		return 0, nil // deliberately no EOF: caller may abandon the stream.
	}
	r.read = true
	copy(p, []byte("data"))
	return 4, nil
}
func (r *partialReadCloser) Close() error { return nil }
