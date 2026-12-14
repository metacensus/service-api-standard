-- Methodologies, evidence questions and their members' holds, answers and
-- grades, all unsigned and held apart from the signed records. A methodology
-- is never updated. Rows carry seq so a read returns them in the order each
-- was first set; an update keeps it. A question's holders are derived on read,
-- never stored.
--
-- A question is keyed by its id and carries topic_id without a foreign key to
-- topics: the service checks the topic above the seam, and store.Reviews holds
-- a question for any topic it is given.
CREATE TABLE methodologies (
    seq    bigint GENERATED ALWAYS AS IDENTITY,
    id     text   PRIMARY KEY,
    record jsonb  NOT NULL
);

CREATE TABLE questions (
    seq            bigint GENERATED ALWAYS AS IDENTITY,
    id             text   PRIMARY KEY,
    topic_id       text   NOT NULL,
    methodology_id text   NOT NULL REFERENCES methodologies,
    record         jsonb  NOT NULL
);
CREATE INDEX questions_topic ON questions (topic_id, seq);

CREATE TABLE holds (
    seq         bigint  GENERATED ALWAYS AS IDENTITY,
    question_id text    NOT NULL REFERENCES questions,
    user_id     text    NOT NULL,
    held        boolean NOT NULL,
    record      jsonb   NOT NULL,
    PRIMARY KEY (question_id, user_id)
);

-- paper_id is empty for a criterion of a Question group.
CREATE TABLE answers (
    seq          bigint GENERATED ALWAYS AS IDENTITY,
    question_id  text   NOT NULL REFERENCES questions,
    paper_id     text   NOT NULL,
    criterion_id text   NOT NULL,
    user_id      text   NOT NULL,
    record       jsonb  NOT NULL,
    PRIMARY KEY (question_id, paper_id, criterion_id, user_id)
);

CREATE TABLE grades (
    seq         bigint  GENERATED ALWAYS AS IDENTITY,
    question_id text    NOT NULL REFERENCES questions,
    user_id     text    NOT NULL,
    submitted   boolean NOT NULL,
    record      jsonb   NOT NULL,
    PRIMARY KEY (question_id, user_id)
);
