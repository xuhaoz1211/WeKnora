-- Narrowing is lossy, but LEFT keeps a requested rollback from failing midway
-- on rows accepted by 000139. Event IDs and accounting payloads are unchanged.
ALTER TABLE model_usage_events
    ALTER COLUMN request_id TYPE VARCHAR(128) USING LEFT(request_id, 128),
    ALTER COLUMN session_id TYPE VARCHAR(64) USING LEFT(session_id, 64),
    ALTER COLUMN ticket_id TYPE VARCHAR(128) USING LEFT(ticket_id, 128),
    ALTER COLUMN organization_id TYPE VARCHAR(128) USING LEFT(organization_id, 128),
    ALTER COLUMN account_id TYPE VARCHAR(128) USING LEFT(account_id, 128),
    ALTER COLUMN operation_id TYPE VARCHAR(128) USING LEFT(operation_id, 128),
    ALTER COLUMN operation_type TYPE VARCHAR(64) USING LEFT(operation_type, 64),
    ALTER COLUMN run_id TYPE VARCHAR(128) USING LEFT(run_id, 128),
    ALTER COLUMN agent_id TYPE VARCHAR(128) USING LEFT(agent_id, 128),
    ALTER COLUMN knowledge_base_id TYPE VARCHAR(64) USING LEFT(knowledge_base_id, 64),
    ALTER COLUMN document_id TYPE VARCHAR(64) USING LEFT(document_id, 64),
    ALTER COLUMN model_id TYPE VARCHAR(64) USING LEFT(model_id, 64);
