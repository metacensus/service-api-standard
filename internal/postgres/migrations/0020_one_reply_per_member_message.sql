-- Backstop for the store's rule that a member message holds one agent reply:
-- a reply that slips past the check under concurrency fails as a duplicate key.
CREATE UNIQUE INDEX analysis_messages_one_reply
    ON analysis_messages (spec_id, ((record->>'inReplyTo')::bigint))
    WHERE (record->>'inReplyTo')::bigint > 0;

CREATE UNIQUE INDEX run_messages_one_reply
    ON run_messages (run_id, user_id, ((record->>'inReplyTo')::bigint))
    WHERE (record->>'inReplyTo')::bigint > 0;
