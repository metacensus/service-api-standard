-- The time a message was recorded, lifted from its record so the run chat's
-- sweep reads the member messages of a time window through an index. A row
-- written without it, as a pod still on the earlier image writes one during a
-- rollout, takes the epoch, which no sweep window holds.
ALTER TABLE run_messages ADD COLUMN recorded timestamptz NOT NULL DEFAULT 'epoch';
UPDATE run_messages SET recorded = (record->>'recorded')::timestamptz WHERE record ? 'recorded';

CREATE INDEX run_messages_member_recorded
    ON run_messages (recorded)
    WHERE record->>'role' = 'Member';
