package analysis

import (
	"errors"
	"fmt"
	"slices"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// checkSpec refuses content a spec cannot hold, as CreateAnalysisSpec's
// spec_invalid lists it: go/service's own, which it does not export, so a
// proposal is held to the same rules. A bump of library-api that changes
// spec_invalid changes this with it.
func checkSpec(spec *v1.AnalysisSpec) error {
	sel := spec.GetSelection()
	clauses := []struct {
		name   string
		filter *v1.AnalysisFilter
	}{{"outcome", sel.GetOutcome()}, {"exposure", sel.GetExposure()}, {"comparator", sel.GetComparator()}}
	var filters []*v1.AnalysisFilter
	for _, c := range clauses {
		if c.filter == nil {
			return fmt.Errorf("the selection has no %s", c.name)
		}
		filters = append(filters, c.filter)
	}
	filters = append(filters, sel.GetFilters()...)
	if sb := spec.GetSandbox(); sb != v1.AnalysisSandbox_Unspecified && !known(sb) {
		return errors.New("the sandbox is not one the contract names")
	}
	if !known(sel.GetMeasure()) {
		return errors.New("the selection has no measure")
	}
	counts := sel.GetCounts()
	if counts != nil && (counts.GetEvents() == "" || counts.GetTotal() == "") {
		return errors.New("the counts need an events field and a total field")
	}
	fields := map[string]*v1.AnalysisFilter{}
	for _, f := range filters {
		switch {
		case !known(f.GetOperator()):
			return fmt.Errorf("the filter on %q has no operator", f.GetField())
		case len(f.GetValues()) == 0:
			return fmt.Errorf("the filter on %q has no values", f.GetField())
		}
		if held, ok := fields[f.GetField()]; ok {
			// Under counts the exposure and the comparator may read one field.
			if counts == nil || held != sel.GetExposure() || f != sel.GetComparator() {
				return fmt.Errorf("%q is in two clauses or filters", f.GetField())
			}
			if v := shared(held.GetValues(), f.GetValues()); v != "" {
				return fmt.Errorf("%q is in both the exposure and the comparator of %q", v, f.GetField())
			}
		}
		fields[f.GetField()] = f
	}
	for _, v := range spec.GetComparability().GetVariants() {
		if len(v.GetRaw()) == 0 {
			return fmt.Errorf("the variant %q has no spellings", v.GetName())
		}
	}
	papers := map[string]bool{}
	for _, s := range spec.GetComparability().GetStudies() {
		if papers[s.GetPaperId()] {
			return fmt.Errorf("two studies of %s", s.GetPaperId())
		}
		papers[s.GetPaperId()] = true
		exposed, comparator := s.GetExposedRowId(), s.GetComparatorRowId()
		switch {
		case counts == nil && (exposed != "" || comparator != ""):
			return fmt.Errorf("the study of %s names an arm, and the selection has no counts", s.GetPaperId())
		case counts != nil && s.GetRowId() != "":
			return fmt.Errorf("the study of %s names a row, and the selection has counts", s.GetPaperId())
		case counts != nil && (exposed == "" || comparator == ""):
			return fmt.Errorf("the study of %s does not name both arms", s.GetPaperId())
		case counts != nil && exposed == comparator:
			return fmt.Errorf("the study of %s names one row as both arms", s.GetPaperId())
		}
	}
	steps := map[string]bool{}
	for _, s := range spec.GetPlan() {
		switch {
		case s.GetCall() == "":
			return fmt.Errorf("the step %q has no call", s.GetStep())
		case steps[s.GetStep()]:
			return fmt.Errorf("two steps of key %q", s.GetStep())
		}
		steps[s.GetStep()] = true
	}
	return nil
}

// shared is a value both lists hold, or "" when none.
func shared(a, b []string) string {
	for _, v := range a {
		if slices.Contains(b, v) {
			return v
		}
	}
	return ""
}

// known reports whether e is a value of its enum other than Unspecified.
func known(e protoreflect.Enum) bool {
	n := e.Number()
	return n != 0 && e.Descriptor().Values().ByNumber(n) != nil
}
