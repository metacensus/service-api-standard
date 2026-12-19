-- A run's approved versions and the members' conversations about it, every
-- record stored whole and keyed under its run.
--
-- A run's approved version is saved as revisions, each kept: revision counts
-- from 1 within a run, and the latest is the one in force.
CREATE TABLE approved_runs (
    run_id   text   NOT NULL REFERENCES runs,
    revision bigint NOT NULL,
    record   jsonb  NOT NULL,
    PRIMARY KEY (run_id, revision)
);

-- seq counts from 1 within a member's conversation on a run. user_id is the
-- member whose conversation it is, whoever wrote the message.
CREATE TABLE run_messages (
    run_id  text   NOT NULL REFERENCES runs,
    user_id text   NOT NULL,
    seq     bigint NOT NULL,
    record  jsonb  NOT NULL,
    PRIMARY KEY (run_id, user_id, seq)
);
