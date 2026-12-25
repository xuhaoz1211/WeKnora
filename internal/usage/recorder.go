package usage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
)

var repositoryState struct {
	sync.RWMutex
	repo Repository
}

// SetRepository installs the process-wide request recorder. Model transports
// are constructed in many packages, so passing a repository through every
// model interface would be invasive and error-prone. Tenant and attribution
// still come exclusively from the individual request context, never globals.
// The returned restore function is intended for isolated tests.
func SetRepository(repo Repository) (restore func()) {
	repositoryState.Lock()
	previous := repositoryState.repo
	repositoryState.repo = repo
	repositoryState.Unlock()
	return func() {
		repositoryState.Lock()
		repositoryState.repo = previous
		repositoryState.Unlock()
	}
}

func currentRepository() Repository {
	repositoryState.RLock()
	repo := repositoryState.repo
	repositoryState.RUnlock()
	return repo
}

// Request describes one actual request to a provider, not a logical operation.
// Transport retries each call Start separately and therefore each get an ID.
type Request struct {
	ModelID   string
	ModelName string
	Service   string
	Metrics   types.JSONMap
}

// Call owns the single terminal transition for one started event.
type Call struct {
	repo     Repository
	tenantID uint64
	eventID  string
	service  string
	metrics  types.JSONMap

	once      sync.Once
	finishErr error
}

var ErrTenantRequired = errors.New("usage metering requires a tenant in the request context")

type modelContextKey struct{}

// WithModel identifies SDK-based transports (notably Ollama) whose request
// structs do not carry WeKnora's model row ID. HTTP Endpoint requests already
// carry that identity directly and do not need this annotation.
func WithModel(ctx context.Context, modelID, service string) context.Context {
	return context.WithValue(ctx, modelContextKey{}, Request{ModelID: modelID, Service: service})
}

func modelFromContext(ctx context.Context) Request {
	request, _ := ctx.Value(modelContextKey{}).(Request)
	return request
}

// SDKRequest resolves the model annotation installed by a concrete model and
// merges the transport's numeric request units.
func SDKRequest(ctx context.Context, modelName, fallbackService string, metrics types.JSONMap) Request {
	request := modelFromContext(ctx)
	request.ModelName = modelName
	if request.Service == "" {
		request.Service = fallbackService
	}
	request.Metrics = metrics
	return request
}

// Start registers intent synchronously before the provider sees a request.
// If the database cannot persist that intent, the paid call is refused rather
// than allowed to become an unmetered fact. A nil repository is supported only
// for standalone unit tests and constructions that never installed metering.
func Start(ctx context.Context, request Request) (*Call, error) {
	repo := currentRepository()
	if repo == nil {
		return nil, nil
	}
	tenantID, ok := types.TenantIDFromContext(ctx)
	if !ok || tenantID == 0 {
		return nil, ErrTenantRequired
	}
	now := time.Now().UTC()
	purpose, _ := types.LLMCallMetadataFromContext(ctx)
	sessionID, _ := types.SessionIDFromContext(ctx)
	requestID, _ := types.RequestIDFromContext(ctx)
	metrics := cloneMetrics(request.Metrics)
	metrics["calls"] = float64(1)
	service := normalizeService(request.Service)
	event := &Event{
		EventID:       uuid.NewString(),
		TenantID:      tenantID,
		RequestID:     requestID,
		SessionID:     sessionID,
		OperationID:   operationIDFromContext(ctx),
		OperationType: operationTypeFromContext(ctx, purpose),
		ModelID:       request.ModelID,
		ModelName:     request.ModelName,
		Service:       service,
		Purpose:       purpose,
		Status:        StatusStarted,
		Metrics:       metrics,
		StartedAt:     now,
	}
	attribution := AttributionFromContext(ctx)
	if attribution != nil && attribution.TenantID != tenantID {
		return nil, errors.New("usage attribution tenant does not match execution tenant")
	}
	event.ApplyAttribution(attribution)
	if attribution == nil {
		event.OperationID = operationIDFromContext(ctx)
		event.OperationType = operationTypeFromContext(ctx, purpose)
	}
	if err := repo.Create(ctx, event); err != nil {
		return nil, fmt.Errorf("register model usage before provider request: %w", err)
	}
	return &Call{repo: repo, tenantID: tenantID, eventID: event.EventID, service: service, metrics: metrics}, nil
}

