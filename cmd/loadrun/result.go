package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// row is one entity row as the result holds it, kept for the review set.
type row struct {
	entity entityDef
	key    string
	values map[string]any
}

// readResult reads one paper's entity tables and its formal sidecar into
// its Result.
func readResult(pdir, paper, paperID string, l *loaded, trace map[string]any) (*v1.ResultCreateRequest, []*row, error) {
	res := &v1.ResultCreateRequest{PaperId: paperID, SchemaVersion: l.file.Version}
	evidence := map[string]*v1.ResultEvidence{}
	atoms := mapOf(trace["atoms"])
	for ref, raw := range atoms {
		a := mapOf(raw)
		if ap := str(a["paper"]); ap != "" && ap != paper {
			continue
		}
		if ev := evidenceOf(ref, a); ev != nil {
			evidence[ref] = ev
		}
	}
	// A field a scope constant fills cites the constant's atom.
	constants := mapOf(trace["scope_constants"])
	scoped := mapOf(trace["scope_constant_bindings"])

	var rows []*row
	for _, e := range l.file.Entities {
		lines, err := readJSONL(filepath.Join(pdir, e.table()+".jsonl"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		for _, values := range lines {
			r := &row{entity: e, key: str(values[e.idColumn()]), values: values}
			out := &v1.ResultRow{Entity: e.Name, Key: r.key}
			if e.Parent != "" {
				out.ParentKey = str(values[e.Parent+"_id"])
			}
			src := mapOf(values["src"])
			for _, f := range e.Fields {
				raw, ok := values[f.Name]
				if !ok {
					continue
				}
				source := mapOf(src[f.Name])
				cell := &v1.ResultCell{Field: f.Name}
				items, printed := []any{raw}, []any{source["printed"]}
				if f.Type == "list" {
					items, _ = raw.([]any)
					printed, _ = source["printed"].([]any)
				}
				for i, item := range items {
					var pt any
					if i < len(printed) {
						pt = printed[i]
					}
					if pt == nil && f.PrintedField != "" && f.Type != "list" {
						pt = values[f.PrintedField]
					}
					if item == nil || item == "" {
						continue // no value; the server refuses an empty one
					}
					cell.Values = append(cell.Values, valueOf(item, l.vocabularyOf(f), str(pt)))
				}
				key := ""
				switch {
				case source != nil && !f.derived():
					var ev *v1.ResultEvidence
					key, ev = citationOf(source)
					if ev != nil && evidence[key] == nil {
						evidence[key] = ev
					}
				case source == nil:
					if c := str(mapOf(scoped[r.key])[f.Name]); c != "" {
						key = str(mapOf(constants[c])["atom"])
					}
				}
				if key != "" && evidence[key] != nil {
					cell.EvidenceKeys = []string{key}
				}
				out.Cells = append(out.Cells, cell)
			}
			rows = append(rows, r)
			res.Rows = append(res.Rows, out)
		}
	}
	for _, key := range sortedKeys(evidence) {
		res.Evidence = append(res.Evidence, evidence[key])
	}
	return res, rows, nil
}

// citationOf is the evidence key a row's source names, and the evidence
// itself when the source carries it inline rather than naming an atom.
func citationOf(source map[string]any) (string, *v1.ResultEvidence) {
	kind := str(source["kind"])
	if kind == "atom" {
		return str(source["atom_id"]), nil
	}
	if kind != "quote" && kind != "table" && kind != "figure" {
		return "", nil
	}
	content := str(source["text"])
	if kind != "quote" {
		content = text(source[kind])
	}
	// The engine's own key for an inline source: stable_id("observation", (kind, content, at)).
	key := stableID("observation", []any{kind, content, source["at"]})
	return key, evidenceOf(key, source)
}

func evidenceOf(key string, a map[string]any) *v1.ResultEvidence {
	ev := &v1.ResultEvidence{Key: key, At: str(a["at"]), Text: str(a["text"])}
	switch str(a["kind"]) {
	case "quote":
		ev.Kind = v1.ResultEvidence_Quote
	case "table":
		ev.Kind, ev.Ref = v1.ResultEvidence_Table, text(a["table"])
	case "figure":
		ev.Kind, ev.Ref = v1.ResultEvidence_Figure, text(a["figure"])
	default:
		return nil
	}
	return ev
}

// valueOf is one value as the contract holds it; vocabulary is the field's,
// printed the label as the paper printed it.
func valueOf(raw any, vocabulary, printed string) *v1.Value {
	switch v := raw.(type) {
	case map[string]any:
		if reason, ok := v["missing"]; ok && len(v) == 1 {
			return &v1.Value{Kind: v1.Value_Missing, Missing: str(reason)}
		}
		if req, ok := v["request"].(map[string]any); ok {
			return &v1.Value{Kind: v1.Value_Term, Term: &v1.ValueTerm{Vocabulary: vocabulary, Printed: str(req["printed_text"])}}
		}
		if _, ok := v["as_printed"]; ok {
			q := &v1.ValueQuantity{AsPrinted: str(v["as_printed"]), Scale: str(v["scale"]), Value: decimal(v["value"])}
			if b, ok := v["lower"].(map[string]any); ok {
				q.Lower = &v1.ValueBound{AsPrinted: str(b["as_printed"]), Value: decimal(b["value"])}
			}
			if b, ok := v["upper"].(map[string]any); ok {
				q.Upper = &v1.ValueBound{AsPrinted: str(b["as_printed"]), Value: decimal(b["value"])}
			}
			return &v1.Value{Kind: v1.Value_Quantity, Quantity: q}
		}
	case string:
		if vocabulary != "" {
			return &v1.Value{Kind: v1.Value_Term, Term: &v1.ValueTerm{Vocabulary: vocabulary, Id: v, Printed: printed}}
		}
		return &v1.Value{Kind: v1.Value_Text, Text: v}
	case json.Number:
		return &v1.Value{Kind: v1.Value_Number, Number: v.String()}
	case bool:
		return &v1.Value{Kind: v1.Value_Flag, Flag: v}
	}
	// A shape the contract has no kind for is kept as its JSON text.
	return &v1.Value{Kind: v1.Value_Text, Text: text(raw)}
}

// decimal is a number as its decimal lexeme; the IR's wire form
// {"$decimal": "33.3"} included.
func decimal(raw any) string {
	switch v := raw.(type) {
	case json.Number:
		return v.String()
	case map[string]any:
		return str(v["$decimal"])
	case string:
		return v
	}
	return ""
}
