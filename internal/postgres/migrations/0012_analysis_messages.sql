-- A spec's agent session and its conversation. A session row exists once the
-- spec's first message opened it, and holds the sandbox it opened in, as
-- AnalysisSandbox.Kind's number; a spec's revisions and the agent's proposals
-- are held to it.
CREATE TABLE analysis_sessions (
    spec_id text    PRIMARY KEY REFERENCES analysis_specs,
    sandbox integer NOT NULL
);

-- seq counts from 1 within a spec; the record is stored whole.
CREATE TABLE analysis_messages (
    spec_id text   NOT NULL REFERENCES analysis_sessions,
    seq     bigint NOT NULL,
    record  jsonb  NOT NULL,
    PRIMARY KEY (spec_id, seq)
);
