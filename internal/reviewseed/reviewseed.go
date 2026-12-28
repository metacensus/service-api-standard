// Package reviewseed loads a review methodology and the evidence questions of
// the topic it reviews, at boot, through store.Reviews.
//
// Neither a methodology nor a question has a write route: this is their only
// write path. The data is embedded, so one image pins code and data.
package reviewseed

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

//go:embed dpyd/methodology.json
var files embed.FS

// Names lists the datasets Load accepts.
var Names = []string{"dpyd"}

// A dataset is a methodology and the topic its questions attach to.
type dataset struct {
	file string
	// topic is the name of the topic the questions attach to. The topic's
	// id is minted by whoever creates it and changes with every reload of the
	// topic, so the topic is found by name; Run looks again every Interval
	// until it exists with its papers and statements, or gives up after Window.
	// Of the topics of that name signed by the author's keys, the first by id,
	// the earliest, is the one.
	topic string
}

var datasets = map[string]dataset{
	"dpyd": {file: "dpyd/methodology.json", topic: "DPYD genotype-guided fluoropyrimidine therapy"},
}

var errUnknownAuthor = errors.New("author names no user")

// Interval and Window are how often Run looks for the topic and how long it
// keeps looking: a topic is seeded after the service boots.
const (
	Interval = 30 * time.Second
	Window   = 30 * time.Minute
)

// sourceSeparator ends a statement's text where its citation begins.
const sourceSeparator = "\n\nSource:"

// category groups the questions of a topic: each is one statement of it.
const category = "Statements"

// Records is what Load reads of the topic's records.
type Records interface {
	ListTopics(ctx context.Context) ([]*v1.TopicSigned, error)
	ListProps(ctx context.Context, topicID string) ([]*v1.PropSigned, error)
	GetUser(ctx context.Context, id string) (*v1.UserSigned, error)
	ListKeys(ctx context.Context, userID string) ([]*v1.KeySigned, error)
	GetMember(ctx context.Context, topicID, userID string) (*v1.Member, error)
}

// Papers is what Load reads of the topic's papers, which are unsigned.
type Papers interface {
	ListPapers(ctx context.Context, topicID string) ([]*v1.Paper, error)
}

// LoadMethodology writes the named dataset's methodology. One already held is
// kept; a held one that differs from the embedded file is logged, since a
// version is never edited and the file's change belongs under a new id.
func LoadMethodology(ctx context.Context, name string, reviews store.Reviews, log *slog.Logger) (*v1.Methodology, error) {
	ds, ok := datasets[name]
	if !ok {
		return nil, fmt.Errorf("unknown review seed %q", name)
	}
	raw, err := files.ReadFile(ds.file)
	if err != nil {
		return nil, err
	}
	m := &v1.Methodology{}
	if err := contract.Unmarshal(raw, m); err != nil {
		return nil, fmt.Errorf("review seed %s: %w", name, err)
	}
	want := proto.Clone(m).(*v1.Methodology)
	m.Recorded = timestamppb.Now()
	switch err := reviews.CreateMethodology(ctx, m); {
	case err == nil:
		log.InfoContext(ctx, "review seed: methodology created", slog.String("event", "review_seed_methodology"), slog.String("id", m.GetId()))
	case store.KindOf(err) == store.AlreadyExists:
		held, err := reviews.GetMethodology(ctx, m.GetId())
		if err != nil {
			return nil, fmt.Errorf("review seed %s: methodology: %w", name, err)
		}
		held.Recorded = nil
		if !proto.Equal(held, want) {
			log.WarnContext(ctx, "review seed: held methodology differs from the embedded file; a change needs a new id", slog.String("event", "review_seed_methodology_differs"), slog.String("id", m.GetId()))
		}
		log.InfoContext(ctx, "review seed: methodology held", slog.String("event", "review_seed_methodology_held"), slog.String("id", m.GetId()))
	default:
		return nil, fmt.Errorf("review seed %s: methodology: %w", name, err)
	}
	return m, nil
}

// Start loads the named dataset's methodology before it returns, an error
// refusing the caller's start, then looks for its questions' topic in the
// background every interval until they are all held or window passes: the
// topic is seeded after the service boots. The topic must be the author's,
// and a question comes only from a Statement prop by a member of it, as the
// store derives membership: by default the author alone, with every-user
// membership any enrolled user. A non-member's statement never becomes a
// question. An empty author seeds no questions
// and logs a warning; an unknown one warns once and is retried. The returned
// channel closes when that work ends.
func Start(ctx context.Context, name string, records Records, papers Papers, reviews store.Reviews, author string, log *slog.Logger, interval, window time.Duration) (<-chan struct{}, error) {
	m, err := LoadMethodology(ctx, name, reviews, log)
	if err != nil {
		return nil, err
	}
	finished := make(chan struct{})
	if author == "" {
		log.WarnContext(ctx, "review seed: REVIEW_SEED_AUTHOR is unset; seeding no questions", slog.String("event", "review_seed_no_author"))
		close(finished)
		return finished, nil
	}
	go func() {
		defer close(finished)
		ctx, cancel := context.WithTimeout(ctx, window)
		defer cancel()
		warned := false
		for {
			done, err := loadQuestions(ctx, datasets[name], m.GetId(), author, records, papers, reviews, log)
			if errors.Is(err, errUnknownAuthor) {
				if !warned {
					log.WarnContext(ctx, "review seed: REVIEW_SEED_AUTHOR names no user yet; retrying", slog.String("event", "review_seed_author_unknown"), slog.String("author", author))
					warned = true
				}
			} else if err != nil {
				log.WarnContext(ctx, "review seed: questions not loaded", slog.String("event", "review_seed_retry"), slog.String("error", err.Error()))
			}
			if done {
				return
			}
			select {
			case <-ctx.Done():
				log.WarnContext(ctx, "review seed: gave up waiting for the topic", slog.String("event", "review_seed_gave_up"), slog.String("topic", datasets[name].topic))
				return
			case <-time.After(interval):
			}
		}
	}()
	return finished, nil
}

