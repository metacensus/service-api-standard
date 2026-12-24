//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/library-api/go/store/storetest"
	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"github.com/metacensus/service-api-standard/internal/signtest"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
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
		Alter:      alter,
	})
}

// tamper empties the stored content of record's row, so a read of it no longer
// yields the digest its signature holds.
func tamper(t *testing.T, s store.Store, record proto.Message) func() {
	t.Helper()
	return rewrite(t, record, func(doc []byte) []byte {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(doc, &m); err != nil {
			t.Fatal(err)
		}
		m["content"] = json.RawMessage(`{}`)
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return out
	})
}

// alter changes a string of the stored content of record's row and keeps the
// content, so a read of it no longer yields the digest its signature holds.
func alter(t *testing.T, s store.Store, record proto.Message) func() {
	t.Helper()
	return rewrite(t, record, func(doc []byte) []byte {
		stored := record.ProtoReflect().New().Interface()
		if err := contract.Unmarshal(doc, stored); err != nil {
			t.Fatal(err)
		}
		m := stored.ProtoReflect()
		content := m.Get(m.Descriptor().Fields().ByName("content")).Message()
		fields := content.Descriptor().Fields()
		for i := 0; i < fields.Len(); i++ {
			if f := fields.Get(i); f.Kind() == protoreflect.StringKind && !f.IsList() && !f.IsMap() {
				content.Set(f, protoreflect.ValueOfString(content.Get(f).String()+"x"))
				out, err := contract.Marshal(stored)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
		}
		t.Fatalf("alter: no string field in the content of %T", record)
		return nil
	})
}

// rewrite replaces the stored document of record's row with change of it, and
// returns what puts the original back.
func rewrite(t *testing.T, record proto.Message, change func(doc []byte) []byte) func() {
	t.Helper()
	return rewriteIn(t, pgtest.Shared(t), record, change)
}

// rewriteIn is rewrite over pool.
func rewriteIn(t *testing.T, pool *pgxpool.Pool, record proto.Message, change func(doc []byte) []byte) func() {
	t.Helper()
	table, where, args, err := postgres.Held(record)
	if err != nil || table == "" {
		t.Fatalf("no row of %T: %v", record, err)
	}
	var doc []byte
	if err := pool.QueryRow(t.Context(), `SELECT record FROM `+table+` WHERE `+where, args...).Scan(&doc); err != nil {
		t.Fatal(err)
	}
	set := func(ctx context.Context, doc []byte) error {
		_, err := pool.Exec(ctx, `UPDATE `+table+` SET record = $`+fmt.Sprint(len(args)+1)+` WHERE `+where, append(slices.Clone(args), doc)...)
		return err
	}
	if err := set(t.Context(), change(doc)); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := set(context.Background(), doc); err != nil {
			t.Error(err)
		}
	}
}

// A stored anchored record holding neither content nor removal fails its read
// with no Kind, which a backend answers as 500.
func TestStore_ReadHoldingNeitherContentNorRemoval(t *testing.T) {
	pool := pgtest.Fresh(t)
	s := postgres.New(pool, policy)
	me := enroll(t, s, "u@example.test")
	topic := topicBy(t, s, me)

	if _, err := pool.Exec(t.Context(), `UPDATE topics SET record = record - 'content' WHERE id = $1`, topic.GetId()); err != nil {
		t.Fatal(err)
	}
	_, err := s.GetTopic(t.Context(), topic.GetId())
	if err == nil || store.KindOf(err) != "" {
		t.Errorf("GetTopic = %v, want an error with no Kind", err)
	}
}

// topicsAndUnsigned is one backend for storetest.RunUnsigned, whose paper cases
// put their topics in the store the papers are held in.
type topicsAndUnsigned struct {
	*postgres.Store
	*postgres.Unsigned
}

func TestUnsigned_Conformance(t *testing.T) {
	storetest.RunUnsigned(t, storetest.UnsignedHarness{
		Open: func(t *testing.T) store.Unsigned {
			pool := pgtest.Shared(t)
			return topicsAndUnsigned{postgres.New(pool, policy), postgres.NewUnsigned(pool)}
		},
	})
}

func TestFiles_Conformance(t *testing.T) {
	storetest.RunFiles(t, storetest.FilesHarness{
		Open:     func(t *testing.T) store.Files { return postgres.NewFiles(pgtest.Shared(t)) },
		Unsigned: func(t *testing.T) store.Unsigned { return postgres.NewUnsigned(pgtest.Shared(t)) },
	})
}

