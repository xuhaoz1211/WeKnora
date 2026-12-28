// Package usage persists provider-call facts for external settlement.
//
// It deliberately contains no prompts, responses, document text, endpoint
// credentials, or Langfuse estimates. A row is the accounting fact for one
// real provider request; a business turn can therefore own many rows.
package usage

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

const (
	StatusStarted      = "started"
	StatusCompleted    = "completed"
	StatusFailed       = "failed"
	StatusUsageMissing = "usage_missing"

	SourceHomeClaw = "homeclaw"
	SourceNative   = "native"
)

// Attribution is the HomeClaw-issued identity of the business operation that
// caused a provider request. AccountID is empty only for an explicitly public
// tenant operation. Native WeKnora users are never copied into AccountID:
// without a signed ticket they are tenant-public consumption in HomeClaw.
type Attribution struct {
	TenantID        uint64    `json:"tenant_id"`
	TicketID        string    `json:"ticket_id"`
	OrganizationID  string    `json:"organization_id"`
	AccountID       string    `json:"account_id,omitempty"`
	OperationID     string    `json:"operation_id"`
	OperationType   string    `json:"operation_type"`
	RunID           string    `json:"run_id,omitempty"`
	AgentID         string    `json:"agent_id,omitempty"`
	KnowledgeBaseID string    `json:"knowledge_base_id,omitempty"`
	DocumentID      string    `json:"document_id,omitempty"`
	IssuedAt        time.Time `json:"issued_at"`
	ExpiresAt       time.Time `json:"expires_at"`
}

// Event is append-only except for the single started -> terminal transition.
// ID is a local database key, not a synchronization cursor: a slow request
// started yesterday can finish after newer rows. Consumers instead use
// FinishedAt + EventID, which is assigned a fresh position when finalized.
type Event struct {
	ID        uint64 `json:"-" gorm:"primaryKey;autoIncrement"`
	EventID   string `json:"event_id" gorm:"type:varchar(64);not null;uniqueIndex"`
	TenantID  uint64 `json:"-" gorm:"not null;index:idx_usage_events_tenant_final,priority:1"`
	RequestID string `json:"request_id,omitempty" gorm:"type:varchar(255);not null;default:''"`
	SessionID string `json:"session_id,omitempty" gorm:"type:varchar(255);not null;default:''"`

	AttributionSource    string     `json:"attribution_source" gorm:"type:varchar(24);not null;default:'native'"`
	TicketID             string     `json:"ticket_id,omitempty" gorm:"type:varchar(255);not null;default:'';index"`
	OrganizationID       string     `json:"organization_id,omitempty" gorm:"type:varchar(255);not null;default:'';index"`
	AccountID            string     `json:"account_id,omitempty" gorm:"type:varchar(255);not null;default:'';index"`
	OperationID          string     `json:"operation_id" gorm:"type:varchar(255);not null;default:'';index"`
	OperationType        string     `json:"operation_type" gorm:"type:varchar(96);not null;default:''"`
	RunID                string     `json:"run_id,omitempty" gorm:"type:varchar(255);not null;default:''"`
	AgentID              string     `json:"agent_id,omitempty" gorm:"type:varchar(255);not null;default:''"`
	KnowledgeBaseID      string     `json:"knowledge_base_id,omitempty" gorm:"type:varchar(255);not null;default:'';index"`
	DocumentID           string     `json:"document_id,omitempty" gorm:"type:varchar(255);not null;default:'';index"`
	AttributionIssuedAt  *time.Time `json:"attribution_issued_at,omitempty"`
	AttributionExpiresAt *time.Time `json:"attribution_expires_at,omitempty"`

	ModelID   string `json:"model_id" gorm:"type:varchar(160);not null;default:'';index"`
	ModelName string `json:"model_name" gorm:"type:varchar(255);not null;default:''"`
	Service   string `json:"service" gorm:"type:varchar(32);not null"`
	Purpose   string `json:"purpose" gorm:"type:varchar(96);not null;default:''"`

	Status        string            `json:"status" gorm:"type:varchar(24);not null;index"`
	UsageReported bool              `json:"usage_reported" gorm:"not null;default:false"`
	Usage         *types.TokenUsage `json:"usage,omitempty" gorm:"type:jsonb;column:usage"`
	Metrics       types.JSONMap     `json:"metrics" gorm:"type:jsonb;not null;default:'{}'"`
	ErrorCode     string            `json:"error_code,omitempty" gorm:"type:varchar(96);not null;default:''"`

	// CorrectionOf links a compensating fact to an earlier event. Existing
	// terminal rows are never rewritten to repair an accounting mistake.
	CorrectionOf string     `json:"correction_of,omitempty" gorm:"type:varchar(64);not null;default:''"`
	StartedAt    time.Time  `json:"started_at" gorm:"not null;index"`
	FinishedAt   *time.Time `json:"finished_at,omitempty" gorm:"index:idx_usage_events_tenant_final,priority:2"`
	CreatedAt    time.Time  `json:"-"`
	UpdatedAt    time.Time  `json:"-"`
}

func (Event) TableName() string { return "model_usage_events" }

// ApplyAttribution copies the verified ticket into the denormalized event.
// The encrypted ticket itself is not persisted.
func (e *Event) ApplyAttribution(a *Attribution) {
	if a == nil {
		e.AttributionSource = SourceNative
		return
	}
	e.AttributionSource = SourceHomeClaw
	e.TicketID = a.TicketID
	e.OrganizationID = a.OrganizationID
	e.AccountID = a.AccountID
	e.OperationID = a.OperationID
	e.OperationType = a.OperationType
	e.RunID = a.RunID
	e.AgentID = a.AgentID
	e.KnowledgeBaseID = a.KnowledgeBaseID
	e.DocumentID = a.DocumentID
	issued, expires := a.IssuedAt, a.ExpiresAt
	e.AttributionIssuedAt = &issued
	e.AttributionExpiresAt = &expires
}

// FinalUpdate is the only mutation accepted for an existing usage event.
type FinalUpdate struct {
	Status        string
	UsageReported bool
	Usage         *types.TokenUsage
	Metrics       types.JSONMap
	ErrorCode     string
	FinishedAt    time.Time
}

// Repository is implemented by the shared GORM store. Finalize must condition
// its UPDATE on status=started, making terminal rows immutable even when a
// response body is closed more than once.
type Repository interface {
	Create(ctx context.Context, event *Event) error
	Finalize(ctx context.Context, tenantID uint64, eventID string, update FinalUpdate) error
	ListFinal(ctx context.Context, tenantID uint64, after time.Time, afterEventID string, limit int) ([]*Event, error)
	ListStaleStarted(ctx context.Context, tenantID uint64, startedBefore time.Time, limit int) ([]*Event, error)
}
