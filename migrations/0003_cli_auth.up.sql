-- CLI PKCE flow persistence (solti-oss spec §4): pending authorizations
-- (state → code_challenge + loopback redirect) and single-use
-- authorization codes, shared across API replicas. The in-memory store
-- remains for tests; this is the production backing.
CREATE TABLE cli_auth_starts (
    state          text PRIMARY KEY,
    code_challenge text NOT NULL,
    redirect_uri   text NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX idx_cli_auth_starts_created ON cli_auth_starts (created_at);

-- Codes are stored hashed (SHA-256) like api_keys (§4); used_at marks
-- the single-use burn (§4).
CREATE TABLE cli_auth_codes (
    code_hash      bytea PRIMARY KEY,
    user_id        uuid NOT NULL REFERENCES users (id),
    code_challenge text NOT NULL,
    expires_at     timestamptz NOT NULL,
    used_at        timestamptz
);

CREATE INDEX idx_cli_auth_codes_expires ON cli_auth_codes (expires_at);
