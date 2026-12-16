-- A publication is found by every identifier its record holds. The record's
-- identifiers are the source; this table indexes them so no two publications
-- hold one, and replaces the doi and pmid columns.

-- Stored records gain the identifiers their doi and pmid fields name, where
-- the record has no entry of that scheme.
UPDATE publications p
SET record = jsonb_set(p.record, '{identifiers}',
    coalesce(p.record -> 'identifiers', '[]'::jsonb)
    || CASE WHEN p.doi IS NOT NULL AND NOT coalesce(p.record -> 'identifiers', '[]'::jsonb) @> '[{"scheme": "Doi"}]'
            THEN jsonb_build_array(jsonb_build_object('scheme', 'Doi', 'value', p.doi))
            ELSE '[]'::jsonb END
    || CASE WHEN p.pmid IS NOT NULL AND NOT coalesce(p.record -> 'identifiers', '[]'::jsonb) @> '[{"scheme": "Pmid"}]'
            THEN jsonb_build_array(jsonb_build_object('scheme', 'Pmid', 'value', p.pmid))
            ELSE '[]'::jsonb END)
WHERE (p.doi IS NOT NULL AND NOT coalesce(p.record -> 'identifiers', '[]'::jsonb) @> '[{"scheme": "Doi"}]')
   OR (p.pmid IS NOT NULL AND NOT coalesce(p.record -> 'identifiers', '[]'::jsonb) @> '[{"scheme": "Pmid"}]');

-- scheme is the enum's name, as the record writes it.
CREATE TABLE publication_identifiers (
    scheme         text NOT NULL,
    value          text NOT NULL,
    publication_id text NOT NULL REFERENCES publications,
    PRIMARY KEY (scheme, value)
);
CREATE INDEX publication_identifiers_publication ON publication_identifiers (publication_id);

INSERT INTO publication_identifiers (scheme, value, publication_id)
SELECT DISTINCT i ->> 'scheme', i ->> 'value', p.id
FROM publications p, jsonb_array_elements(p.record -> 'identifiers') i
WHERE coalesce(i ->> 'value', '') <> '';

-- Dropping the columns drops their unique constraints and the CHECK on them.
ALTER TABLE publications DROP COLUMN doi, DROP COLUMN pmid;
