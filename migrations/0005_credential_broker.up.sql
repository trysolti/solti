-- Credential broker (solti-oss spec §7.6; W13). Append-only addition on
-- top of 0004_budget_guardrails (§6.1).

-- Project secret registry: values are stored SEALED (secretsbox
-- AES-256-GCM, §12 — base64(nonce ‖ ciphertext‖tag)); plaintext is
-- never stored or returned by the API. Session templates reference
-- entries as ${secrets.NAME}; at dispatch (§7.6) the control plane
-- unseals ONLY the referenced names and injects them into the §7.2
-- bootstrap bundle.
CREATE TABLE project_secrets (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id uuid NOT NULL REFERENCES projects(id),
    name text NOT NULL CHECK (name ~ '^[a-z0-9_]+$' AND length(name) <= 128),
    sealed_value bytea NOT NULL,       -- secretsbox sealed box (§12)
    description text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (project_id, name)
);

-- Broker audit (§7.6): per session what was minted/injected — kind,
-- store/role ref, version, sha256 of the resolved value, mint scope,
-- expiry. NEVER secret material; names are not secrets.
ALTER TABLE agent_sessions
    ADD COLUMN credential_refs jsonb;
