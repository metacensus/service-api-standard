package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	apiserver "github.com/metacensus/library-api/go/server"
	"github.com/metacensus/service-api-standard/internal/server"
	"go.yaml.in/yaml/v3"
	"golang.org/x/text/unicode/norm"
	"google.golang.org/protobuf/proto"
)

// engineName is the engine whose run folders this reads.
const engineName = "comparanda-dev"

// curatorBranch is the branch whose saved state is a finished run's output.
const curatorBranch = "curator-on"

// plan is every request one run folder becomes, in the order the API takes
// them; the run id is filled in once CreateRun answers.
type plan struct {
	run          *v1.RunCreateRequest
	vocabularies []*v1.VocabularyCreateRequest
	papers       []paperRecords
	runWide      *v1.ReviewSetCreateRequest // posted last: it completes the run
	warnings     []string
}

// paperRecords are one extracted paper's result and review set.
type paperRecords struct {
	result    *v1.ResultCreateRequest
	reviewSet *v1.ReviewSetCreateRequest
}

// The run folder's manifest.json, as far as a record reads it.
type manifest struct {
	RunID   string `json:"run_id"`
	RunName string `json:"run_name"`
	Code    struct {
		GitSHA        string `json:"git_sha"`
		GitDirtySrc   bool   `json:"git_dirty_src"`
		SrcTreeSHA256 string `json:"src_tree_sha256"`
	} `json:"code"`
	Prompts map[string]map[string]string `json:"prompts"`
	Models  map[string]struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
		Thinking string `json:"thinking"`
	} `json:"models"`
	Papers []string `json:"papers"`
	Inputs struct {
		Bundles     map[string]string `json:"bundles"`
		Seeds       map[string]string `json:"seeds"`
		Authorities map[string]string `json:"authorities"`
		FormalRules *struct {
			Version string `json:"version"`
		} `json:"formal_rules"`
	} `json:"inputs"`
	Schema map[string]struct {
		Version string `json:"version"`
	} `json:"schema"`
	PapersStatus map[string]map[string]any `json:"papers_status"`
	FailedPapers map[string]struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	} `json:"failed_papers"`
}

// A schema.yaml: its entities and their fields.
type schemaFile struct {
	Version  string      `yaml:"version"`
	Entities []entityDef `yaml:"entities"`
}

type entityDef struct {
	Name   string     `yaml:"name"`
	Table  string     `yaml:"table"`
	Parent string     `yaml:"parent"`
	Key    []string   `yaml:"key"`
	Fields []fieldDef `yaml:"fields"`
}

func (e entityDef) table() string {
	if e.Table != "" {
		return e.Table
	}
	return e.Name + "s"
}

func (e entityDef) idColumn() string { return e.Name + "_id" }

type fieldDef struct {
	Name           string   `yaml:"name"`
	Type           string   `yaml:"type"`
	Description    string   `yaml:"description"`
	Required       bool     `yaml:"required"`
	MissingReasons []string `yaml:"missing_reasons"`
	FieldMode      string   `yaml:"field_mode"`
	PrintedField   string   `yaml:"printed_field"`
	Vocabulary     *struct {
		Mode           string `yaml:"mode"`
		Authority      string `yaml:"authority"`
		Store          string `yaml:"store"`
		AuthorityTable string `yaml:"authority_table"`
	} `yaml:"vocabulary"`
	Computed *struct {
		FromField string `yaml:"from_field"`
		Via       string `yaml:"via"`
	} `yaml:"computed"`
}

func (f fieldDef) mode() string { return firstOf(f.FieldMode, "free") }

// derived is true for a field whose value the run computed, which cites no
// evidence of its own.
func (f fieldDef) derived() bool {
	return f.Computed != nil || f.mode() == "computed" || f.mode() == "read"
}

// loaded is one schema version, read from its folder.
type loaded struct {
	dir    string
	file   schemaFile
	vocabs map[string]string // store key -> vocabulary name
}

// vocabularyOf is the name of the vocabulary f's values are entries of, or "".
func (l *loaded) vocabularyOf(f fieldDef) string {
	if f.Vocabulary == nil {
		return ""
	}
	return l.vocabs[storeKey(f)]
}

// storeKey identifies a field's store: the engine shares one store between
// the fields of one name.
func storeKey(f fieldDef) string { return f.Name }

