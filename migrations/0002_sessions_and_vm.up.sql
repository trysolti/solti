-- Session + VM lifecycle schema (solti-oss spec §6.2, §7, §9.2; W3).
-- Append-only addition on top of 0001_core_identity (§6.1).

CREATE TABLE agent_sessions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id uuid NOT NULL REFERENCES projects(id),
    state text NOT NULL CHECK (state IN ('scheduled','provisioning','booting','running',
                                         'idle','turn_running','tearing_down','completed',
                                         'failed','canceled')),
    template jsonb NOT NULL,           -- prompt, system_prompt, model_provider, model, image, env (sealed), timeout_seconds
    vm jsonb,                          -- VMRef + size + spot + region/zone + PlacementDecision.note (§3.5)
    tunnel_session_id text,
    workspace jsonb,                   -- workspace volume binding
    cost_estimate jsonb,               -- {usd_per_hour, usd_total, source} (§11)
    dispatched_at timestamptz,
    started_at timestamptz,
    finished_at timestamptz,
    idle_since timestamptz,            -- drives the 15m no-viewer idle kill (§8)
    error text,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Claim queue for the scheduler tick (§8): scheduled sessions, oldest first.
CREATE INDEX idx_agent_sessions_claim
    ON agent_sessions (created_at, id) WHERE state = 'scheduled';

-- Append-only transcript index (§6.2, §12 audit trail).
CREATE TABLE session_events (
    id bigserial PRIMARY KEY,
    session_id uuid NOT NULL REFERENCES agent_sessions(id),
    kind text NOT NULL,
    payload jsonb,
    at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX idx_session_events_session ON session_events (session_id, id);

CREATE TABLE workspace_volumes (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id uuid NOT NULL REFERENCES projects(id),
    mode text NOT NULL CHECK (mode IN ('persistent','ephemeral')),
    location jsonb,                    -- resolved StorageProvider location (§3.3)
    last_session_id uuid,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE cron_agent_sessions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id uuid NOT NULL REFERENCES projects(id),
    name text NOT NULL,
    schedule_cron text NOT NULL,       -- 5-field cron expr
    schedule_tz text NOT NULL DEFAULT 'UTC',
    template jsonb NOT NULL,           -- prompt, system_prompt, model_provider, model, image, env, timeout_seconds
    concurrency_policy text NOT NULL DEFAULT 'forbid' CHECK (concurrency_policy IN ('forbid','allow','replace')),
    workspace_mode text NOT NULL DEFAULT 'ephemeral' CHECK (workspace_mode IN ('persistent','ephemeral')),
    webhook_url text,
    webhook_secret bytea,
    enabled boolean NOT NULL DEFAULT true,
    next_run_at timestamptz NOT NULL,  -- aligned to tz; recomputed after every tick (§9.2)
    last_run_at timestamptz,
    skipped_count int NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz,
    UNIQUE (project_id, name)
);

CREATE INDEX idx_cron_agent_sessions_due
    ON cron_agent_sessions (next_run_at) WHERE enabled;

CREATE TABLE cron_agent_session_runs (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    cron_session_id uuid NOT NULL REFERENCES cron_agent_sessions(id),
    agent_session_id uuid REFERENCES agent_sessions(id),  -- set once spawned
    trigger text NOT NULL CHECK (trigger IN ('scheduled','manual')),
    state text NOT NULL,               -- mirrors agent_sessions.state
    started_at timestamptz,
    finished_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX idx_cron_agent_session_runs_cron ON cron_agent_session_runs (cron_session_id, id);

-- SOLTI_VM_TOKEN one-time bootstrap credentials (§7.2): single-use,
-- TTL-bound, pre-bound to the session, provider VM id bound at first use.
CREATE TABLE vm_tokens (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    session_id uuid NOT NULL UNIQUE REFERENCES agent_sessions(id),
    token_hash bytea NOT NULL,         -- SHA-256 of the clear token
    expires_at timestamptz NOT NULL,
    used_at timestamptz,               -- single-use (§7.2)
    bound_vm jsonb                     -- provider VM id bound at first use
);
