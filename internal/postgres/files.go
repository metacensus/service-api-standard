package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
)

// Files is store.Files over publication_files. Each file is stored whole as
// protojson, its seal included, so a read returns the record as it was sealed
// and store.CheckFileSeal holds on it.
type Files struct {
	pool *pgxpool.Pool
}

var _ store.Files = (*Files)(nil)

// NewFiles returns a Files over pool; Migrate must already have run.
func NewFiles(pool *pgxpool.Pool) *Files { return &Files{pool: pool} }

func (f *Files) CreatePublicationFile(ctx context.Context, record *v1.PublicationFile) error {
	const op = "CreatePublicationFile"
	if _, err := store.ParseID(store.PublicationFileID, record.GetId()); err != nil {
		return err
	}
	if err := validateFile(record); err != nil {
		return err
	}
	if err := store.CheckFileSeal(record); err != nil {
		return err
	}
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		var publicationID string
		if err := tx.QueryRow(ctx, `SELECT publication_id FROM publication_versions WHERE id = $1`, record.GetPublicationVersionId()).Scan(&publicationID); err != nil {
			if kindOf(err) == store.NotFound {
				return store.InvalidContent
			}
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO publication_files (id, version_id, publication_id, sha256, record) VALUES ($1, $2, $3, $4, $5)`,
			record.GetId(), record.GetPublicationVersionId(), publicationID, record.GetSha256(), doc)
		return err
	}))
}

func (f *Files) GetPublicationFile(ctx context.Context, publicationID, fileID string) (*v1.PublicationFile, error) {
	return one(ctx, f.pool, "GetPublicationFile", &v1.PublicationFile{},
		`SELECT record FROM publication_files WHERE publication_id = $1 AND id = $2`, publicationID, fileID)
}

func (f *Files) ListPublicationFiles(ctx context.Context, publicationID string) ([]*v1.PublicationFile, error) {
	const op = "ListPublicationFiles"
	var exists bool
	if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM publications WHERE id = $1)`, publicationID).Scan(&exists); err != nil {
		return nil, fail(op, err)
	}
	if !exists {
		return nil, store.NotFound
	}
	return many(ctx, f.pool, op, func() *v1.PublicationFile { return &v1.PublicationFile{} },
		`SELECT record FROM publication_files WHERE publication_id = $1 ORDER BY id`, publicationID)
}
