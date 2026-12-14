package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
)

// Protocols is store.Protocols over one table, keyed by topic.
type Protocols struct {
	pool *pgxpool.Pool
}

var _ store.Protocols = (*Protocols)(nil)

// NewProtocols returns a Protocols over pool; Migrate must already have run.
func NewProtocols(pool *pgxpool.Pool) *Protocols { return &Protocols{pool: pool} }

func (p *Protocols) CreateProtocol(ctx context.Context, record *v1.Protocol) error {
	const op = "CreateProtocol"
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	_, err = p.pool.Exec(ctx, `INSERT INTO protocols (topic_id, id, record) VALUES ($1, $2, $3)`, record.GetTopicId(), record.GetId(), doc)
	return fail(op, err)
}

func (p *Protocols) GetProtocol(ctx context.Context, topicID string) (*v1.Protocol, error) {
	return one(ctx, p.pool, "GetProtocol", &v1.Protocol{}, `SELECT record FROM protocols WHERE topic_id = $1`, topicID)
}

func (p *Protocols) UpdateProtocol(ctx context.Context, record *v1.Protocol) error {
	const op = "UpdateProtocol"
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	tag, err := p.pool.Exec(ctx, `UPDATE protocols SET record = $3 WHERE topic_id = $1 AND id = $2`, record.GetTopicId(), record.GetId(), doc)
	if err != nil {
		return fail(op, err)
	}
	if tag.RowsAffected() == 0 {
		return store.NotFound
	}
	return nil
}
