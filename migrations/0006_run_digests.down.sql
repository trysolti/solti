-- Reverse of 0006_run_digests (§6.1 append-only contract).
DROP TABLE IF EXISTS project_digests;

ALTER TABLE cron_agent_sessions
    DROP COLUMN IF EXISTS notify;

ALTER TABLE cron_agent_session_runs
    DROP COLUMN IF EXISTS summary;
