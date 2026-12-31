// Command service is the MetaCensus API over Postgres: it wires a
// postgres-backed store.Store, and sessions, login challenges, key requests,
// rate counts and provider pacing in Valkey, into metacensus/library-api's
// go/service and serves it.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/metacensus/library-api/go/auth"
	"github.com/metacensus/library-api/go/doi"
	"github.com/metacensus/library-api/go/kit"
	"github.com/metacensus/library-api/go/pubmed"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/valkey"
	"golang.org/x/time/rate"

	"github.com/metacensus/service-api-standard/internal/analysis"
	"github.com/metacensus/service-api-standard/internal/config"
	"github.com/metacensus/service-api-standard/internal/keyrequests"
	"github.com/metacensus/service-api-standard/internal/objectstore"
	"github.com/metacensus/service-api-standard/internal/postgres"
	"github.com/metacensus/service-api-standard/internal/reviewseed"
	"github.com/metacensus/service-api-standard/internal/runchat"
	"github.com/metacensus/service-api-standard/internal/server"
	"github.com/metacensus/service-api-standard/internal/stats"
	"github.com/metacensus/service-api-standard/internal/worker"
)

const (
	bootTimeout = 30 * time.Second
	// providerTimeout bounds a request to a publication provider, PubMed or doi.org.
	providerTimeout = 10 * time.Second
	// readyTimeout bounds /readyz's ping of Postgres.
	readyTimeout = 2 * time.Second
)

func main() {
	logger := kit.NewLogger(os.Stdout)
	os.Exit(run(logger))
}

// run returns the exit code, so deferred cleanup (the pool, the signal
// handler) runs before the process exits.
func run(logger *slog.Logger) int {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		logger.Error("refusing to start", slog.String("error", err.Error()))
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	pool, err := openDatabase(ctx, cfg)
	if err != nil {
		logger.Error("refusing to start", slog.String("error", err.Error()))
		return 1
	}
	defer pool.Close()

	store, err := valkey.New(cfg.Valkey)
	if err != nil {
		logger.Error("refusing to start", slog.String("error", err.Error()))
		return 1
	}
	defer store.Close()

	if cfg.EveryUserMember {
		logger.Warn("EVERY_USER_MEMBER is on: every enrolled user is a member of every topic; staging only, never production",
			slog.String("event", "every_user_member"))
	}
	if cfg.InstitutionKeyGenerated {
		logger.Warn("INSTITUTION_KEY_FILE is unset: the institution key was made at start, so seals will not verify after a restart",
			slog.String("event", "institution_key_generated"), slog.String("rp_id", cfg.InstitutionRPID))
	}
	svc := serviceConfig(pool, store, cfg, pubmed.DefaultBaseURL, doi.DefaultBaseURL, logger)
	requests, err := keyrequests.New(cfg.Valkey, participantPolicy(cfg), svc.Now)
	if err != nil {
		logger.Error("refusing to start", slog.String("error", err.Error()))
		return 1
	}
	defer requests.Close()
	svc.KeyRequests = requests
	if cfg.FilesBucket != "" {
		awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.AWSRegion))
		if err != nil {
			logger.Error("refusing to start", slog.String("error", err.Error()))
			return 1
		}
		sweeper := &objectstore.Sweeper{Bytes: filesBucket(&svc, pool, cfg, s3.NewFromConfig(awsCfg)), Logger: logger}
		var sweeping sync.WaitGroup
		sweeping.Go(func() { sweeper.Run(ctx) })
		// The sweep stops before the pool closes, however the server ends.
		defer func() {
			stop()
			sweeping.Wait()
		}()
	}
	if cfg.ReviewSeed != "" {
		// The methodology loads before the service starts; the questions, once the seeded topic exists.
		if _, err := reviewseed.Start(ctx, cfg.ReviewSeed, svc.Store, svc.Unsigned, svc.Reviews, cfg.ReviewSeedAuthor, logger, reviewseed.Interval, reviewseed.Window); err != nil {
			logger.Error("refusing to start", slog.String("error", err.Error()))
			return 1
		}
	}
	var analysisWorker, runChatWorker *worker.Binding
	if cfg.AnalysisWorker != "" {
		reviewer, err := worker.InCluster(cfg.AnalysisWorkerAudience)
		if err != nil {
			logger.Error("refusing to start", slog.String("error", err.Error()))
			return 1
		}
		b := worker.AnalysisBinding(cfg.AnalysisWorker, cfg.AnalysisWorkerAudience, reviewer, svc.Analyses.(worker.Scope))
		analysisWorker = &b
	}
	if cfg.RunChatWorker != "" {
		reviewer, err := worker.InCluster(cfg.RunChatWorkerAudience)
		if err != nil {
			logger.Error("refusing to start", slog.String("error", err.Error()))
			return 1
		}
		b := worker.RunChatBinding(cfg.RunChatWorker, cfg.RunChatWorkerAudience, reviewer)
		runChatWorker = &b
	}
	var (
		agent   analysis.Agent
		runner  analysis.Runner
		runChat runchat.Agent
	)
	if cfg.TemporalAddress != "" {
		workers, err := stats.Dial(cfg.TemporalAddress, cfg.TemporalNamespace, cfg.StatsTaskQueue, logger)
		if err != nil {
			logger.Error("refusing to start", slog.String("error", err.Error()))
			return 1
		}
		defer workers.Close()
		agent, runner, svc.Calls = workers, workers, workers
		reaper := &analysis.Reaper{Analyses: postgres.NewAnalyses(pool), Workflows: workers, Now: svc.Now, Logger: logger}
		var reaping sync.WaitGroup
		reaping.Go(func() { reaper.Run(ctx) })
		// The reaper stops before the client and the pool close, however the server ends.
		defer func() {
			stop()
			reaping.Wait()
		}()
		if cfg.RunChatTaskQueue != "" {
			runChat = workers.RunChat(cfg.RunChatTaskQueue)
			sweeper := &runchat.Sweeper{Messages: postgres.NewRunChats(pool), Agent: runChat, Now: svc.Now, Logger: logger}
			var sweeping sync.WaitGroup
			sweeping.Go(func() { sweeper.Run(ctx) })
			defer func() {
				stop()
				sweeping.Wait()
			}()
		}
	}
	if err := server.New(cfg.Port, api(svc, analysisWorker, runChatWorker, agent, runner, runChat, logger), logger, postgresReady(pool)).Run(ctx); err != nil {
		logger.Error("server stopped", slog.String("error", err.Error()))
		return 1
	}
	logger.Info("stopped cleanly", slog.String("event", "stopped"))
	return 0
}

