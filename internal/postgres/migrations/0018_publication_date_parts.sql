-- A publication's published becomes a PublicationDate message under the same
-- JSON name, and the strict decode of a stored record refuses the string a
-- record held before. An empty string drops the key; a string of a year with an
-- optional month, named or numbered, and an optional day becomes those parts;
-- any other string, such as a range of months, becomes the date's medlineDate.
-- A paper's embedded publication is filled on read, so a stored copy of it goes.
UPDATE publications
SET record = CASE
    WHEN record ->> 'published' = '' THEN record - 'published'
    WHEN m IS NOT NULL THEN jsonb_set(record, '{published}',
        jsonb_strip_nulls(jsonb_build_object('year', m[1], 'month', m[2], 'day', m[3])))
    ELSE jsonb_set(record, '{published}', jsonb_build_object('medlineDate', record ->> 'published'))
END
FROM (SELECT id, regexp_match(record ->> 'published',
    '^(\d{4})(?: (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec|\d{1,2}))?(?: (\d{1,2}))?$') AS m
    FROM publications) d
WHERE publications.id = d.id AND jsonb_typeof(record -> 'published') = 'string';

UPDATE papers SET record = record - 'publication' WHERE record ? 'publication';
