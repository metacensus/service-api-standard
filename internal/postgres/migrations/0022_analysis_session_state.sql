-- The session's state and since, an AnalysisSession holding only those two
-- fields, stored whole so since reads back to the nanosecond. A session row
-- exists once the first message opens it, and that message sets state; null
-- only on a row that predates this migration.
ALTER TABLE analysis_sessions ADD COLUMN state jsonb;
