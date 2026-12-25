package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
)

// InjectTaskAttribution persists the verified operation identity in an async
// payload. This is plaintext internal state, not the opaque HTTP ticket; it
// contains IDs only and is never exposed by the usage-event API as a credential.
func InjectTaskAttribution(ctx context.Context, carrier types.UsageAttributionCarrier) {
	if carrier == nil {
		return
	}
	attribution := AttributionFromContext(ctx)
	if attribution == nil {
		return
	}
	raw, err := json.Marshal(attribution)
	if err == nil {
		carrier.SetUsageAttribution(raw)
	}
}

// RestoreTaskAttribution validates persisted internal identity without
// applying the original HTTP expiry. A retry remains the same business
// operation even when a large import finishes days later. Start still checks
// the attribution tenant against the execution tenant before every paid call.
func RestoreTaskAttribution(ctx context.Context, raw json.RawMessage) (context.Context, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return ctx, nil
	}
	var attribution Attribution
	if err := json.Unmarshal(raw, &attribution); err != nil {
		return nil, fmt.Errorf("decode persisted usage attribution: %w", err)
	}
	if err := validateAttributionFields(&attribution); err != nil {
		return nil, err
	}
	return WithAttribution(ctx, &attribution), nil
}

// AsynqMiddleware restores attribution for every worker task type, including
// future handlers. It runs independently of Langfuse being enabled.
func AsynqMiddleware() asynq.MiddlewareFunc {
	return func(next asynq.Handler) asynq.Handler {
		return asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
			var payload struct {
				TenantID        uint64          `json:"tenant_id"`
				KnowledgeBaseID string          `json:"knowledge_base_id"`
				KBID            string          `json:"kb_id"`
				KnowledgeID     string          `json:"knowledge_id"`
				Tracing         json.RawMessage `json:"usage_attribution"`
			}
			if err := json.Unmarshal(task.Payload(), &payload); err == nil && len(payload.Tracing) > 0 {
				restored, err := RestoreTaskAttribution(ctx, payload.Tracing)
				if err != nil {
					return err
				}
				attribution := AttributionFromContext(restored)
				if payload.TenantID != 0 && attribution.TenantID != payload.TenantID {
					return errors.New("usage attribution tenant does not match task tenant")
				}
				if attribution.KnowledgeBaseID == "" {
					attribution.KnowledgeBaseID = payload.KnowledgeBaseID
					if attribution.KnowledgeBaseID == "" {
						attribution.KnowledgeBaseID = payload.KBID
					}
				}
				if attribution.DocumentID == "" {
					attribution.DocumentID = payload.KnowledgeID
				}
				ctx = WithAttribution(restored, attribution)
			}
			return next.ProcessTask(ctx, task)
		})
	}
}
