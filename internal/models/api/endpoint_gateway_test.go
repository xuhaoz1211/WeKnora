package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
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
	secutils "github.com/Tencent/WeKnora/internal/utils"
	"github.com/google/uuid"
)

// The outbound X-HomeClaw-Request-Id policy is pinned here: only a HomeClaw
// model gateway (Bearer hcwg1.<uuid>.<43 base64url>) may receive the header,
// the value is always the verified attribution operation ID, and gateway
// calls never produce a local usage event because HomeClaw's gateway vendor
// receipt is the single settlement fact.

func gatewayBearer(t *testing.T) string {
	t.Helper()
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	return "Bearer hcwg1." + uuid.NewString() + "." + base64.RawURLEncoding.EncodeToString(secret)
}

func gatewayAttributionContext(tenantID uint64, operationID string) context.Context {
	now := time.Now().UTC()
	return usage.WithAttribution(context.WithValue(context.Background(), types.TenantIDContextKey, tenantID),
		&usage.Attribution{
			TenantID: tenantID, TicketID: "ticket", OrganizationID: "org", AccountID: "member",
			OperationID: operationID, OperationType: "agent_turn",
			IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
		})
}

type capturedRequest struct {
	header         string
	idempotencyKey string
	authorization  string
}

type requestLog struct {
	mu   sync.Mutex
	hits []capturedRequest
}

func (l *requestLog) add(hit capturedRequest) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hits = append(l.hits, hit)
}

func (l *requestLog) all() []capturedRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]capturedRequest(nil), l.hits...)
}

func captureServer(t *testing.T, hits *requestLog, reply string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.add(capturedRequest{
			header:         r.Header.Get(usage.HomeClawRequestIDHeader),
			idempotencyKey: r.Header.Get(usage.IdempotencyKeyHeader),
			authorization:  r.Header.Get("Authorization"),
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
}

// allowLoopbackForSSRF follows the package idiom (response_limit_test.go):
// this file's tests run before endpoint_test.go's first Setenv, so the SSRF
// whitelist singleton must be re-armed here or every 127.0.0.1 test server is
// rejected before the request is built.
func allowLoopbackForSSRF(t *testing.T) {
	t.Helper()
	t.Setenv("SSRF_WHITELIST", "127.0.0.1")
	secutils.ResetSSRFWhitelistForTest()
	t.Cleanup(secutils.ResetSSRFWhitelistForTest)
}

func TestEndpointGatewayRequestForwardsOperationIDAndSkipsMetering(t *testing.T) {
	allowLoopbackForSSRF(t)
	repo := newEndpointUsageRepository()
	restore := usage.SetRepository(repo)
	defer restore()

	var hits requestLog
	server := captureServer(t, &hits, `{"usage":{"total_tokens":23}}`)
	defer server.Close()

	endpoint := Endpoint{Client: server.Client(), ModelID: "model-row", Model: "gw-model",
		Auth: BearerAuth(strings.TrimPrefix(gatewayBearer(t), "Bearer "))}
	var decoded map[string]any
	if err := endpoint.PostJSON(gatewayAttributionContext(42, "operation-1"), server.URL+"/v1/chat/completions",
		map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}, &decoded); err != nil {
		t.Fatal(err)
	}

	if len(repo.events) != 0 {
		t.Fatalf("gateway call produced a local usage event: %#v", repo.events)
	}
	seen := hits.all()
	if len(seen) != 1 {
		t.Fatalf("expected 1 provider call, got %d", len(seen))
	}
	if seen[0].header != "operation-1" {
		t.Fatalf("gateway did not receive the verified operation id: %q", seen[0].header)
	}
}

func TestEndpointGatewayStreamRequestForwardsOperationIDAndSkipsMetering(t *testing.T) {
	allowLoopbackForSSRF(t)
	repo := newEndpointUsageRepository()
	restore := usage.SetRepository(repo)
	defer restore()

	var hits requestLog
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.add(capturedRequest{header: r.Header.Get(usage.HomeClawRequestIDHeader)})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()

	endpoint := Endpoint{Client: server.Client(), ModelID: "model-row", Model: "gw-model",
		Auth: BearerAuth(strings.TrimPrefix(gatewayBearer(t), "Bearer "))}
	req, _, err := endpoint.NewRequest(gatewayAttributionContext(42, "operation-1"), server.URL+"/v1/chat/completions",
		map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}, true)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := endpoint.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "[DONE]") {
		t.Fatalf("gateway stream body was not passed through: %q", raw)
	}

	if len(repo.events) != 0 {
		t.Fatalf("gateway stream produced a local usage event: %#v", repo.events)
	}
	seen := hits.all()
	if len(seen) != 1 || seen[0].header != "operation-1" {
		t.Fatalf("gateway stream did not receive the verified operation id: %#v", seen)
	}
}

