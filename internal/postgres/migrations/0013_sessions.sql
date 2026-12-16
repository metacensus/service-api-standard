-- The session tokens auth.Sessions hands out, each stored as the SHA-256 of
-- the bearer token, so a leaked database or backup holds no usable token.
-- session_id names the login lineage a token was minted on; Revoke drops it
-- whole. Rows are deleted when a refresh token rotates or its lineage is
-- revoked, and rows past expires_at when the next session is issued.
CREATE TABLE session_tokens (
    hash       bytea       PRIMARY KEY,
    kind       text        NOT NULL CHECK (kind IN ('access', 'refresh')),
    session_id text        NOT NULL,
    caller_id  text        NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX session_tokens_session ON session_tokens (session_id);
CREATE INDEX session_tokens_expires ON session_tokens (expires_at);
