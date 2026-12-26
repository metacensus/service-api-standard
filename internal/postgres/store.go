// Package postgres is store.Store and store.Unsigned over Postgres; see AGENTS.md, "Storage".
package postgres

import (
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type Store struct {
	pool   *pgxpool.Pool
	policy signing.Policy
	// everyUserMember makes every enrolled user a member of every topic; see EveryUserMember.
	everyUserMember bool
}

// Option configures a Store.
type Option func(*Store)

// EveryUserMember makes ListMembers and GetMember treat every enrolled user as a
// member of every topic, ListMemberTopics included, joined when the topic was recorded. It is for staging
// only, until membership is recorded (https://github.com/metacensus/library-api/issues/132).
func EveryUserMember() Option { return func(s *Store) { s.everyUserMember = true } }

var _ store.Store = (*Store)(nil)

// New returns a Store over pool; Migrate must already have run.
func New(pool *pgxpool.Pool, policy signing.Policy, opts ...Option) *Store {
	s := &Store{pool: pool, policy: policy}
	for _, o := range opts {
		o(s)
	}
	return s
}

// CreateUser is CreateAccount without a passkey credential or user handle.
func (s *Store) CreateUser(ctx context.Context, record *v1.UserSigned, publicKey string) error {
	return s.createAccount(ctx, "CreateUser", record, publicKey, "", "")
}

// CreateAccount creates the user and binds its sign-up key, keeping the
// passkey's credential id and the account's user handle for ListCredentials.
func (s *Store) CreateAccount(ctx context.Context, record *v1.UserSigned, publicKey, credentialID, userHandle string) error {
	return s.createAccount(ctx, "CreateAccount", record, publicKey, credentialID, userHandle)
}

func (s *Store) createAccount(ctx context.Context, op string, record *v1.UserSigned, publicKey, credentialID, userHandle string) error {
	if _, err := store.ParseID(store.UserID, record.GetId()); err != nil {
		return err
	}
	keyID := record.GetUserSignature().GetKeyId()
	pub, err := signing.EnrolledKey(publicKey, keyID)
	if err != nil {
		return store.InvalidContent
	}
	if err := verify(s, op, pub, record); err != nil {
		return err
	}
	doc, err := contract.Marshal(record)
	if err != nil {
		return fail(op, err)
	}
	return fail(op, pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO users (id, email, record, user_handle) VALUES ($1, $2, $3, $4)`,
			record.GetId(), record.GetContent().GetEmail(), doc, userHandle); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO user_keys (key_id, user_id, public_key, credential_id) VALUES ($1, $2, $3, $4)`,
			keyID, record.GetId(), publicKey, credentialID)
		return err
	}))
}

