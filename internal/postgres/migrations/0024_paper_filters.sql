-- A topic's paper filters, every revision kept and stored whole: revision
-- counts from 1 within a filter, and the latest is the one in force. seq keeps
-- the order the filters were created in. A filter is keyed by its id under its
-- topic.
CREATE TABLE paper_filter_revisions (
    seq      bigint GENERATED ALWAYS AS IDENTITY,
    topic_id text   NOT NULL,
    id       text   NOT NULL,
    revision bigint NOT NULL,
    record   jsonb  NOT NULL,
    PRIMARY KEY (topic_id, id, revision)
);
