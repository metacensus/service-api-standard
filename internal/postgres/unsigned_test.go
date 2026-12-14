package postgres

import (
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"google.golang.org/protobuf/proto"
)

func TestDedupe(t *testing.T) {
	doi := &v1.Identifier{Scheme: v1.Identifier_Doi, Value: "10.1000/x"}
	pmid := &v1.Identifier{Scheme: v1.Identifier_Pmid, Value: "10.1000/x"}
	got := dedupe([]*v1.Identifier{doi, pmid, {Scheme: v1.Identifier_Doi, Value: "10.1000/x"}})
	if want := []*v1.Identifier{doi, pmid}; len(got) != len(want) || !proto.Equal(got[0], want[0]) || !proto.Equal(got[1], want[1]) {
		t.Errorf("dedupe = %v, want %v", got, want)
	}
}