// enrolledKey resolves keyID to its owner and public key, as store.NotFound
// unless the key is enrolled to a user not removed (removal frees the email),
// and says whether it is revoked. Authenticate and write both resolve through
// it. A write passes lock, so a removal or a revocation waits for the write's
// transaction, and a write waits for theirs. Revocation is read in a statement
// of its own, after lock is taken, so it sees one committed while it waited.
func enrolledKey(ctx context.Context, q queryer, keyID, lock string) (owner, publicKey string, revoked bool, err error) {
	if err := q.QueryRow(ctx, `SELECT k.user_id, k.public_key FROM user_keys k JOIN users u ON u.id = k.user_id
		WHERE k.key_id = $1 AND u.email IS NOT NULL `+lock, keyID).Scan(&owner, &publicKey); err != nil {
		return "", "", false, err
	}
	err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM revoked_keys WHERE key_id = $1)`, keyID).Scan(&revoked)
	return owner, publicKey, revoked, err
}

// Authenticate resolves each key id as write does, verifies the assertion
// under the first enrolled one, and returns its owner. UnknownKey if none is
// enrolled; Unauthenticated if keyIDs is empty, the enrolled key is revoked,
// or the assertion does not stand.
func (s *Store) Authenticate(ctx context.Context, keyIDs []string, challenge []byte, assertion *v1.Signature_Assertion) (string, error) {
	if len(keyIDs) == 0 {
		return "", store.Unauthenticated
	}
	for _, keyID := range keyIDs {
		owner, publicKey, revoked, err := enrolledKey(ctx, s.pool, keyID, "")
		if kindOf(err) == store.NotFound {
			continue
		}
		if err != nil {
			return "", fail("Authenticate", err)
		}
		if revoked {
			return "", store.Unauthenticated
		}
		pub, err := signing.DecodePublicKey(publicKey)
		if err != nil {
			return "", fail("Authenticate", err)
		}
		if err := signing.VerifyAssertion(pub, assertion, challenge, s.policy); err != nil {
			return "", store.Unauthenticated
		}
		return owner, nil
	}
	return "", store.UnknownKey
}

// EnrollKey binds the key record names to callerID's account in user_keys, where
// sign-up's key is bound, so it resolves on every later write and login.
func (s *Store) EnrollKey(ctx context.Context, callerID string, record *v1.KeySigned, possession *v1.Signature) error {
	return write(ctx, s, "EnrollKey", callerID, record, func(tx pgx.Tx, doc []byte) error {
		if _, err := store.ParseID(store.KeyID, record.GetId()); err != nil {
			return err
		}
		c := record.GetContent()
		keyID := possession.GetKeyId()
		pub, err := signing.EnrolledKey(c.GetPublicKey(), keyID)
		if err != nil || c.GetUserId() != callerID {
			return store.InvalidContent
		}
		if err := signing.VerifyUser(pub, c, record.GetInterpretation(), possession, s.policy); err != nil {
			return store.Errf(store.SignatureInvalid, "EnrollKey", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO user_keys (key_id, user_id, public_key, credential_id) VALUES ($1, $2, $3, $4)`,
			keyID, callerID, c.GetPublicKey(), c.GetCredentialId()); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO enrolled_keys (id, user_id, key_id, record) VALUES ($1, $2, $3, $4)`,
			record.GetId(), callerID, keyID, doc)
		return err
	})
}

// ListKeys returns the keys userID enrolled through EnrollKey, oldest first.
func (s *Store) ListKeys(ctx context.Context, userID string) ([]*v1.KeySigned, error) {
	return signedMany(ctx, s, "ListKeys", func() *v1.KeySigned { return &v1.KeySigned{} },
		`SELECT record FROM enrolled_keys WHERE user_id = $1 ORDER BY seq`, userID)
}

// ListCredentials returns the credential of each key userID's account holds
// and has not revoked, the sign-up key's first, then the enrolled keys oldest
// first, with the account's user handle. NotFound if no user has the id.
func (s *Store) ListCredentials(ctx context.Context, userID string) (*v1.CredentialList, error) {
	const op = "ListCredentials"
	out := &v1.CredentialList{}
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT user_handle FROM users WHERE id = $1`, userID).Scan(&out.UserHandle); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT k.credential_id, k.key_id
			FROM user_keys k
			LEFT JOIN enrolled_keys e ON e.key_id = k.key_id
			LEFT JOIN revoked_keys r ON r.key_id = k.key_id
			WHERE k.user_id = $1 AND r.key_id IS NULL
			ORDER BY e.seq NULLS FIRST`, userID)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*v1.Credential, error) {
			c := &v1.Credential{}
			return c, row.Scan(&c.CredentialId, &c.KeyId)
		})
		return err
	})
	if err != nil {
		return nil, fail(op, err)
	}
	return out, nil
}

// CreateKeyRevocation stores record and revokes the keys it names in one
// transaction. The account's keys are locked first, in key order, so of two
// revocations of one account the second waits for the first and its floor
// counts what the first revoked, and a write signed by one of those keys waits
// for the revocation, then refuses it.
func (s *Store) CreateKeyRevocation(ctx context.Context, callerID string, record *v1.KeyRevocationSigned) error {
	const op = "CreateKeyRevocation"
	return fail(op, pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT key_id FROM user_keys WHERE user_id = $1 ORDER BY key_id FOR UPDATE`, callerID)
		if err != nil {
			return err
		}
		held, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		doc, err := authorize(ctx, tx, s, op, callerID, record)
		if err != nil {
			return err
		}
		if _, err := store.ParseID(store.KeyRevocationID, record.GetId()); err != nil {
			return err
		}
		named := record.GetContent().GetKeyIds()
		if len(named) == 0 || record.GetContent().GetUserId() != callerID {
			return store.InvalidContent
		}
		for i, keyID := range named {
			if slices.Contains(named[:i], keyID) || !slices.Contains(held, keyID) {
				return store.InvalidContent
			}
		}
		// Read after the lock, so it holds every revocation stored before it.
		rows, err = tx.Query(ctx, `SELECT key_id FROM revoked_keys WHERE key_id = ANY($1)`, held)
		if err != nil {
			return err
		}
		revoked, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		live := 0
		for _, keyID := range held {
			if !slices.Contains(revoked, keyID) && !slices.Contains(named, keyID) {
				live++
			}
		}
		if live < 2 {
			return store.InvalidContent
		}
		for _, keyID := range named {
			if slices.Contains(revoked, keyID) {
				return store.AlreadyExists
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO key_revocations (id, user_id, record) VALUES ($1, $2, $3)`,
			record.GetId(), callerID, doc); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO revoked_keys (key_id, revocation_id, recorded)
			SELECT key_id, $2, $3 FROM unnest($1::text[]) AS key_id`,
			named, record.GetId(), record.GetRecorded().AsTime())
		return err
	}))
}

