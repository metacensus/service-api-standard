package postgres

import (
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"google.golang.org/protobuf/proto"
)

func TestHeldIdentifiers_Publication(t *testing.T) {
	doi := &v1.Identifier{Scheme: v1.Identifier_Doi, Value: "10.1000/x"}
	arxiv := &v1.Identifier{Scheme: v1.Identifier_Arxiv, Value: "2101.00001"}
	tests := []struct {
		name string
		pub  *v1.Publication
		want []*v1.Identifier
	}{
		{"fields only", &v1.Publication{Doi: "10.1000/x", Pmid: "1"},
			[]*v1.Identifier{doi, {Scheme: v1.Identifier_Pmid, Value: "1"}}},
		{"identifiers only", &v1.Publication{Identifiers: []*v1.Identifier{arxiv}}, []*v1.Identifier{arxiv}},
		{"a field repeating an identifier is held once", &v1.Publication{Doi: "10.1000/x", Identifiers: []*v1.Identifier{doi, arxiv}},
			[]*v1.Identifier{doi, arxiv}},
		{"nothing", &v1.Publication{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := heldIdentifiers(tt.pub)
			if len(got) != len(tt.want) {
				t.Fatalf("heldIdentifiers = %v, want %v", got, tt.want)
			}
			for i := range got {
				if !proto.Equal(got[i], tt.want[i]) {
					t.Errorf("heldIdentifiers[%d] = %v, want %v", i, got[i], tt.want[i])
				}
			}
		})
	}
}
