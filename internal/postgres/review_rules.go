package postgres

import (
	"slices"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
)

// validateMethodology refuses a methodology store.Reviews documents as
// InvalidContent: an id of the wrong kind, no grade criterion, no
// a scale, group or criterion id of the wrong kind or held
// twice, a scale with no option or several not applicable, a group with no
// criterion, a Paper group after a Question group, a group scope or criterion
// reason Unspecified, and a criterion or strength_scale_id naming a scale the
// methodology does not hold.
func validateMethodology(m *v1.Methodology) error {
	if _, err := store.ParseID(store.MethodologyID, m.GetId()); err != nil {
		return err
	}
	if m.GetGrade() == nil || !partsAreWellFormed(m) {
		return store.InvalidContent
	}
	known := func(scaleID string) bool {
		return slices.ContainsFunc(m.GetScales(), func(sc *v1.MethodologyScale) bool { return sc.GetScaleId() == scaleID })
	}
	if m.GetStrengthScaleId() != "" && !known(m.GetStrengthScaleId()) {
		return store.InvalidContent
	}
	criteria := []*v1.MethodologyCriterion{m.GetGrade()}
	var sawQuestion bool
	for _, g := range m.GetGroups() {
		switch g.GetScope() {
		case v1.MethodologyGroup_Paper:
			if sawQuestion {
				return store.InvalidContent
			}
		case v1.MethodologyGroup_Question:
			sawQuestion = true
		default:
			return store.InvalidContent
		}
		criteria = append(criteria, g.GetCriteria()...)
	}
	for _, c := range criteria {
		if c.GetReason() == v1.MethodologyCriterion_Unspecified || !known(c.GetScaleId()) {
			return store.InvalidContent
		}
	}
	return nil
}

// partsAreWellFormed reports whether m's scales, groups and criteria, the
// grade criterion included, carry ids of their kind, each once, and whether
// every scale holds an option, at most one not applicable, and every group a
// criterion.
func partsAreWellFormed(m *v1.Methodology) bool {
	seen := map[string]bool{}
	fresh := func(kind store.IDKind, id string) bool {
		_, err := store.ParseID(kind, id)
		ok := err == nil && !seen[id]
		seen[id] = true
		return ok
	}
	for _, sc := range m.GetScales() {
		na := 0
		for _, o := range sc.GetOptions() {
			if o.GetNotApplicable() {
				na++
			}
		}
		if !fresh(store.MethodologyScaleID, sc.GetScaleId()) || len(sc.GetOptions()) == 0 || na > 1 {
			return false
		}
	}
	for _, g := range m.GetGroups() {
		if !fresh(store.MethodologyGroupID, g.GetGroupId()) || len(g.GetCriteria()) == 0 {
			return false
		}
		for _, c := range g.GetCriteria() {
			if !fresh(store.MethodologyCriterionID, c.GetCriterionId()) {
				return false
			}
		}
	}
	return fresh(store.MethodologyCriterionID, m.GetGrade().GetCriterionId())
}

// criterionOf is the criterion of m with id, and the scope of the group it sits
// in; nil if m holds none.
func criterionOf(m *v1.Methodology, id string) (*v1.MethodologyCriterion, v1.MethodologyGroup_Scope) {
	for _, g := range m.GetGroups() {
		for _, c := range g.GetCriteria() {
			if c.GetCriterionId() == id {
				return c, g.GetScope()
			}
		}
	}
	return nil, v1.MethodologyGroup_Unspecified
}

// onScale reports whether value is an option of the scale of m named scaleID.
func onScale(m *v1.Methodology, scaleID, value string) bool {
	for _, sc := range m.GetScales() {
		if sc.GetScaleId() == scaleID {
			return slices.ContainsFunc(sc.GetOptions(), func(o *v1.MethodologyOption) bool { return o.GetValue() == value })
		}
	}
	return false
}

