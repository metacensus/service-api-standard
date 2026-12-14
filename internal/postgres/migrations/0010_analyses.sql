-- topic_id carries no foreign key to topics: the service checks the topic
-- above the seam, and store.Analyses holds a record for any topic it is given.
-- Rows carry seq so a list returns them in creation order. A revision is
-- bigint so every uint32 the contract carries fits.
CREATE TABLE analysis_specs (
    seq      bigint  GENERATED ALWAYS AS IDENTITY,
    id       text    PRIMARY KEY,
    topic_id text    NOT NULL,
    latest   bigint  NOT NULL
);
CREATE INDEX analysis_specs_topic ON analysis_specs (topic_id, seq);

CREATE TABLE analysis_spec_revisions (
    spec_id  text    NOT NULL REFERENCES analysis_specs,
    revision bigint  NOT NULL,
    record   jsonb   NOT NULL,
    PRIMARY KEY (spec_id, revision)
);

CREATE TABLE analysis_confirmations (
    spec_id  text    NOT NULL,
    revision bigint  NOT NULL,
    record   jsonb   NOT NULL,
    PRIMARY KEY (spec_id, revision),
    FOREIGN KEY (spec_id, revision) REFERENCES analysis_spec_revisions
);

-- runner is the one caller UpdateAnalysis accepts; the record never names it.
CREATE TABLE analyses (
    seq           bigint  GENERATED ALWAYS AS IDENTITY,
    id            text    PRIMARY KEY,
    topic_id      text    NOT NULL,
    spec_id       text    NOT NULL,
    spec_revision bigint  NOT NULL,
    runner        text    NOT NULL,
    running       boolean NOT NULL,
    record        jsonb   NOT NULL,
    FOREIGN KEY (spec_id, spec_revision) REFERENCES analysis_confirmations
);
CREATE INDEX analyses_topic ON analyses (topic_id, seq);
