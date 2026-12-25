-- The session's state and since, an AnalysisSession holding only those two
-- fields, stored whole so since reads back to the nanosecond. Null until the
-- first message opens the session.
ALTER TABLE analysis_sessions ADD COLUMN state jsonb;
