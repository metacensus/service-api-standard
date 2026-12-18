//go:build integration

package postgres_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
)

func TestAnalyses_ListRunningAnalyses(t *testing.T) {
	ctx := t.Context()
	as := postgres.NewAnalyses(pgtest.Fresh(t))
	cutoff := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	// analysis stores a Running Analysis of a new topic's spec, recorded at.
	analysis := func(at time.Time) *v1.Analysis {
		topicID, specID := store.NewID(store.TopicID), store.NewID(store.AnalysisSpecID)
		if err := as.CreateAnalysisSpec(ctx, &v1.AnalysisSpec{Id: specID, TopicId: topicID, Revision: 1}); err != nil {
			t.Fatal(err)
		}
		if err := as.SetAnalysisConfirmation(ctx, &v1.AnalysisConfirmation{TopicId: topicID, AnalysisSpecId: specID, Revision: 1}); err != nil {
			t.Fatal(err)
		}
		record := &v1.Analysis{Id: store.NewID(store.AnalysisID), Recorded: timestamppb.New(at), Started: timestamppb.New(at), TopicId: topicID, AnalysisSpecId: specID,
			SpecRevision: 1, Status: v1.Analysis_Running}
		if err := as.CreateAnalysis(ctx, record, "runner"); err != nil {
			t.Fatal(err)
		}
		return record
	}
	// Three topics' Analyses recorded before the cutoff, in id order.
	old := []*v1.Analysis{analysis(cutoff.Add(-time.Hour)), analysis(cutoff.Add(-time.Microsecond)), analysis(cutoff.Add(-time.Minute))}
	slices.SortFunc(old, func(a, b *v1.Analysis) int { return strings.Compare(a.GetId(), b.GetId()) })
	analysis(cutoff)
	finished := analysis(cutoff.Add(-time.Hour))
	finished.Status = v1.Analysis_Failed
	if err := as.UpdateAnalysis(ctx, "runner", finished); err != nil {
		t.Fatal(err)
	}
	got, err := as.GetAnalysis(ctx, finished.GetTopicId(), finished.GetId())
	if err != nil || !got.GetStarted().AsTime().Equal(cutoff.Add(-time.Hour)) || got.GetStatus() != v1.Analysis_Failed {
		t.Errorf("GetAnalysis = %v, %v, want the Failed analysis with its started kept", got, err)
	}
	cases := []struct {
		name    string
		afterID string
		limit   int
		want    []*v1.Analysis
	}{
		{"success - every topic's, not one at the cutoff or finished", "", 10, old},
		{"success - a page", "", 2, old[:2]},
		{"success - the page after", old[1].GetId(), 2, old[2:]},
		{"success - past the last", old[2].GetId(), 2, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := as.ListRunningAnalyses(ctx, cutoff, tc.afterID, tc.limit)
			if err != nil || !slices.EqualFunc(got, tc.want, func(a, b *v1.Analysis) bool { return proto.Equal(a, b) }) {
				t.Errorf("ListRunningAnalyses = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}
