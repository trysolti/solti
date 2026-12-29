-- Reverse of 0004_budget_guardrails.up.sql.
ALTER TABLE cron_agent_session_runs DROP COLUMN IF EXISTS skip_reason;
ALTER TABLE cron_agent_sessions DROP COLUMN IF EXISTS precheck_url;
ALTER TABLE cron_agent_sessions DROP COLUMN IF EXISTS failure_streak;
ALTER TABLE cron_agent_sessions DROP COLUMN IF EXISTS disabled_reason;
ALTER TABLE cron_agent_sessions DROP COLUMN IF EXISTS disable_after_failures;
ALTER TABLE cron_agent_sessions DROP COLUMN IF EXISTS monthly_budget_usd;
ALTER TABLE agent_sessions DROP COLUMN IF EXISTS usage;