func loadSchema(dir string) (*loaded, error) {
	b, err := readFile(filepath.Join(dir, "schema.yaml"))
	if err != nil {
		return nil, err
	}
	l := &loaded{dir: dir, vocabs: map[string]string{}}
	if err := yaml.Unmarshal(b, &l.file); err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	if len(l.file.Entities) == 0 {
		return nil, fmt.Errorf("%s: the schema declares no entities, so its rows have no tables", dir)
	}
	// A vocabulary is named as its first field names it: "batch.material".
	for _, e := range l.file.Entities {
		for _, f := range e.Fields {
			if f.Vocabulary == nil {
				continue
			}
			if _, ok := l.vocabs[storeKey(f)]; !ok {
				l.vocabs[storeKey(f)] = e.Name + "." + f.Name
			}
		}
	}
	return l, nil
}

func (l *loaded) frame() (*v1.RunFrame, error) {
	digest, err := fileDigest(filepath.Join(l.dir, "schema.yaml"))
	if err != nil {
		return nil, err
	}
	fr := &v1.RunFrame{Version: l.file.Version, Sha256: digest}
	for _, e := range l.file.Entities {
		ent := &v1.RunFrame_Entity{Name: e.Name, Parent: e.Parent, Key: e.Key}
		for _, f := range e.Fields {
			field := &v1.RunFrame_Field{
				Name: f.Name, Type: f.Type, Description: f.Description, Mode: f.mode(), Required: f.Required,
				Vocabulary: l.vocabularyOf(f), PrintedField: f.PrintedField, MissingReasons: missingReasons(f),
			}
			if f.Computed != nil {
				field.Computed = &v1.RunFrame_Computed{FromField: f.Computed.FromField, Via: f.Computed.Via}
			}
			ent.Fields = append(ent.Fields, field)
		}
		fr.Entities = append(fr.Entities, ent)
	}
	return fr, nil
}

// missingReasons are the reasons a Missing value of f may give: the engine's
// default unless the schema names them.
func missingReasons(f fieldDef) []string {
	if f.MissingReasons != nil {
		return f.MissingReasons
	}
	return []string{"not_reported", "not_applicable"}
}

