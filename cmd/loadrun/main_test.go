package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

// testdata/synthetic-run is a run folder in the engine's layout, assembled
// from the engine's synthetic public bundle: its schema, vocabulary, rules
// and certificate files as they are, its one row as the table builder
// writes it, and a formal sidecar holding the bundle's atoms, readings and
// certificate derivations under their legacy ids. Its manifest, its one log
// line and its engine and prompt digests are synthetic. library-api's
// contract examples were built from the same bundle, and the tests hold the
// loader's records to them.
const (
	fixture = "testdata/synthetic-run"
	topic   = "topc:0192a642-817d-7a3e-a282-d7a282ebd482"
	paper   = "papr:0192a642-817d-7a3e-a282-d7a282ebd483"
	runID   = "run:0192a642-817d-7a3e-a282-d7a282ebd484"
)

type recorded struct {
	path, auth string
	body       []byte
}

// fakeAPI answers CreateRun with runID and every other write with its
// status, recording each request.
type fakeAPI struct {
	mu       sync.Mutex
	requests []recorded
	status   int
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, recorded{path: r.URL.EscapedPath(), auth: r.Header.Get("Authorization"), body: body})
	f.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/run") {
		out, _ := contract.Marshal(&v1.Run{Id: runID, TopicId: topic})
		_, _ = w.Write(out)
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
	}
	_, _ = w.Write([]byte("{}"))
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// loadInto runs the loader over the fixture against the API at url, with
// token as the caller's.
func loadInto(t *testing.T, url, token string, extra ...string) error {
	t.Helper()
	args := append([]string{"-api", url, "-topic", topic, "-paper", "synthetic-workshop=" + paper}, extra...)
	args = append(args, fixture)
	getenv := func(k string) string {
		if k == tokenEnv {
			return token
		}
		return ""
	}
	return run(context.Background(), args, getenv, io.Discard, quiet())
}

