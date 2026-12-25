-- A topic's paper filters, every revision kept and stored whole: revision
-- counts from 1 within a filter, and the latest is the one in force. seq keeps
-- the order the filters were created in; a filter's id is unique across
-- topics, held on its first revision.
CREATE TABLE paper_filter_revisions (
    seq      bigint GENERATED ALWAYS AS IDENTITY,
    topic_id text   NOT NULL,
    id       text   NOT NULL,
    revision bigint NOT NULL,
    record   jsonb  NOT NULL,
    PRIMARY KEY (topic_id, id, revision)
);
CREATE UNIQUE INDEX paper_filter_revisions_first ON paper_filter_revisions (id) WHERE revision = 1;