// readRun reads the run folder dir into the requests that record it.
// papers maps each of the run's paper ids to the topic's; state, when set,
// names the state folder to read.
func readRun(dir, topicID string, papers map[string]string, state string) (*plan, error) {
	var m manifest
	if err := readJSON(filepath.Join(dir, "manifest.json"), &m); err != nil {
		return nil, err
	}
	p := &plan{}
	stateDir, version, err := chooseState(dir, &m, state)
	if err != nil {
		return nil, err
	}
	versions, err := schemaVersions(stateDir)
	if err != nil {
		return nil, err
	}
	var current *loaded
	var frames []*v1.RunFrame
	for _, v := range versions {
		l, err := loadSchema(filepath.Join(stateDir, "schema", v))
		if err != nil {
			return nil, err
		}
		fr, err := l.frame()
		if err != nil {
			return nil, err
		}
		frames = append(frames, fr)
		if v == version {
			current = l
		}
	}
	if current == nil {
		return nil, fmt.Errorf("%s holds no schema %q", stateDir, version)
	}

	// Papers: every paper the run was given, then any it holds tables for.
	tablesDir := filepath.Join(stateDir, "tables")
	extracted := map[string]bool{}
	if entries, err := os.ReadDir(tablesDir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				extracted[e.Name()] = true
			}
		}
	}
	listed := slices.Clone(m.Papers)
	for _, paper := range sortedKeys(extracted) {
		if !slices.Contains(listed, paper) {
			listed = append(listed, paper)
		}
	}
	for _, paper := range listed {
		if _, ok := papers[paper]; !ok {
			return nil, fmt.Errorf("the run's paper %q has no -paper mapping to the topic's", paper)
		}
	}

	run := &v1.RunCreateRequest{
		TopicId: topicID,
		Name:    firstOf(m.RunName, m.RunID),
		Engine: &v1.RunEngine{
			Name: engineName, Version: m.Code.GitSHA, Modified: m.Code.GitDirtySrc,
			SourceSha256: prefixed(m.Code.SrcTreeSHA256),
		},
		Frames: frames,
	}
	for _, role := range sortedKeys(m.Models) {
		route := m.Models[role]
		r := &v1.RunRole{Name: role, PromptSha256: prefixed(m.Prompts[role]["composed"])}
		if route.Provider != "" || route.Model != "" {
			r.Model = &v1.Model{Provider: route.Provider, Name: route.Model, Effort: route.Thinking}
		}
		run.Roles = append(run.Roles, r)
	}
	for _, paper := range listed {
		rp := &v1.RunPaper{PaperId: papers[paper], InputSha256: prefixed(m.Inputs.Bundles[paper]), Outcome: v1.RunPaper_Extracted}
		if extracted[paper] {
			if rp.Pins, err = paperPins(dir, stateDir, paper); err != nil {
				return nil, err
			}
		} else {
			rp.Outcome = v1.RunPaper_Failed
			rp.Reason = failedReason(&m, paper)
		}
		run.Papers = append(run.Papers, rp)
	}
	if run.Pins, err = runPins(dir, stateDir, versions, &m); err != nil {
		return nil, err
	}
	p.run = run

	// Vocabularies, as the run ended: one per store a frame field names.
	terms := map[string]*v1.VocabularyCreateRequest{} // store field -> vocabulary
	for _, e := range current.file.Entities {
		for _, f := range e.Fields {
			name := e.Name + "." + f.Name
			if f.Vocabulary == nil || current.vocabs[storeKey(f)] != name {
				continue
			}
			var v *v1.VocabularyCreateRequest
			// As the engine does, an authority table wins over a store.
			if f.Vocabulary.AuthorityTable != "" {
				v, err = readAuthorityTable(current.dir, f, name)
			} else {
				v, err = readVocabulary(filepath.Join(current.dir, f.Vocabulary.Store), name, f.Vocabulary.Mode == "closed", f.Vocabulary.Authority)
			}
			if err != nil {
				return nil, err
			}
			p.vocabularies = append(p.vocabularies, v)
			terms[f.Name] = v
		}
	}

	// Results and review sets, paper by paper, then the run-wide set.
	rs := newReviewItems(m, terms)
	for _, paper := range listed {
		if !extracted[paper] {
			continue
		}
		pdir := filepath.Join(tablesDir, paper)
		var trace map[string]any
		if err := readJSON(filepath.Join(pdir, "formal.json"), &trace); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		res, rows, err := readResult(pdir, paper, papers[paper], current, trace)
		if err != nil {
			return nil, err
		}
		if trace != nil {
			selected, err := certificateSelection(dir, pdir, paper, trace)
			if err != nil {
				return nil, err
			}
			rs.addPaper(paper, trace, rows, selected)
		}
		p.papers = append(p.papers, paperRecords{result: res})
	}
	logged, err := readReviewLog(filepath.Join(dir, "logs", "review.jsonl"))
	if err != nil {
		return nil, err
	}
	for _, l := range logged {
		paper := l.paper
		if !extracted[paper] {
			paper = ""
		}
		rs.addLogged(paper, l.item)
	}
	for i, paper := range slices.DeleteFunc(slices.Clone(listed), func(s string) bool { return !extracted[s] }) {
		// An item shows only evidence its paper's result holds.
		held := map[string]bool{}
		for _, e := range p.papers[i].result.GetEvidence() {
			held[e.GetKey()] = true
		}
		items := rs.itemsOf(paper)
		for _, item := range items {
			item.EvidenceKeys = slices.DeleteFunc(item.EvidenceKeys, func(k string) bool { return !held[k] })
		}
		p.papers[i].reviewSet = &v1.ReviewSetCreateRequest{TopicId: topicID, PaperId: papers[paper], ReviewItems: items}
	}
	p.runWide = &v1.ReviewSetCreateRequest{TopicId: topicID, ReviewItems: rs.itemsOf("")}
	p.warnings = append(p.warnings, rs.warnings...)
	return p, p.whole()
}

// capOf is the API's cap on a request's body: service-api-standard admits
// RunBodyBytes on a result, vocabulary or review set, the default elsewhere.
func capOf(m proto.Message) int {
	switch m.(type) {
	case *v1.ResultCreateRequest, *v1.VocabularyCreateRequest, *v1.ReviewSetCreateRequest:
		return server.RunBodyBytes
	}
	return int(apiserver.DefaultMaxBodyBytes)
}

