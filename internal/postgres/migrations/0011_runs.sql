-- A topic's runs and what each holds, every record stored whole and written
-- once. Rows carry seq so a list returns them in creation order.
--
-- A run is keyed by its id and carries topic_id without a foreign key to
-- topics: the service checks the topic above the seam, and store.Runs holds a
-- run for any topic it is given. The rest key under their run.
CREATE TABLE runs (
    seq      bigint GENERATED ALWAYS AS IDENTITY,
    id       text   PRIMARY KEY,
    topic_id text   NOT NULL,
    record   jsonb  NOT NULL
);
CREATE INDEX runs_topic ON runs (topic_id, seq);

CREATE TABLE run_results (
    seq      bigint GENERATED ALWAYS AS IDENTITY,
    id       text   PRIMARY KEY,
    run_id   text   NOT NULL REFERENCES runs,
    paper_id text   NOT NULL,
    record   jsonb  NOT NULL,
    UNIQUE (run_id, paper_id)
);

CREATE TABLE run_vocabularies (
    seq    bigint GENERATED ALWAYS AS IDENTITY,
    id     text   PRIMARY KEY,
    run_id text   NOT NULL REFERENCES runs,
    name   text   NOT NULL,
    record jsonb  NOT NULL,
    UNIQUE (run_id, name)
);

-- paper_id is empty for the run-wide set, whose presence completes the run.
CREATE TABLE run_review_sets (
    seq      bigint GENERATED ALWAYS AS IDENTITY,
    id       text   PRIMARY KEY,
    run_id   text   NOT NULL REFERENCES runs,
    paper_id text   NOT NULL,
    record   jsonb  NOT NULL,
    UNIQUE (run_id, paper_id)
);

CREATE TABLE run_judgments (
    seq      bigint GENERATED ALWAYS AS IDENTITY,
    id       text   PRIMARY KEY,
    run_id   text   NOT NULL REFERENCES runs,
    user_id  text   NOT NULL,
    item_key text   NOT NULL,
    record   jsonb  NOT NULL
);
CREATE INDEX run_judgments_run ON run_judgments (run_id, seq);
