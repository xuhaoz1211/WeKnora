package usage

import (
	"context"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

// HomeClawRequestIDHeader is the outbound correlation header HomeClaw's model
// gateway echoes onto its vendor receipt. WeKnora sends it only to a HomeClaw
// model gateway and only with the already verified attribution operation ID:
// never the inbound header value, never a freshly generated UUID, and never
// any account, organization, or encrypted ticket material.
const HomeClawRequestIDHeader = "X-HomeClaw-Request-Id"

// IdempotencyKeyHeader identifies one logical retryable request. Unlike the
// operation ID, it is freshly generated for each PostJSONWithRetry call and is
// stable only across that call's transport attempts.
const IdempotencyKeyHeader = "Idempotency-Key"

type idempotencyKeyContextKey struct{}

// WithIdempotencyKey attaches transport-retry identity to a derived context.
// It is not an authorization or billing identity and must not be reused by a
// separate logical request.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKeyContextKey{}, key)
}

func idempotencyKeyFromContext(ctx context.Context) string {
	key, _ := ctx.Value(idempotencyKeyContextKey{}).(string)
	return key
}

// HomeClawModelGatewayCapabilityHeader advertises the exact outbound behavior
// required before HomeClaw will distribute hcwg1 credentials to this fork.
// It is a build capability, not an identity or authorization assertion.
const (
	HomeClawModelGatewayCapabilityHeader = "X-WeKnora-HomeClaw-Model-Gateway"
	HomeClawModelGatewayCapability       = "request-id-v2"
)

// A HomeClaw model-gateway space credential looks like
// "Bearer hcwg1.<uuid>.<43 base64url chars>" on the wire. That format is the
// single signal that a destination is a HomeClaw model gateway: it is the only
// peer allowed to receive the correlation header, and its calls are the only
// ones this fork must not meter (HomeClaw's gateway vendor receipt is the
// single model-settlement fact).
const (
	homeClawGatewayScheme      = "hcwg1"
	homeClawGatewaySecretChars = 43 // base64url without padding of a 32-byte secret
)

// IsHomeClawGatewayAuth reports whether an Authorization header value is a
// HomeClaw model-gateway space credential. Anything else — ordinary vendor
// API keys, other schemes, malformed or truncated tokens — is a third-party
// destination.
func IsHomeClawGatewayAuth(authorization string) bool {
	token, found := strings.CutPrefix(authorization, "Bearer ")
	if !found {
		return false
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != homeClawGatewayScheme {
		return false
	}
	if _, err := uuid.Parse(parts[1]); err != nil {
		return false
	}
	return isBase64URLChars(parts[2], homeClawGatewaySecretChars)
}

func isBase64URLChars(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// PrepareGatewayRequest applies the outbound correlation-header policy to one
// prepared provider request and reports whether the request targets a HomeClaw
// model gateway. The caller must skip local usage.Start/Finish metering for
// gateway requests.
//
// The policy is: only a HomeClaw model gateway may receive the correlation
// header, and only the verified attribution OperationID may populate it — the
// value is read from the context attribution, never from the inbound header,
// and no new UUID is minted here. Any value smuggled in through static custom
// headers is stripped, and without a valid attribution the header is removed
// even for the gateway itself.
func PrepareGatewayRequest(req *http.Request) bool {
	if req == nil {
		return false
	}
	if !IsHomeClawGatewayAuth(req.Header.Get("Authorization")) {
		// Correlation and retry identity never cross to a third-party vendor,
		// no matter what static custom headers tried to attach.
		req.Header.Del(HomeClawRequestIDHeader)
		req.Header.Del(IdempotencyKeyHeader)
		return false
	}
	operationID := ""
	if attribution := AttributionFromContext(req.Context()); attribution != nil {
		operationID = attribution.OperationID
	}
	if operationID == "" {
		req.Header.Del(HomeClawRequestIDHeader)
	} else {
		req.Header.Set(HomeClawRequestIDHeader, operationID)
	}
	if key := idempotencyKeyFromContext(req.Context()); key != "" {
		req.Header.Set(IdempotencyKeyHeader, key)
	} else {
		req.Header.Del(IdempotencyKeyHeader)
	}
	return true
}