// NCBI allows 3 requests a second without a key and 10 with one.
const (
	unkeyedRate = 3
	keyedRate   = 10
)

// doiRate is a modest courtesy to doi.org, which asks only for polite use.
const doiRate = 5

// serviceConfig is what the process serves, its records in pool and its
// sessions, challenges, rate counts and provider pacing in store, which every
// replica shares; pubmedBase is the NCBI endpoint its Resolver and Searcher
// call, doiBase the doi.org endpoint its Resolver falls back to. Run sets its
// KeyRequests, which reach the store on a connection of their own.
func serviceConfig(pool *pgxpool.Pool, store *valkey.Client, cfg *config.Config, pubmedBase, doiBase string, logger *slog.Logger) service.Config {
	perSecond := rate.Limit(unkeyedRate)
	if cfg.NCBIAPIKey != "" {
		perSecond = keyedRate
	}
	provider := pubmed.New(pubmed.Config{
		BaseURL: pubmedBase,
		APIKey:  cfg.NCBIAPIKey,
		Tool:    "service-api-standard",
		// A hung NCBI fails the request instead of holding it.
		HTTPClient: kit.NewClient(providerTimeout),
		Wait:       pace(store, "pubmed", perSecond, cfg.Replicas, logger),
	})
	doiProvider := doi.New(doi.Config{
		BaseURL:    doiBase,
		HTTPClient: kit.NewClient(providerTimeout),
		Wait:       pace(store, "doi", doiRate, cfg.Replicas, logger),
	})
	now := time.Now
	policy := participantPolicy(cfg)
	return service.Config{
		// Built here, not defaulted by service.New, so the analysis routes
		// mounted beside go/service's resolve the same sessions and every
		// replica spends the same challenges and counts the same limits, on
		// the clock go/service is given.
		Sessions:        valkey.NewSessions(store, auth.MemoryConfig{Now: now}),
		Challenges:      valkey.NewChallenges(store, auth.ChallengeConfig{Now: now}),
		Counters:        valkey.NewCounters(store, now),
		Now:             now,
		Store:           postgres.New(pool, policy, storeOptions(cfg)...),
		Unsigned:        postgres.NewUnsigned(pool),
		Files:           postgres.NewFiles(pool),
		Protocols:       postgres.NewProtocols(pool),
		Reviews:         postgres.NewReviews(pool),
		Runs:            postgres.NewRuns(pool),
		RunChats:        postgres.NewRunChats(pool),
		Analyses:        postgres.NewAnalyses(pool),
		Resolver:        service.Resolvers{provider, doiProvider},
		Searcher:        provider,
		InstitutionKey:  cfg.InstitutionKey,
		InstitutionRPID: cfg.InstitutionRPID,
		RateLimits: service.RateLimits{
			Disabled:         cfg.RateLimitDisabled,
			TrustedProxyHops: cfg.TrustedProxyHops,
		},
		EarlierInstitutionKeys: cfg.EarlierInstitutionKeys,
	}
}

