-- The keys a user enrolled through EnrollKey, each as the KeySigned record that
-- binds it; the key itself resolves through user_keys, as the sign-up key does.
-- seq orders a user's keys oldest first.
CREATE TABLE enrolled_keys (
    id      text   PRIMARY KEY,
    seq     bigint GENERATED ALWAYS AS IDENTITY,
    user_id text   NOT NULL REFERENCES users,
    key_id  text   NOT NULL UNIQUE REFERENCES user_keys,
    record  jsonb  NOT NULL
);
CREATE INDEX enrolled_keys_user ON enrolled_keys (user_id, seq);
