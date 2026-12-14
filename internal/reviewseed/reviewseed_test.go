package reviewseed

import (
	"context"
	"io"
	"log/slog"
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
)

type fakeRecords struct {
	topics []*v1.TopicSigned
	props  []*v1.PropSigned
	papers []*v1.PaperSigned
}

func (f fakeRecords) ListTopics(context.Context) ([]*v1.TopicSigned, error) { return f.topics, nil }
func (f fakeRecords) ListProps(context.Context, string) ([]*v1.PropSigned, error) {
	return f.props, nil
}
func (f fakeRecords) ListPapers(context.Context, string) ([]*v1.PaperSigned, error) {
	return f.papers, nil
}

// fakeReviews holds what store.Reviews' seed calls write.
type fakeReviews struct {
	store.Reviews
	methodologies map[string]bool
	questions     []*v1.Question
}

func (f *fakeReviews) CreateMethodology(_ context.Context, m *v1.Methodology) error {
	if f.methodologies[m.GetId()] {
		return store.Errf(store.AlreadyExists, "CreateMethodology", nil)
	}
	f.methodologies[m.GetId()] = true
	return nil
}

func (f *fakeReviews) ListQuestions(context.Context, string) ([]*v1.Question, error) {
	return f.questions, nil
}

func (f *fakeReviews) CreateQuestion(_ context.Context, q *v1.Question) error {
	f.questions = append(f.questions, q)
	return nil
}

func records() fakeRecords {
	topicID := store.NewID(store.TopicID)
	return fakeRecords{
		topics: []*v1.TopicSigned{
			{Id: store.NewID(store.TopicID), Content: &v1.Topic{Name: "Other"}},
			{Id: topicID, Content: &v1.Topic{Name: datasets["dpyd"].topic}},
		},
		props: []*v1.PropSigned{
			{Id: "p1", Content: &v1.Prop{Type: v1.Prop_TopicQuestion, Description: "Should it?"}},
			{Id: "p2", Content: &v1.Prop{Type: v1.Prop_Statement, Description: "A is 0.75.\n\nSource: Amstutz 2018."}},
			{Id: "p3", Content: &v1.Prop{Type: v1.Prop_Statement, Description: "B holds."}},
			{Id: "p4", Content: &v1.Prop{Type: v1.Prop_Statement, Description: "Removed."}, Removal: &v1.Removal{}},
		},
		papers: []*v1.PaperSigned{{Id: "pa1"}, {Id: "pa2"}},
	}
}

func load(t *testing.T, rec Records, rv *fakeReviews) {
	t.Helper()
	if err := Load(t.Context(), "dpyd", rec, rv, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
}

func TestLoad_WritesMethodologyAndOneQuestionPerStatement(t *testing.T) {
	rv := &fakeReviews{methodologies: map[string]bool{}}
	load(t, records(), rv)

	if len(rv.methodologies) != 1 {
		t.Fatalf("methodologies = %d, want 1", len(rv.methodologies))
	}
	if len(rv.questions) != 2 {
		t.Fatalf("questions = %d, want 2", len(rv.questions))
	}
	if got := rv.questions[0].GetText(); got != "A is 0.75." {
		t.Errorf("text = %q, want the statement without its source", got)
	}
	if got := len(rv.questions[0].GetPaperIds()); got != 2 {
		t.Errorf("paper ids = %d, want 2", got)
	}
	for id := range rv.methodologies {
		if rv.questions[0].GetMethodologyId() != id {
			t.Errorf("question names %q, want the loaded methodology %q", rv.questions[0].GetMethodologyId(), id)
		}
	}
}

func TestLoad_IsIdempotent(t *testing.T) {
	rv := &fakeReviews{methodologies: map[string]bool{}}
	rec := records()
	load(t, rec, rv)
	load(t, rec, rv)
	if len(rv.methodologies) != 1 || len(rv.questions) != 2 {
		t.Errorf("after two loads: %d methodologies, %d questions; want 1 and 2", len(rv.methodologies), len(rv.questions))
	}
}

func TestLoad_SkipsQuestionsWithoutTheTopic(t *testing.T) {
	rv := &fakeReviews{methodologies: map[string]bool{}}
	load(t, fakeRecords{}, rv)
	if len(rv.methodologies) != 1 || len(rv.questions) != 0 {
		t.Errorf("%d methodologies, %d questions; want 1 and 0", len(rv.methodologies), len(rv.questions))
	}
}

func TestLoad_RefusesUnknownName(t *testing.T) {
	if err := Load(t.Context(), "nope", fakeRecords{}, &fakeReviews{}, slog.Default()); err == nil {
		t.Error("want an error for an unknown seed")
	}
}

// TestEmbeddedMethodologyIsValid holds the embedded file to the store's rules,
// so a bad edit fails here and not at boot.
func TestEmbeddedMethodologyIsValid(t *testing.T) {
	rv := &fakeReviews{methodologies: map[string]bool{}}
	load(t, fakeRecords{}, rv)
}