func TestEndpointGatewayRetryForwardsTheSameOperationIDOnEveryAttempt(t *testing.T) {
	allowLoopbackForSSRF(t)
	repo := newEndpointUsageRepository()
	restore := usage.SetRepository(repo)
	defer restore()

	var attempts atomic.Int32
	var hits requestLog
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.add(capturedRequest{
			header:         req.Header.Get(usage.HomeClawRequestIDHeader),
			idempotencyKey: req.Header.Get(usage.IdempotencyKeyHeader),
		})
		if attempts.Add(1) == 1 {
			return nil, errors.New("connection reset")
		}
		return &http.Response{
			StatusCode: 200, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(`{"usage":{"total_tokens":9}}`)),
		}, nil
	})}
	endpoint := Endpoint{Client: client, ModelID: "model-row", Model: "gw-model",
		Auth: BearerAuth(strings.TrimPrefix(gatewayBearer(t), "Bearer "))}
	var decoded map[string]any
	if err := endpoint.PostJSONWithRetry(gatewayAttributionContext(42, "operation-1"),
		"http://127.0.0.1/v1/embeddings", map[string]any{"input": []any{"one"}},
		&decoded, RetryPolicy{MaxRetries: 1}, "embedding"); err != nil {
		t.Fatal(err)
	}

	seen := hits.all()
	if len(seen) != 2 {
		t.Fatalf("expected 2 attempts, got %d", len(seen))
	}
	for i, hit := range seen {
		if hit.header != "operation-1" {
			t.Fatalf("attempt %d carried header %q, want the same operation id", i, hit.header)
		}
		if hit.idempotencyKey == "" || hit.idempotencyKey != seen[0].idempotencyKey {
			t.Fatalf("attempt %d carried idempotency key %q, want one stable non-empty key", i, hit.idempotencyKey)
		}
		if _, err := uuid.Parse(hit.idempotencyKey); err != nil {
			t.Fatalf("attempt %d carried invalid idempotency key: %v", i, err)
		}
	}
	if len(repo.events) != 0 {
		t.Fatalf("gateway retry produced local usage events: %#v", repo.events)
	}
}

func TestEndpointGatewayRetryUsesFreshIdempotencyKeyPerLogicalRequest(t *testing.T) {
	allowLoopbackForSSRF(t)
	var hits requestLog
	server := captureServer(t, &hits, `{"data":[]}`)
	defer server.Close()
	endpoint := Endpoint{Client: server.Client(), ModelID: "model-row", Model: "gw-model",
		Auth: BearerAuth(strings.TrimPrefix(gatewayBearer(t), "Bearer "))}
	ctx := gatewayAttributionContext(42, "same-operation")
	for i := 0; i < 2; i++ {
		var decoded map[string]any
		if err := endpoint.PostJSONWithRetry(ctx, server.URL+"/v1/embeddings",
			map[string]any{"input": []any{"identical body"}}, &decoded, RetryPolicy{}, "embedding"); err != nil {
			t.Fatal(err)
		}
	}
	seen := hits.all()
	if len(seen) != 2 {
		t.Fatalf("expected 2 independent calls, got %d", len(seen))
	}
	if seen[0].idempotencyKey == "" || seen[0].idempotencyKey == seen[1].idempotencyKey {
		t.Fatalf("independent requests reused an idempotency key: %#v", seen)
	}
	if seen[0].header != "same-operation" || seen[1].header != "same-operation" {
		t.Fatalf("independent requests lost operation correlation: %#v", seen)
	}
}

func TestEndpointVendorRequestNeverCarriesRequestIDAndStillMeters(t *testing.T) {
	allowLoopbackForSSRF(t)
	repo := newEndpointUsageRepository()
	restore := usage.SetRepository(repo)
	defer restore()

	var hits requestLog
	server := captureServer(t, &hits, `{"usage":{"total_tokens":23}}`)
	defer server.Close()

	endpoint := Endpoint{Client: server.Client(), ModelID: "model-row", Model: "vendor-model",
		Headers: map[string]string{
			usage.HomeClawRequestIDHeader: "forged-static-header",
			usage.IdempotencyKeyHeader:    "forged-static-key",
		}}
	var decoded map[string]any
	if err := endpoint.PostJSON(gatewayAttributionContext(42, "operation-1"), server.URL+"/v1/embeddings",
		map[string]any{"input": []any{"one"}}, &decoded); err != nil {
		t.Fatal(err)
	}

	seen := hits.all()
	if len(seen) != 1 {
		t.Fatalf("expected 1 provider call, got %d", len(seen))
	}
	if seen[0].header != "" {
		t.Fatalf("vendor request leaked the correlation header %q", seen[0].header)
	}
	if seen[0].idempotencyKey != "" {
		t.Fatalf("vendor request leaked the idempotency key %q", seen[0].idempotencyKey)
	}
	if len(repo.events) != 1 {
		t.Fatalf("vendor request lost its usage event: %#v", repo.events)
	}
	if repo.events[0].OperationID != "operation-1" {
		t.Fatalf("vendor event lost the attribution operation id: %#v", repo.events[0])
	}
}

