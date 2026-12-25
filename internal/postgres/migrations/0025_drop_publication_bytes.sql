-- Files' bytes are held in the files bucket, one object per sha256, so the
-- table that held them in Postgres goes.
DROP TABLE IF EXISTS publication_bytes;

COMMENT ON TABLE publication_file_puts IS
    'When each address was last put to the files bucket. internal/objectstore holds how a put and the sweep use it.';
