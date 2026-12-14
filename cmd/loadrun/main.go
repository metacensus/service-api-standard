// Command loadrun records one finished Comparanda run through the MetaCensus
// API: it reads the run's folder and posts, as the run's recorder, its Run,
// each Vocabulary, each paper's Result and ReviewSet, and last the run-wide
// ReviewSet, which completes the run.
//
//	METACENSUS_TOKEN=<access token> go run ./cmd/loadrun \
//	    -api https://<host> -topic topc:<uuid> \
//	    -paper <comparanda paper id>=papr:<uuid> [-paper ...] \
//	    <run folder>
//
// -dry-run prints every request it would send, one JSON object a line, and
// sends nothing. -run names a run already recorded, to finish a load that
// stopped partway: CreateRun is skipped, and a record the run already holds
// (409) is skipped too. The run-wide review set is posted last and completes
// the run.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"google.golang.org/protobuf/proto"
)

// prefix is where the API mounts library-api's routes.
const prefix = "/metacensus/api/v1"

// tokenEnv holds the caller's bearer token, so it never appears in a flag or
// a log line.
const tokenEnv = "METACENSUS_TOKEN"

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(context.Background(), os.Args[1:], os.Getenv, os.Stdout, logger); err != nil {
		logger.Error("load failed", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

// papersFlag is the repeated -paper <comparanda id>=<topic paper id>.
type papersFlag map[string]string

func (p papersFlag) String() string { return fmt.Sprint(map[string]string(p)) }

func (p papersFlag) Set(v string) error {
	from, to, ok := strings.Cut(v, "=")
	if !ok || from == "" || to == "" {
		return fmt.Errorf("want <comparanda paper id>=<topic paper id>, got %q", v)
	}
	p[from] = to
	return nil
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer, logger *slog.Logger) error {
	fs := flag.NewFlagSet("loadrun", flag.ContinueOnError)
	api := fs.String("api", "http://localhost:8080", "the API's base URL")
	topic := fs.String("topic", "", "the topic the run belongs to (topc:...)")
	runID := fs.String("run", "", "a run already recorded, to finish loading into")
	state := fs.String("state", "", "the state folder within the run to read, relative to it; default: the curated branch if it finished, else state/")
	dryRun := fs.Bool("dry-run", false, "print the requests and send nothing")
	papers := papersFlag{}
	fs.Var(papers, "paper", "<comparanda paper id>=<topic paper id>, once per paper of the run")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("want exactly one run folder")
	}
	if *topic == "" {
		return errors.New("-topic is required")
	}
	p, err := readRun(fs.Arg(0), *topic, papers, *state)
	if err != nil {
		return err
	}
	for _, w := range p.warnings {
		logger.Warn(w)
	}
	var send sender
	if *dryRun {
		send = &printer{out: stdout}
	} else {
		token := getenv(tokenEnv)
		if token == "" {
			return fmt.Errorf("%s is not set", tokenEnv)
		}
		send = &client{base: strings.TrimRight(*api, "/"), token: token, hc: &http.Client{Timeout: time.Minute}}
	}
	return load(ctx, send, p, *runID, logger)
}

// load posts the plan's records in the order the contract needs them.
func load(ctx context.Context, send sender, p *plan, runID string, logger *slog.Logger) error {
	topicPath := prefix + "/topic/" + url.PathEscape(p.run.GetTopicId())
	if runID == "" {
		got := &v1.Run{}
		if err := send.post(ctx, topicPath+"/run", p.run, got); err != nil {
			return fmt.Errorf("CreateRun: %w", err)
		}
		runID = got.GetId()
		logger.Info("recorded the run", slog.String("run", runID), slog.String("name", p.run.GetName()))
	}
	runPath := topicPath + "/run/" + url.PathEscape(runID)
	if runID == "" { // a dry run: CreateRun answered nothing
		runPath = topicPath + "/run/{runId}"
	}
	step := func(what, path string, req proto.Message) error {
		err := send.post(ctx, path, req, nil)
		var conflict *conflictError
		if errors.As(err, &conflict) {
			logger.Info("already recorded; skipped", slog.String("record", what))
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		logger.Info("recorded", slog.String("record", what))
		return nil
	}
	for _, v := range p.vocabularies {
		v.TopicId, v.RunId = p.run.GetTopicId(), runID
		if err := step("vocabulary "+v.GetName(), runPath+"/vocabulary", v); err != nil {
			return err
		}
	}
	for _, pr := range p.papers {
		pr.result.TopicId, pr.result.RunId = p.run.GetTopicId(), runID
		if err := step("result of "+pr.result.GetPaperId(), runPath+"/result", pr.result); err != nil {
			return err
		}
		pr.reviewSet.TopicId, pr.reviewSet.RunId = p.run.GetTopicId(), runID
		if err := step("review set of "+pr.reviewSet.GetPaperId(), runPath+"/review-set", pr.reviewSet); err != nil {
			return err
		}
	}
	// The run-wide set is the run's last write: it completes the run.
	p.runWide.TopicId, p.runWide.RunId = p.run.GetTopicId(), runID
	if err := step("run-wide review set", runPath+"/review-set", p.runWide); err != nil {
		return err
	}
	return nil
}

// sender posts one request and decodes its answer into resp, when resp is
// not nil.
type sender interface {
	post(ctx context.Context, path string, req, resp proto.Message) error
}

// conflictError is a 409: the run already holds the record, or is complete.
type conflictError struct{ body string }

func (e *conflictError) Error() string { return "409 " + e.body }

type client struct {
	base, token string
	hc          *http.Client
}

func (c *client) post(ctx context.Context, path string, req, resp proto.Message) error {
	body, err := contract.Marshal(req)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+c.token)
	res, err := c.hc.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	switch {
	case res.StatusCode == http.StatusConflict:
		return &conflictError{body: strings.TrimSpace(string(answer))}
	case res.StatusCode/100 != 2:
		return fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(answer)))
	case resp != nil:
		return contract.Unmarshal(answer, resp)
	}
	return nil
}

// printer is -dry-run's sender: each request as one JSON line, nothing sent.
type printer struct{ out io.Writer }

func (p *printer) post(_ context.Context, path string, req, _ proto.Message) error {
	body, err := contract.Marshal(req)
	if err != nil {
		return err
	}
	line, err := json.Marshal(struct {
		Method string          `json:"method"`
		Path   string          `json:"path"`
		Body   json.RawMessage `json:"body"`
	}{http.MethodPost, path, body})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(p.out, "%s\n", line)
	return err
}
