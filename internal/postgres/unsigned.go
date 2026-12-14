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

// Unsigned is store.Unsigned over the tables of the records no member signs;
// publications, which papers reference by foreign key, and their versions.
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
		return holdIdentifiers(ctx, tx, "publication_id", record.GetId(), heldIdentifiers(record))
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

// heldIdentifiers is the union of the record's identifiers and the ids its doi
// and pmid fields name, each once.
func heldIdentifiers(p *v1.Publication) []*v1.Identifier {
	all := slices.Clone(p.GetIdentifiers())
	if doi := p.GetDoi(); doi != "" {
		all = append(all, &v1.Identifier{Scheme: v1.Identifier_Doi, Value: doi})
	}
	if pmid := p.GetPmid(); pmid != "" {
		all = append(all, &v1.Identifier{Scheme: v1.Identifier_Pmid, Value: pmid})
	}
	return dedupe(all)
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

// FindPublication orders the DOI's holder first; an empty argument matches
// nothing.
func (u *Unsigned) FindPublication(ctx context.Context, doi, pmid string) (*v1.Publication, error) {
	return one(ctx, u.pool, "FindPublication", &v1.Publication{},
		`SELECT p.record FROM publication_identifiers i JOIN publications p ON p.id = i.publication_id
		WHERE (i.scheme = 'Doi' AND i.value = $1 AND $1 <> '') OR (i.scheme = 'Pmid' AND i.value = $2 AND $2 <> '')
		ORDER BY (i.scheme = 'Doi') DESC LIMIT 1`, doi, pmid)
}
