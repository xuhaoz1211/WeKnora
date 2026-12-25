-- One immutable accounting fact per real provider request. Rows are inserted
-- as started and may transition once to completed/failed/usage_missing.
CREATE TABLE IF NOT EXISTS model_usage_events (
    id BIGSERIAL PRIMARY KEY,
    event_id VARCHAR(64) NOT NULL UNIQUE,
    tenant_id BIGINT NOT NULL,
    request_id VARCHAR(128) NOT NULL DEFAULT '',
    session_id VARCHAR(64) NOT NULL DEFAULT '',
    attribution_source VARCHAR(24) NOT NULL DEFAULT 'native',
    ticket_id VARCHAR(128) NOT NULL DEFAULT '',
    organization_id VARCHAR(128) NOT NULL DEFAULT '',
    account_id VARCHAR(128) NOT NULL DEFAULT '',
    operation_id VARCHAR(128) NOT NULL DEFAULT '',
    operation_type VARCHAR(64) NOT NULL DEFAULT '',
    run_id VARCHAR(128) NOT NULL DEFAULT '',
    agent_id VARCHAR(128) NOT NULL DEFAULT '',
    knowledge_base_id VARCHAR(64) NOT NULL DEFAULT '',
    document_id VARCHAR(64) NOT NULL DEFAULT '',
    attribution_issued_at TIMESTAMPTZ,
    attribution_expires_at TIMESTAMPTZ,
    model_id VARCHAR(64) NOT NULL DEFAULT '',
    model_name VARCHAR(255) NOT NULL DEFAULT '',
    service VARCHAR(32) NOT NULL,
    purpose VARCHAR(96) NOT NULL DEFAULT '',
    status VARCHAR(24) NOT NULL,
    usage_reported BOOLEAN NOT NULL DEFAULT FALSE,
    usage JSONB,
    metrics JSONB NOT NULL DEFAULT '{}',
    error_code VARCHAR(96) NOT NULL DEFAULT '',
    correction_of VARCHAR(64) NOT NULL DEFAULT '',
    started_at TIMESTAMPTZ NOT NULL,
    finished_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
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

-- A terminal accounting fact can only be corrected by a compensating event.
-- The repository also guards its Finalize update, but direct SQL must not be
-- able to rewrite or delete a fact after HomeClaw has synchronized it.
CREATE OR REPLACE FUNCTION reject_model_usage_terminal_mutation()
RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'terminal model usage events are immutable';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER model_usage_events_terminal_immutable
BEFORE UPDATE OR DELETE ON model_usage_events
FOR EACH ROW
WHEN (OLD.status <> 'started')
EXECUTE FUNCTION reject_model_usage_terminal_mutation();
