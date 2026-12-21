package postgres

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
)

// Unsigned is store.Unsigned over the tables of the records no member signs:
// publications, their versions, and the papers that include a publication in
// a topic.
type Unsigned struct {
	pool *pgxpool.Pool
}

var _ store.Unsigned = (*Unsigned)(nil)

// NewUnsigned returns an Unsigned over pool, the one Store uses; Migrate must
// already have run.
func NewUnsigned(pool *pgxpool.Pool) *Unsigned { return &Unsigned{pool: pool} }

func (u *Unsigned) CreatePublication(ctx context.Context, record *v1.Publication) error {
	const op = "CreatePublication"
	if _, err := store.ParseID(store.PublicationID, record.GetId()); err != nil {
		return err
	}
	if err := validatePublication(record); err != nil {
		return err
	}
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	err = pgx.BeginFunc(ctx, u.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO publications (id, record) VALUES ($1, $2)`, record.GetId(), doc); err != nil {
			return err
		}
		return holdIdentifiers(ctx, tx, "publication_id", record.GetId(), dedupe(record.GetIdentifiers()))
	})
	return fail(op, err)
}

// holdIdentifiers records ids as held by one holder, named by its column in
// publication_identifiers.
func holdIdentifiers(ctx context.Context, tx pgx.Tx, column, holder string, ids []*v1.Identifier) error {
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `INSERT INTO publication_identifiers (scheme, value, `+column+`) VALUES ($1, $2, $3)`,
			id.GetScheme().String(), id.GetValue(), holder); err != nil {
			return err
		}
	}
	return nil
}

func (u *Unsigned) CreatePublicationVersion(ctx context.Context, record *v1.PublicationVersion) error {
	const op = "CreatePublicationVersion"
	if _, err := store.ParseID(store.PublicationVersionID, record.GetId()); err != nil {
		return err
	}
	if err := validateVersion(record); err != nil {
		return err
	}
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginFunc(ctx, u.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO publication_versions (id, publication_id, stage, published, record) VALUES ($1, $2, $3, $4, $5)`,
			record.GetId(), record.GetPublicationId(), record.GetStage().String(), record.GetPublished(), doc); err != nil {
			return err
		}
		return holdIdentifiers(ctx, tx, "version_id", record.GetId(), dedupe(record.GetIdentifiers()))
	}))
}

func (u *Unsigned) GetPublicationVersion(ctx context.Context, id string) (*v1.PublicationVersion, error) {
	return one(ctx, u.pool, "GetPublicationVersion", &v1.PublicationVersion{}, `SELECT record FROM publication_versions WHERE id = $1`, id)
}

func (u *Unsigned) ListPublicationVersions(ctx context.Context, publicationID string) ([]*v1.PublicationVersion, error) {
	const op = "ListPublicationVersions"
	var exists bool
	if err := u.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM publications WHERE id = $1)`, publicationID).Scan(&exists); err != nil {
		return nil, fail(op, err)
	}
	if !exists {
		return nil, store.NotFound
	}
	return many(ctx, u.pool, op, func() *v1.PublicationVersion { return &v1.PublicationVersion{} },
		`SELECT record FROM publication_versions WHERE publication_id = $1 ORDER BY id`, publicationID)
}

// dedupe drops each identifier already seen, by scheme and value.
func dedupe(all []*v1.Identifier) []*v1.Identifier {
	seen := map[string]bool{}
	return slices.DeleteFunc(slices.Clone(all), func(id *v1.Identifier) bool {
		key := id.GetScheme().String() + "\x00" + id.GetValue()
		dup := seen[key]
		seen[key] = true
		return dup
	})
}

func (u *Unsigned) GetPublication(ctx context.Context, id string) (*v1.Publication, error) {
	return one(ctx, u.pool, "GetPublication", &v1.Publication{}, `SELECT record FROM publications WHERE id = $1`, id)
}

// FindPublicationByIdentifiers answers the publication holding the first of ids
// that any publication holds; an identifier with no scheme or no value matches
// nothing.
func (u *Unsigned) FindPublicationByIdentifiers(ctx context.Context, ids []*v1.Identifier) (*v1.Publication, error) {
	schemes := make([]string, len(ids))
	values := make([]string, len(ids))
	for i, id := range ids {
		schemes[i], values[i] = id.GetScheme().String(), id.GetValue()
	}
	return one(ctx, u.pool, "FindPublicationByIdentifiers", &v1.Publication{},
		`SELECT p.record FROM unnest($1::text[], $2::text[]) WITH ORDINALITY AS q(scheme, value, n)
		JOIN publication_identifiers i ON i.scheme = q.scheme AND i.value = q.value
		JOIN publications p ON p.id = i.publication_id
		WHERE q.scheme <> 'Unspecified' AND q.value <> ''
		ORDER BY q.n LIMIT 1`, schemes, values)
}

func (u *Unsigned) CreatePaper(ctx context.Context, record *v1.Paper) error {
	const op = "CreatePaper"
	if _, err := store.ParseID(store.PaperID, record.GetId()); err != nil {
		return err
	}
	if err := validatePaper(record); err != nil {
		return err
	}
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	_, err = u.pool.Exec(ctx, `INSERT INTO papers (topic_id, id, publication_id, record) VALUES ($1, $2, $3, $4)`,
		record.GetTopicId(), record.GetId(), record.GetPublicationId(), doc)
	return fail(op, err)
}

func (u *Unsigned) GetPaper(ctx context.Context, topicID, paperID string) (*v1.Paper, error) {
	return one(ctx, u.pool, "GetPaper", &v1.Paper{}, `SELECT record FROM papers WHERE topic_id = $1 AND id = $2`, topicID, paperID)
}

// ListPapers answers NotFound for a topic that does not exist, and an empty
// list for one that holds no paper.
func (u *Unsigned) ListPapers(ctx context.Context, topicID string) ([]*v1.Paper, error) {
	const op = "ListPapers"
	var exists bool
	if err := u.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM topics WHERE id = $1)`, topicID).Scan(&exists); err != nil {
		return nil, fail(op, err)
	}
	if !exists {
		return nil, store.NotFound
	}
	return many(ctx, u.pool, op, func() *v1.Paper { return &v1.Paper{} }, `SELECT record FROM papers WHERE topic_id = $1 ORDER BY id`, topicID)
}

func (u *Unsigned) FindPaper(ctx context.Context, topicID, publicationID string) (*v1.Paper, error) {
	return one(ctx, u.pool, "FindPaper", &v1.Paper{},
		`SELECT record FROM papers WHERE topic_id = $1 AND publication_id = $2`, topicID, publicationID)
}