// ListKeyRevocations returns userID's revocations, oldest first.
func (s *Store) ListKeyRevocations(ctx context.Context, userID string) ([]*v1.KeyRevocationSigned, error) {
	return signedMany(ctx, s, "ListKeyRevocations", func() *v1.KeyRevocationSigned { return &v1.KeyRevocationSigned{} },
		`SELECT record FROM key_revocations WHERE user_id = $1 ORDER BY seq`, userID)
}

func (s *Store) GetUser(ctx context.Context, id string) (*v1.UserSigned, error) {
	return signedOne(ctx, s, "GetUser", &v1.UserSigned{}, `SELECT record FROM users WHERE id = $1`, id)
}

func (s *Store) ListUsers(ctx context.Context) ([]*v1.UserSigned, error) {
	return signedMany(ctx, s, "ListUsers", func() *v1.UserSigned { return &v1.UserSigned{} }, `SELECT record FROM users ORDER BY id`)
}

func (s *Store) CreateTopic(ctx context.Context, callerID string, record *v1.TopicSigned) error {
	return write(ctx, s, "CreateTopic", callerID, record, func(tx pgx.Tx, doc []byte) error {
		if _, err := store.ParseID(store.TopicID, record.GetId()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO topics (id, record) VALUES ($1, $2)`, record.GetId(), doc)
		return err
	})
}

func (s *Store) GetTopic(ctx context.Context, id string) (*v1.TopicSigned, error) {
	return signedOne(ctx, s, "GetTopic", &v1.TopicSigned{}, `SELECT record FROM topics WHERE id = $1`, id)
}

func (s *Store) ListTopics(ctx context.Context) ([]*v1.TopicSigned, error) {
	return signedMany(ctx, s, "ListTopics", func() *v1.TopicSigned { return &v1.TopicSigned{} }, `SELECT record FROM topics ORDER BY id`)
}

func (s *Store) ListMemberTopics(ctx context.Context, userID string) ([]*v1.TopicSigned, error) {
	if s.everyUserMember {
		return signedMany(ctx, s, "ListMemberTopics", func() *v1.TopicSigned { return &v1.TopicSigned{} },
			`SELECT t.record FROM topics t WHERE EXISTS (SELECT 1 FROM users WHERE id = $1 AND email IS NOT NULL) ORDER BY t.id`, userID)
	}
	return signedMany(ctx, s, "ListMemberTopics", func() *v1.TopicSigned { return &v1.TopicSigned{} },
		`SELECT t.record FROM topics t JOIN user_keys k ON k.key_id = t.record #>> '{userSignature,keyId}'
		WHERE k.user_id = $1 ORDER BY t.id`, userID)
}

// author derives a topic's only member: the owner of its signing key, joined
// when the topic was recorded. NotFound if the topic does not exist; a topic
// whose key resolves to no owner is an error.
func (s *Store) author(ctx context.Context, op, topicID string) (*v1.Member, error) {
	var owner *string
	var doc []byte
	if err := s.pool.QueryRow(ctx, `SELECT k.user_id, t.record FROM topics t
		LEFT JOIN user_keys k ON k.key_id = t.record #>> '{userSignature,keyId}' WHERE t.id = $1`, topicID).Scan(&owner, &doc); err != nil {
		return nil, fail(op, err)
	}
	if owner == nil {
		return nil, fail(op, fmt.Errorf("topic %s: signing key has no owner", topicID))
	}
	topic := &v1.TopicSigned{}
	if err := contract.Unmarshal(doc, topic); err != nil {
		return nil, fail(op, err)
	}
	return &v1.Member{Id: *owner, Joined: topic.GetRecorded()}, nil
}

func (s *Store) ListMembers(ctx context.Context, topicID string) ([]*v1.Member, error) {
	m, err := s.author(ctx, "ListMembers", topicID)
	if err != nil {
		return nil, err
	}
	if s.everyUserMember {
		return s.allUsersAsMembers(ctx, "ListMembers", m)
	}
	return []*v1.Member{m}, nil
}

// allUsersAsMembers lists every enrolled user as joined when the topic was recorded.
func (s *Store) allUsersAsMembers(ctx context.Context, op string, author *v1.Member) ([]*v1.Member, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM users WHERE email IS NOT NULL ORDER BY id`)
	if err != nil {
		return nil, fail(op, err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fail(op, err)
	}
	members := make([]*v1.Member, 0, len(ids))
	for _, id := range ids {
		members = append(members, &v1.Member{Id: id, Joined: author.GetJoined()})
	}
	return members, nil
}

func (s *Store) GetMember(ctx context.Context, topicID, userID string) (*v1.Member, error) {
	m, err := s.author(ctx, "GetMember", topicID)
	if err != nil {
		return nil, err
	}
	if m.GetId() == userID {
		return m, nil
	}
	if s.everyUserMember {
		var exists bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1 AND email IS NOT NULL)`, userID).Scan(&exists); err != nil {
			return nil, fail("GetMember", err)
		}
		if exists {
			return &v1.Member{Id: userID, Joined: m.GetJoined()}, nil
		}
	}
	return nil, store.NotFound
}