// whole is an error for a plan the server would refuse only at its end, once
// records it cannot take back are written: a vocabulary a frame names and the
// plan lacks, which makes the run-wide set incomplete, or a body over the cap.
func (p *plan) whole() error {
	held := map[string]bool{}
	for _, v := range p.vocabularies {
		held[v.GetName()] = true
	}
	for _, f := range p.run.GetFrames() {
		for _, e := range f.GetEntities() {
			for _, field := range e.GetFields() {
				if name := field.GetVocabulary(); name != "" && !held[name] {
					return fmt.Errorf("frame %s names vocabulary %s, which the run folder does not hold as the run ended", f.GetVersion(), name)
				}
			}
		}
	}
	bodies := []proto.Message{p.run, p.runWide}
	for _, v := range p.vocabularies {
		bodies = append(bodies, v)
	}
	for _, r := range p.papers {
		bodies = append(bodies, r.result, r.reviewSet)
	}
	for _, b := range bodies {
		doc, err := contract.Marshal(b)
		if err != nil {
			return err
		}
		if limit := capOf(b); len(doc) > limit {
			return fmt.Errorf("a %T of %d bytes is over the API's %d-byte cap", b, len(doc), limit)
		}
	}
	return nil
}

// chooseState is the folder holding the run's final state and its schema
// version: the curated branch once it saved its summary, else state/.
func chooseState(dir string, m *manifest, override string) (string, string, error) {
	pick := func(rel, branch string) (string, string, error) {
		stateDir := filepath.Join(dir, rel)
		version := m.Schema[branch].Version
		if version == "" {
			vs, err := schemaVersions(stateDir)
			if err != nil {
				return "", "", err
			}
			if len(vs) == 0 {
				return "", "", fmt.Errorf("%s holds no schema version", stateDir)
			}
			version = vs[len(vs)-1]
		}
		return stateDir, version, nil
	}
	if override != "" {
		return pick(override, "")
	}
	branch := filepath.Join("branches", curatorBranch)
	if _, err := os.Stat(filepath.Join(dir, branch, "summary.json")); err == nil {
		return pick(branch, curatorBranch)
	}
	return pick("state", "start")
}

