-- The key revocations a user signed, each as its KeyRevocationSigned record.
-- seq orders a user's revocations oldest first. user_id is lifted from the
-- record, so a revocation whose content a Remover removed still lists.
CREATE TABLE key_revocations (
    id      text   PRIMARY KEY,
    seq     bigint GENERATED ALWAYS AS IDENTITY,
    user_id text   NOT NULL REFERENCES users,
    record  jsonb  NOT NULL
);
CREATE INDEX key_revocations_user ON key_revocations (user_id, seq);

-- Each revoked key, with the revocation that revoked it and that revocation's
-- recorded. It is held apart from the record, so a content removal of the
-- revocation leaves its keys revoked, and the trigger below keeps the list
-- only growing: a revoked key is revoked for good.
CREATE TABLE revoked_keys (
    key_id        text        PRIMARY KEY REFERENCES user_keys,
    revocation_id text        NOT NULL REFERENCES key_revocations,
    recorded      timestamptz NOT NULL
);

CREATE FUNCTION revoked_keys_only_grow() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'revoked_keys only grows: % refused', TG_OP;
END
$$;

CREATE TRIGGER revoked_keys_only_grow
    BEFORE UPDATE OR DELETE ON revoked_keys
    FOR EACH ROW EXECUTE FUNCTION revoked_keys_only_grow();

CREATE TRIGGER revoked_keys_never_truncated
    BEFORE TRUNCATE ON revoked_keys
    FOR EACH STATEMENT EXECUTE FUNCTION revoked_keys_only_grow();

-- RevokeCaller ends every session of an account by its caller_id.
CREATE INDEX session_tokens_caller ON session_tokens (caller_id);
