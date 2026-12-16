//go:build integration

package postgres_test

import (
	"sync"
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// races is how many times a test runs two writes against each other; without
// the question's row lock a race goes wrong nearly every time.
const races = 50

// reviewFixture is a question whose one criterion is required, with the
// records its writes are built from.
type reviewFixture struct {
	topicID, questionID, criterionID string
}

func newReviewFixture(t *testing.T, r *postgres.Reviews) reviewFixture {
	t.Helper()
	scale, gradeScale := store.NewID(store.MethodologyScaleID), store.NewID(store.MethodologyScaleID)
	f := reviewFixture{
		topicID:     store.NewID(store.TopicID),
		questionID:  store.NewID(store.QuestionID),
		criterionID: store.NewID(store.MethodologyCriterionID),
	}
	m := &v1.Methodology{
		Id:       store.NewID(store.MethodologyID),
		Recorded: timestamppb.Now(),
		Scales: []*v1.MethodologyScale{
			{ScaleId: scale, Options: []*v1.MethodologyOption{{Value: "high"}}},
			{ScaleId: gradeScale, Options: []*v1.MethodologyOption{{Value: "A"}}},
		},
		Groups: []*v1.MethodologyGroup{{
			GroupId: store.NewID(store.MethodologyGroupID),
			Scope:   v1.MethodologyGroup_Question,
			Criteria: []*v1.MethodologyCriterion{
				{CriterionId: f.criterionID, ScaleId: scale, Required: true, Reason: v1.MethodologyCriterion_Optional},
			},
		}},
		Grade: &v1.MethodologyCriterion{CriterionId: store.NewID(store.MethodologyCriterionID), ScaleId: gradeScale, Reason: v1.MethodologyCriterion_Optional},
	}
	if err := r.CreateMethodology(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	q := &v1.Question{Id: f.questionID, Recorded: timestamppb.Now(), TopicId: f.topicID, MethodologyId: m.GetId()}
	if err := r.CreateQuestion(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f reviewFixture) hold(userID string, held bool) *v1.Hold {
	return &v1.Hold{Recorded: timestamppb.Now(), TopicId: f.topicID, QuestionId: f.questionID, UserId: userID, Held: held}
}

func (f reviewFixture) answer(userID, value string) *v1.Answer {
	return &v1.Answer{Recorded: timestamppb.Now(), TopicId: f.topicID, QuestionId: f.questionID, CriterionId: f.criterionID, UserId: userID, Value: value}
}

func (f reviewFixture) submission(userID string) *v1.Grade {
	return &v1.Grade{Recorded: timestamppb.Now(), TopicId: f.topicID, QuestionId: f.questionID, UserId: userID, Grade: "A", Submitted: timestamppb.Now()}
}

// holdingWithAnswer is a fixture whose member holds the question with its
// required answer set.
func holdingWithAnswer(t *testing.T, r *postgres.Reviews) (reviewFixture, string) {
	t.Helper()
	f := newReviewFixture(t, r)
	userID := store.NewID(store.UserID)
	if err := r.SetHold(t.Context(), f.hold(userID, true)); err != nil {
		t.Fatal(err)
	}
	if err := r.SetAnswer(t.Context(), f.answer(userID, "high")); err != nil {
		t.Fatal(err)
	}
	return f, userID
}

// race runs a and b at once and returns their errors.
func race(a, b func() error) (errA, errB error) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); <-start; errA = a() }()
	go func() { defer wg.Done(); <-start; errB = b() }()
	close(start)
	wg.Wait()
	return errA, errB
}

// Blanking a required answer races a submission: whichever lands first, a
// submitted grade never sits beside a blank required answer.
func TestReviews_AnswerRacesSubmission(t *testing.T) {
	r := postgres.NewReviews(pgtest.Shared(t))
	for range races {
		f, userID := holdingWithAnswer(t, r)
		errAnswer, errGrade := race(
			func() error { return r.SetAnswer(t.Context(), f.answer(userID, "")) },
			func() error { return r.SetGrade(t.Context(), f.submission(userID)) },
		)
		if errAnswer != nil && store.KindOf(errAnswer) != store.Submitted {
			t.Fatalf("SetAnswer = %v, want nil or Submitted", errAnswer)
		}
		if errGrade != nil && store.KindOf(errGrade) != store.Incomplete {
			t.Fatalf("SetGrade = %v, want nil or Incomplete", errGrade)
		}
		if errAnswer != nil || errGrade != nil {
			continue
		}
		answers, err := r.ListAnswers(t.Context(), f.topicID, f.questionID, userID, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if answers[0].GetValue() == "" {
			t.Fatal("a submitted grade sits beside a blank required answer")
		}
	}
}

// Leaving races a submission: a member who submitted still holds the question.
func TestReviews_LeaveRacesSubmission(t *testing.T) {
	r := postgres.NewReviews(pgtest.Shared(t))
	for range races {
		f, userID := holdingWithAnswer(t, r)
		errHold, errGrade := race(
			func() error { return r.SetHold(t.Context(), f.hold(userID, false)) },
			func() error { return r.SetGrade(t.Context(), f.submission(userID)) },
		)
		if errHold != nil && store.KindOf(errHold) != store.Submitted {
			t.Fatalf("SetHold = %v, want nil or Submitted", errHold)
		}
		if errGrade != nil && store.KindOf(errGrade) != store.NotHolder {
			t.Fatalf("SetGrade = %v, want nil or NotHolder", errGrade)
		}
		if errHold != nil || errGrade != nil {
			continue
		}
		t.Fatal("both the leave and the submission succeeded")
	}
}

func TestReviews_GetQuestionWithoutID(t *testing.T) {
	r := postgres.NewReviews(pgtest.Shared(t))
	f := newReviewFixture(t, r)
	if _, err := r.GetQuestion(t.Context(), f.topicID, ""); store.KindOf(err) != store.NotFound {
		t.Errorf("GetQuestion = %v, want NotFound", err)
	}
}