// validateAnswer refuses an answer to a question q under m that names a paper
// q does not rest on, a criterion m does not hold, a paper on a Question
// criterion or none on a Paper one, or a value off the criterion's scale, as
// InvalidContent; a reason where the criterion's is Omitted, as ReasonOmitted;
// and an ill-formed anchor, as InvalidContent.
func validateAnswer(m *v1.Methodology, q *v1.Question, a *v1.Answer) error {
	c, scope := criterionOf(m, a.GetCriterionId())
	switch {
	case c == nil,
		scope == v1.MethodologyGroup_Paper && !slices.Contains(q.GetPaperIds(), a.GetPaperId()),
		scope == v1.MethodologyGroup_Question && a.GetPaperId() != "",
		a.GetValue() != "" && !onScale(m, c.GetScaleId(), a.GetValue()):
		return store.InvalidContent
	}
	if a.GetReason() != "" && c.GetReason() == v1.MethodologyCriterion_Omitted {
		return store.ReasonOmitted
	}
	for _, anchor := range a.GetAnchors() {
		if !anchorIsWellFormed(anchor, a.GetUserId()) {
			return store.InvalidContent
		}
	}
	return nil
}

// anchorIsWellFormed reports whether a locates its passage one way, names a
// file exactly when it has quads, each of eight centipoints, and carries only
// well-formed Produced acts of userID.
func anchorIsWellFormed(a *v1.Anchor, userID string) bool {
	if a.GetPage() == 0 && len(a.GetQuads()) == 0 && a.GetExact() == "" ||
		a.GetPage() != 0 && len(a.GetQuads()) != 0 ||
		(len(a.GetQuads()) != 0) != (a.GetPublicationFileId() != "") ||
		len(a.GetActs()) == 0 {
		return false
	}
	for _, q := range a.GetQuads() {
		if len(q.GetCentipoints()) != 8 {
			return false
		}
	}
	for _, act := range a.GetActs() {
		if act.GetAct() != v1.Provenance_Produced || act.GetTime() == nil || !producerIsWellFormed(act.GetProducer(), userID) {
			return false
		}
	}
	return true
}

// producerIsWellFormed reports whether p is userID alone or with a model
// (provider and name set) or a tool.
func producerIsWellFormed(p *v1.Producer, userID string) bool {
	m := p.GetModel()
	return p.GetUserId() == userID && p.GetRunId() == "" && p.GetRole() == "" &&
		(m == nil || m.GetProvider() != "" && m.GetName() != "" && p.GetTool() == "")
}

// validateGrade refuses a grade off the grade criterion's scale as
// InvalidContent, and a reason where the grade criterion's is Omitted as
// ReasonOmitted.
func validateGrade(m *v1.Methodology, g *v1.Grade) error {
	if g.GetGrade() != "" && !onScale(m, m.GetGrade().GetScaleId(), g.GetGrade()) {
		return store.InvalidContent
	}
	if g.GetReason() != "" && m.GetGrade().GetReason() == v1.MethodologyCriterion_Omitted {
		return store.ReasonOmitted
	}
	return nil
}

// complete reports whether grade, with its user's answers, may be submitted. A
// required criterion's answer needs a value, so the reason Required asks for
// is checked only where there is one.
func complete(m *v1.Methodology, q *v1.Question, grade *v1.Grade, answers []*v1.Answer) bool {
	if grade.GetGrade() == "" || grade.GetReason() == "" && m.GetGrade().GetReason() == v1.MethodologyCriterion_Required {
		return false
	}
	answer := func(paperID, criterionID string) *v1.Answer {
		i := slices.IndexFunc(answers, func(a *v1.Answer) bool {
			return a.GetPaperId() == paperID && a.GetCriterionId() == criterionID
		})
		if i < 0 {
			return nil
		}
		return answers[i]
	}
	for _, g := range m.GetGroups() {
		papers := []string{""}
		if g.GetScope() == v1.MethodologyGroup_Paper {
			papers = q.GetPaperIds()
		}
		for _, c := range g.GetCriteria() {
			for _, paperID := range papers {
				a := answer(paperID, c.GetCriterionId())
				if c.GetRequired() && a.GetValue() == "" {
					return false
				}
				if a.GetValue() != "" && a.GetReason() == "" && c.GetReason() == v1.MethodologyCriterion_Required {
					return false
				}
			}
		}
	}
	return true
}
