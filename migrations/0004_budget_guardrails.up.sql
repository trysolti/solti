-- Budget guardrails (solti-oss spec §9.2, §9.4; W12). Append-only
-- addition on top of 0002_sessions_and_vm (§6.1).

-- Cumulative usage the harness reports on turn boundaries (§7.5
-- usage events; §9.4 budget enforcement consumes it): {input, output,
-- cache_read, cache_write, total_tokens, provenance, turns_completed}.
ALTER TABLE agent_sessions
    ADD COLUMN usage jsonb;

ALTER TABLE cron_agent_sessions
    ADD COLUMN monthly_budget_usd numeric,            -- W12 (§9.4): calendar-month cap, combined VM+tokens
    ADD COLUMN disable_after_failures int,            -- W12 (§9.4): consecutive-failure auto-disable (>= 1 when set)
    ADD COLUMN disabled_reason text,                  -- set when auto-disabled ('consecutive_failures'); cleared on manual re-enable
    ADD COLUMN failure_streak int NOT NULL DEFAULT 0, -- W12: counter driving disable_after_failures
    ADD COLUMN precheck_url text;                     -- W12 (§9.4): zero-cost GET gate before spawn

ALTER TABLE cron_agent_session_runs
    ADD COLUMN skip_reason text;       -- W12 (§9.4): why a tick was skipped ('precheck' | 'budget') on state='skipped' rows