// Finish completes the event with a detached database context. Provider
// cancellation must not cancel the accounting write as well. The repository's
// conditional update makes this safe to call from both EOF and Close paths.
func (c *Call) Finish(status string, tokenUsage *types.TokenUsage, metrics types.JSONMap, errorCode string) error {
	if c == nil {
		return nil
	}
	c.once.Do(func() {
		if status != StatusCompleted && status != StatusFailed && status != StatusUsageMissing {
			status = StatusFailed
			if errorCode == "" {
				errorCode = "invalid_terminal_status"
			}
		}
		reported := tokenUsage != nil && (tokenUsage.PromptTokens > 0 || tokenUsage.CompletionTokens > 0 || tokenUsage.TotalTokens > 0)
		if status == StatusCompleted && requiresTokenUsage(c.service) && !reported {
			status = StatusUsageMissing
		}
		if status == StatusCompleted && c.service == "asr" && !reported && metricNumber(metrics, "duration_seconds") <= 0 {
			status = StatusUsageMissing
		}
		mergedMetrics := cloneMetrics(c.metrics)
		for key, value := range cloneMetrics(metrics) {
			mergedMetrics[key] = value
		}
		update := FinalUpdate{
			Status:        status,
			UsageReported: reported,
			Usage:         tokenUsage,
			Metrics:       mergedMetrics,
			ErrorCode:     cleanErrorCode(errorCode),
			FinishedAt:    time.Now().UTC(),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		c.finishErr = c.repo.Finalize(ctx, c.tenantID, c.eventID, update)
	})
	return c.finishErr
}

// FinishResponse extracts only usage and numeric billing units from a raw
// provider response. The raw body is never attached to the event.
func (c *Call) FinishResponse(status string, raw []byte, errorCode string) error {
	if c == nil {
		return nil
	}
	tokenUsage, metrics := ExtractResponse(raw, c.service)
	return c.Finish(status, tokenUsage, metrics, errorCode)
}

func requiresTokenUsage(service string) bool {
	switch service {
	case "chat", "embedding", "vlm", "ollama_chat", "ollama_embedding", "ollama_vlm":
		return true
	default:
		return false
	}
}

func normalizeService(service string) string {
	service = strings.ToLower(strings.TrimSpace(service))
	if service == "" {
		return "other"
	}
	if len(service) > 32 {
		return service[:32]
	}
	return service
}

func cleanErrorCode(code string) string {
	code = strings.TrimSpace(code)
	if len(code) > 96 {
		return code[:96]
	}
	return code
}

func cloneMetrics(input types.JSONMap) types.JSONMap {
	output := make(types.JSONMap, len(input)+1)
	for key, value := range input {
		// Only scalar numeric/boolean/string units are accepted. Nested request
		// objects could accidentally carry prompts or document text.
		switch value.(type) {
		case float64, float32, int, int8, int16, int32, int64,
			uint, uint8, uint16, uint32, uint64, string, bool:
			output[key] = value
		}
	}
	return output
}

func metricNumber(metrics types.JSONMap, key string) float64 {
	if metrics == nil {
		return 0
	}
	switch value := metrics[key].(type) {
	case float64:
		return value
	case float32:
		return float64(value)
	case int:
		return float64(value)
	case int64:
		return float64(value)
	default:
		return 0
	}
}

func operationIDFromContext(ctx context.Context) string {
	if requestID, ok := types.RequestIDFromContext(ctx); ok {
		return requestID
	}
	if sessionID, ok := types.SessionIDFromContext(ctx); ok {
		return sessionID
	}
	return ""
}

func operationTypeFromContext(ctx context.Context, purpose string) string {
	if purpose != "" {
		return purpose
	}
	return "model_request"
}

// trackedResponseBody retains only a bounded suffix. Usage is normally the
// last object in JSON and SSE responses; retaining an unbounded embedding
// response would duplicate many megabytes of vectors for every request.
type trackedResponseBody struct {
	inner io.ReadCloser
	call  *Call

	mu     sync.Mutex
	tail   []byte
	closed bool
}

const responseTailLimit = 1 << 20

func TrackResponseBody(inner io.ReadCloser, call *Call) io.ReadCloser {
	if call == nil {
		return inner
	}
	return &trackedResponseBody{inner: inner, call: call}
}

func (b *trackedResponseBody) Read(p []byte) (int, error) {
	n, err := b.inner.Read(p)
	if n > 0 {
		b.mu.Lock()
		b.tail = append(b.tail, p[:n]...)
		if len(b.tail) > responseTailLimit {
			excess := len(b.tail) - responseTailLimit
			copy(b.tail, b.tail[excess:])
			b.tail = b.tail[:responseTailLimit]
		}
		b.mu.Unlock()
	}
	if err != nil {
		if err == io.EOF {
			b.finish(StatusCompleted, "")
		} else {
			// A truncated response is already a completed physical provider call.
			// Finish here rather than relying on a caller to Close before retrying.
			b.finish(StatusFailed, "read_response")
		}
	}
	return n, err
}

func (b *trackedResponseBody) Close() error {
	err := b.inner.Close()
	b.finish(StatusFailed, "response_closed_early")
	return err
}

func (b *trackedResponseBody) finish(status, errorCode string) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	raw := append([]byte(nil), b.tail...)
	b.tail = nil
	b.mu.Unlock()
	// OpenAI-compatible clients stop decoding at the explicit SSE [DONE]
	// marker rather than reading through socket EOF. Closing after that marker
	// is a complete provider response, not a consumer disconnect. Other early
	// closes remain failed even when a partial usage object happened to arrive.
	if status == StatusFailed && errorCode == "response_closed_early" && hasSSETerminator(raw) {
		status = StatusCompleted
		errorCode = ""
	}
	_ = b.call.FinishResponse(status, raw, errorCode)
}

func hasSSETerminator(raw []byte) bool {
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		if bytes.Equal(bytes.TrimSpace(line[len("data:"):]), []byte("[DONE]")) {
			return true
		}
	}
	return false
}