// example reads one of library-api's contract examples of a run's records.
func example(t *testing.T, name string, m proto.Message) {
	t.Helper()
	cmd := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/metacensus/library-api")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	dir, err := cmd.Output()
	if err != nil {
		t.Fatalf("locate library-api: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(dir)), "go", "contract", "testdata", "run", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	mustUnmarshal(t, b, m)
}

func mustUnmarshal(t *testing.T, b []byte, m proto.Message) {
	t.Helper()
	if err := contract.Unmarshal(b, m); err != nil {
		t.Fatal(err)
	}
}

// same fails unless got equals the contract's example want.
func same(t *testing.T, what string, got, want any, opts ...cmp.Option) {
	t.Helper()
	if diff := cmp.Diff(want, got, append(opts, protocmp.Transform())...); diff != "" {
		t.Errorf("%s differs from the contract's example (-want +got):\n%s", what, diff)
	}
}

// items compares a set's items as the contract's examples hold them: a
// summary is words for a person, and covers have no order.
var items = cmp.Options{
	protocmp.IgnoreFields(&v1.ReviewItem{}, "summary"),
	protocmp.SortRepeated(func(a, b *v1.ReviewItem_Claim) bool { return a.GetRowKey()+a.GetField() < b.GetRowKey()+b.GetField() }),
	cmpopts.SortSlices(func(a, b *v1.ReviewItem) bool { return a.GetKey() < b.GetKey() }),
}

func TestLoad_MatchesTheContractExamples(t *testing.T) {
	api := &fakeAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	if err := loadInto(t, srv.URL, "test-token"); err != nil {
		t.Fatal(err)
	}
	base := "/metacensus/api/v1/topic/" + topic + "/run"
	wantPaths := []string{base, base + "/" + runID + "/vocabulary", base + "/" + runID + "/result",
		base + "/" + runID + "/review-set", base + "/" + runID + "/review-set"}
	var gotPaths []string
	for _, r := range api.requests {
		gotPaths = append(gotPaths, r.path)
		if r.auth != "Bearer test-token" {
			t.Errorf("%s: Authorization = %q", r.path, r.auth)
		}
	}
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("paths = %v, want %v", gotPaths, wantPaths)
	}

	var run, wantRun v1.Run
	mustUnmarshal(t, api.requests[0].body, &run)
	example(t, "Run", &wantRun)
	same(t, "the run's frames", run.GetFrames(), wantRun.GetFrames())
	if len(run.GetPapers()) != 1 || run.GetPapers()[0].GetPaperId() != paper || run.GetPapers()[0].GetOutcome() != v1.RunPaper_Extracted {
		t.Fatalf("papers = %v", run.GetPapers())
	}
	pinned := func(pins []*v1.RunPin) (out []string) {
		for _, p := range pins {
			out = append(out, p.GetRole()+" "+p.GetName())
		}
		return out
	}
	if got, want := pinned(run.GetPins()), []string{"rules state/schema/s001/rules.yaml"}; !slices.Equal(got, want) {
		t.Errorf("run pins = %v, want %v", got, want)
	}
	if got, want := pinned(run.GetPapers()[0].GetPins()), []string{
		"ir state/tables/synthetic-workshop/formal.json",
		"certificate state/tables/synthetic-workshop/cert.json",
		"tables state/tables/synthetic-workshop/batchs.jsonl",
	}; !slices.Equal(got, want) {
		t.Fatalf("paper pins = %v, want %v", got, want)
	}
	// The certificate and rules are the bundle's, so their digests are the example's.
	same(t, "the certificate's digest", run.GetPapers()[0].GetPins()[1].GetSha256(), wantRun.GetPapers()[0].GetPins()[1].GetSha256())
	same(t, "the rules' digest", run.GetPins()[0].GetSha256(), wantRun.GetPins()[0].GetSha256())

	var vocab, wantVocab v1.Vocabulary
	mustUnmarshal(t, api.requests[1].body, &vocab)
	example(t, "Vocabulary", &wantVocab)
	same(t, "the vocabulary", &vocab, &wantVocab, protocmp.IgnoreFields(&v1.Vocabulary{}, "id", "recorded", "topic_id", "run_id"))

	var result, wantResult v1.Result
	mustUnmarshal(t, api.requests[2].body, &result)
	example(t, "Result", &wantResult)
	same(t, "the result", &result, &wantResult, protocmp.IgnoreFields(&v1.Result{}, "id", "recorded", "topic_id", "run_id", "paper_id"))

	var set, wantSet v1.ReviewSet
	mustUnmarshal(t, api.requests[3].body, &set)
	example(t, "ReviewSet", &wantSet)
	if set.GetPaperId() != paper {
		t.Errorf("the paper's set names %q", set.GetPaperId())
	}
	same(t, "the paper's review items", set.GetReviewItems(), wantSet.GetReviewItems(), items)

	var wide, wantWide v1.ReviewSet
	mustUnmarshal(t, api.requests[4].body, &wide)
	example(t, "ReviewSet-run-wide", &wantWide)
	if wide.GetPaperId() != "" || len(wide.GetReviewItems()) == 0 {
		t.Fatalf("the run-wide set names %q and holds %d items", wide.GetPaperId(), len(wide.GetReviewItems()))
	}
	// The fixture's one log line names no paper, so it joins the run-wide set.
	n := len(wide.GetReviewItems()) - 1
	if logged := wide.GetReviewItems()[n]; logged.GetKind() != "low_confidence" {
		t.Fatalf("last run-wide item = %v, want the log's", logged)
	}
	same(t, "the run-wide review items", wide.GetReviewItems()[:n], wantWide.GetReviewItems(), items)
}

func TestLoad_ContinuesARecordedRun(t *testing.T) {
	api := &fakeAPI{status: http.StatusConflict}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	if err := loadInto(t, srv.URL, "test-token", "-run", runID); err != nil {
		t.Fatalf("a run that holds its records already: %v", err)
	}
	if len(api.requests) != 4 || strings.HasSuffix(api.requests[0].path, "/run") {
		t.Errorf("want CreateRun skipped and four writes, got %d", len(api.requests))
	}
}

func TestLoad_Refusals(t *testing.T) {
	refusing := httptest.NewServer(&fakeAPI{status: http.StatusUnprocessableEntity})
	t.Cleanup(refusing.Close)
	for _, tt := range []struct {
		name string
		load func() error
		want string
	}{
		{name: "a write the API refuses", want: "422", load: func() error { return loadInto(t, refusing.URL, "test-token") }},
		{name: "a paper with no mapping", want: "no -paper mapping", load: func() error {
			return run(context.Background(), []string{"-topic", topic, "-paper", "other=papr:x", fixture}, func(string) string { return "t" }, io.Discard, quiet())
		}},
		{name: "no token", want: tokenEnv, load: func() error { return loadInto(t, refusing.URL, "") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.load(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want one naming %q", err, tt.want)
			}
		})
	}
}

func TestDryRun_SendsNothing(t *testing.T) {
	var out bytes.Buffer
	err := run(context.Background(), []string{"-dry-run", "-topic", topic, "-paper", "synthetic-workshop=" + paper, fixture},
		func(string) string { return "" }, &out, quiet())
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("want five requests printed, got %d", len(lines))
	}
	var last struct{ Path string }
	if err := json.Unmarshal([]byte(lines[4]), &last); err != nil || !strings.HasSuffix(last.Path, "/run/{runId}/review-set") {
		t.Errorf("last = %q (%v)", last.Path, err)
	}
}