func (s *Store) CreateProp(ctx context.Context, callerID string, record *v1.PropSigned) error {
	return write(ctx, s, "CreateProp", callerID, record, func(tx pgx.Tx, doc []byte) error {
		if _, err := store.ParseID(store.PropID, record.GetId()); err != nil {
			return err
		}
		if err := validateProp(callerID, record); err != nil {
			return err
		}
		if err := validateTarget(ctx, tx, record); err != nil {
			return err
		}
		if err := validateSubject(ctx, tx, record); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO props (topic_id, id, record) VALUES ($1, $2, $3)`,
			record.GetContent().GetTopicId(), record.GetId(), doc)
		return err
	})
}

func (s *Store) GetProp(ctx context.Context, topicID, propID string) (*v1.PropSigned, error) {
	return signedOne(ctx, s, "GetProp", &v1.PropSigned{}, `SELECT record FROM props WHERE topic_id = $1 AND id = $2`, topicID, propID)
}

func (s *Store) ListProps(ctx context.Context, topicID string) ([]*v1.PropSigned, error) {
	return signedMany(ctx, s, "ListProps", func() *v1.PropSigned { return &v1.PropSigned{} }, `SELECT record FROM props WHERE topic_id = $1 ORDER BY id`, topicID)
}

func (s *Store) SetVote(ctx context.Context, callerID string, record *v1.VoteSigned) error {
	return write(ctx, s, "SetVote", callerID, record, func(tx pgx.Tx, doc []byte) error {
		if err := validateVote(callerID, record); err != nil {
			return err
		}
		c := record.GetContent()
		tag, err := tx.Exec(ctx, `INSERT INTO votes (topic_id, prop_id, user_id, record) VALUES ($1, $2, $3, $4)
			ON CONFLICT (topic_id, prop_id, user_id) DO UPDATE SET record = excluded.record
			WHERE votes.record->'removal' IS NULL`,
			c.GetTopicId(), c.GetPropId(), c.GetUserId(), doc)
		if err == nil && tag.RowsAffected() == 0 {
			return store.AlreadyExists
		}
		return err
	})
}

func (s *Store) ListVotes(ctx context.Context, topicID, propID string) ([]*v1.VoteSigned, error) {
	return signedMany(ctx, s, "ListVotes", func() *v1.VoteSigned { return &v1.VoteSigned{} },
		`SELECT record FROM votes WHERE topic_id = $1 AND prop_id = $2 ORDER BY user_id`, topicID, propID)
}

func (s *Store) ListTopicVotes(ctx context.Context, topicID, userID string) ([]*v1.VoteSigned, error) {
	const op = "ListTopicVotes"
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM topics WHERE id = $1)`, topicID).Scan(&exists); err != nil {
		return nil, fail(op, err)
	}
	if !exists {
		return nil, store.NotFound
	}
	return signedMany(ctx, s, op, func() *v1.VoteSigned { return &v1.VoteSigned{} },
		`SELECT record FROM votes WHERE topic_id = $1 AND ($2 = '' OR user_id = $2) ORDER BY prop_id, user_id`, topicID, userID)
}

type signed[C proto.Message] interface {
	proto.Message
	GetContent() C
	GetInterpretation() *v1.Interpretation
	GetUserSignature() *v1.Signature
	GetRecorded() *timestamppb.Timestamp
}

// write runs fn with the marshalled record once the signature is callerID's and stands.
func write[C proto.Message](ctx context.Context, s *Store, op, callerID string, record signed[C], fn func(tx pgx.Tx, doc []byte) error) error {
	return fail(op, pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		doc, err := authorize(ctx, tx, s, op, callerID, record)
		if err != nil {
			return err
		}
		return fn(tx, doc)
	}))
}

