-- Removing an anchored record's content sets removal in the stored record and
-- keeps both signatures. A removed user's email is NULL: the address is
-- content, and UNIQUE holds only between emails present.
ALTER TABLE users ALTER COLUMN email DROP NOT NULL;