// authorKeyIDs is the ids of the user's keys: the one that signed the account
// and each one enrolled since.
func authorKeyIDs(ctx context.Context, records Records, author string) (map[string]bool, error) {
	user, err := records.GetUser(ctx, author)
	if store.KindOf(err) == store.NotFound {
		return nil, errUnknownAuthor
	}
	if err != nil {
		return nil, fmt.Errorf("author: %w", err)
	}
	keys, err := records.ListKeys(ctx, author)
	if err != nil {
		return nil, fmt.Errorf("author keys: %w", err)
	}
	ids := map[string]bool{user.GetUserSignature().GetKeyId(): true}
	for _, k := range keys {
		pub, err := signing.DecodePublicKey(k.GetContent().GetPublicKey())
		if err != nil {
			return nil, fmt.Errorf("author key %s: %w", k.GetId(), err)
		}
		id, err := signing.KeyID(pub)
		if err != nil {
			return nil, fmt.Errorf("author key %s: %w", k.GetId(), err)
		}
		ids[id] = true
	}
	return ids, nil
}

// loadQuestions finds the author's topic and writes one question for each
// Statement prop by a member of it that the topic does not yet hold under this
// methodology, matched by text, resting on all the topic's papers. It reports
// done when the topic exists with papers and every member's statement has its
// question. A membership read that fails other than NotFound writes nothing
// and reports the error, for the next pass to retry.
func loadQuestions(ctx context.Context, ds dataset, methodologyID, author string, records Records, source Papers, reviews store.Reviews, log *slog.Logger) (bool, error) {
	keys, err := authorKeyIDs(ctx, records, author)
	if err != nil {
		return false, err
	}
	topics, err := records.ListTopics(ctx)
	if err != nil {
		return false, fmt.Errorf("topics: %w", err)
	}
	var topicID string
	for _, t := range topics {
		if t.GetRemoval() == nil && t.GetContent().GetName() == ds.topic && keys[t.GetUserSignature().GetKeyId()] {
			topicID = t.GetId()
			break
		}
	}
	if topicID == "" {
		return false, nil
	}
	props, err := records.ListProps(ctx, topicID)
	if err != nil {
		return false, fmt.Errorf("props: %w", err)
	}
	papers, err := source.ListPapers(ctx, topicID)
	if err != nil {
		return false, fmt.Errorf("papers: %w", err)
	}
	var paperIDs []string
	for _, p := range papers {
		paperIDs = append(paperIDs, p.GetId())
	}
	member := map[string]bool{}
	var texts []string
	for _, p := range props {
		if p.GetRemoval() != nil || p.GetContent().GetType() != v1.Prop_Statement {
			continue
		}
		by := p.GetAuthorId()
		is, known := member[by]
		if !known {
			_, err := records.GetMember(ctx, topicID, by)
			switch {
			case err == nil:
				is = true
			case store.KindOf(err) != store.NotFound:
				return false, fmt.Errorf("member %s: %w", by, err)
			}
			member[by] = is
		}
		if is {
			text, _, _ := strings.Cut(p.GetContent().GetDescription(), sourceSeparator)
			texts = append(texts, strings.TrimSpace(text))
		}
	}
	if len(paperIDs) == 0 || len(texts) == 0 {
		return false, nil
	}
	held, err := reviews.ListQuestions(ctx, topicID)
	if err != nil {
		return false, fmt.Errorf("questions: %w", err)
	}
	have := map[string]bool{}
	for _, q := range held {
		if q.GetMethodologyId() == methodologyID {
			have[q.GetText()] = true
		}
	}
	created := 0
	for _, text := range texts {
		if have[text] {
			continue
		}
		q := &v1.Question{
			Id:            store.NewID(store.QuestionID),
			Recorded:      timestamppb.Now(),
			TopicId:       topicID,
			MethodologyId: methodologyID,
			Text:          text,
			Category:      category,
			PaperIds:      paperIDs,
		}
		if err := reviews.CreateQuestion(ctx, q); err != nil {
			return false, fmt.Errorf("question: %w", err)
		}
		have[text] = true
		created++
	}
	log.InfoContext(ctx, "review seed: questions held", slog.String("event", "review_seed_questions"), slog.String("topic_id", topicID), slog.Int("created", created))
	return true, nil
}
