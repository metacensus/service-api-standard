package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/proto"
)

// Reviews is store.Reviews over the tables of methodologies, questions and
// their members' holds, answers and grades. A question's holders are derived on
// every read. Every write locks its question's row first, so the writes of one
// question run one at a time and a submission is checked against the answers it
// submits.
type Reviews struct {
	pool *pgxpool.Pool
}

var _ store.Reviews = (*Reviews)(nil)

// NewReviews returns a Reviews over pool; Migrate must already have run.
func NewReviews(pool *pgxpool.Pool) *Reviews { return &Reviews{pool: pool} }

func (r *Reviews) CreateMethodology(ctx context.Context, record *v1.Methodology) error {
	const op = "CreateMethodology"
	if err := validateMethodology(record); err != nil {
		return err
	}
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO methodologies (id, record) VALUES ($1, $2)`, record.GetId(), doc)
	return fail(op, err)
}

func (r *Reviews) GetMethodology(ctx context.Context, id string) (*v1.Methodology, error) {
	return one(ctx, r.pool, "GetMethodology", &v1.Methodology{}, `SELECT record FROM methodologies WHERE id = $1`, id)
}

func (r *Reviews) ListMethodologies(ctx context.Context) ([]*v1.Methodology, error) {
	return many(ctx, r.pool, "ListMethodologies", func() *v1.Methodology { return &v1.Methodology{} }, `SELECT record FROM methodologies ORDER BY seq`)
}

func (r *Reviews) CreateQuestion(ctx context.Context, record *v1.Question) error {
	const op = "CreateQuestion"
	if _, err := store.ParseID(store.QuestionID, record.GetId()); err != nil {
		return err
	}
	stored := proto.Clone(record).(*v1.Question)
	stored.Holders = nil
	doc, err := contract.Marshal(stored)
	if err != nil {
		return fail(op, err)
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO questions (id, topic_id, methodology_id, record) VALUES ($1, $2, $3, $4)`,
		record.GetId(), record.GetTopicId(), record.GetMethodologyId(), doc)
	return fail(op, err)
}

func (r *Reviews) GetQuestion(ctx context.Context, topicID, questionID string) (*v1.Question, error) {
	const op = "GetQuestion"
	var out []*v1.Question
	err := r.read(ctx, op, func(tx pgx.Tx) (err error) {
		out, err = questionsOf(ctx, tx, op, topicID, questionID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, store.NotFound
	}
	return out[0], nil
}

func (r *Reviews) ListQuestions(ctx context.Context, topicID string) ([]*v1.Question, error) {
	const op = "ListQuestions"
	var out []*v1.Question
	err := r.read(ctx, op, func(tx pgx.Tx) (err error) {
		out, err = questionsOf(ctx, tx, op, topicID, "")
		return err
	})
	return out, err
}

func (r *Reviews) SetHold(ctx context.Context, record *v1.Hold) error {
	const op = "SetHold"
	stored := proto.Clone(record).(*v1.Hold)
	stored.Submitted = nil
	doc, err := contract.Marshal(stored)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, _, err := lock(ctx, tx, record.GetTopicId(), record.GetQuestionId()); err != nil {
			return err
		}
		if !record.GetHeld() {
			var holds, submitted bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM holds WHERE question_id = $1 AND user_id = $2),
				EXISTS (SELECT 1 FROM grades WHERE question_id = $1 AND user_id = $2 AND submitted)`,
				record.GetQuestionId(), record.GetUserId()).Scan(&holds, &submitted); err != nil {
				return err
			}
			if !holds {
				return nil
			}
			if submitted {
				return store.Submitted
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO holds (question_id, user_id, held, record) VALUES ($1, $2, $3, $4)
			ON CONFLICT (question_id, user_id) DO UPDATE SET held = EXCLUDED.held, record = EXCLUDED.record`,
			record.GetQuestionId(), record.GetUserId(), record.GetHeld(), doc)
		return err
	}))
}