func TestBytes_Conformance(t *testing.T) {
	storetest.RunBytes(t, storetest.BytesHarness{
		Open: func(t *testing.T) store.Bytes { return postgres.NewBytes(pgtest.Shared(t)) },
	})
}

func TestProtocols_Conformance(t *testing.T) {
	storetest.RunProtocols(t, storetest.ProtocolsHarness{
		Open: func(t *testing.T) store.Protocols { return postgres.NewProtocols(pgtest.Shared(t)) },
	})
}

func TestRuns_Conformance(t *testing.T) {
	storetest.RunRuns(t, storetest.RunsHarness{
		Open:       func(t *testing.T) store.Runs { return postgres.NewRuns(pgtest.Shared(t)) },
		Concurrent: true,
	})
}

// runsAndChats is the store RunChatsHarness opens: the runs, and the
// conversations beside them.
type runsAndChats struct {
	*postgres.Runs
	*postgres.RunChats
}

func TestRunChats_Conformance(t *testing.T) {
	storetest.RunRunChats(t, storetest.RunChatsHarness{
		Open: func(t *testing.T) storetest.RunChatsStore {
			pool := pgtest.Shared(t)
			return runsAndChats{postgres.NewRuns(pool), postgres.NewRunChats(pool)}
		},
		Concurrent: true,
	})
}

func TestReviews_Conformance(t *testing.T) {
	storetest.RunReviews(t, storetest.ReviewsHarness{
		Open: func(t *testing.T) store.Reviews { return postgres.NewReviews(pgtest.Shared(t)) },
	})
}

func TestAnalyses_Conformance(t *testing.T) {
	storetest.RunAnalyses(t, storetest.AnalysesHarness{
		Open: func(t *testing.T) store.Analyses { return postgres.NewAnalyses(pgtest.Shared(t)) },
	})
}