// schemaVersions are the state's schema versions in the order the run
// adopted them.
func schemaVersions(stateDir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(stateDir, "schema"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(stateDir, "schema", e.Name(), "schema.yaml")); e.IsDir() && err == nil {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

func failedReason(m *manifest, paper string) string {
	if f, ok := m.FailedPapers[paper]; ok {
		return firstOf(f.Reason, f.Status, "failed its extraction gate")
	}
	if s, ok := m.PapersStatus[paper]["extract"].(string); ok && s != "" {
		return "extract: " + s
	}
	return "not extracted"
}

// pinner digests files of the run folder, each once, named relative to it.
type pinner struct {
	dir  string
	seen map[string]bool
	out  []*v1.RunPin
}

func (p *pinner) glob(role, pattern string) error {
	matches, _ := filepath.Glob(pattern)
	sort.Strings(matches)
	for _, path := range matches {
		rel, err := filepath.Rel(p.dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if p.seen[rel] {
			continue
		}
		digest, err := fileDigest(path)
		if err != nil {
			return err
		}
		p.seen[rel] = true
		p.out = append(p.out, &v1.RunPin{Role: role, Name: rel, Sha256: digest})
	}
	return nil
}

// runPins digests the run-wide files no record holds: its rules, seeds and
// authority tables. A schema's and a vocabulary's digests are their records'.
func runPins(dir, stateDir string, versions []string, m *manifest) ([]*v1.RunPin, error) {
	p := &pinner{dir: dir, seen: map[string]bool{}}
	for _, v := range versions {
		sdir := filepath.Join(stateDir, "schema", v)
		if err := p.glob("rules", filepath.Join(sdir, "rules.yaml")); err != nil {
			return nil, err
		}
		if err := p.glob("authority", filepath.Join(sdir, "authorities", "*")); err != nil {
			return nil, err
		}
	}
	// Inputs the run read from outside its folder, by the digests it recorded.
	for _, in := range []struct {
		role, folder string
		files        map[string]string
	}{{"seed", "seeds", m.Inputs.Seeds}, {"authority", "authorities", m.Inputs.Authorities}} {
		for _, name := range sortedKeys(in.files) {
			if digest := prefixed(in.files[name]); digest != "" {
				p.out = append(p.out, &v1.RunPin{Role: in.role, Name: in.folder + "/" + name, Sha256: digest})
			}
		}
	}
	return p.out, nil
}

// paperPins digests what the run wrote for one paper: its formal record,
// its certificate and its tables.
func paperPins(dir, stateDir, paper string) ([]*v1.RunPin, error) {
	p := &pinner{dir: dir, seen: map[string]bool{}}
	pdir := filepath.Join(stateDir, "tables", paper)
	for _, g := range []struct{ role, pattern string }{
		{"ir", filepath.Join(pdir, "formal.json")},
		{"certificate", filepath.Join(pdir, "cert.json")},
		{"certificate", filepath.Join(dir, "extractions", paper, "cert.json")},
		{"tables", filepath.Join(pdir, "*.jsonl")},
	} {
		if err := p.glob(g.role, g.pattern); err != nil {
			return nil, err
		}
	}
	return p.out, nil
}

// entryKeys are the keys an entry has in a store file; any other is an
// attribute.
var entryKeys = map[string]bool{"id": true, "label": true, "scope": true, "excludes": true, "status": true, "authority": true,
	"aliases": true, "broader": true, "components": true, "defined_from": true, "introduced_in": true, "history": true}

// readVocabulary reads one store file (vocab/<field>.yaml): its live entries
// and its retired ids.
func readVocabulary(path, name string, closed bool, authority string) (*v1.VocabularyCreateRequest, error) {
	b, err := readFile(path)
	if err != nil {
		return nil, err
	}
	var store struct {
		Version string           `yaml:"version"`
		Entries []map[string]any `yaml:"entries"`
		Retired []struct {
			OldID         string   `yaml:"old_id"`
			Reason        string   `yaml:"reason"`
			Version       string   `yaml:"version"`
			ReplacedBy    string   `yaml:"replaced_by"`
			Consider      []string `yaml:"consider"`
			TargetField   string   `yaml:"target_field"`
			MigrationRule string   `yaml:"migration_rule"`
		} `yaml:"retired"`
	}
	if err := yaml.Unmarshal(b, &store); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	v := &v1.VocabularyCreateRequest{Name: name, Version: store.Version, Sha256: digestOf(b), Closed: closed, Authority: authority}
	for _, raw := range store.Entries {
		e := &v1.VocabularyEntry{
			Id: str(raw["id"]), Label: str(raw["label"]), Scope: str(raw["scope"]), Excludes: str(raw["excludes"]),
			Broader: str(raw["broader"]), Aliases: strs(raw["aliases"]), Components: strs(raw["components"]),
			Authority: authorityOf(raw["authority"]),
		}
		switch firstOf(str(raw["status"]), "active") {
		case "active":
			e.Status = v1.VocabularyEntry_Active
		case "provisional":
			e.Status = v1.VocabularyEntry_Provisional
		default:
			continue // a retired entry is in the retired list
		}
		for _, k := range sortedKeys(raw) {
			if !entryKeys[k] {
				e.Attributes = append(e.Attributes, &v1.VocabularyEntry_Attribute{Name: k, Value: text(raw[k])})
			}
		}
		v.Entries = append(v.Entries, e)
	}
	for _, r := range store.Retired {
		v.Retired = append(v.Retired, &v1.Vocabulary_Retired{
			OldId: r.OldID, Reason: r.Reason, Version: r.Version, ReplacedBy: r.ReplacedBy,
			Consider: r.Consider, TargetField: r.TargetField, MigrationRule: r.MigrationRule,
		})
	}
	return v, nil
}

// authorityOf is an entry's mapping to a standard: its source, and every
// other key of the engine's mapping as an attribute.
func authorityOf(raw any) *v1.VocabularyEntry_Authority {
	a, ok := raw.(map[string]any)
	if !ok || len(a) == 0 {
		return nil
	}
	source := firstOf(str(a["source"]), str(a["name"]))
	out := &v1.VocabularyEntry_Authority{Source: source}
	for _, k := range sortedKeys(a) {
		if (k == "source" || k == "name") && str(a[k]) == source {
			continue
		}
		out.Attributes = append(out.Attributes, &v1.VocabularyEntry_Attribute{Name: k, Value: text(a[k])})
	}
	return out
}

// readAuthorityTable builds a closed vocabulary from its authority table, as
// the engine does on load: an entry per term, its id under the table's id
// scheme, then the curator's aliases from vocab/<field>.closed-aliases.yaml.
func readAuthorityTable(schemaDir string, f fieldDef, name string) (*v1.VocabularyCreateRequest, error) {
	path := filepath.Join(schemaDir, f.Vocabulary.AuthorityTable)
	b, err := readFile(path)
	if err != nil {
		return nil, err
	}
	var table struct {
		Standard struct {
			Name    string `yaml:"name"`
			Version string `yaml:"version"`
		} `yaml:"standard"`
		IDScheme string `yaml:"id_scheme"`
		Terms    []struct {
			Code       string         `yaml:"code"`
			Label      string         `yaml:"label"`
			Definition string         `yaml:"definition"`
			Excludes   string         `yaml:"excludes"`
			Broader    string         `yaml:"broader"`
			Attributes map[string]any `yaml:"attributes"`
			Synonyms   []struct {
				Text string `yaml:"text"`
			} `yaml:"synonyms"`
		} `yaml:"terms"`
	}
	if err := yaml.Unmarshal(b, &table); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	termID := func(code, label string) string {
		if table.IDScheme == "code" {
			return code
		}
		return slugify(label)
	}
	labels := map[string]string{}
	for _, t := range table.Terms {
		labels[t.Code] = t.Label
	}
	v := &v1.VocabularyCreateRequest{Name: name, Version: "v001", Sha256: digestOf(b), Closed: true, Authority: f.Vocabulary.Authority}
	byID := map[string]*v1.VocabularyEntry{}
	for _, t := range table.Terms {
		e := &v1.VocabularyEntry{
			Id: termID(t.Code, t.Label), Label: t.Label, Status: v1.VocabularyEntry_Active,
			Scope: strings.TrimSpace(t.Definition), Excludes: strings.TrimSpace(t.Excludes),
			Authority: &v1.VocabularyEntry_Authority{Source: table.Standard.Name, Attributes: []*v1.VocabularyEntry_Attribute{
				{Name: "code", Value: t.Code}, {Name: "version", Value: table.Standard.Version},
			}},
		}
		if t.Broader != "" {
			e.Broader = termID(t.Broader, labels[t.Broader])
		}
		seen := map[string]bool{normalizeLabel(t.Label): true}
		for _, s := range t.Synonyms {
			if key := normalizeLabel(s.Text); !seen[key] {
				seen[key] = true
				e.Aliases = append(e.Aliases, s.Text)
			}
		}
		for _, k := range sortedKeys(t.Attributes) {
			e.Attributes = append(e.Attributes, &v1.VocabularyEntry_Attribute{Name: k, Value: text(t.Attributes[k])})
		}
		v.Entries = append(v.Entries, e)
		byID[e.Id] = e
	}
	aliases := filepath.Join(schemaDir, "vocab", f.Name+".closed-aliases.yaml")
	if ab, err := readFile(aliases); err == nil {
		var replay struct {
			Version string `yaml:"version"`
			Aliases []struct {
				ID    string `yaml:"id"`
				Alias string `yaml:"alias"`
			} `yaml:"aliases"`
		}
		if err := yaml.Unmarshal(ab, &replay); err != nil {
			return nil, fmt.Errorf("%s: %w", aliases, err)
		}
		v.Version = firstOf(replay.Version, v.Version)
		for _, a := range replay.Aliases {
			if e := byID[a.ID]; e != nil && !slices.Contains(e.Aliases, a.Alias) {
				e.Aliases = append(e.Aliases, a.Alias)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, e := range v.Entries {
		sort.Strings(e.Aliases)
	}
	return v, nil
}

var (
	whitespace = regexp.MustCompile(`\s+`)
	nonSlug    = regexp.MustCompile(`[^a-z0-9]+`)
	// dashes are folded to "-", as the engine's label key folds them.
	dashes = strings.NewReplacer("‐", "-", "‑", "-", "‒", "-", "–", "-", "—", "-", "―", "-", "−", "-", "﹘", "-", "﹣", "-", "－", "-")
)

// normalizeLabel is the engine's lookup key for a label: NFKC, dashes folded,
// case folded, whitespace collapsed.
func normalizeLabel(s string) string {
	s = dashes.Replace(norm.NFKC.String(s))
	return strings.TrimSpace(whitespace.ReplaceAllString(strings.ToLower(s), " "))
}

// slugify is the engine's slug id: the label's key, ASCII-folded, each run
// of anything but a-z and 0-9 one "_".
func slugify(label string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(normalizeLabel(label)) {
		if r < unicode.MaxASCII {
			b.WriteRune(r)
		}
	}
	return strings.Trim(nonSlug.ReplaceAllString(b.String(), "_"), "_")
}
