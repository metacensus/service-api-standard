-- A protocol's registrations, stored whole. protocol_id carries no foreign key
-- to protocols: the service checks the protocol and the digest above the seam,
-- as it does for store.Protocols. challenge is what the user signature covers,
-- held once per topic, so a replay under a fresh id never makes an older draft
-- stand again.
CREATE TABLE protocol_registrations (
    id          text  PRIMARY KEY,
    topic_id    text  NOT NULL REFERENCES topics,
    protocol_id text  NOT NULL,
    challenge   bytea NOT NULL,
    record      jsonb NOT NULL,
    UNIQUE (topic_id, challenge)
);
CREATE INDEX protocol_registrations_protocol ON protocol_registrations (topic_id, protocol_id, id);
