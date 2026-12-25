package usage

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
)

type attributionTaskPayload struct {
	TenantID        uint64 `json:"tenant_id"`
	KnowledgeBaseID string `json:"knowledge_base_id"`
	KnowledgeID     string `json:"knowledge_id"`
	types.TracingContext
}

func TestAsynqUsageAttributionSurvivesExpiryAndKeepsOperation(t *testing.T) {
	original := &Attribution{TenantID: 7, TicketID: "ticket-old", OrganizationID: "org-1",
		AccountID: "account-1", OperationID: "operation-retry", OperationType: "knowledge_document_upload",
		IssuedAt: time.Now().Add(-72 * time.Hour), ExpiresAt: time.Now().Add(-71 * time.Hour)}
	payload := &attributionTaskPayload{TenantID: 7, KnowledgeBaseID: "kb-task", KnowledgeID: "doc-task"}
	InjectTaskAttribution(WithAttribution(context.Background(), original), payload)
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	task := asynq.NewTask("knowledge:add", raw)
	called := false
	h := AsynqMiddleware()(asynq.HandlerFunc(func(ctx context.Context, _ *asynq.Task) error {
		called = true
		restored := AttributionFromContext(ctx)
		if restored == nil || restored.AccountID != "account-1" || restored.OperationID != "operation-retry" ||
			restored.KnowledgeBaseID != "kb-task" || restored.DocumentID != "doc-task" {
			t.Fatalf("worker attribution changed: %#v", restored)
		}
		return nil
	}))
	if err := h.ProcessTask(context.Background(), task); err != nil {
		t.Fatalf("expired HTTP ticket must remain valid as the original async operation: %v", err)
	}
	if !called {
		t.Fatal("worker handler was not called")
	}
}

func TestAsynqUsageAttributionRejectsTenantMismatchAndMalformedPayload(t *testing.T) {
	now := time.Now()
	payload := &attributionTaskPayload{TenantID: 8}
	InjectTaskAttribution(WithAttribution(context.Background(), &Attribution{TenantID: 7,
		TicketID: "ticket", OrganizationID: "org", OperationID: "operation", OperationType: "test",
		IssuedAt: now, ExpiresAt: now.Add(time.Minute)}), payload)
	raw, _ := json.Marshal(payload)
	for name, task := range map[string]*asynq.Task{
		"cross tenant": asynq.NewTask("knowledge:add", raw),
		"malformed":    asynq.NewTask("knowledge:add", []byte(`{"tenant_id":7,"usage_attribution":{"tenant_id":7}}`)),
	} {
		t.Run(name, func(t *testing.T) {
			called := false
			h := AsynqMiddleware()(asynq.HandlerFunc(func(context.Context, *asynq.Task) error {
				called = true
				return nil
			}))
			if err := h.ProcessTask(context.Background(), task); err == nil {
				t.Fatal("invalid worker attribution was accepted")
			}
			if called {
				t.Fatal("paid task ran with invalid attribution")
			}
		})
	}
}

func TestAsynqUsageAttributionLeavesLegacyNativeTaskPublic(t *testing.T) {
	task := asynq.NewTask("knowledge:add", []byte(`{"tenant_id":7,"knowledge_base_id":"kb-native"}`))
	h := AsynqMiddleware()(asynq.HandlerFunc(func(ctx context.Context, _ *asynq.Task) error {
		if attribution := AttributionFromContext(ctx); attribution != nil {
			t.Fatalf("legacy native task acquired a guessed identity: %#v", attribution)
		}
		return nil
	}))
	if err := h.ProcessTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
}
