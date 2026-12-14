//go:build integration

package postgres_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/library-api/go/store/storetest"
	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var policy = signing.ParticipantPolicy(storetest.Origin)

func TestStore_Conformance(t *testing.T) {
	storetest.Run(t, storetest.Harness{
		Open: func(t *testing.T) store.Store { return postgres.New(pgtest.Shared(t), policy) },
		Unsigned: func(t *testing.T) store.Unsigned {
			return postgres.NewUnsigned(pgtest.Shared(t))
		},
		Signatures: storetest.Hard,
		Tamper:     tamper,
	})
}

// tamper empties the stored content of record's row, so a read of it no longer
// yields the digest its signature holds.
func tamper(t *testing.T, s store.Store, record proto.Message) func() {
	t.Helper()
	pool := pgtest.Shared(t)
	var table, where string
	var args []any
	switch r := record.(type) {
	case *v1.UserSigned:
		table, where, args = "users", "id = $1", []any{r.GetId()}
	case *v1.TopicSigned:
		table, where, args = "topics", "id = $1", []any{r.GetId()}
	case *v1.PropSigned:
		table, where, args = "props", "topic_id = $1 AND id = $2", []any{r.GetContent().GetTopicId(), r.GetId()}
	case *v1.PaperSigned:
		table, where, args = "papers", "topic_id = $1 AND id = $2", []any{r.GetContent().GetTopicId(), r.GetId()}
	case *v1.VoteSigned:
		c := r.GetContent()
		table, where, args = "votes", "topic_id = $1 AND prop_id = $2 AND user_id = $3", []any{c.GetTopicId(), c.GetPropId(), c.GetUserId()}
	default:
		t.Fatalf("tamper: no table holds %T", record)
	}
	var doc []byte
	if err := pool.QueryRow(t.Context(), `SELECT record FROM `+table+` WHERE `+where, args...).Scan(&doc); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE `+table+` SET record = jsonb_set(record, '{content}', '{}') WHERE `+where, args...); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := pool.Exec(context.Background(), `UPDATE `+table+` SET record = $`+fmt.Sprint(len(args)+1)+` WHERE `+where, append(args, doc)...); err != nil {
			t.Error(err)
		}
	}
}

func TestUnsigned_Conformance(t *testing.T) {
	storetest.RunUnsigned(t, storetest.UnsignedHarness{
		Open: func(t *testing.T) store.Unsigned { return postgres.NewUnsigned(pgtest.Shared(t)) },
	})
}

func TestStore_ListsEmpty(t *testing.T) {
	s := postgres.New(pgtest.Fresh(t), policy)
	ctx := context.Background()

	tests := []struct {
		name string
		list func() (int, bool, error) // length, non-nil
	}{
		{"success - users", func() (int, bool, error) { r, err := s.ListUsers(ctx); return len(r), r != nil, err }},
		{"success - topics", func() (int, bool, error) { r, err := s.ListTopics(ctx); return len(r), r != nil, err }},
		{"success - props", func() (int, bool, error) { r, err := s.ListProps(ctx, "t"); return len(r), r != nil, err }},
		{"success - votes", func() (int, bool, error) { r, err := s.ListVotes(ctx, "t", "p"); return len(r), r != nil, err }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, nonNil, err := tt.list()
			if err != nil || n != 0 || !nonNil {
				t.Errorf("list = (len %d, non-nil %v, %v), want an empty non-nil slice", n, nonNil, err)
			}
		})
	}
}

// Postgres refuses \u0000 in a jsonb string, which no other backend does.
func TestStore_NulInContent(t *testing.T) {
	s := postgres.New(pgtest.Fresh(t), policy)
	ctx := context.Background()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := signing.EncodePublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	userID := store.NewID(store.UserID)
	user := &v1.UserSigned{Id: userID, Content: &v1.User{Email: "u@example.test"}}
	user.Interpretation, user.UserSignature = sign(t, key, user.GetContent())
	if err := s.EnrollUser(ctx, user, pub, "hash"); err != nil {
		t.Fatalf("EnrollUser: %v", err)
	}

	topic := &v1.TopicSigned{Id: store.NewID(store.TopicID), Content: &v1.Topic{Name: "a\x00b"}}
	topic.Interpretation, topic.UserSignature = sign(t, key, topic.GetContent())
	if err := s.CreateTopic(ctx, userID, topic); store.KindOf(err) != store.InvalidContent {
		t.Errorf("CreateTopic = %v, want InvalidContent", err)
	}
}

// A removed user's email no longer enrolls a credential and can be enrolled again.
func TestStore_RemovedUserFreesEmail(t *testing.T) {
	s := postgres.New(pgtest.Fresh(t), policy)
	ctx := context.Background()

	enroll := func() *v1.UserSigned {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pub, err := signing.EncodePublicKey(&key.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		user := &v1.UserSigned{Id: store.NewID(store.UserID), Content: &v1.User{Email: "u@example.test"}}
		user.Interpretation, user.UserSignature = sign(t, key, user.GetContent())
		if err := s.EnrollUser(ctx, user, pub, "hash"); err != nil {
			t.Fatalf("EnrollUser: %v", err)
		}
		return user
	}
	first := enroll()
	removal := &v1.Removal{UserId: first.GetId(), Recorded: timestamppb.Now()}
	if err := s.RemoveContent(ctx, first, removal); err != nil {
		t.Fatalf("RemoveContent: %v", err)
	}
	if _, _, err := s.Credential(ctx, "u@example.test"); store.KindOf(err) != store.Unauthenticated {
		t.Errorf("Credential = %v, want Unauthenticated", err)
	}
	second := enroll()
	if id, _, err := s.Credential(ctx, "u@example.test"); err != nil || id != second.GetId() {
		t.Errorf("Credential = %q, %v, want %q", id, err, second.GetId())
	}
}

func TestStore_ClosedPool(t *testing.T) {
	pool := pgtest.Fresh(t)
	s := postgres.New(pool, policy)
	pool.Close()

	if _, err := s.ListTopics(context.Background()); store.KindOf(err) != store.Unavailable {
		t.Errorf("ListTopics = %v, want Unavailable", err)
	}
}

func sign(t *testing.T, key *ecdsa.PrivateKey, content proto.Message) (*v1.Interpretation, *v1.Signature) {
	t.Helper()
	keyID, err := signing.KeyID(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	interp := signing.Interpretation(content)
	at := timestamppb.Now()
	challenge, err := signing.UserChallenge(content, interp, keyID, at)
	if err != nil {
		t.Fatal(err)
	}
	authData := signing.AuthenticatorData(storetest.RPID, signing.FlagUP|signing.FlagUV)
	assertion, err := signing.Assert(key, challenge, authData, signing.ClientData{Type: signing.TypeGet, Origin: storetest.Origin})
	if err != nil {
		t.Fatal(err)
	}
	return interp, &v1.Signature{KeyId: keyID, Time: at, Assertion: assertion}
}
