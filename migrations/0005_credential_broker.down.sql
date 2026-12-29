-- Reverse of 0005_credential_broker (§6.1 append-only contract).
ALTER TABLE agent_sessions
    DROP COLUMN IF EXISTS credential_refs;

DROP TABLE IF EXISTS project_secrets;
