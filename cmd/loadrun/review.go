package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// reviewItems gathers a run's review items: each premise once in the run,
// with every cell it supports, in its paper's set or, for one that spans
// papers, in the run-wide set.
type reviewItems struct {
	libraryVersion string
	terms          map[string]*v1.VocabularyCreateRequest // store field -> vocabulary
	byKey          map[string]*pending
	logged         map[string][]*v1.ReviewItem // paper ("" for the run) -> items
	warnings       []string
}

type pending struct {
	item   *v1.ReviewItem
	paper  string // "" for an item of the run-wide set
	covers map[[2]string]bool
}

// paperLocal kinds name a premise within one paper; any other spans papers.
var paperLocal = map[string]bool{"atom": true, "reading": true, "value": true, "conflict": true}

func newReviewItems(m manifest, terms map[string]*v1.VocabularyCreateRequest) *reviewItems {
	r := &reviewItems{terms: terms, byKey: map[string]*pending{}, logged: map[string][]*v1.ReviewItem{}}
	if m.Inputs.FormalRules != nil {
		r.libraryVersion = m.Inputs.FormalRules.Version
	}
	return r
}

// addPaper adds the items of one paper's formal sidecar: the review items of
// every viable route of its claims, and of its conflicts. selected holds the
// keys the paper's certificate chose.
func (r *reviewItems) addPaper(paper string, trace map[string]any, rows []*row, selected map[string]bool) {
	keys := r.engineKeys(trace, rows)
	weights := mapOf(trace["review_item_weights"])
	mandatory := map[string]bool{}
	for _, id := range strs(trace["mandatory_items"]) {
		mandatory[id] = true
	}
	readings, atoms := mapOf(trace["readings"]), mapOf(trace["atoms"])

	get := func(legacy string) *pending {
		key, ok := keys[legacy]
		if !ok {
			kind, _, _ := strings.Cut(legacy, ":")
			key = []any{kind, legacy}
			r.warnings = append(r.warnings, fmt.Sprintf("%s: review item %s has no engine id this loader can rebuild; keyed by its legacy id", paper, legacy))
		}
		kind := str(key[0])
		owner := ""
		if paperLocal[kind] {
			owner = paper
		}
		id := canonical(key)
		if p, ok := r.byKey[id]; ok && p.paper != owner {
			// One paper-local id in two papers: the run-wide key names the paper.
			id = canonical(map[string]any{"paper": paper, "item": key})
		}
		p, ok := r.byKey[id]
		if !ok {
			p = &pending{paper: owner, covers: map[[2]string]bool{}, item: &v1.ReviewItem{Key: id, Kind: kind}}
			p.item.EvidenceKeys, p.item.Summary = r.describe(key, readings, atoms)
			if owner == "" {
				p.item.EvidenceKeys = nil
			}
			r.byKey[id] = p
		}
		if s, ok := weights[legacy].(json.Number); ok {
			if n, err := s.Int64(); err == nil && n >= 0 && n <= math.MaxUint32 {
				p.item.Seconds = uint32(n)
			}
		}
		p.item.Mandatory = p.item.Mandatory || mandatory[legacy]
		p.item.Selected = p.item.Selected || selected[canonical(key)]
		return p
	}

	routes := mapOf(trace["routes"])
	for _, rowKey := range sortedKeys(routes) {
		fields := mapOf(routes[rowKey])
		for _, field := range sortedKeys(fields) {
			choices, _ := fields[field].([]any)
			for _, c := range choices {
				route := mapOf(c)
				if viable, ok := route["viable"].(bool); ok && !viable {
					continue
				}
				for _, legacy := range strs(route["review_item_ids"]) {
					get(legacy).covers[[2]string{rowKey, field}] = true
				}
			}
		}
	}
	conflicts, _ := trace["conflicts"].([]any)
	for _, c := range conflicts {
		conflict := mapOf(c)
		claim := strs(conflict["claim_id"])
		ids := strs(conflict["review_item_ids"])
		if m := str(conflict["mandatory_review_item_id"]); m != "" {
			ids = append(ids, m)
		}
		for _, legacy := range ids {
			p := get(legacy)
			if p.item.Kind == "conflict" {
				p.item.Tier = str(conflict["tier"])
			}
			if len(claim) == 2 {
				p.covers[[2]string{claim[0], claim[1]}] = true
			}
		}
	}
}

