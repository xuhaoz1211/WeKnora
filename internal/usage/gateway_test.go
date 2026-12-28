package usage

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func homeClawGatewayBearer(t *testing.T) string {
	t.Helper()
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	return "Bearer hcwg1." + uuid.NewString() + "." + base64.RawURLEncoding.EncodeToString(secret)
}

func TestIsHomeClawGatewayAuthRecognizesOnlySpaceGatewayCredentials(t *testing.T) {
	valid := homeClawGatewayBearer(t)
	if !IsHomeClawGatewayAuth(valid) {
		t.Fatalf("valid gateway credential was rejected: %q", valid)
	}
	cases := []struct {
		name  string
		value string
	}{
		{"empty", ""},
		{"vendor api key", "Bearer sk-1234567890abcdef"},
		{"basic scheme", "Basic aGN3ZzEueHl6"},
		{"missing secret part", "Bearer hcwg1." + uuid.NewString()},
		{"extra part", "Bearer hcwg1." + uuid.NewString() + ".abc.def"},
		{"wrong scheme id", "Bearer hcwg2." + uuid.NewString() + ".abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ01"},
		{"non uuid middle", "Bearer hcwg1.not-a-uuid.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ01"},
		{"short secret", "Bearer hcwg1." + uuid.NewString() + ".tooshort"},
		{"long secret", "Bearer hcwg1." + uuid.NewString() + ".abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ012"},
		{"non base64url secret", "Bearer hcwg1." + uuid.NewString() + ".abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0+/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if IsHomeClawGatewayAuth(tc.value) {
				t.Fatalf("non gateway authorization was recognized: %q", tc.value)
			}
		})
	}
}

func TestPrepareGatewayRequestForwardsOnlyVerifiedOperationID(t *testing.T) {
	now := time.Now().UTC()
	attribution := &Attribution{
		TenantID: 42, TicketID: "ticket", OrganizationID: "org", AccountID: "member",
		OperationID: "operation-1", OperationType: "agent_turn",
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}

	t.Run("gateway request carries the context operation id", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "http://gateway.example/v1/chat/completions", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", homeClawGatewayBearer(t))
		req = req.WithContext(WithAttribution(context.Background(), attribution))
		if !PrepareGatewayRequest(req) {
			t.Fatal("gateway request was not recognized")
		}
		if got := req.Header.Get(HomeClawRequestIDHeader); got != "operation-1" {
			t.Fatalf("header = %q, want the verified operation id", got)
		}
	})

	t.Run("gateway request without attribution sends no header", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "http://gateway.example/v1/chat/completions", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", homeClawGatewayBearer(t))
		req.Header.Set(HomeClawRequestIDHeader, "smuggled")
		if !PrepareGatewayRequest(req) {
			t.Fatal("gateway request was not recognized")
		}
		if got := req.Header.Get(HomeClawRequestIDHeader); got != "" {
			t.Fatalf("header leaked without attribution: %q", got)
		}
	})

	t.Run("gateway request with empty operation id sends no header", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "http://gateway.example/v1/chat/completions", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", homeClawGatewayBearer(t))
		req.Header.Set(HomeClawRequestIDHeader, "stale")
		emptyOperation := *attribution
		emptyOperation.OperationID = ""
		req = req.WithContext(WithAttribution(context.Background(), &emptyOperation))
		if !PrepareGatewayRequest(req) {
			t.Fatal("gateway request was not recognized")
		}
		if got := req.Header.Get(HomeClawRequestIDHeader); got != "" {
			t.Fatalf("empty operation id left a header behind: %q", got)
		}
	})

	t.Run("vendor request never carries the header", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "http://vendor.example/v1/chat/completions", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer sk-real-vendor-key")
		req.Header.Set(HomeClawRequestIDHeader, "smuggled")
		req = req.WithContext(WithAttribution(context.Background(), attribution))
		if PrepareGatewayRequest(req) {
			t.Fatal("vendor request was misclassified as gateway")
		}
		if got := req.Header.Get(HomeClawRequestIDHeader); got != "" {
			t.Fatalf("header leaked to a third-party vendor: %q", got)
		}
	})

	t.Run("nil request is not a gateway", func(t *testing.T) {
		if PrepareGatewayRequest(nil) {
			t.Fatal("nil request was classified as gateway")
		}
	})
}

func TestPrepareGatewayRequestIdempotencyKeyPolicy(t *testing.T) {
	t.Run("gateway receives only the context retry key", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "http://gateway.example/v1/embeddings", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", homeClawGatewayBearer(t))
		req.Header.Set(IdempotencyKeyHeader, "forged-static-key")
		req = req.WithContext(WithIdempotencyKey(context.Background(), "logical-request-key"))
		if !PrepareGatewayRequest(req) {
			t.Fatal("gateway request was not recognized")
		}
		if got := req.Header.Get(IdempotencyKeyHeader); got != "logical-request-key" {
			t.Fatalf("idempotency key = %q", got)
		}
	})

	t.Run("static and vendor keys are stripped", func(t *testing.T) {
		for _, authorization := range []string{homeClawGatewayBearer(t), "Bearer ordinary-vendor-key"} {
			req, err := http.NewRequest(http.MethodPost, "http://provider.example/v1/embeddings", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", authorization)
			req.Header.Set(IdempotencyKeyHeader, "forged-static-key")
			PrepareGatewayRequest(req)
			if got := req.Header.Get(IdempotencyKeyHeader); got != "" {
				t.Fatalf("key leaked without retry context or to a vendor: %q", got)
			}
		}
	})
}

type stubRoundTripper struct {
	header string
	hits   int
}

func (s *stubRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	s.hits++
	s.header = req.Header.Get(HomeClawRequestIDHeader)
	return &http.Response{
		StatusCode: 200, Header: make(http.Header), Request: req,
		Body: io.NopCloser(strings.NewReader(`{"usage":{"total_tokens":7}}`)),
	}, nil
}

func TestSDKTransportSkipsMeteringForGatewayRequests(t *testing.T) {
	repo := newMemoryRepository()
	repo.events = make(map[string]*Event)
	restore := SetRepository(repo)
	defer restore()

	base := &stubRoundTripper{}
	transport := NewSDKTransport(base, "gw-model", "rerank")
	req, err := http.NewRequest(http.MethodPost, "http://gateway.example/v1/rerank", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", homeClawGatewayBearer(t))
	req = req.WithContext(WithAttribution(context.Background(), &Attribution{
		TenantID: 42, TicketID: "ticket", OrganizationID: "org", OperationID: "operation-1",
		OperationType: "agent_turn", IssuedAt: time.Now().UTC().Add(-time.Minute),
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}))

	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if base.hits != 1 {
		t.Fatalf("gateway SDK request did not reach the base transport: %d", base.hits)
	}
	if base.header != "operation-1" {
		t.Fatalf("gateway SDK request lost the operation id header: %q", base.header)
	}
	if len(repo.events) != 0 {
		t.Fatalf("gateway SDK request was metered locally: %#v", repo.events)
	}
}
