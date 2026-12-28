package usage

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
)

const defaultSDKResponseLimit int64 = 4 << 20

// SDKTransport meters every physical non-streaming SDK request, including
// retries hidden inside a vendor SDK. Model identity and numeric request units
// come from WithModel and WithHTTPFacts on each request context. Responses are
// bounded because these transports are used for rerank score/usage payloads,
// never for document bodies or model streams.
type SDKTransport struct {
	base             http.RoundTripper
	modelName        string
	service          string
	maxResponseBytes int64
}

func NewSDKTransport(base http.RoundTripper, modelName, service string) *SDKTransport {
	return &SDKTransport{base: base, modelName: modelName, service: service, maxResponseBytes: defaultSDKResponseLimit}
}

func (t *SDKTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if PrepareGatewayRequest(request) {
		// A HomeClaw model-gateway call is settled by HomeClaw's own vendor
		// receipt; the SDK transport must neither meter it again nor strip the
		// correlation header the gateway needs.
		return base.RoundTrip(request)
	}
	call, err := Start(request.Context(), SDKRequest(
		request.Context(), t.modelName, t.service, HTTPFactsFromContext(request.Context()),
	))
	if err != nil {
		// The provider transport has not run, so an SDK retry cannot turn one
		// unregistered paid request into an unmetered fact.
		return nil, fmt.Errorf("register model usage: %w", err)
	}
	if call == nil {
		// Preserve standalone/unit-test behavior when metering is not installed.
		return base.RoundTrip(request)
	}

	response, err := base.RoundTrip(request)
	if err != nil {
		_ = call.Finish(StatusFailed, nil, nil, "transport_error")
		return nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, t.maxResponseBytes+1))
	if err != nil {
		_ = call.Finish(StatusFailed, nil, nil, "read_response")
		return nil, fmt.Errorf("read SDK response: %w", err)
	}
	if int64(len(raw)) > t.maxResponseBytes {
		_ = call.Finish(StatusFailed, nil, nil, "response_too_large")
		return nil, fmt.Errorf("SDK response exceeds %d bytes", t.maxResponseBytes)
	}

	status := StatusCompleted
	errorCode := ""
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		status = StatusFailed
		errorCode = fmt.Sprintf("http_%d", response.StatusCode)
	}
	// A finalization outage leaves a started row for the stale-event API. Do
	// not turn it into an SDK retry: that would issue another paid request
	// solely because accounting storage had a transient failure.
	_ = call.FinishResponse(status, raw, errorCode)

	// The SDK still receives its original response bytes. Only this bounded
	// local buffer is used for usage extraction; raw content never enters Event.
	response.Body = io.NopCloser(bytes.NewReader(raw))
	return response, nil
}