// addLogged adds an item of logs/review.jsonl to paper's set, or to the
// run-wide set for "".
func (r *reviewItems) addLogged(paper string, item *v1.ReviewItem) {
	r.logged[paper] = append(r.logged[paper], item)
}

// engineKeys maps each legacy review-item id of a paper's sidecar to the
// engine's id: the sidecar's own map where it has one, else rebuilt as the
// engine builds it.
func (r *reviewItems) engineKeys(trace map[string]any, rows []*row) map[string][]any {
	keys := map[string][]any{}
	for ref := range mapOf(trace["atoms"]) {
		keys["atom:"+ref] = []any{"atom", ref}
	}
	for ref := range mapOf(trace["readings"]) {
		keys["reading:"+ref] = []any{"reading", ref}
	}
	for _, rw := range rows {
		for _, f := range rw.entity.Fields {
			raw, ok := rw.values[f.Name]
			if !ok {
				continue
			}
			n := 1
			if list, ok := raw.([]any); f.Type == "list" && ok {
				n = len(list)
			}
			for offset := range n {
				keys[stableID("value", rw.key, f.Name, offset)] = []any{"value", rw.key, f.Name, offset}
			}
		}
	}
	for _, fields := range mapOf(trace["routes"]) {
		for _, choices := range mapOf(fields) {
			list, _ := choices.([]any)
			for _, c := range list {
				route := mapOf(c)
				id, version := str(route["rule_id"]), str(route["rule_version"])
				if id != "" && r.libraryVersion != "" {
					keys[stableID("rule", r.libraryVersion, id, version)] = []any{"rule", r.libraryVersion, id, version}
				}
				for _, legacy := range strs(route["review_item_ids"]) {
					if rest, ok := strings.CutPrefix(legacy, "vocab_entry:"); ok {
						field, entry, _ := strings.Cut(rest, ":")
						if at := strings.LastIndex(entry, "@"); at >= 0 {
							keys[legacy] = []any{"vocabEntry", field, entry[:at], entry[at+1:]}
						}
					}
				}
			}
		}
	}
	conflicts, _ := trace["conflicts"].([]any)
	for _, c := range conflicts {
		conflict := mapOf(c)
		if m := str(conflict["mandatory_review_item_id"]); m != "" {
			keys[m] = []any{"conflict", conflict["kind"], conflict["route_ids"]}
		}
	}
	for legacy, key := range mapOf(trace["review_item_keys"]) {
		if k, ok := key.([]any); ok && len(k) > 0 {
			keys[legacy] = k
		}
	}
	return keys
}

// describe is an item's evidence keys and its summary for a person.
func (r *reviewItems) describe(key []any, readings, atoms map[string]any) ([]string, string) {
	parts := key[1:]
	at := func(i int) string {
		if i < len(parts) {
			return text(parts[i])
		}
		return ""
	}
	switch str(key[0]) {
	case "atom":
		ref := at(0)
		a := mapOf(atoms[ref])
		quoted := compact(str(a["text"]))
		if kind := str(a["kind"]); kind != "quote" {
			where := strings.Join(nonEmpty(kind+" "+text(a[kind]), str(a["at"])), ", ")
			return []string{ref}, where + ": " + quoted
		}
		return []string{ref}, "the passage " + quoted
	case "reading":
		ref := at(0)
		reading := mapOf(readings[ref])
		var keys []string
		for _, a := range strs(reading["atoms"]) {
			if _, ok := atoms[a]; ok {
				keys = append(keys, a)
			}
		}
		return keys, ref + " = " + pyJSON(reading["value"])
	case "rule":
		return nil, fmt.Sprintf("rule %s %s of %s", at(1), at(2), at(0))
	case "vocabEntry":
		field, id, version := at(0), at(1), at(2)
		printed := id
		if v := r.terms[field]; v != nil {
			for _, e := range v.GetEntries() {
				if e.GetId() == id {
					printed = firstOf(firstOfList(e.GetAliases()), e.GetLabel())
				}
			}
		}
		return nil, fmt.Sprintf("%s is %s %s at %s", compact(printed), field, id, version)
	case "value":
		return nil, at(1) + " as extracted"
	case "conflict":
		return nil, at(0) + " conflict"
	}
	return nil, compact(key)
}

