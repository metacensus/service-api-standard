-- The login challenges auth.Challenges hands out, each stored as the SHA-256 of
-- the challenge. Spend deletes the row, so a challenge is accepted once across
-- every replica; rows past expires_at are deleted when the next challenge is
-- issued.
CREATE TABLE login_challenges (
    hash       bytea       PRIMARY KEY,
    expires_at timestamptz NOT NULL
);
CREATE INDEX login_challenges_expires ON login_challenges (expires_at);