// authorize holds record's signature to a live key of callerID's account, as
// store.Store states, within tx, and returns the record marshalled.
func authorize[C proto.Message](ctx context.Context, tx pgx.Tx, s *Store, op, callerID string, record signed[C]) ([]byte, error) {
	owner, publicKey, revoked, err := enrolledKey(ctx, tx, record.GetUserSignature().GetKeyId(), "FOR SHARE OF u, k")
	if kindOf(err) == store.NotFound || (err == nil && (owner != callerID || revoked)) {
		return nil, store.Unauthenticated
	}
	if err != nil {
		return nil, err
	}
	pub, err := signing.DecodePublicKey(publicKey)
	if err != nil {
		return nil, err
	}
	if err := verify(s, op, pub, record); err != nil {
		return nil, err
	}
	return contract.Marshal(record)
}

// verify holds record's user signature to pub, then to the window around its
// recorded, so a signature that does not verify is never SignatureStale.
func verify[C proto.Message](s *Store, op string, pub *ecdsa.PublicKey, record signed[C]) error {
	if err := signing.VerifyUser(pub, record.GetContent(), record.GetInterpretation(), record.GetUserSignature(), s.policy); err != nil {
		return store.Errf(store.SignatureInvalid, op, err)
	}
	return store.Timely(record.GetUserSignature(), record.GetRecorded())
}

// queryer is what a pool and a transaction share.
type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// one returns the single unsigned record sql selects, or store.NotFound.
func one[M proto.Message](ctx context.Context, db queryer, op string, m M, sql string, args ...any) (M, error) {
	var doc []byte
	if err := db.QueryRow(ctx, sql, args...).Scan(&doc); err != nil {
		return m, fail(op, err)
	}
	return m, fail(op, decode(doc, m))
}

// many returns every unsigned record sql selects, never nil.
func many[M proto.Message](ctx context.Context, db queryer, op string, newM func() M, sql string, args ...any) ([]M, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, fail(op, err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (M, error) {
		m := newM()
		var doc []byte
		if err := row.Scan(&doc); err != nil {
			return m, err
		}
		return m, decode(doc, m)
	})
	if out == nil && err == nil {
		out = []M{}
	}
	return out, fail(op, err)
}

// signedOne is one for a record a user signed: it verifies the record as verifySigned says.
func signedOne[M proto.Message](ctx context.Context, s *Store, op string, m M, sql string, args ...any) (M, error) {
	var doc []byte
	if err := s.pool.QueryRow(ctx, sql, args...).Scan(&doc); err != nil {
		return m, fail(op, err)
	}
	if err := contract.Unmarshal(doc, m); err != nil {
		return m, fail(op, err)
	}
	keys, err := s.keysOf(ctx, m)
	if err != nil {
		return m, fail(op, err)
	}
	return m, fail(op, s.verifySigned(keys, m))
}

// signedMany is many for records a user signed. Every row is read before any
// is verified, which needs a connection of its own for each key it resolves.
func signedMany[M proto.Message](ctx context.Context, s *Store, op string, newM func() M, sql string, args ...any) ([]M, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fail(op, err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (M, error) {
		m := newM()
		var doc []byte
		if err := row.Scan(&doc); err != nil {
			return m, err
		}
		return m, contract.Unmarshal(doc, m)
	})
	if err != nil {
		return nil, fail(op, err)
	}
	if out == nil {
		out = []M{}
	}
	keys, err := s.keysOf(ctx, protoSlice(out)...)
	if err != nil {
		return nil, fail(op, err)
	}
	for _, m := range out {
		if err := s.verifySigned(keys, m); err != nil {
			return nil, fail(op, err)
		}
	}
	return out, nil
}

