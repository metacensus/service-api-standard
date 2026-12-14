package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
)

// Unsigned is store.Unsigned over the tables of the records no member signs;
// today that is publications, which papers reference by foreign key.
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
	_, err = u.pool.Exec(ctx, `INSERT INTO publications (id, doi, pmid, record) VALUES ($1, NULLIF($2, ''), NULLIF($3, ''), $4)`,
		record.GetId(), record.GetDoi(), record.GetPmid(), doc)
	return fail(op, err)
}

func (u *Unsigned) GetPublication(ctx context.Context, id string) (*v1.Publication, error) {
	return one(ctx, u.pool, "GetPublication", &v1.Publication{}, `SELECT record FROM publications WHERE id = $1`, id)
}

// FindPublication orders the DOI's holder first; an empty argument matches
// nothing, since an absent id is stored as NULL.
func (u *Unsigned) FindPublication(ctx context.Context, doi, pmid string) (*v1.Publication, error) {
	return one(ctx, u.pool, "FindPublication", &v1.Publication{},
		`SELECT record FROM publications WHERE doi = $1 OR pmid = $2 ORDER BY (doi = $1) IS TRUE DESC LIMIT 1`, doi, pmid)
}
