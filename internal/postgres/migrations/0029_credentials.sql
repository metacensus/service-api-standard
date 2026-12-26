-- The passkey credential id of each enrolled key and the user handle of each
-- account, as the sign-up and the key enrolment carried them; ListCredentials
-- serves them. Empty where an account predates them.
ALTER TABLE user_keys ADD COLUMN credential_id text NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN user_handle text NOT NULL DEFAULT '';