func TestDeviceLinks_Conformance(t *testing.T) {
	storetest.RunDeviceLinks(t, storetest.DeviceLinksHarness{
		Open: func(t *testing.T) store.DeviceLinks {
			return postgres.NewDeviceLinks(pgtest.Shared(t), policy, postgres.DeviceLinksConfig{})
		},
		Signatures: storetest.Hard,
		Concurrent: true,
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
	user := &v1.UserSigned{Id: userID, Recorded: timestamppb.Now(), Content: &v1.User{Email: "u@example.test"}}
	user.Interpretation, user.UserSignature = me.Sign(user.GetContent())
	if err := s.EnrollUser(ctx, user, me.PublicKey, "hash"); err != nil {
		t.Fatalf("EnrollUser: %v", err)
	}

	topic := &v1.TopicSigned{Id: store.NewID(store.TopicID), Recorded: timestamppb.Now(), Content: &v1.Topic{Name: "a\x00b"}}
	topic.Interpretation, topic.UserSignature = me.Sign(topic.GetContent())
	if err := s.CreateTopic(ctx, userID, topic); store.KindOf(err) != store.InvalidContent {
		t.Errorf("CreateTopic = %v, want InvalidContent", err)
	}
}

// A removed user's key no longer logs in, and its email can be enrolled again.
func TestStore_RemovedUserFreesEmail(t *testing.T) {
	s := postgres.New(pgtest.Fresh(t), policy)
	ctx := context.Background()

	enroll := func() (*v1.UserSigned, *signtest.Participant) {
		me := signtest.New(t, storetest.RPID, storetest.Origin)
		user := &v1.UserSigned{Id: store.NewID(store.UserID), Recorded: timestamppb.Now(), Content: &v1.User{Email: "u@example.test"}}
		user.Interpretation, user.UserSignature = me.Sign(user.GetContent())
		if err := s.EnrollUser(ctx, user, me.PublicKey, "hash"); err != nil {
			t.Fatalf("EnrollUser: %v", err)
		}
		return user, me
	}
	login := func(me *signtest.Participant) (string, error) {
		challenge := []byte("a challenge")
		return s.Authenticate(ctx, []string{me.KeyID}, challenge, me.Login(challenge))
	}
	first, firstKey := enroll()
	if id, err := login(firstKey); err != nil || id != first.GetId() {
		t.Fatalf("Authenticate before removal = %q, %v, want %q", id, err, first.GetId())
	}
	removal := &v1.Removal{UserId: first.GetId(), Recorded: timestamppb.Now()}
	if err := s.RemoveContent(ctx, first, removal); err != nil {
		t.Fatalf("RemoveContent: %v", err)
	}
	if _, err := login(firstKey); store.KindOf(err) != store.Unauthenticated {
		t.Errorf("Authenticate after removal = %v, want Unauthenticated", err)
	}
	second, secondKey := enroll()
	if id, err := login(secondKey); err != nil || id != second.GetId() {
		t.Errorf("Authenticate as the re-enrolled user = %q, %v, want %q", id, err, second.GetId())
	}
}

// A removed user's key signs no write, an enrollment of a further key included.
func TestStore_RemovedUserKeySignsNothing(t *testing.T) {
	s := postgres.New(pgtest.Fresh(t), policy)
	ctx := context.Background()
	me := signtest.New(t, storetest.RPID, storetest.Origin)
	user := &v1.UserSigned{Id: store.NewID(store.UserID), Recorded: timestamppb.Now(), Content: &v1.User{Email: "u@example.test"}}
	user.Interpretation, user.UserSignature = me.Sign(user.GetContent())
	if err := s.EnrollUser(ctx, user, me.PublicKey, "hash"); err != nil {
		t.Fatalf("EnrollUser: %v", err)
	}
	newTopic := func() *v1.TopicSigned {
		topic := &v1.TopicSigned{Id: store.NewID(store.TopicID), Recorded: timestamppb.Now(), Content: &v1.Topic{Name: "a topic"}}
		topic.Interpretation, topic.UserSignature = me.Sign(topic.GetContent())
		return topic
	}
	if err := s.CreateTopic(ctx, user.GetId(), newTopic()); err != nil {
		t.Fatalf("CreateTopic before removal: %v", err)
	}
	if err := s.RemoveContent(ctx, user, &v1.Removal{UserId: user.GetId(), Recorded: timestamppb.Now()}); err != nil {
		t.Fatalf("RemoveContent: %v", err)
	}

	if err := s.CreateTopic(ctx, user.GetId(), newTopic()); store.KindOf(err) != store.Unauthenticated {
		t.Errorf("CreateTopic = %v, want Unauthenticated", err)
	}

	other := signtest.New(t, storetest.RPID, storetest.Origin)
	key := &v1.KeySigned{Id: store.NewID(store.KeyID), Recorded: timestamppb.Now(), Content: &v1.Key{UserId: user.GetId(), PublicKey: other.PublicKey}}
	key.Interpretation, key.UserSignature = me.Sign(key.GetContent())
	_, possession := other.Sign(key.GetContent())
	if err := s.EnrollKey(ctx, user.GetId(), key, possession); store.KindOf(err) != store.Unauthenticated {
		t.Errorf("EnrollKey = %v, want Unauthenticated", err)
	}
}

// A row rewritten with its content and the challenge its assertion carries
// together still holds a digest the content yields; its assertion, signed over
// the original, does not verify, and no read returns it.
func TestStore_ReadRefusesRewrittenRecord(t *testing.T) {
	pool := pgtest.Fresh(t)
	s := postgres.New(pool, policy)
	ctx := context.Background()
	me := signtest.New(t, storetest.RPID, storetest.Origin)
	user := &v1.UserSigned{Id: store.NewID(store.UserID), Recorded: timestamppb.Now(), Content: &v1.User{Email: "u@example.test"}}
	user.Interpretation, user.UserSignature = me.Sign(user.GetContent())
	if err := s.EnrollUser(ctx, user, me.PublicKey, "hash"); err != nil {
		t.Fatalf("EnrollUser: %v", err)
	}
	topic := &v1.TopicSigned{Id: store.NewID(store.TopicID), Recorded: timestamppb.Now(), Content: &v1.Topic{Name: "a topic"}}
	topic.Interpretation, topic.UserSignature = me.Sign(topic.GetContent())
	if err := s.CreateTopic(ctx, user.GetId(), topic); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	if _, err := s.GetTopic(ctx, topic.GetId()); err != nil {
		t.Fatalf("GetTopic before the rewrite: %v", err)
	}

	rewriteIn(t, pool, topic, func(doc []byte) []byte {
		stored := &v1.TopicSigned{}
		if err := contract.Unmarshal(doc, stored); err != nil {
			t.Fatal(err)
		}
		stored.Content.Name = "another topic"
		digest, err := store.Digest(stored)
		if err != nil {
			t.Fatal(err)
		}
		cdj, err := base64.RawURLEncoding.DecodeString(stored.GetUserSignature().GetAssertion().GetClientDataJson())
		if err != nil {
			t.Fatal(err)
		}
		var cd map[string]any
		if err := json.Unmarshal(cdj, &cd); err != nil {
			t.Fatal(err)
		}
		cd["challenge"] = base64.RawURLEncoding.EncodeToString(digest)
		if cdj, err = json.Marshal(cd); err != nil {
			t.Fatal(err)
		}
		stored.UserSignature.Assertion.ClientDataJson = base64.RawURLEncoding.EncodeToString(cdj)
		out, err := contract.Marshal(stored)
		if err != nil {
			t.Fatal(err)
		}
		return out
	})

	if _, err := s.GetTopic(ctx, topic.GetId()); err == nil {
		t.Error("GetTopic of a rewritten record succeeded")
	}
	if _, err := s.ListTopics(ctx); err == nil {
		t.Error("ListTopics over a rewritten record succeeded")
	}
}

// A record whose content was removed verifies over its kept digest, and its
// signer's removal does not stop it.
func TestStore_RemovedRecordsVerifyOverKeptDigest(t *testing.T) {
	s := postgres.New(pgtest.Fresh(t), policy)
	ctx := context.Background()
	me := signtest.New(t, storetest.RPID, storetest.Origin)
	user := &v1.UserSigned{Id: store.NewID(store.UserID), Recorded: timestamppb.Now(), Content: &v1.User{Email: "u@example.test"}}
	user.Interpretation, user.UserSignature = me.Sign(user.GetContent())
	if err := s.EnrollUser(ctx, user, me.PublicKey, "hash"); err != nil {
		t.Fatalf("EnrollUser: %v", err)
	}
	topic := &v1.TopicSigned{Id: store.NewID(store.TopicID), Recorded: timestamppb.Now(), Content: &v1.Topic{Name: "a topic"}}
	topic.Interpretation, topic.UserSignature = me.Sign(topic.GetContent())
	if err := s.CreateTopic(ctx, user.GetId(), topic); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	removal := &v1.Removal{UserId: user.GetId(), Recorded: timestamppb.Now()}
	for _, record := range []proto.Message{topic, user} {
		if err := s.RemoveContent(ctx, record, removal); err != nil {
			t.Fatalf("RemoveContent of %T: %v", record, err)
		}
	}

	if got, err := s.GetTopic(ctx, topic.GetId()); err != nil || got.GetRemoval() == nil {
		t.Errorf("GetTopic = %v, %v, want the removed topic", got, err)
	}
	if got, err := s.GetUser(ctx, user.GetId()); err != nil || got.GetRemoval() == nil {
		t.Errorf("GetUser = %v, %v, want the removed user", got, err)
	}
	if _, err := s.ListTopics(ctx); err != nil {
		t.Errorf("ListTopics: %v", err)
	}
}

// A removed record whose kept assertion no longer verifies is refused on read.
func TestStore_ReadRefusesRemovedRecordWithBadAssertion(t *testing.T) {
	pool := pgtest.Fresh(t)
	s := postgres.New(pool, policy)
	ctx := context.Background()
	me := enroll(t, s, "u@example.test")
	topic := topicBy(t, s, me)
	if err := s.RemoveContent(ctx, topic, &v1.Removal{UserId: me.id, Recorded: timestamppb.Now()}); err != nil {
		t.Fatalf("RemoveContent: %v", err)
	}
	if _, err := s.GetTopic(ctx, topic.GetId()); err != nil {
		t.Fatalf("GetTopic before the rewrite: %v", err)
	}

	change := func(edit func(*v1.TopicSigned)) func() {
		t.Helper()
		return rewriteIn(t, pool, topic, func(doc []byte) []byte {
			stored := &v1.TopicSigned{}
			if err := contract.Unmarshal(doc, stored); err != nil {
				t.Fatal(err)
			}
			edit(stored)
			out, err := contract.Marshal(stored)
			if err != nil {
				t.Fatal(err)
			}
			return out
		})
	}
	for name, edit := range map[string]func(*v1.TopicSigned){
		"signature": func(r *v1.TopicSigned) {
			der, err := base64.RawURLEncoding.DecodeString(r.GetUserSignature().GetAssertion().GetSignature())
			if err != nil {
				t.Fatal(err)
			}
			der[len(der)-1] ^= 1 // still base64url once encoded, so the read fails at the ECDSA check
			r.UserSignature.Assertion.Signature = base64.RawURLEncoding.EncodeToString(der)
		},
		"spec":        func(r *v1.TopicSigned) { r.Interpretation.Spec = "other" },
		"contentType": func(r *v1.TopicSigned) { r.Interpretation.ContentType = "metacensus.v1.Other" },
	} {
		restore := change(edit)
		if _, err := s.GetTopic(ctx, topic.GetId()); err == nil {
			t.Errorf("GetTopic with a removed record's %s changed succeeded", name)
		}
		if _, err := s.ListTopics(ctx); err == nil {
			t.Errorf("ListTopics with a removed record's %s changed succeeded", name)
		}
		restore()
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
