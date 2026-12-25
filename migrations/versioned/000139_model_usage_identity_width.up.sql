-- Match the usage feed and attribution-ticket contracts. The initial 000138
-- widths only fit bare UUIDs; synthetic service/session identities and the
-- signed attribution fields can legitimately be longer. Rejecting the INSERT
-- also refuses the provider call, so the old widths broke embedding and chat.
ALTER TABLE model_usage_events
    ALTER COLUMN request_id TYPE VARCHAR(255),
    ALTER COLUMN session_id TYPE VARCHAR(255),
    ALTER COLUMN ticket_id TYPE VARCHAR(255),
    ALTER COLUMN organization_id TYPE VARCHAR(255),
    ALTER COLUMN account_id TYPE VARCHAR(255),
    ALTER COLUMN operation_id TYPE VARCHAR(255),
    ALTER COLUMN operation_type TYPE VARCHAR(96),
    ALTER COLUMN run_id TYPE VARCHAR(255),
    ALTER COLUMN agent_id TYPE VARCHAR(255),
    ALTER COLUMN knowledge_base_id TYPE VARCHAR(255),
    ALTER COLUMN document_id TYPE VARCHAR(255),
    ALTER COLUMN model_id TYPE VARCHAR(160);
