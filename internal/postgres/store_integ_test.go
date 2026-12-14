//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/library-api/go/store/storetest"
	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"github.com/metacensus/service-api-standard/internal/signtest"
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
	table, where, args, err := postgres.Held(record)
	if err != nil || table == "" {
		t.Fatalf("tamper: no row of %T: %v", record, err)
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

	me := signtest.New(t, storetest.RPID, storetest.Origin)
	userID := store.NewID(store.UserID)
	user := &v1.UserSigned{Id: userID, Content: &v1.User{Email: "u@example.test"}}
	user.Interpretation, user.UserSignature = me.Sign(user.GetContent())
	if err := s.EnrollUser(ctx, user, me.PublicKey, "hash"); err != nil {
		t.Fatalf("EnrollUser: %v", err)
	}

	topic := &v1.TopicSigned{Id: store.NewID(store.TopicID), Content: &v1.Topic{Name: "a\x00b"}}
	topic.Interpretation, topic.UserSignature = me.Sign(topic.GetContent())
	if err := s.CreateTopic(ctx, userID, topic); store.KindOf(err) != store.InvalidContent {
		t.Errorf("CreateTopic = %v, want InvalidContent", err)
	}
}

// A removed user's email no longer enrolls a credential and can be enrolled again.
func TestStore_RemovedUserFreesEmail(t *testing.T) {
	s := postgres.New(pgtest.Fresh(t), policy)
	ctx := context.Background()

	enroll := func() *v1.UserSigned {
		me := signtest.New(t, storetest.RPID, storetest.Origin)
		user := &v1.UserSigned{Id: store.NewID(store.UserID), Content: &v1.User{Email: "u@example.test"}}
		user.Interpretation, user.UserSignature = me.Sign(user.GetContent())
		if err := s.EnrollUser(ctx, user, me.PublicKey, "hash"); err != nil {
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

// Removing a removed record changes nothing and keeps the first removal,
// whether it is passed as read since or as written before.
func TestStore_RemoveContentTwice(t *testing.T) {
	pool := pgtest.Fresh(t)
	s := postgres.New(pool, policy)
	ctx := context.Background()
	me := signtest.New(t, storetest.RPID, storetest.Origin)
	recorded := timestamppb.Now()

	user := &v1.UserSigned{Id: store.NewID(store.UserID), Recorded: recorded, Content: &v1.User{Email: "u@example.test"}}
	user.Interpretation, user.UserSignature = me.Sign(user.GetContent())
	if err := s.EnrollUser(ctx, user, me.PublicKey, "hash"); err != nil {
		t.Fatalf("EnrollUser: %v", err)
	}
	topic := &v1.TopicSigned{Id: store.NewID(store.TopicID), Recorded: recorded, Content: &v1.Topic{Name: "Elections"}}
	topic.Interpretation, topic.UserSignature = me.Sign(topic.GetContent())
	prop := &v1.PropSigned{Id: store.NewID(store.PropID), Recorded: recorded, AuthorId: user.GetId(),
		Content: &v1.Prop{TopicId: topic.GetId(), Type: v1.Prop_Statement, Description: "ranked choice"}}
	prop.Interpretation, prop.UserSignature = me.Sign(prop.GetContent())
	vote := &v1.VoteSigned{Recorded: recorded,
		Content: &v1.Vote{TopicId: topic.GetId(), PropId: prop.GetId(), UserId: user.GetId(), Position: v1.Vote_For}}
	vote.Interpretation, vote.UserSignature = me.Sign(vote.GetContent())
	publication := &v1.Publication{Id: store.NewID(store.PublicationID), Doi: "10.1200/jco.2018.79.5780"}
	paper := &v1.PaperSigned{Id: store.NewID(store.PaperID), Recorded: recorded,
		Content: &v1.Paper{TopicId: topic.GetId(), PublicationId: publication.GetId()}}
	paper.Interpretation, paper.UserSignature = me.Sign(paper.GetContent())

	uid := user.GetId()
	for _, err := range []error{
		s.CreateTopic(ctx, uid, topic),
		s.CreateProp(ctx, uid, prop),
		s.SetVote(ctx, uid, vote),
		postgres.NewUnsigned(pool).CreatePublication(ctx, publication),
		s.CreatePaper(ctx, uid, paper),
	} {
		if err != nil {
			t.Fatalf("create: %v", err)
		}
	}

	tests := []struct {
		name   string
		record proto.Message
		read   func() (proto.Message, error)
	}{
		{"success - a user", user, func() (proto.Message, error) { return s.GetUser(ctx, user.GetId()) }},
		{"success - a topic", topic, func() (proto.Message, error) { return s.GetTopic(ctx, topic.GetId()) }},
		{"success - a prop", prop, func() (proto.Message, error) { return s.GetProp(ctx, topic.GetId(), prop.GetId()) }},
		{"success - a vote", vote, func() (proto.Message, error) {
			votes, err := s.ListVotes(ctx, topic.GetId(), prop.GetId())
			if err != nil || len(votes) != 1 {
				return nil, fmt.Errorf("votes = %d, %v", len(votes), err)
			}
			return votes[0], nil
		}},
		{"success - a paper", paper, func() (proto.Message, error) { return s.GetPaper(ctx, topic.GetId(), paper.GetId()) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := &v1.Removal{UserId: uid, Recorded: timestamppb.New(time.Unix(1_700_000_100, 0))}
			if err := s.RemoveContent(ctx, tt.record, first); err != nil {
				t.Fatalf("first RemoveContent: %v", err)
			}
			removed, err := tt.read()
			if err != nil {
				t.Fatalf("read after removal: %v", err)
			}
			for name, again := range map[string]proto.Message{"as read after removal": removed, "as written": tt.record} {
				later := &v1.Removal{UserId: uid, Recorded: timestamppb.New(time.Unix(1_700_000_200, 0))}
				if err := s.RemoveContent(ctx, again, later); err != nil {
					t.Errorf("RemoveContent %s = %v, want nil", name, err)
				}
				if got, err := tt.read(); err != nil || !proto.Equal(got, removed) {
					t.Errorf("after RemoveContent %s: read = %v, %v, want %v", name, got, err, removed)
				}
			}
		})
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
