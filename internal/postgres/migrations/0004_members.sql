-- A topic's author is the owner of its signing key; membership is read through
-- this index.
CREATE INDEX topics_author_key ON topics ((record #>> '{userSignature,keyId}'));

-- A prop's authorId is the owner of its signing key. It sits outside the
-- content digest and every signature, so stored props gain it unchanged
-- otherwise.
UPDATE props p
SET record = jsonb_set(p.record, '{authorId}', to_jsonb(k.user_id))
FROM user_keys k
WHERE k.key_id = p.record #>> '{userSignature,keyId}'
  AND p.record -> 'authorId' IS NULL;
