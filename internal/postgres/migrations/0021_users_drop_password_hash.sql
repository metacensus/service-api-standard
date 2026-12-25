-- The service stores no password: a member signs in with a passkey alone.
ALTER TABLE users DROP COLUMN password_hash;
