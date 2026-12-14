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
	err = pgx.BeginFunc(ctx, u.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO publications (id, record) VALUES ($1, $2)`, record.GetId(), doc); err != nil {
			return err
		}
		for _, id := range heldIdentifiers(record) {
			if _, err := tx.Exec(ctx, `INSERT INTO publication_identifiers (scheme, value, publication_id) VALUES ($1, $2, $3)`,
				id.GetScheme().String(), id.GetValue(), record.GetId()); err != nil {
				return err
			}
		}
		return nil
	})
	return fail(op, err)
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
	seen := map[string]bool{}
	return slices.DeleteFunc(all, func(id *v1.Identifier) bool {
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
