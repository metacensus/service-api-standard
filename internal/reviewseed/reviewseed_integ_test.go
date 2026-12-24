//go:build integration

package reviewseed_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"github.com/metacensus/service-api-standard/internal/reviewseed"
)

// records is a seeded topic as the store would list it. A question's topic id
// is not a foreign key, so the topic needs no row.
type records struct{}

const topicName = "DPYD genotype-guided fluoropyrimidine therapy"

func (records) ListTopics(context.Context) ([]*v1.TopicSigned, error) {
	return []*v1.TopicSigned{{Id: "topic-1", Content: &v1.Topic{Name: topicName}, UserSignature: &v1.Signature{KeyId: "kid-1"}}}, nil
}

func (records) ListProps(context.Context, string) ([]*v1.PropSigned, error) {
	return []*v1.PropSigned{
		{Id: "p1", AuthorId: "user-1", Content: &v1.Prop{Type: v1.Prop_Statement, Description: "A is 0.75.\n\nSource: x."}},
		{Id: "p2", AuthorId: "user-1", Content: &v1.Prop{Type: v1.Prop_Statement, Description: "B holds."}},
	}, nil
}

func (records) GetUser(context.Context, string) (*v1.UserSigned, error) {
	return &v1.UserSigned{Id: "user-1", UserSignature: &v1.Signature{KeyId: "kid-1"}}, nil
}

func (records) ListKeys(context.Context, string) ([]*v1.KeySigned, error) { return nil, nil }

func (records) GetMember(_ context.Context, _, userID string) (*v1.Member, error) {
	return &v1.Member{Id: userID}, nil
}

func (records) ListPapers(context.Context, string) ([]*v1.Paper, error) {
	return []*v1.Paper{{Id: "pa1"}}, nil
}

// TestStart_PassesStoreRulesAndIsIdempotent loads each dataset into Postgres
// twice: the store accepts the embedded methodology and the questions, and a
// second boot holds them.
func TestStart_PassesStoreRulesAndIsIdempotent(t *testing.T) {
	reviews := postgres.NewReviews(pgtest.Fresh(t))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, name := range reviewseed.Names {
		for range 2 {
			finished, err := reviewseed.Start(t.Context(), name, records{}, records{}, reviews, "user-1", log, time.Millisecond, 10*time.Second)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			<-finished
		}
	}
	ms, err := reviews.ListMethodologies(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	qs, err := reviews.ListQuestions(t.Context(), "topic-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != len(reviewseed.Names) || len(qs) != 2 {
		t.Errorf("%d methodologies, %d questions; want %d and 2", len(ms), len(qs), len(reviewseed.Names))
	}
}
