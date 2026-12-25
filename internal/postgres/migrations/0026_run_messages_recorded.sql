-- The time a message was recorded, lifted from its record so the run chat's
-- sweep reads the member messages of a time window through an index.
ALTER TABLE run_messages ADD COLUMN recorded timestamptz;
UPDATE run_messages SET recorded = COALESCE((record->>'recorded')::timestamptz, 'epoch');
ALTER TABLE run_messages ALTER COLUMN recorded SET NOT NULL;

CREATE INDEX run_messages_member_recorded
    ON run_messages (recorded)
    WHERE record->>'role' = 'Member';
