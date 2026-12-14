// Package reviewseed loads a review methodology and the evidence questions of
// the topic it reviews, at boot, through store.Reviews.
//
// Neither a methodology nor a question has a write route: this is their only
// write path. The data is embedded, so one image pins code and data.
package reviewseed

import (
	"context"
	"embed"
	"fmt"
	"log/slog"
	"strings"

	"github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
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
	// topic, so the topic is found by name; when no topic of that name exists
	// the questions are skipped with a log line and a later boot loads them.
	topic string
}

var datasets = map[string]dataset{
	"dpyd": {file: "dpyd/methodology.json", topic: "DPYD genotype-guided 5-FU"},
}

// sourceSeparator ends a statement's text where its citation begins.
const sourceSeparator = "\n\nSource:"

// category groups the questions of a topic: each is one statement of it.
const category = "Statements"

// Records is what Load reads of the topic's records.
type Records interface {
	ListTopics(ctx context.Context) ([]*v1.TopicSigned, error)
	ListProps(ctx context.Context, topicID string) ([]*v1.PropSigned, error)
	ListPapers(ctx context.Context, topicID string) ([]*v1.PaperSigned, error)
}

// Load writes the named dataset's methodology, then, when its topic exists
// and holds no question yet, one question for each of the topic's Statement
// props, resting on all of the topic's papers. Each step is idempotent: a
// methodology already held is kept, and a topic that holds questions is left
// alone.
func Load(ctx context.Context, name string, records Records, reviews store.Reviews, log *slog.Logger) error {
	ds, ok := datasets[name]
	if !ok {
		return fmt.Errorf("unknown review seed %q", name)
	}
	raw, err := files.ReadFile(ds.file)
	if err != nil {
		return err
	}
	m := &v1.Methodology{}
	if err := contract.Unmarshal(raw, m); err != nil {
		return fmt.Errorf("review seed %s: %w", name, err)
	}
	m.Recorded = timestamppb.Now()
	switch err := reviews.CreateMethodology(ctx, m); {
	case err == nil:
		log.Info("review seed: methodology created", slog.String("event", "review_seed_methodology"), slog.String("id", m.GetId()))
	case store.KindOf(err) == store.AlreadyExists:
		log.Info("review seed: methodology held", slog.String("event", "review_seed_methodology_held"), slog.String("id", m.GetId()))
	default:
		return fmt.Errorf("review seed %s: methodology: %w", name, err)
	}
	return loadQuestions(ctx, ds, m.GetId(), records, reviews, log)
}

func loadQuestions(ctx context.Context, ds dataset, methodologyID string, records Records, reviews store.Reviews, log *slog.Logger) error {
	topics, err := records.ListTopics(ctx)
	if err != nil {
		return fmt.Errorf("review seed: topics: %w", err)
	}
	var topicID string
	for _, t := range topics {
		if t.GetRemoval() == nil && t.GetContent().GetName() == ds.topic {
			topicID = t.GetId()
			break
		}
	}
	if topicID == "" {
		log.Info("review seed: topic absent, questions skipped", slog.String("event", "review_seed_topic_absent"), slog.String("topic", ds.topic))
		return nil
	}
	held, err := reviews.ListQuestions(ctx, topicID)
	if err != nil {
		return fmt.Errorf("review seed: questions: %w", err)
	}
	if len(held) > 0 {
		log.Info("review seed: questions held", slog.String("event", "review_seed_questions_held"), slog.String("topic_id", topicID))
		return nil
	}
	props, err := records.ListProps(ctx, topicID)
	if err != nil {
		return fmt.Errorf("review seed: props: %w", err)
	}
	papers, err := records.ListPapers(ctx, topicID)
	if err != nil {
		return fmt.Errorf("review seed: papers: %w", err)
	}
	var paperIDs []string
	for _, p := range papers {
		if p.GetRemoval() == nil {
			paperIDs = append(paperIDs, p.GetId())
		}
	}
	created := 0
	for _, p := range props {
		if p.GetRemoval() != nil || p.GetContent().GetType() != v1.Prop_Statement {
			continue
		}
		text, _, _ := strings.Cut(p.GetContent().GetDescription(), sourceSeparator)
		q := &v1.Question{
			Id:            store.NewID(store.QuestionID),
			Recorded:      timestamppb.Now(),
			TopicId:       topicID,
			MethodologyId: methodologyID,
			Text:          strings.TrimSpace(text),
			Category:      category,
			PaperIds:      paperIDs,
		}
		if err := reviews.CreateQuestion(ctx, q); err != nil && store.KindOf(err) != store.AlreadyExists {
			return fmt.Errorf("review seed: question: %w", err)
		}
		created++
	}
	log.Info("review seed: questions created", slog.String("event", "review_seed_questions"), slog.String("topic_id", topicID), slog.Int("count", created))
	return nil
}