// decode reads doc into m. A record a user signed is read through signedOne or
// signedMany, which verify it too.
func decode(doc []byte, m proto.Message) error {
	if err := contract.Unmarshal(doc, m); err != nil {
		return err
	}
	if store.FormOf(m) == v1.Form_Anchored {
		return fmt.Errorf("%s: anchored, and read unverified", m.ProtoReflect().Descriptor().FullName())
	}
	return nil
}

// keyring holds the public keys one read resolved, by key id.
type keyring map[string]*ecdsa.PublicKey

func protoSlice[M proto.Message](ms []M) []proto.Message {
	out := make([]proto.Message, len(ms))
	for i, m := range ms {
		out[i] = m
	}
	return out
}

// userSignature is the user signature of an anchored record, nil of any other.
func userSignature(m proto.Message) *v1.Signature {
	if store.FormOf(m) != v1.Form_Anchored {
		return nil
	}
	r := m.ProtoReflect()
	return r.Get(r.Descriptor().Fields().ByName("user_signature")).Message().Interface().(*v1.Signature)
}

// keysOf resolves the keys the anchored records among ms are signed under, in
// one query. It reads user_keys without the enrolled-user filter, which keeps
// a removed user's key: a signature outlives the removal of what it signed.
// Each key is bound to its id, as enrolling it bound it.
func (s *Store) keysOf(ctx context.Context, ms ...proto.Message) (keyring, error) {
	var ids []string
	for _, m := range ms {
		if sig := userSignature(m); sig != nil {
			ids = append(ids, sig.GetKeyId())
		}
	}
	keys := keyring{}
	if len(ids) == 0 {
		return keys, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT key_id, public_key FROM user_keys WHERE key_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	type enrolled struct{ keyID, publicKey string }
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (enrolled, error) {
		var e enrolled
		return e, row.Scan(&e.keyID, &e.publicKey)
	})
	if err != nil {
		return nil, err
	}
	for _, e := range found {
		pub, err := signing.EnrolledKey(e.publicKey, e.keyID)
		if err != nil {
			return nil, fmt.Errorf("enrolled key %q: %v", e.keyID, err) // %v: a stored key's fault is no caller's InvalidContent
		}
		keys[e.keyID] = pub
	}
	return keys, nil
}

// verifySigned checks an anchored record's user signature against the signer's
// enrolled key, as write did. A record that holds content is verified over it
// by signing.VerifyUser. A record whose content was removed holds only the
// digest its assertion carries, and the assertion is verified over that.
// Records of other forms hold no user signature to check.
func (s *Store) verifySigned(keys keyring, m proto.Message) error {
	sig := userSignature(m)
	if sig == nil {
		return nil
	}
	r := m.ProtoReflect()
	fields := r.Descriptor().Fields()
	name := r.Descriptor().FullName()
	content := fields.ByName("content")
	if !r.Has(content) && !r.Has(fields.ByName("removal")) {
		return fmt.Errorf("%s: holds neither content nor removal", name)
	}
	pub, ok := keys[sig.GetKeyId()]
	if !ok {
		return fmt.Errorf("%s: no enrolled key %q", name, sig.GetKeyId())
	}
	interp := r.Get(fields.ByName("interpretation")).Message().Interface().(*v1.Interpretation)
	if r.Has(content) {
		if err := signing.VerifyUser(pub, r.Get(content).Message().Interface(), interp, sig, s.policy); err != nil {
			return fmt.Errorf("%s: user signature does not verify over the content: %v", name, err) // %v: a stored record's fault is no caller's SignatureInvalid
		}
		return nil
	}
	// The kept digest was signed under the interpretation the record keeps.
	if interp.GetSpec() != signing.Spec {
		return fmt.Errorf("%s: interpretation spec is %q, want %q", name, interp.GetSpec(), signing.Spec)
	}
	if want := string(content.Message().FullName()); interp.GetContentType() != want {
		return fmt.Errorf("%s: interpretation contentType is %q, want %q", name, interp.GetContentType(), want)
	}
	digest, err := challenge(sig)
	if err != nil {
		return fmt.Errorf("%s: user signature: %w", name, err)
	}
	if err := signing.VerifyAssertion(pub, sig.GetAssertion(), digest, s.policy); err != nil {
		return fmt.Errorf("%s: user signature does not verify over its kept digest: %v", name, err)
	}
	return nil
}

