-- A publication's doi and pmid keys leave the contract, and the strict decode
-- of a stored record refuses a key it no longer knows. A record written after
-- 0005 may name a DOI or PMID in those keys alone, though publication_identifiers
-- already indexes it, so each is first made an entry of the record's identifiers
-- where none holds that value, and then both keys are removed.
UPDATE publications p
SET record = jsonb_set(p.record, '{identifiers}',
    coalesce(p.record -> 'identifiers', '[]'::jsonb)
    || CASE WHEN coalesce(p.record ->> 'doi', '') <> ''
             AND NOT coalesce(p.record -> 'identifiers', '[]'::jsonb) @> jsonb_build_array(jsonb_build_object('scheme', 'Doi', 'value', p.record ->> 'doi'))
            THEN jsonb_build_array(jsonb_build_object('scheme', 'Doi', 'value', p.record ->> 'doi'))
            ELSE '[]'::jsonb END
    || CASE WHEN coalesce(p.record ->> 'pmid', '') <> ''
             AND NOT coalesce(p.record -> 'identifiers', '[]'::jsonb) @> jsonb_build_array(jsonb_build_object('scheme', 'Pmid', 'value', p.record ->> 'pmid'))
            THEN jsonb_build_array(jsonb_build_object('scheme', 'Pmid', 'value', p.record ->> 'pmid'))
            ELSE '[]'::jsonb END) - 'doi' - 'pmid'
WHERE p.record ? 'doi' OR p.record ? 'pmid';
