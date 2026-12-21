-- Core identity + bootstrap schema (solti-oss spec §6.2, W2 subset).
-- Session/cron/workspace tables arrive with their workstreams (W3/W5);
-- migrations are append-only once released (§6.1).

CREATE EXTENSION IF NOT EXISTS citext;

CREATE TABLE users (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email citext UNIQUE NOT NULL,
    password_hash text,                -- argon2id PHC string; NULL for OIDC-only users
    oidc_issuer text,
    oidc_subject text,
    UNIQUE (oidc_issuer, oidc_subject),
    display_name text,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE orgs (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    slug citext UNIQUE NOT NULL,
    name text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE org_members (
    org_id uuid NOT NULL REFERENCES orgs(id),
    user_id uuid NOT NULL REFERENCES users(id),
    role text NOT NULL CHECK (role IN ('org_admin','member')),
    PRIMARY KEY (org_id, user_id)
);

CREATE TABLE projects (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL REFERENCES orgs(id),
    slug citext NOT NULL,
    name text NOT NULL,
    storage jsonb,                     -- resolved StorageProvider location (§3.3)
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, slug)
);

CREATE TABLE api_keys (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL REFERENCES orgs(id),
    project_id uuid REFERENCES projects(id),   -- NULL = org-scoped
    user_id uuid NOT NULL REFERENCES users(id),
    name text NOT NULL,
    prefix text NOT NULL,              -- first 11 chars of the sk_ token, display only
    key_hash bytea NOT NULL,           -- SHA-256 of the full sk_ token
    created_at timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz,
    revoked_at timestamptz
);

CREATE INDEX idx_api_keys_prefix ON api_keys (prefix) WHERE revoked_at IS NULL;

-- Declarative first-boot bootstrap singleton (§5.2): id=1 row stores the
-- SHA-256 digest of the effective declaration.
CREATE TABLE bootstrap_state (
    id int PRIMARY KEY CHECK (id = 1),
    digest bytea NOT NULL,
    applied_at timestamptz NOT NULL DEFAULT now()
);
