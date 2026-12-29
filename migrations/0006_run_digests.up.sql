-- Run digests & notifications (solti-oss spec §9.5; W14). Append-only
-- addition on top of 0005_credential_broker (§6.1).

-- Run summary artifact (§9.5): written by the scheduler at the run's
-- terminal transition — {last_assistant_message, exit_state, exit_reason,
-- duration_s, cost{vm_usd, tokens_usd, total_usd}, agent_session_id,
-- skip_reason, links{transcript, cron_run}}. Delivery payloads
-- (Slack/Discord/SMTP, §9.5) derive from it.
ALTER TABLE cron_agent_session_runs
    ADD COLUMN summary jsonb;

-- Per-cron push policy (§9.5): immediate notification policy for this
-- definition's terminal run events.
ALTER TABLE cron_agent_sessions
    ADD COLUMN notify text NOT NULL DEFAULT 'failure_only'
        CHECK (notify IN ('always', 'failure_only', 'off'));

-- Daily project digest idempotency (§9.5): one digest per project per
-- UTC day; the (project_id, day) pair IS the digest_sent marker — the
-- scheduler claims the day with INSERT … ON CONFLICT DO NOTHING and
-- sends only when the insert wins.
CREATE TABLE project_digests (
    project_id uuid NOT NULL REFERENCES projects(id),
    day date NOT NULL,                 -- the send day (reports the previous UTC day)
    sent_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (project_id, day)
);