func (r *Reviews) SetAnswer(ctx context.Context, record *v1.Answer) error {
	const op = "SetAnswer"
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q, m, err := writable(ctx, tx, record.GetTopicId(), record.GetQuestionId(), record.GetUserId())
		if err != nil {
			return err
		}
		if err := validateAnswer(m, q, record); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO answers (question_id, paper_id, criterion_id, user_id, record) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (question_id, paper_id, criterion_id, user_id) DO UPDATE SET record = EXCLUDED.record`,
			record.GetQuestionId(), record.GetPaperId(), record.GetCriterionId(), record.GetUserId(), doc)
		return err
	}))
}

func (r *Reviews) ListAnswers(ctx context.Context, topicID, questionID, callerID, paperID, userID string) ([]*v1.Answer, error) {
	const op = "ListAnswers"
	var out []*v1.Answer
	err := r.read(ctx, op, func(tx pgx.Tx) error {
		own, err := readsOnlyOwn(ctx, tx, topicID, questionID, callerID)
		if err != nil {
			return err
		}
		out, err = many(ctx, tx, op, func() *v1.Answer { return &v1.Answer{} },
			`SELECT record FROM answers WHERE question_id = $1 AND (NOT $2 OR user_id = $3)
			AND ($4 = '' OR paper_id = $4) AND ($5 = '' OR user_id = $5) ORDER BY seq`, questionID, own, callerID, paperID, userID)
		return err
	})
	return out, err
}

func (r *Reviews) SetGrade(ctx context.Context, record *v1.Grade) error {
	const op = "SetGrade"
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q, m, err := writable(ctx, tx, record.GetTopicId(), record.GetQuestionId(), record.GetUserId())
		if err != nil {
			return err
		}
		if err := validateGrade(m, record); err != nil {
			return err
		}
		if record.GetSubmitted() != nil {
			answers, err := many(ctx, tx, op, func() *v1.Answer { return &v1.Answer{} },
				`SELECT record FROM answers WHERE question_id = $1 AND user_id = $2`, record.GetQuestionId(), record.GetUserId())
			if err != nil {
				return err
			}
			if !complete(m, q, record, answers) {
				return store.Incomplete
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO grades (question_id, user_id, submitted, record) VALUES ($1, $2, $3, $4)
			ON CONFLICT (question_id, user_id) DO UPDATE SET submitted = EXCLUDED.submitted, record = EXCLUDED.record`,
			record.GetQuestionId(), record.GetUserId(), record.GetSubmitted() != nil, doc)
		return err
	}))
}

func (r *Reviews) ListGrades(ctx context.Context, topicID, questionID, callerID, userID string) ([]*v1.Grade, error) {
	const op = "ListGrades"
	var out []*v1.Grade
	err := r.read(ctx, op, func(tx pgx.Tx) error {
		own, err := readsOnlyOwn(ctx, tx, topicID, questionID, callerID)
		if err != nil {
			return err
		}
		out, err = many(ctx, tx, op, func() *v1.Grade { return &v1.Grade{} },
			`SELECT record FROM grades WHERE question_id = $1 AND (NOT $2 OR user_id = $3) AND ($4 = '' OR user_id = $4) ORDER BY seq`,
			questionID, own, callerID, userID)
		return err
	})
	return out, err
}

// read runs fn over one snapshot, so a question and its holders, or the read
// rule and the records it limits, are read together.
func (r *Reviews) read(ctx context.Context, op string, fn func(tx pgx.Tx) error) error {
	return fail(op, pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, fn))
}