// itemsOf is paper's set, or the run-wide set for "": its formal items
// ordered by key, as the engine orders its selection, then its logged ones.
func (r *reviewItems) itemsOf(paper string) []*v1.ReviewItem {
	out := []*v1.ReviewItem{}
	for _, id := range sortedKeys(r.byKey) {
		p := r.byKey[id]
		if p.paper != paper {
			continue
		}
		claims := make([][2]string, 0, len(p.covers))
		for c := range p.covers {
			claims = append(claims, c)
		}
		slices.SortFunc(claims, func(a, b [2]string) int {
			return strings.Compare(a[0]+"\x00"+a[1], b[0]+"\x00"+b[1])
		})
		p.item.Covers = nil
		for _, c := range claims {
			p.item.Covers = append(p.item.Covers, &v1.ReviewItem_Claim{RowKey: c[0], Field: c[1]})
		}
		out = append(out, p.item)
	}
	return append(out, r.logged[paper]...)
}

// certificateSelection is the set of item keys a paper's certificate chose
// for the smallest set of judgments, as canonical JSON; empty where the run
// holds no certificate for the paper.
func certificateSelection(dir, pdir, paper string, trace map[string]any) (map[string]bool, error) {
	selected := map[string]bool{}
	add := func(selection any) {
		items, _ := mapOf(selection)["selected_items"].([]any)
		for _, item := range items {
			selected[canonical(item)] = true
		}
	}
	add(trace["selection"])
	for _, path := range []string{filepath.Join(pdir, "cert.json"), filepath.Join(dir, "extractions", paper, "cert.json")} {
		var cert map[string]any
		err := readJSON(path, &cert)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		add(cert["selection"])
	}
	return selected, nil
}

// loggedItem is a line of logs/review.jsonl and the paper it names.
type loggedItem struct {
	paper string
	item  *v1.ReviewItem
}

// readReviewLog reads logs/review.jsonl, each line an item for a person, in
// the order the run wrote them.
func readReviewLog(path string) ([]loggedItem, error) {
	lines, err := readJSONL(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []loggedItem
	seen := map[string]bool{}
	for _, rec := range lines {
		delete(rec, "ts")
		delete(rec, "resume")
		key := canonical(rec)
		if seen[key] {
			continue
		}
		seen[key] = true
		item := &v1.ReviewItem{Key: key, Kind: str(rec["kind"]), Summary: truncate(canonical(maps(rec, "kind")), 1000)}
		out = append(out, loggedItem{paper: str(rec["paper"]), item: item})
	}
	return out, nil
}

// pyJSON is v as the engine's Python prints it: ", " and ": " between parts.
func pyJSON(v any) string {
	switch x := v.(type) {
	case map[string]any:
		parts := make([]string, 0, len(x))
		for _, k := range sortedKeys(x) {
			parts = append(parts, compact(k)+": "+pyJSON(x[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			parts = append(parts, pyJSON(item))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return compact(v)
}

func firstOfList(s []string) string {
	if len(s) > 0 {
		return s[0]
	}
	return ""
}
