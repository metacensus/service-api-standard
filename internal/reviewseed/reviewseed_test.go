package reviewseed

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/metacensus/library-api/go/contract"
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

func (f *fakeReviews) GetMethodology(context.Context, string) (*v1.Methodology, error) {
	m := &v1.Methodology{}
	raw, _ := files.ReadFile(datasets["dpyd"].file)
	err := contract.Unmarshal(raw, m)
	return m, err
}

func (f *fakeReviews) ListQuestions(context.Context, string) ([]*v1.Question, error) {
	return f.questions, nil
}

func (f *fakeReviews) CreateQuestion(_ context.Context, q *v1.Question) error {
	f.questions = append(f.questions, q)
	return nil
}

func records() fakeRecords {
	topicID := "topic-dpyd"
	return fakeRecords{
		topics: []*v1.TopicSigned{
			{Id: "topic-other", Content: &v1.Topic{Name: "Other"}},
			{Id: "topic-removed", Content: &v1.Topic{Name: datasets["dpyd"].topic}, Removal: &v1.Removal{}},
			{Id: topicID, Content: &v1.Topic{Name: datasets["dpyd"].topic}},
		},
		props: []*v1.PropSigned{
			{Id: "p1", Content: &v1.Prop{Type: v1.Prop_TopicQuestion, Description: "Should it?"}},
			{Id: "p2", Content: &v1.Prop{Type: v1.Prop_Statement, Description: "A is 0.75.\n\nSource: Amstutz 2018."}},
			{Id: "p3", Content: &v1.Prop{Type: v1.Prop_Statement, Description: "B holds."}},
			{Id: "p4", Content: &v1.Prop{Type: v1.Prop_Statement, Description: "Removed."}, Removal: &v1.Removal{}},
		},
		papers: []*v1.PaperSigned{{Id: "pa1"}, {Id: "pa2"}, {Id: "pa3", Removal: &v1.Removal{}}},
	}
}

func start(t *testing.T, rec Records, rv *fakeReviews) {
	t.Helper()
	finished, err := Start(t.Context(), "dpyd", rec, rv, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Millisecond, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	<-finished
}

func TestStart_WritesMethodologyAndOneQuestionPerStatement(t *testing.T) {
	rec := records()
	rv := &fakeReviews{methodologies: map[string]bool{}}
	start(t, rec, rv)

	if len(rv.methodologies) != 1 {
		t.Fatalf("methodologies = %d, want 1", len(rv.methodologies))
	}
	if len(rv.questions) != 2 {
		t.Fatalf("questions = %d, want 2", len(rv.questions))
	}
	q := rv.questions[0]
	if q.GetText() != "A is 0.75." {
		t.Errorf("text = %q, want the statement without its source", q.GetText())
	}
	if q.GetTopicId() != "topic-dpyd" || q.GetCategory() != category {
		t.Errorf("topic %q, category %q", q.GetTopicId(), q.GetCategory())
	}
	if got := q.GetPaperIds(); len(got) != 2 || got[0] != "pa1" {
		t.Errorf("paper ids = %v, want the two live papers", got)
	}
	if !rv.methodologies[q.GetMethodologyId()] {
		t.Errorf("question names %q, not the loaded methodology", q.GetMethodologyId())
	}
}

func TestStart_IsIdempotentAndCompletesAPartialLoad(t *testing.T) {
	rec := records()
	rv := &fakeReviews{methodologies: map[string]bool{}}
	start(t, rec, rv)
	start(t, rec, rv)
	if len(rv.methodologies) != 1 || len(rv.questions) != 2 {
		t.Fatalf("after two loads: %d methodologies, %d questions; want 1 and 2", len(rv.methodologies), len(rv.questions))
	}
	rv.questions = rv.questions[:1]
	start(t, rec, rv)
	if len(rv.questions) != 2 {
		t.Errorf("questions = %d after a partial load, want the missing one added", len(rv.questions))
	}
}

func TestStart_WaitsForTheTopic(t *testing.T) {
	rec := &lateRecords{fakeRecords: records(), after: 3}
	rv := &fakeReviews{methodologies: map[string]bool{}}
	start(t, rec, rv)
	if len(rv.questions) != 2 {
		t.Errorf("questions = %d, want 2 once the topic appeared", len(rv.questions))
	}
}

func TestStart_GivesUpWithoutTheTopic(t *testing.T) {
	rv := &fakeReviews{methodologies: map[string]bool{}}
	finished, err := Start(t.Context(), "dpyd", fakeRecords{}, rv, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Millisecond, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	<-finished
	if len(rv.methodologies) != 1 || len(rv.questions) != 0 {
		t.Errorf("%d methodologies, %d questions; want 1 and 0", len(rv.methodologies), len(rv.questions))
	}
}

func TestStart_WaitsForPapers(t *testing.T) {
	rec := records()
	rec.papers = nil
	rv := &fakeReviews{methodologies: map[string]bool{}}
	finished, err := Start(t.Context(), "dpyd", rec, rv, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Millisecond, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	<-finished
	if len(rv.questions) != 0 {
		t.Errorf("questions = %d, want none before the topic has papers", len(rv.questions))
	}
}

func TestStart_RefusesUnknownName(t *testing.T) {
	if _, err := Start(t.Context(), "nope", fakeRecords{}, &fakeReviews{}, slog.Default(), time.Millisecond, time.Millisecond); err == nil {
		t.Error("want an error for an unknown seed")
	}
}

// lateRecords shows the topic only from its after-th ListTopics call.
type lateRecords struct {
	fakeRecords
	after, calls int
}

func (l *lateRecords) ListTopics(ctx context.Context) ([]*v1.TopicSigned, error) {
	l.calls++
	if l.calls < l.after {
		return nil, nil
	}
	return l.fakeRecords.ListTopics(ctx)
}
