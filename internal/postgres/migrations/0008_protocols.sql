-- A topic's one protocol, stored whole. It is keyed by topic and carries no
-- foreign key to topics: the service checks the topic above the seam, and
-- store.Protocols holds a protocol for any topic it is given.
CREATE TABLE protocols (
    topic_id text  PRIMARY KEY,
    id       text  NOT NULL UNIQUE,
    record   jsonb NOT NULL
);
