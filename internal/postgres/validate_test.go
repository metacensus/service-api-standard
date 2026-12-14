package postgres

import (
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
)

func TestValidateProp_Prop(t *testing.T) {
	prop := func(topicID string) *v1.PropSigned {
		return &v1.PropSigned{AuthorId: "me", Content: &v1.Prop{TopicId: topicID}}
	}
	tests := []struct {
		name string
		prop *v1.PropSigned
		want error
	}{
		{"success - names a topic", prop("t"), nil},
		{"error - empty topic id", prop(""), store.InvalidContent},
		{"error - someone else's authorship", &v1.PropSigned{AuthorId: "other", Content: &v1.Prop{TopicId: "t"}}, store.InvalidContent},
		{"error - no author", &v1.PropSigned{Content: &v1.Prop{TopicId: "t"}}, store.InvalidContent},
		{"error - no content", &v1.PropSigned{}, store.InvalidContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validateProp("me", tt.prop); got != tt.want {
				t.Errorf("validateProp = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidateVote_Vote(t *testing.T) {
	vote := func(topic, prop, user string) *v1.VoteSigned {
		return &v1.VoteSigned{Content: &v1.Vote{TopicId: topic, PropId: prop, UserId: user}}
	}
	tests := []struct {
		name string
		vote *v1.VoteSigned
		want error
	}{
		{"success - caller's own vote", vote("t", "p", "me"), nil},
		{"error - empty topic id", vote("", "p", "me"), store.InvalidContent},
		{"error - empty prop id", vote("t", "", "me"), store.InvalidContent},
		{"error - empty user id", vote("t", "p", ""), store.InvalidContent},
		{"error - someone else's vote", vote("t", "p", "other"), store.InvalidContent},
		{"error - no content", &v1.VoteSigned{}, store.InvalidContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validateVote("me", tt.vote); got != tt.want {
				t.Errorf("validateVote = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidatePublication_Publication(t *testing.T) {
	doi := &v1.Identifier{Scheme: v1.Identifier_Doi, Value: "10.1000/x"}
	tests := []struct {
		name string
		pub  *v1.Publication
		want error
	}{
		{"success - one identifier", &v1.Publication{Identifiers: []*v1.Identifier{doi}}, nil},
		{"error - no identifier", &v1.Publication{}, store.InvalidContent},
		{"error - identifier without a scheme", &v1.Publication{Identifiers: []*v1.Identifier{doi, {Value: "x"}}}, store.InvalidContent},
		{"error - identifier without a value", &v1.Publication{Identifiers: []*v1.Identifier{doi, {Scheme: v1.Identifier_Arxiv}}}, store.InvalidContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validatePublication(tt.pub); got != tt.want {
				t.Errorf("validatePublication = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSubjectPaper_Prop(t *testing.T) {
	subject := &v1.PropSubject{PaperId: "p1"}
	tests := []struct {
		name    string
		prop    *v1.Prop
		want    string
		wantErr error
	}{
		{"success - screen names a paper", &v1.Prop{Type: v1.Prop_PaperScreen, Subject: subject}, "p1", nil},
		{"success - eligible names a paper", &v1.Prop{Type: v1.Prop_PaperEligible, Subject: subject}, "p1", nil},
		{"success - extraction complete names a paper", &v1.Prop{Type: v1.Prop_PaperExtractionComplete, Subject: subject}, "p1", nil},
		{"success - include in meta-analysis names a paper", &v1.Prop{Type: v1.Prop_PaperIncludeMetaAnalysis, Subject: subject}, "p1", nil},
		{"success - statement names none", &v1.Prop{Type: v1.Prop_Statement}, "", nil},
		{"error - paper type with no subject", &v1.Prop{Type: v1.Prop_PaperScreen}, "", store.InvalidContent},
		{"error - paper type with an empty paper id", &v1.Prop{Type: v1.Prop_PaperScreen, Subject: &v1.PropSubject{}}, "", store.InvalidContent},
		{"error - other type with a subject", &v1.Prop{Type: v1.Prop_Statement, Subject: subject}, "", store.InvalidContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := subjectPaper(tt.prop)
			if got != tt.want || err != tt.wantErr {
				t.Errorf("subjectPaper = %q, %v, want %q, %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