// participantPolicy is how the service verifies a member's signature: from
// the origins it allows.
func participantPolicy(cfg *config.Config) signing.Policy {
	return signing.ParticipantPolicy(cfg.AllowedOrigins...)
}

// filesBucket serves svc's bytes from the bucket cfg names, through objects,
// and returns them for the sweep.
func filesBucket(svc *service.Config, pool *pgxpool.Pool, cfg *config.Config, objects objectstore.Objects) *objectstore.Bytes {
	files := objectstore.New(pool, objects, cfg.FilesBucket, svc.Now)
	svc.Bytes = files
	return files
}

// api is svc's handlers, with the analysis routes go/service leaves to this
// service served by internal/analysis. Agent, when set, is woken by each
// member's message; runner, when set, starts each Analysis. Each worker, when
// set, is bound as its Binding says: the analysis worker to every spec's
// session and every Analysis started, the run chat worker to every run's
// conversations. RunChat, when set, is woken by each member's message to a run.
func api(svc service.Config, analysisWorker, runChatWorker *worker.Binding, agent analysis.Agent, runner analysis.Runner, runChat runchat.Agent, logger *slog.Logger) analysis.Mount {
	var admit func(rpc string) func(http.Handler) http.Handler
	var identity string
	var bindings []worker.Binding
	if analysisWorker != nil {
		identity = analysisWorker.Identity
		bindings = append(bindings, *analysisWorker)
	}
	if runChatWorker != nil {
		svc.RunWorker = runChatWorker.Identity
		bindings = append(bindings, *runChatWorker)
	}
	if len(bindings) > 0 {
		admit = (&worker.Admission{Bindings: bindings, Users: svc.Sessions}).Middleware
		svc.Sessions = worker.WithWorker(svc.Sessions)
		svc.Store = worker.Members{Store: svc.Store}
	}
	svc.Worker = identity
	handlers := service.New(svc)
	return analysis.Mount{
		Handlers: handlers,
		RunChat:  runchat.New(runchat.Config{Handlers: handlers, Agent: runChat, Logger: logger}),
		Admit:    admit,
		Routes: analysis.New(analysis.Config{
			Store:    svc.Store,
			Analyses: svc.Analyses,
			Handlers: handlers,
			Now:      svc.Now,
			Worker:   identity,
			Agent:    agent,
			Runner:   runner,
			Logger:   logger,
		}),
	}
}

// postgresReady is /readyz's check: the pool answers a ping within
// readyTimeout.
func postgresReady(pool *pgxpool.Pool) kit.Check {
	return kit.Check{Name: "postgres", Timeout: readyTimeout, Ping: pool.Ping}
}

func storeOptions(cfg *config.Config) []postgres.Option {
	if cfg.EveryUserMember {
		return []postgres.Option{postgres.EveryUserMember()}
	}
	return nil
}

// openDatabase migrates, then opens the pool the service serves over. With
// MigrationURL set the migrations run over a pool of their own, closed before
// serving; otherwise they run over the serving pool.
func openDatabase(ctx context.Context, cfg *config.Config) (*pgxpool.Pool, error) {
	ctx, cancel := context.WithTimeout(ctx, bootTimeout)
	defer cancel()

	if cfg.MigrationURL != "" {
		migrator, err := pgxpool.New(ctx, cfg.MigrationURL)
		if err != nil {
			return nil, fmt.Errorf("migration database: %w", err)
		}
		err = migrator.Ping(ctx)
		if err == nil {
			err = postgres.Migrate(ctx, migrator)
		}
		migrator.Close()
		if err != nil {
			return nil, fmt.Errorf("migration database: %w", err)
		}
	}

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	if err = pool.Ping(ctx); err == nil && cfg.MigrationURL == "" {
		err = postgres.Migrate(ctx, pool)
	}
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("database: %w", err)
	}
	return pool, nil
}
