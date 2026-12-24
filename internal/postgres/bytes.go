package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/store"
)

// Bytes is store.Bytes over one table, addressed by sha256.
type Bytes struct {
	pool *pgxpool.Pool
}

var _ store.Bytes = (*Bytes)(nil)

// NewBytes returns a Bytes over pool; Migrate must already have run.
func NewBytes(pool *pgxpool.Pool) *Bytes { return &Bytes{pool: pool} }

func (b *Bytes) PutBytes(ctx context.Context, sha256 string, body []byte) error {
	_, err := b.pool.Exec(ctx, `INSERT INTO publication_bytes (sha256, body) VALUES ($1, $2) ON CONFLICT DO NOTHING`, sha256, body)
	return fail("PutBytes", err)
}

func (b *Bytes) GetBytes(ctx context.Context, sha256 string) ([]byte, error) {
	var body []byte
	if err := b.pool.QueryRow(ctx, `SELECT body FROM publication_bytes WHERE sha256 = $1`, sha256).Scan(&body); err != nil {
		return nil, fail("GetBytes", err)
	}
	return body, nil
}

func (b *Bytes) DeleteBytes(ctx context.Context, sha256 string) error {
	_, err := b.pool.Exec(ctx, `DELETE FROM publication_bytes WHERE sha256 = $1`, sha256)
	return fail("DeleteBytes", err)
}
