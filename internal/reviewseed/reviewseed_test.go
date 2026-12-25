package reviewseed

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/store"
)

const author = "user-op"

type fakeRecords struct {
	topics []*v1.TopicSigned
	props  []*v1.PropSigned
	papers []*v1.Paper
	users  map[string]*v1.UserSigned
	keys   map[string][]*v1.KeySigned
	// members is the ids of the topic's members.
	members map[string]bool
	// memberErr, when set, is what every GetMember returns.
	memberErr error
	// memberCalls counts GetMember calls.
	memberCalls *int
}

func (f fakeRecords) GetMember(_ context.Context, _, userID string) (*v1.Member, error) {
	if f.memberCalls != nil {
		*f.memberCalls++
	}
	if f.memberErr != nil {
		return nil, f.memberErr
	}
	if f.members[userID] {
		return &v1.Member{Id: userID}, nil
	}
	return nil, store.Errf(store.NotFound, "GetMember", nil)
}

func (f fakeRecords) GetUser(_ context.Context, id string) (*v1.UserSigned, error) {
	if u, ok := f.users[id]; ok {
		return u, nil
	}
	return nil, store.Errf(store.NotFound, "GetUser", nil)
}

func (f fakeRecords) ListKeys(_ context.Context, userID string) ([]*v1.KeySigned, error) {
	return f.keys[userID], nil
}

func (f fakeRecords) ListTopics(context.Context) ([]*v1.TopicSigned, error) { return f.topics, nil }
func (f fakeRecords) ListProps(context.Context, string) ([]*v1.PropSigned, error) {
	return f.props, nil
}
func (f fakeRecords) ListPapers(context.Context, string) ([]*v1.Paper, error) {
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
	raw, err := files.ReadFile(datasets["dpyd"].file)
	if err != nil {
		return nil, err
	}
	return m, contract.Unmarshal(raw, m)
}

func (f *fakeReviews) ListQuestions(context.Context, string) ([]*v1.Question, error) {
	return f.questions, nil
}

func (f *fakeReviews) CreateQuestion(_ context.Context, q *v1.Question) error {
	f.questions = append(f.questions, q)
	return nil
}

// topic is a topic of the dataset's name signed with the key keyID.
func topic(id, keyID string) *v1.TopicSigned {
	return &v1.TopicSigned{Id: id, Content: &v1.Topic{Name: datasets["dpyd"].topic}, UserSignature: &v1.Signature{KeyId: keyID}}
}

func records() fakeRecords {
	topicID := "topic-dpyd"
	return fakeRecords{
		users:   map[string]*v1.UserSigned{author: {Id: author, UserSignature: &v1.Signature{KeyId: "kid-op"}}},
		members: map[string]bool{author: true},
		topics: []*v1.TopicSigned{
			{Id: "topic-other", Content: &v1.Topic{Name: "Other"}, UserSignature: &v1.Signature{KeyId: "kid-op"}},
			{Id: "topic-removed", Content: &v1.Topic{Name: datasets["dpyd"].topic}, Removal: &v1.Removal{}, UserSignature: &v1.Signature{KeyId: "kid-op"}},
			topic(topicID, "kid-op"),
		},
		props: []*v1.PropSigned{
			{Id: "p1", AuthorId: author, Content: &v1.Prop{Type: v1.Prop_TopicQuestion, Description: "Should it?"}},
			{Id: "p2", AuthorId: author, Content: &v1.Prop{Type: v1.Prop_Statement, Description: "A is 0.75.\n\nSource: Amstutz 2018."}},
			{Id: "p3", AuthorId: author, Content: &v1.Prop{Type: v1.Prop_Statement, Description: "B holds."}},
			{Id: "p4", AuthorId: author, Content: &v1.Prop{Type: v1.Prop_Statement, Description: "Removed."}, Removal: &v1.Removal{}},
		},
		papers: []*v1.Paper{{Id: "pa1"}, {Id: "pa2"}},
	}
}

// both is the records and the papers a seed reads, which one fake holds.
type both interface {
	Records
	Papers
}

