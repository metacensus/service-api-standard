//go:build integration

package postgres_test

import (
	"context"
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/library-api/go/store/storetest"
	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"github.com/metacensus/service-api-standard/internal/signtest"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type person struct {
	*signtest.Participant
	id string
}

func enroll(t *testing.T, s *postgres.Store, email string) person {
	t.Helper()
	p := signtest.New(t, storetest.RPID, storetest.Origin)
	u := &v1.UserSigned{Id: store.NewID(store.UserID), Recorded: timestamppb.Now(), Content: &v1.User{Email: email}}
	u.Interpretation, u.UserSignature = p.Sign(u.GetContent())
	if err := s.CreateAccount(context.Background(), u, p.PublicKey, "Y3JlZA", "aGFuZGxl"); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	return person{Participant: p, id: u.GetId()}
}

func topicBy(t *testing.T, s *postgres.Store, p person) *v1.TopicSigned {
	t.Helper()
	tp := &v1.TopicSigned{Id: store.NewID(store.TopicID), Recorded: timestamppb.Now(), Content: &v1.Topic{Name: "t"}}
	tp.Interpretation, tp.UserSignature = p.Sign(tp.GetContent())
	if err := s.CreateTopic(context.Background(), p.id, tp); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	return tp
}

func propBy(t *testing.T, p person, author string, content *v1.Prop) *v1.PropSigned {
	t.Helper()
	pr := &v1.PropSigned{Id: store.NewID(store.PropID), Recorded: timestamppb.Now(), AuthorId: author, Content: content}
	pr.Interpretation, pr.UserSignature = p.Sign(content)
	return pr
}

func TestStore_Members(t *testing.T) {
	s := postgres.New(pgtest.Fresh(t), policy)
	ctx := context.Background()
	ada, bob, cy := enroll(t, s, "ada@example.test"), enroll(t, s, "bob@example.test"), enroll(t, s, "cy@example.test")
	adas := topicBy(t, s, ada)
	topicBy(t, s, bob)

	members, err := s.ListMembers(ctx, adas.GetId())
	if err != nil || len(members) != 1 || members[0].GetId() != ada.id || !members[0].GetJoined().AsTime().Equal(adas.GetRecorded().AsTime()) {
		t.Errorf("ListMembers = %v, %v, want Ada alone, joined when recorded", members, err)
	}
	if m, err := s.GetMember(ctx, adas.GetId(), ada.id); err != nil || m.GetId() != ada.id {
		t.Errorf("GetMember(Ada) = %v, %v, want the author, a member from creation", m, err)
	}
	if _, err := s.GetMember(ctx, adas.GetId(), bob.id); store.KindOf(err) != store.NotFound {
		t.Errorf("GetMember(Bob) = %v, want NotFound", err)
	}
	if _, err := s.ListMembers(ctx, "missing"); store.KindOf(err) != store.NotFound {
		t.Errorf("ListMembers(missing) = %v, want NotFound", err)
	}
	if got, err := s.ListMemberTopics(ctx, ada.id); err != nil || len(got) != 1 || got[0].GetId() != adas.GetId() {
		t.Errorf("ListMemberTopics(Ada) = %v, %v, want her topic only", got, err)
	}
	for _, id := range []string{cy.id, ""} {
		if got, err := s.ListMemberTopics(ctx, id); err != nil || got == nil || len(got) != 0 {
			t.Errorf("ListMemberTopics(%q) = %v, %v, want empty", id, got, err)
		}
	}
}

func TestStore_CreatePropRefusals(t *testing.T) {
	s := postgres.New(pgtest.Fresh(t), policy)
	ctx := context.Background()
	ada, bob := enroll(t, s, "ada@example.test"), enroll(t, s, "bob@example.test")
	topic := topicBy(t, s, ada)
	in := func(typ v1.Prop_Type, target *v1.PropTarget) *v1.Prop {
		return &v1.Prop{TopicId: topic.GetId(), Type: typ, Description: "d", Target: target}
	}
	target := func(id string) *v1.PropTarget { return &v1.PropTarget{UserId: id} }

	tests := []struct {
		name   string
		author string
		prop   *v1.Prop
		want   store.Kind
	}{
		{"success - statement", ada.id, in(v1.Prop_Statement, nil), ""},
		{"success - admit an enrolled non-member", ada.id, in(v1.Prop_UserAdmit, target(bob.id)), ""},
		{"success - expel a member", ada.id, in(v1.Prop_UserExpulse, target(ada.id)), ""},
		{"error - authorId is someone else", bob.id, in(v1.Prop_Statement, nil), store.InvalidContent},
		{"error - no authorId", "", in(v1.Prop_Statement, nil), store.InvalidContent},
		{"error - admit without a target", ada.id, in(v1.Prop_UserAdmit, nil), store.InvalidContent},
		{"error - admit with an empty target", ada.id, in(v1.Prop_UserAdmit, target("")), store.InvalidContent},
		{"error - admit an unenrolled user", ada.id, in(v1.Prop_UserAdmit, target("u_nobody")), store.InvalidContent},
		{"error - admit a member", ada.id, in(v1.Prop_UserAdmit, target(ada.id)), store.InvalidContent},
		{"error - expel without a target", ada.id, in(v1.Prop_UserExpulse, nil), store.InvalidContent},
		{"error - expel a non-member", ada.id, in(v1.Prop_UserExpulse, target(bob.id)), store.InvalidContent},
		{"error - target on another type", ada.id, in(v1.Prop_Statement, target(bob.id)), store.InvalidContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.CreateProp(ctx, ada.id, propBy(t, ada, tt.author, tt.prop))
			if store.KindOf(err) != tt.want {
				t.Errorf("CreateProp = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestStore_ListTopicVotes(t *testing.T) {
	s := postgres.New(pgtest.Fresh(t), policy)
	ctx := context.Background()
	ada, bob := enroll(t, s, "ada@example.test"), enroll(t, s, "bob@example.test")
	topic := topicBy(t, s, ada)
	vote := func(pr *v1.PropSigned, p person) {
		t.Helper()
		v := &v1.VoteSigned{Recorded: timestamppb.Now(), Content: &v1.Vote{TopicId: topic.GetId(), PropId: pr.GetId(), UserId: p.id, Position: v1.Vote_For}}
		v.Interpretation, v.UserSignature = p.Sign(v.GetContent())
		if err := s.SetVote(ctx, p.id, v); err != nil {
			t.Fatalf("SetVote: %v", err)
		}
	}
	for range 2 {
		pr := propBy(t, ada, ada.id, &v1.Prop{TopicId: topic.GetId(), Type: v1.Prop_Statement, Description: "d"})
		if err := s.CreateProp(ctx, ada.id, pr); err != nil {
			t.Fatal(err)
		}
		vote(pr, ada)
		vote(pr, bob)
	}
	if got, err := s.ListTopicVotes(ctx, topic.GetId(), ""); err != nil || len(got) != 4 {
		t.Errorf("ListTopicVotes(all) = %d votes, %v, want 4", len(got), err)
	}
	if got, err := s.ListTopicVotes(ctx, topic.GetId(), bob.id); err != nil || len(got) != 2 {
		t.Errorf("ListTopicVotes(Bob) = %d votes, %v, want 2", len(got), err)
	}
	if got, err := s.ListTopicVotes(ctx, topic.GetId(), "u_nobody"); err != nil || got == nil || len(got) != 0 {
		t.Errorf("ListTopicVotes(nobody) = %v, %v, want empty", got, err)
	}
	if _, err := s.ListTopicVotes(ctx, "missing", ""); store.KindOf(err) != store.NotFound {
		t.Errorf("ListTopicVotes(missing) = %v, want NotFound", err)
	}
}

// The backfill sets a stored prop's authorId from its key's owner.
func TestMigrate_BackfillsAuthorID(t *testing.T) {
	pool := pgtest.Fresh(t)
	s := postgres.New(pool, policy)
	ctx := context.Background()
	ada := enroll(t, s, "ada@example.test")
	topic := topicBy(t, s, ada)
	pr := propBy(t, ada, ada.id, &v1.Prop{TopicId: topic.GetId(), Type: v1.Prop_Statement, Description: "d"})
	if err := s.CreateProp(ctx, ada.id, pr); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE props SET record = record - 'authorId';
		DROP INDEX topics_author_key; DELETE FROM schema_migrations WHERE version = 4`); err != nil {
		t.Fatal(err)
	}
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	got, err := s.GetProp(ctx, topic.GetId(), pr.GetId())
	if err != nil || got.GetAuthorId() != ada.id {
		t.Errorf("GetProp authorId = %q, %v, want %q", got.GetAuthorId(), err, ada.id)
	}
}

func TestStore_EveryUserMember(t *testing.T) {
	pool := pgtest.Fresh(t)
	s := postgres.New(pool, policy, postgres.EveryUserMember())
	ctx := context.Background()
	ada, bob := enroll(t, s, "ada@example.test"), enroll(t, s, "bob@example.test")
	adas := topicBy(t, s, ada)

	members, err := s.ListMembers(ctx, adas.GetId())
	if err != nil || len(members) != 2 {
		t.Fatalf("ListMembers = %v, %v, want both users", members, err)
	}
	for _, m := range members {
		if !m.GetJoined().AsTime().Equal(adas.GetRecorded().AsTime()) {
			t.Errorf("member %s joined %v, want when the topic was recorded", m.GetId(), m.GetJoined())
		}
	}
	if m, err := s.GetMember(ctx, adas.GetId(), bob.id); err != nil || m.GetId() != bob.id {
		t.Errorf("GetMember(Bob) = %v, %v, want a member", m, err)
	}
	if _, err := s.GetMember(ctx, adas.GetId(), "user:unknown"); store.KindOf(err) != store.NotFound {
		t.Errorf("GetMember(unknown user) = %v, want NotFound", err)
	}
	if _, err := s.GetMember(ctx, "missing", bob.id); store.KindOf(err) != store.NotFound {
		t.Errorf("GetMember(missing topic) = %v, want NotFound", err)
	}

	if got, err := s.ListMemberTopics(ctx, bob.id); err != nil || len(got) != 1 || got[0].GetId() != adas.GetId() {
		t.Errorf("ListMemberTopics(Bob) = %v, %v, want Ada's topic", got, err)
	}
	if got, err := s.ListMemberTopics(ctx, "user:unknown"); err != nil || got == nil || len(got) != 0 {
		t.Errorf("ListMemberTopics(unknown) = %v, %v, want empty", got, err)
	}

	off := postgres.New(pool, policy)
	if got, err := off.ListMembers(ctx, adas.GetId()); err != nil || len(got) != 1 || got[0].GetId() != ada.id {
		t.Errorf("ListMembers with the flag off = %v, %v, want Ada alone", got, err)
	}
	if got, err := off.ListMemberTopics(ctx, bob.id); err != nil || len(got) != 0 {
		t.Errorf("ListMemberTopics(Bob) with the flag off = %v, %v, want none", got, err)
	}
	if _, err := off.GetMember(ctx, adas.GetId(), bob.id); store.KindOf(err) != store.NotFound {
		t.Errorf("GetMember(Bob) with the flag off = %v, want NotFound", err)
	}
}
