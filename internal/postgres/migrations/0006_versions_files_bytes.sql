-- A publication's versions, the files members upload of them, and the bytes
-- of those files. Each record is stored whole; the columns are what a
-- constraint needs.
CREATE TABLE publication_versions (
    id             text  PRIMARY KEY,
    publication_id text  NOT NULL REFERENCES publications,
    stage          text  NOT NULL,
    published      text  NOT NULL,
    record         jsonb NOT NULL,
    UNIQUE (publication_id, stage, published)
);

-- An identifier has one holder, a publication or a version.
ALTER TABLE publication_identifiers
    ALTER COLUMN publication_id DROP NOT NULL,
    ADD COLUMN version_id text REFERENCES publication_versions,
    ADD CHECK ((publication_id IS NULL) <> (version_id IS NULL));
CREATE INDEX publication_identifiers_version ON publication_identifiers (version_id);

-- A file is anchored, so its record keeps both signatures when its content is
-- removed; sha256 stays as the column that holds one body once per version.
CREATE TABLE publication_files (
    id             text  PRIMARY KEY,
    version_id     text  NOT NULL REFERENCES publication_versions,
    publication_id text  NOT NULL REFERENCES publications,
    sha256         text  NOT NULL,
    record         jsonb NOT NULL,
    UNIQUE (version_id, sha256)
);
CREATE INDEX publication_files_publication ON publication_files (publication_id);

-- Bytes are addressed by their content, so one body held for many files is
-- held once.
CREATE TABLE publication_bytes (
    sha256 text  PRIMARY KEY,
    body   bytea NOT NULL
);
