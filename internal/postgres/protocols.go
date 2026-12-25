package postgres

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/signing"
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

// CreateProtocolRegistration holds a registration to its author and keeps its
// signed statement once per topic. The protocol and the digest's match to its
// draft are the service's to check, so a registration names any protocol id.
func (s *Store) CreateProtocolRegistration(ctx context.Context, callerID string, record *v1.ProtocolRegistrationSigned) error {
	return write(ctx, s, "CreateProtocolRegistration", callerID, record, func(tx pgx.Tx, doc []byte) error {
		c := record.GetContent()
		if _, err := store.ParseID(store.ProtocolRegistrationID, record.GetId()); err != nil {
			return err
		}
		if _, err := store.ParseID(store.ProtocolID, c.GetProtocolId()); err != nil {
			return err
		}
		digest, ok := strings.CutPrefix(c.GetProtocolSha256(), "sha256:")
		if !ok || !sha256Hex.MatchString(digest) || record.GetAuthorId() != callerID {
			return store.InvalidContent
		}
		sig := record.GetUserSignature()
		challenge, err := signing.UserChallenge(c, record.GetInterpretation(), sig.GetKeyId(), sig.GetTime())
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO protocol_registrations (id, topic_id, protocol_id, challenge, record) VALUES ($1, $2, $3, $4, $5)`,
			record.GetId(), c.GetTopicId(), c.GetProtocolId(), challenge, doc)
		return err
	})
}

// ListProtocolRegistrations returns a protocol's registrations oldest first:
// their ids are UUIDv7, so id order is minting order.
func (s *Store) ListProtocolRegistrations(ctx context.Context, topicID, protocolID string) ([]*v1.ProtocolRegistrationSigned, error) {
	return signedMany(ctx, s, "ListProtocolRegistrations", func() *v1.ProtocolRegistrationSigned { return &v1.ProtocolRegistrationSigned{} },
		`SELECT record FROM protocol_registrations WHERE topic_id = $1 AND protocol_id = $2 ORDER BY id`, topicID, protocolID)
}