// challenge is the digest sig's assertion signs: clientDataJSON.challenge.
func challenge(sig *v1.Signature) ([]byte, error) {
	cdj, err := base64.RawURLEncoding.DecodeString(sig.GetAssertion().GetClientDataJson())
	if err != nil {
		return nil, err
	}
	var cd struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(cdj, &cd); err != nil {
		return nil, err
	}
	return base64.RawURLEncoding.DecodeString(cd.Challenge)
}

var _ store.Remover = (*Store)(nil)

// RemoveContent clears the content of the stored record record names and sets
// removal on it, leaving both signatures. A removed user's email is freed.
// Removing a removed record changes nothing, whether record is as read since
// or as written before.
func (s *Store) RemoveContent(ctx context.Context, record proto.Message, removal *v1.Removal) error {
	const op = "RemoveContent"
	if store.FormOf(record) != v1.Form_Anchored {
		return store.InvalidContent
	}
	table, where, args, err := held(record)
	if err != nil {
		return fail(op, err)
	}
	if table == "" {
		return store.InvalidContent
	}
	return fail(op, pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		stored := record.ProtoReflect().New().Interface()
		var doc []byte
		if err := tx.QueryRow(ctx, `SELECT record FROM `+table+` WHERE `+where+` FOR UPDATE`, args...).Scan(&doc); err != nil {
			return err
		}
		if err := contract.Unmarshal(doc, stored); err != nil {
			return err
		}
		m := stored.ProtoReflect()
		fields := m.Descriptor().Fields()
		if m.Has(fields.ByName("removal")) {
			if !proto.Equal(sealed(stored), sealed(record)) {
				return store.NotFound
			}
			return nil
		}
		if !proto.Equal(stored, record) {
			return store.NotFound
		}
		m.Clear(fields.ByName("content"))
		m.Set(fields.ByName("removal"), protoreflect.ValueOfMessage(proto.Clone(removal).ProtoReflect()))
		doc, err := contract.Marshal(stored)
		if err != nil {
			return err
		}
		set := fmt.Sprintf("record = $%d", len(args)+1)
		if table == "users" {
			set += ", email = NULL"
		}
		_, err = tx.Exec(ctx, `UPDATE `+table+` SET `+set+` WHERE `+where, append(args, doc)...)
		return err
	}))
}

// sealed is record without the content and removal its signatures outlive.
func sealed(record proto.Message) proto.Message {
	out := proto.Clone(record)
	m := out.ProtoReflect()
	fields := m.Descriptor().Fields()
	m.Clear(fields.ByName("content"))
	m.Clear(fields.ByName("removal"))
	return out
}

// keyed is the condition on a topic's record id, which names the topic too
// while the content that holds it remains.
func keyed(id, topicID string) (where string, args []any) {
	if topicID == "" {
		return "id = $1", []any{id}
	}
	return "topic_id = $1 AND id = $2", []any{topicID, id}
}

// held names the table, and the key as a condition over $1.., of the row
// record is stored in, whether or not its content is removed. A vote has no
// id, so a removed one is found by its user signature.
func held(record proto.Message) (table, where string, args []any, err error) {
	switch r := record.(type) {
	case *v1.UserSigned:
		return "users", "id = $1", []any{r.GetId()}, nil
	case *v1.KeySigned:
		return "enrolled_keys", "id = $1", []any{r.GetId()}, nil
	case *v1.KeyRevocationSigned:
		return "key_revocations", "id = $1", []any{r.GetId()}, nil
	case *v1.TopicSigned:
		return "topics", "id = $1", []any{r.GetId()}, nil
	case *v1.PropSigned:
		where, args := keyed(r.GetId(), r.GetContent().GetTopicId())
		return "props", where, args, nil
	case *v1.ProtocolRegistrationSigned:
		where, args := keyed(r.GetId(), r.GetContent().GetTopicId())
		return "protocol_registrations", where, args, nil
	case *v1.VoteSigned:
		if c := r.GetContent(); c != nil {
			return "votes", "topic_id = $1 AND prop_id = $2 AND user_id = $3", []any{c.GetTopicId(), c.GetPropId(), c.GetUserId()}, nil
		}
		sig, err := contract.Marshal(r.GetUserSignature())
		if err != nil {
			return "", "", nil, err
		}
		return "votes", "record->'userSignature' = $1::jsonb", []any{string(sig)}, nil
	}
	return "", "", nil, nil
}
