-- When each address was last put to the files bucket. A put upserts its row
-- before writing the object; the sweep deletes an object only while holding
-- its row FOR UPDATE, so a put of an address the sweep is deleting waits, and
-- writes the object again once the delete commits.
CREATE TABLE publication_file_puts (
    sha256 text        PRIMARY KEY,
    put_at timestamptz NOT NULL
);
