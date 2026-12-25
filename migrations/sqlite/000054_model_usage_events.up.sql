CREATE TABLE IF NOT EXISTS model_usage_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id VARCHAR(64) NOT NULL UNIQUE,
    tenant_id BIGINT NOT NULL,
    request_id VARCHAR(255) NOT NULL DEFAULT '',
    session_id VARCHAR(255) NOT NULL DEFAULT '',
    attribution_source VARCHAR(24) NOT NULL DEFAULT 'native',
    ticket_id VARCHAR(255) NOT NULL DEFAULT '',
    organization_id VARCHAR(255) NOT NULL DEFAULT '',
    account_id VARCHAR(255) NOT NULL DEFAULT '',
    operation_id VARCHAR(255) NOT NULL DEFAULT '',
    operation_type VARCHAR(96) NOT NULL DEFAULT '',
    run_id VARCHAR(255) NOT NULL DEFAULT '',
    agent_id VARCHAR(255) NOT NULL DEFAULT '',
    knowledge_base_id VARCHAR(255) NOT NULL DEFAULT '',
    document_id VARCHAR(255) NOT NULL DEFAULT '',
    attribution_issued_at DATETIME,
    attribution_expires_at DATETIME,
    model_id VARCHAR(160) NOT NULL DEFAULT '',
    model_name VARCHAR(255) NOT NULL DEFAULT '',
    service VARCHAR(32) NOT NULL,
    purpose VARCHAR(96) NOT NULL DEFAULT '',
    status VARCHAR(24) NOT NULL,
    usage_reported BOOLEAN NOT NULL DEFAULT FALSE,
    usage JSONB,
    metrics JSONB NOT NULL DEFAULT '{}',
    error_code VARCHAR(96) NOT NULL DEFAULT '',
    correction_of VARCHAR(64) NOT NULL DEFAULT '',
    started_at DATETIME NOT NULL,
    finished_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT model_usage_events_status_check
        CHECK (status IN ('started', 'completed', 'failed', 'usage_missing'))
);
CREATE INDEX IF NOT EXISTS idx_usage_events_tenant_final
    ON model_usage_events(tenant_id, finished_at, event_id);
CREATE INDEX IF NOT EXISTS idx_usage_events_tenant_started
    ON model_usage_events(tenant_id, started_at) WHERE status = 'started';
CREATE INDEX IF NOT EXISTS idx_usage_events_ticket ON model_usage_events(ticket_id);
CREATE INDEX IF NOT EXISTS idx_usage_events_organization ON model_usage_events(organization_id);
CREATE INDEX IF NOT EXISTS idx_usage_events_account ON model_usage_events(account_id);
CREATE INDEX IF NOT EXISTS idx_usage_events_operation ON model_usage_events(operation_id);
CREATE INDEX IF NOT EXISTS idx_usage_events_knowledge_base ON model_usage_events(knowledge_base_id);
CREATE INDEX IF NOT EXISTS idx_usage_events_model ON model_usage_events(model_id);

CREATE TRIGGER model_usage_events_terminal_immutable_update
BEFORE UPDATE ON model_usage_events
WHEN OLD.status <> 'started'
BEGIN
    SELECT RAISE(ABORT, 'terminal model usage events are immutable');
END;

CREATE TRIGGER model_usage_events_terminal_immutable_delete
BEFORE DELETE ON model_usage_events
WHEN OLD.status <> 'started'
BEGIN
    SELECT RAISE(ABORT, 'terminal model usage events are immutable');
END;