func TestEndpointGatewayRequestWithoutAttributionSendsNoHeaderAndNoEvent(t *testing.T) {
	allowLoopbackForSSRF(t)
	repo := newEndpointUsageRepository()
	restore := usage.SetRepository(repo)
	defer restore()

	var hits requestLog
	server := captureServer(t, &hits, `{"usage":{"total_tokens":23}}`)
	defer server.Close()

	endpoint := Endpoint{Client: server.Client(), ModelID: "model-row", Model: "gw-model",
		Auth:    BearerAuth(strings.TrimPrefix(gatewayBearer(t), "Bearer ")),
		Headers: map[string]string{usage.HomeClawRequestIDHeader: "forged-static-header"}}
	var decoded map[string]any
	if err := endpoint.PostJSON(usageTestContext(), server.URL+"/v1/embeddings",
		map[string]any{"input": []any{"one"}}, &decoded); err != nil {
		t.Fatal(err)
	}

	if len(repo.events) != 0 {
		t.Fatalf("gateway call without attribution produced a local usage event: %#v", repo.events)
	}
	seen := hits.all()
	if len(seen) != 1 {
		t.Fatalf("expected 1 provider call, got %d", len(seen))
	}
	if seen[0].header != "" {
		t.Fatalf("header was not stripped from an unattributed gateway call: %q", seen[0].header)
	}
}

func TestEndpointGatewayNon2xxBehavesLikeVendorNon2xx(t *testing.T) {
	allowLoopbackForSSRF(t)
	repo := newEndpointUsageRepository()
	restore := usage.SetRepository(repo)
	defer restore()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":"gateway down"}`)
	}))
	defer server.Close()

	endpoint := Endpoint{Client: server.Client(), ModelID: "model-row", Model: "gw-model",
		Auth: BearerAuth(strings.TrimPrefix(gatewayBearer(t), "Bearer "))}
	var decoded map[string]any
	err := endpoint.PostJSON(gatewayAttributionContext(42, "operation-1"), server.URL+"/v1/chat/completions",
		map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}, &decoded)
	if err == nil {
		t.Fatal("gateway non-2xx was not surfaced as an error")
	}
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("gateway non-2xx was not an HTTPError: %v", err)
	}
	if len(repo.events) != 0 {
		t.Fatalf("gateway error produced a local usage event: %#v", repo.events)
	}
}

func TestEndpointGatewayNilCallFinishIsSafeWhenRepositoryIsMissing(t *testing.T) {
	allowLoopbackForSSRF(t)
	restore := usage.SetRepository(nil)
	defer restore()

	var hits requestLog
	server := captureServer(t, &hits, `{"usage":{"total_tokens":23}}`)
	defer server.Close()

	endpoint := Endpoint{Client: server.Client(), ModelID: "model-row", Model: "gw-model",
		Auth: BearerAuth(strings.TrimPrefix(gatewayBearer(t), "Bearer "))}
	var decoded map[string]any
	if err := endpoint.PostJSON(gatewayAttributionContext(42, "operation-1"), server.URL+"/v1/chat/completions",
		map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded == nil {
		t.Fatal("gateway response was not decoded")
	}
	seen := hits.all()
	if len(seen) != 1 || seen[0].header != "operation-1" {
		t.Fatalf("gateway call without metering still needed the header: %#v", seen)
	}
}

// JSON round-trip guard so a renamed header constant fails loudly here rather
// than silently leaking a stale name to the wire.
func TestGatewayHeaderConstantMatchesTheWireName(t *testing.T) {
	if usage.HomeClawRequestIDHeader != "X-HomeClaw-Request-Id" {
		t.Fatalf("unexpected header constant %q", usage.HomeClawRequestIDHeader)
	}
	encoded, err := json.Marshal(usage.HomeClawRequestIDHeader)
	if err != nil || string(encoded) != `"X-HomeClaw-Request-Id"` {
		t.Fatalf("header constant does not round trip: %s %v", encoded, err)
	}
}
