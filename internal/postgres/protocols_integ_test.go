//go:build integration

package postgres_test

import (
	"context"
	"strings"
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func registrationBy(t *testing.T, p person, author string, content *v1.ProtocolRegistration) *v1.ProtocolRegistrationSigned {
	t.Helper()
	r := &v1.ProtocolRegistrationSigned{Id: store.NewID(store.ProtocolRegistrationID), Recorded: timestamppb.Now(), AuthorId: author, Content: content}
	r.Interpretation, r.UserSignature = p.Sign(content)
	return r
}

func TestStore_ProtocolRegistrations(t *testing.T) {
	s := postgres.New(pgtest.Fresh(t), policy)
	ctx := context.Background()
	ada := enroll(t, s, "ada@example.test")
	topic := topicBy(t, s, ada)
	protocolID := store.NewID(store.ProtocolID)
	draft := func(digit string) *v1.ProtocolRegistration {
		return &v1.ProtocolRegistration{TopicId: topic.GetId(), ProtocolId: protocolID, ProtocolSha256: "sha256:" + strings.Repeat(digit, 64)}
	}

	first, second := registrationBy(t, ada, ada.id, draft("a")), registrationBy(t, ada, ada.id, draft("b"))
	for _, r := range []*v1.ProtocolRegistrationSigned{first, second} {
		if err := s.CreateProtocolRegistration(ctx, ada.id, r); err != nil {
			t.Fatalf("CreateProtocolRegistration: %v", err)
		}
	}
	got, err := s.ListProtocolRegistrations(ctx, topic.GetId(), protocolID)
	if err != nil || len(got) != 2 || !proto.Equal(got[0], first) || !proto.Equal(got[1], second) {
		t.Errorf("ListProtocolRegistrations = %v, %v, want both, oldest first, as written", got, err)
	}
	if got, err := s.ListProtocolRegistrations(ctx, topic.GetId(), store.NewID(store.ProtocolID)); err != nil || got == nil || len(got) != 0 {
		t.Errorf("ListProtocolRegistrations(another protocol) = %v, %v, want empty", got, err)
	}

	removal := &v1.Removal{UserId: ada.id, Recorded: timestamppb.Now()}
	if err := s.RemoveContent(ctx, first, removal); err != nil {
		t.Fatalf("RemoveContent: %v", err)
	}
	got, err = s.ListProtocolRegistrations(ctx, topic.GetId(), protocolID)
	if err != nil || len(got) != 2 || got[0].GetContent() != nil || got[0].GetRemoval() == nil || !proto.Equal(got[1], second) {
		t.Errorf("ListProtocolRegistrations after removal = %v, %v, want the first removed and the second whole", got, err)
	}
}

func TestStore_CreateProtocolRegistrationRefusals(t *testing.T) {
	s := postgres.New(pgtest.Fresh(t), policy)
	ctx := context.Background()
	ada, bob := enroll(t, s, "ada@example.test"), enroll(t, s, "bob@example.test")
	topic := topicBy(t, s, ada)
	in := func(topicID, protocolID, digest string) *v1.ProtocolRegistration {
		return &v1.ProtocolRegistration{TopicId: topicID, ProtocolId: protocolID, ProtocolSha256: digest}
	}
	protocolID, digest := store.NewID(store.ProtocolID), "sha256:"+strings.Repeat("c", 64)
	held := registrationBy(t, ada, ada.id, in(topic.GetId(), protocolID, digest))
	if err := s.CreateProtocolRegistration(ctx, ada.id, held); err != nil {
		t.Fatalf("CreateProtocolRegistration: %v", err)
	}
	replay := proto.Clone(held).(*v1.ProtocolRegistrationSigned)
	replay.Id = store.NewID(store.ProtocolRegistrationID)
	sameID := registrationBy(t, ada, ada.id, in(topic.GetId(), protocolID, digest))
	sameID.Id = held.GetId()
	withID := func(id string) *v1.ProtocolRegistrationSigned {
		r := registrationBy(t, ada, ada.id, in(topic.GetId(), protocolID, digest))
		r.Id = id
		return r
	}

	tests := []struct {
		name   string
		caller string
		record *v1.ProtocolRegistrationSigned
		want   store.Kind
	}{
		{"success - the same draft registered again", ada.id, registrationBy(t, ada, ada.id, in(topic.GetId(), protocolID, digest)), ""},
		{"error - authorId is someone else", ada.id, registrationBy(t, ada, bob.id, in(topic.GetId(), protocolID, digest)), store.InvalidContent},
		{"error - signed by another than the caller", bob.id, registrationBy(t, ada, bob.id, in(topic.GetId(), protocolID, digest)), store.Unauthenticated},
		{"error - a missing topic", ada.id, registrationBy(t, ada, ada.id, in(store.NewID(store.TopicID), protocolID, digest)), store.InvalidContent},
		{"error - protocolId of another kind", ada.id, registrationBy(t, ada, ada.id, in(topic.GetId(), store.NewID(store.PropID), digest)), store.InvalidContent},
		{"error - id of another kind", ada.id, withID(store.NewID(store.PropID)), store.InvalidContent},
		{"error - digest without its prefix", ada.id, registrationBy(t, ada, ada.id, in(topic.GetId(), protocolID, strings.Repeat("c", 64))), store.InvalidContent},
		{"error - digest in uppercase hex", ada.id, registrationBy(t, ada, ada.id, in(topic.GetId(), protocolID, "sha256:"+strings.Repeat("C", 64))), store.InvalidContent},
		{"error - digest too short", ada.id, registrationBy(t, ada, ada.id, in(topic.GetId(), protocolID, "sha256:"+strings.Repeat("c", 63))), store.InvalidContent},
		{"error - an id already held", ada.id, sameID, store.AlreadyExists},
		{"error - a signed statement replayed under a fresh id", ada.id, replay, store.AlreadyExists},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.CreateProtocolRegistration(ctx, tt.caller, tt.record)
			if store.KindOf(err) != tt.want {
				t.Errorf("CreateProtocolRegistration = %v, want %q", err, tt.want)
			}
		})
	}
}