func start(t *testing.T, rec both, rv *fakeReviews) {
	t.Helper()
	finished, err := Start(t.Context(), "dpyd", rec, rec, rv, author, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Millisecond, time.Second)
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
		t.Errorf("paper ids = %v, want the two papers", got)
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
	finished, err := Start(t.Context(), "dpyd", fakeRecords{}, fakeRecords{}, rv, author, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Millisecond, 20*time.Millisecond)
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
	finished, err := Start(t.Context(), "dpyd", rec, rec, rv, author, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Millisecond, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	<-finished
	if len(rv.questions) != 0 {
		t.Errorf("questions = %d, want none before the topic has papers", len(rv.questions))
	}
}

func TestStart_RefusesUnknownName(t *testing.T) {
	if _, err := Start(t.Context(), "nope", fakeRecords{}, fakeRecords{}, &fakeReviews{}, author, slog.Default(), time.Millisecond, time.Millisecond); err == nil {
		t.Error("want an error for an unknown seed")
	}
}

// startOnce runs Start over rec for author and window, and returns the questions it wrote, with what it logged.
func startOnce(t *testing.T, rec both, author string, window time.Duration) (*fakeReviews, string) {
	t.Helper()
	rv := &fakeReviews{methodologies: map[string]bool{}}
	var out bytes.Buffer
	finished, err := Start(t.Context(), "dpyd", rec, rec, rv, author, slog.New(slog.NewTextHandler(&out, nil)), time.Millisecond, window)
	if err != nil {
		t.Fatal(err)
	}
	<-finished
	return rv, out.String()
}

func TestStart_TrustsTheAuthorsTopicAndItsMembers(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := signing.EncodePublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := signing.KeyID(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	stmt := func(id, by, text string) *v1.PropSigned {
		return &v1.PropSigned{Id: id, AuthorId: by, Content: &v1.Prop{Type: v1.Prop_Statement, Description: text}}
	}
	tests := []struct {
		name     string
		edit     func(*fakeRecords)
		author   string
		want     []string
		wantTop  string
		wantWarn int
	}{
		{
			name: "success - a stranger's statement makes no question",
			edit: func(r *fakeRecords) { r.props = append(r.props, stmt("p5", "user-other", "C holds.")) },
			want: []string{"A is 0.75.", "B holds."}, author: author, wantTop: "topic-dpyd",
		},
		{
			name: "success - a member's statement makes a question",
			edit: func(r *fakeRecords) {
				r.props = append(r.props, stmt("p5", "user-member", "C holds."))
				r.members["user-member"] = true
			},
			want: []string{"A is 0.75.", "B holds.", "C holds."}, author: author, wantTop: "topic-dpyd",
		},
		{
			name: "success - only members' statements make questions when the author has none",
			edit: func(r *fakeRecords) {
				r.props = []*v1.PropSigned{stmt("p5", "user-member", "C holds."), stmt("p6", "user-other", "D holds.")}
				r.members["user-member"] = true
			},
			want: []string{"C holds."}, author: author, wantTop: "topic-dpyd",
		},
		{
			name: "success - a same-named topic by another user is never picked, even listed first",
			edit: func(r *fakeRecords) {
				r.topics = append([]*v1.TopicSigned{topic("topic-aaa", "kid-other")}, r.topics...)
			},
			want: []string{"A is 0.75.", "B holds."}, author: author, wantTop: "topic-dpyd",
		},
		{
			name: "success - of two topics by the author, the earlier is picked",
			edit: func(r *fakeRecords) { r.topics = append([]*v1.TopicSigned{topic("topic-0001", "kid-op")}, r.topics...) },
			want: []string{"A is 0.75.", "B holds."}, author: author, wantTop: "topic-0001",
		},
		{
			name: "success - a topic signed with an enrolled key counts",
			edit: func(r *fakeRecords) {
				r.topics = []*v1.TopicSigned{topic("topic-enrolled", enrolled)}
				r.keys = map[string][]*v1.KeySigned{author: {{Id: "key-1", Content: &v1.Key{PublicKey: enc}}}}
			},
			want: []string{"A is 0.75.", "B holds."}, author: author, wantTop: "topic-enrolled",
		},
		{
			name: "success - an unknown author seeds nothing",
			want: nil, author: "user-unknown", wantWarn: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := records()
			if tt.edit != nil {
				tt.edit(&rec)
			}
			rv, logged := startOnce(t, rec, tt.author, 20*time.Millisecond)
			if n := strings.Count(logged, "event=review_seed_author_unknown"); n != tt.wantWarn || strings.Contains(logged, "review_seed_retry") {
				t.Errorf("unknown-author warnings = %d, want %d and no retry; log = %q", n, tt.wantWarn, logged)
			}
			if tt.wantWarn > 0 && !slices.ContainsFunc(strings.Split(logged, "\n"), func(l string) bool {
				return strings.Contains(l, "level=WARN") && strings.Contains(l, "event=review_seed_author_unknown")
			}) {
				t.Errorf("log = %q, want one line at level WARN for the unknown author", logged)
			}
			var got []string
			for _, q := range rv.questions {
				got = append(got, q.GetText())
				if q.GetTopicId() != tt.wantTop {
					t.Errorf("topic = %q, want %q", q.GetTopicId(), tt.wantTop)
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("questions = %q, want %q", got, tt.want)
			}
			if len(rv.methodologies) != 1 {
				t.Errorf("methodologies = %d, want 1", len(rv.methodologies))
			}
		})
	}
}

func TestStart_UnsetAuthorSeedsNothingAndWarns(t *testing.T) {
	rec := &lateRecords{fakeRecords: records(), after: 1}
	rv, logged := startOnce(t, rec, "", 20*time.Millisecond)
	if len(rv.methodologies) != 1 || len(rv.questions) != 0 {
		t.Errorf("%d methodologies, %d questions; want 1 and 0", len(rv.methodologies), len(rv.questions))
	}
	if rec.calls != 0 {
		t.Errorf("ListTopics called %d times, want none", rec.calls)
	}
	if !strings.Contains(logged, "event=review_seed_no_author") || !strings.Contains(logged, "level=WARN") {
		t.Errorf("log = %q, want the no-author warning", logged)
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

// lateUser knows the author only from its after-th GetUser call.
type lateUser struct {
	fakeRecords
	after, calls int
}

func (l *lateUser) GetUser(ctx context.Context, id string) (*v1.UserSigned, error) {
	l.calls++
	if l.calls < l.after {
		return nil, store.Errf(store.NotFound, "GetUser", nil)
	}
	return l.fakeRecords.GetUser(ctx, id)
}

func TestStart_AuthorSigningUpLaterIsSeededAfterOneWarning(t *testing.T) {
	rec := &lateUser{fakeRecords: records(), after: 3}
	rv, logged := startOnce(t, rec, author, 10*time.Second)
	if n := strings.Count(logged, "event=review_seed_author_unknown"); n != 1 {
		t.Errorf("unknown-author warnings = %d, want 1; log = %q", n, logged)
	}
	if len(rv.questions) != 2 {
		t.Errorf("questions = %d, want 2", len(rv.questions))
	}
}

func TestStart_MembershipReadFailureWritesNothingAndRetries(t *testing.T) {
	rec := records()
	rec.memberErr = store.Errf(store.Unavailable, "GetMember", nil)
	rv, logged := startOnce(t, rec, author, 20*time.Millisecond)
	if len(rv.questions) != 0 {
		t.Errorf("questions = %d, want none while membership cannot be read", len(rv.questions))
	}
	if !strings.Contains(logged, "event=review_seed_retry") {
		t.Errorf("log = %q, want the failed pass logged for retry", logged)
	}
}

func TestStart_ReadsEachAuthorsMembershipOncePerPass(t *testing.T) {
	rec := records()
	calls := 0
	rec.memberCalls = &calls
	rv, _ := startOnce(t, rec, author, time.Second)
	if len(rv.questions) != 2 {
		t.Fatalf("questions = %d, want 2", len(rv.questions))
	}
	if calls != 1 {
		t.Errorf("GetMember calls = %d for two statements by one author in one pass, want 1", calls)
	}
}