// questionsOf returns a topic's questions in creation order, or the one named
// by questionID, each with its holders filled.
func questionsOf(ctx context.Context, db queryer, op, topicID, questionID string) ([]*v1.Question, error) {
	rows, err := db.Query(ctx, `SELECT record FROM questions q
		WHERE q.topic_id = $1 AND ($2 = '' OR q.id = $2) ORDER BY q.seq`, topicID, questionID)
	if err != nil {
		return nil, fail(op, err)
	}
	questions, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*v1.Question, error) {
		var doc []byte
		if err := row.Scan(&doc); err != nil {
			return nil, err
		}
		q := &v1.Question{}
		return q, decode(doc, q)
	})
	if err != nil {
		return nil, fail(op, err)
	}
	if questions == nil {
		return []*v1.Question{}, nil
	}

	// A holder's submitted is the submitted of that member's grade.
	ids := make([]string, len(questions))
	for i, q := range questions {
		ids[i] = q.GetId()
	}
	rows, err = db.Query(ctx, `SELECT h.question_id, h.record, g.record FROM holds h
		LEFT JOIN grades g ON g.question_id = h.question_id AND g.user_id = h.user_id
		WHERE h.question_id = ANY($1) AND h.held ORDER BY h.seq`, ids)
	if err != nil {
		return nil, fail(op, err)
	}
	type held struct {
		questionID string
		hold       *v1.Hold
	}
	holds, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (held, error) {
		var h held
		var holdDoc, gradeDoc []byte
		if err := row.Scan(&h.questionID, &holdDoc, &gradeDoc); err != nil {
			return h, err
		}
		h.hold = &v1.Hold{}
		if err := decode(holdDoc, h.hold); err != nil {
			return h, err
		}
		grade := &v1.Grade{}
		if gradeDoc != nil {
			if err := decode(gradeDoc, grade); err != nil {
				return h, err
			}
		}
		h.hold.Submitted = grade.GetSubmitted()
		return h, nil
	})
	if err != nil {
		return nil, fail(op, err)
	}
	for _, q := range questions {
		for _, h := range holds {
			if h.questionID == q.GetId() {
				q.Holders = append(q.Holders, h.hold)
			}
		}
	}
	return questions, nil
}

// readsOnlyOwn reports whether callerID has a review of the topic pending,
// which limits them to their own records on every question of it: a question of
// the topic they hold and have not submitted their grade for. NotFound if the
// topic holds no such question.
func readsOnlyOwn(ctx context.Context, db queryer, topicID, questionID, callerID string) (bool, error) {
	var found, own bool
	err := db.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM questions WHERE id = $1 AND topic_id = $2),
		EXISTS (SELECT 1 FROM questions q
			JOIN holds h ON h.question_id = q.id AND h.user_id = $3 AND h.held
			LEFT JOIN grades g ON g.question_id = q.id AND g.user_id = $3
			WHERE q.topic_id = $2 AND NOT COALESCE(g.submitted, false))`, questionID, topicID, callerID).Scan(&found, &own)
	if err != nil {
		return false, err
	}
	if !found {
		return false, store.NotFound
	}
	return own, nil
}

// lock returns a topic's question and its methodology, holding the question's
// row until tx ends. NotFound if the topic holds no such question.
func lock(ctx context.Context, tx pgx.Tx, topicID, questionID string) (*v1.Question, *v1.Methodology, error) {
	var qDoc, mDoc []byte
	if err := tx.QueryRow(ctx, `SELECT q.record, m.record FROM questions q JOIN methodologies m ON m.id = q.methodology_id
		WHERE q.id = $1 AND q.topic_id = $2 FOR UPDATE OF q`, questionID, topicID).Scan(&qDoc, &mDoc); err != nil {
		return nil, nil, err
	}
	q, m := &v1.Question{}, &v1.Methodology{}
	if err := decode(qDoc, q); err != nil {
		return nil, nil, err
	}
	return q, m, decode(mDoc, m)
}

// writable is lock for a user who may write to the question: NotHolder if they
// do not hold it, Submitted once they have submitted.
func writable(ctx context.Context, tx pgx.Tx, topicID, questionID, userID string) (*v1.Question, *v1.Methodology, error) {
	q, m, err := lock(ctx, tx, topicID, questionID)
	if err != nil {
		return nil, nil, err
	}
	var held, submitted bool
	err = tx.QueryRow(ctx, `SELECT h.held, COALESCE(g.submitted, false) FROM holds h
		LEFT JOIN grades g ON g.question_id = h.question_id AND g.user_id = h.user_id
		WHERE h.question_id = $1 AND h.user_id = $2`, questionID, userID).Scan(&held, &submitted)
	switch {
	case errors.Is(err, pgx.ErrNoRows), err == nil && !held:
		return nil, nil, store.NotHolder
	case err != nil:
		return nil, nil, err
	case submitted:
		return nil, nil, store.Submitted
	}
	return q, m, nil
}
