// Package config reads and validates the service's runtime configuration from
// the process environment at startup.
package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/valkey"

	"github.com/metacensus/service-api-standard/internal/reviewseed"
)

const defaultPort = 3001

// defaultValkeyPrefix begins this service's keys when VALKEY_PREFIX is unset.
const defaultValkeyPrefix = "standard:"

// generatedRPID binds the seals of a key made at start when INSTITUTION_RP_ID is unset; they are throwaway.
const generatedRPID = "localhost"

type Config struct {
	Port int
	// DatabaseURL is a secret: it carries the Postgres password.
	DatabaseURL string
	// MigrationURL is a secret and optional: a connection string for the role
	// that owns the schema. When set, the migrations run over it at boot and
	// the service then serves over DatabaseURL.
	MigrationURL   string
	AllowedOrigins []string
	// NCBIAPIKey is optional and a secret; without it PubMed answers at NCBI's unkeyed rate.
	NCBIAPIKey string
	// ReviewSeed names the review dataset loaded at boot, one of reviewseed.Names; empty loads none.
	ReviewSeed string
	// ReviewSeedAuthor is the id of the user whose topic and Statement props the seed uses; empty seeds no questions.
	ReviewSeedAuthor string
	// TrustedProxyHops is how many proxies in front append to X-Forwarded-For;
	// Login and SignUp key their rate limits on the entry that many from the right.
	// At least 1, and required: behind a proxy every caller would otherwise share its address.
	TrustedProxyHops int
	// RateLimitDisabled turns off Login's and SignUp's rate limits.
	RateLimitDisabled bool
	// EveryUserMember makes every signed-in user a member of every topic. Staging only.
	EveryUserMember bool
	// AnalysisWorker is the service account bound to every spec's session,
	// "system:serviceaccount:<namespace>:<name>"; empty admits no worker.
	AnalysisWorker string
	// AnalysisWorkerAudience is the audience the worker's projected token is
	// minted for; set exactly when AnalysisWorker is.
	AnalysisWorkerAudience string
	// RunChatWorker is the service account bound to every run's conversations,
	// in the same form, and RunChatWorkerAudience the audience its token is
	// minted for; set together or not at all, empty admits no worker, and
	// sending a message answers 503. It differs from AnalysisWorker.
	RunChatWorker         string
	RunChatWorkerAudience string
	// RunChatTaskQueue is the task queue of the run chat agent's workflows; set
	// exactly when RunChatWorker is, and with TemporalAddress, which a member's
	// message wakes the agent through.
	RunChatTaskQueue string
	// TemporalAddress, TemporalNamespace and StatsTaskQueue name where a
	// spec's agent session runs, in plaintext; all set or none, and none
	// starts no session.
	TemporalAddress   string
	TemporalNamespace string
	StatsTaskQueue    string
	// FilesBucket names the S3 bucket that holds uploaded files' bytes, in
	// AWSRegion; empty serves no files.
	FilesBucket string
	AWSRegion   string
	// InstitutionKey is MetaCensus's P-256 signing key, which seals a finished
	// run: read from the file INSTITUTION_KEY_FILE names, else made at load,
	// when InstitutionKeyGenerated is set and seals do not outlive the process.
	// A secret.
	InstitutionKey          *ecdsa.PrivateKey
	InstitutionKeyGenerated bool
	// EarlierInstitutionKeys are the public halves of the keys InstitutionKey
	// replaced, served beside it so their seals still verify.
	EarlierInstitutionKeys []*ecdsa.PublicKey
	// InstitutionRPID is the host of the first ALLOWED_ORIGINS entry, the
	// relying party the service already knows; a seal's authenticator data binds it.
	InstitutionRPID string
	// Valkey is the store, found through its Sentinels, that holds sessions,
	// login challenges, key requests, rate counts and the pacing of PubMed and
	// doi.org. Its passwords are secrets.
	Valkey valkey.Config
	// Replicas is how many replicas serve: while Valkey cannot answer, each
	// paces a provider at its rate divided by Replicas.
	Replicas int
}

// configError carries every problem found in one pass, so a container that refuses
// to start says so once rather than once per missing variable.
type configError struct {
	Problems []string
}

func (e *configError) Error() string {
	return "invalid configuration:\n  - " + strings.Join(e.Problems, "\n  - ")
}

func Load(getenv func(string) string) (*Config, error) {
	var problems []string

	port := defaultPort
	if raw := strings.TrimSpace(getenv("PORT")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 65535 {
			problems = append(problems, fmt.Sprintf("PORT must be an integer in 1-65535 (got %q)", raw))
		} else {
			port = parsed
		}
	}

	dsn := strings.TrimSpace(getenv("DATABASE_URL"))
	if dsn == "" {
		problems = append(problems, "DATABASE_URL is required")
	}

	var origins []string
	if raw := strings.TrimSpace(getenv("ALLOWED_ORIGINS")); raw == "" {
		problems = append(problems, "ALLOWED_ORIGINS is required")
	} else {
		for _, o := range strings.Split(raw, ",") {
			o = strings.TrimSpace(o)
			if !isOrigin(o) {
				problems = append(problems, fmt.Sprintf("ALLOWED_ORIGINS entry %q must be an origin, scheme://host[:port] with no path", o))
				continue
			}
			origins = append(origins, o)
		}
	}

	seed := strings.TrimSpace(getenv("REVIEW_SEED"))
	if seed != "" && !slices.Contains(reviewseed.Names, seed) {
		problems = append(problems, fmt.Sprintf("REVIEW_SEED must be one of %v or empty (got %q)", reviewseed.Names, seed))
	}

	hops := 0
	if raw := strings.TrimSpace(getenv("TRUSTED_PROXY_HOPS")); raw == "" {
		problems = append(problems, "TRUSTED_PROXY_HOPS is required")
	} else if n, err := strconv.Atoi(raw); err != nil || n < 1 {
		problems = append(problems, "TRUSTED_PROXY_HOPS must be an integer of at least 1 (got "+strconv.Quote(raw)+")")
	} else {
		hops = n
	}
	disabled := false
	if raw := strings.TrimSpace(getenv("RATE_LIMIT_DISABLED")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			problems = append(problems, "RATE_LIMIT_DISABLED must be true or false (got "+strconv.Quote(raw)+")")
		}
		disabled = b
	}
	everyMember := false
	if raw := strings.TrimSpace(getenv("EVERY_USER_MEMBER")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			problems = append(problems, "EVERY_USER_MEMBER must be true or false (got "+strconv.Quote(raw)+")")
		}
		everyMember = b
	}

	worker, audience := workerPair(getenv, "ANALYSIS_WORKER", &problems)
	runChatWorker, runChatAudience := workerPair(getenv, "RUN_CHAT_WORKER", &problems)
	if worker != "" && worker == runChatWorker {
		problems = append(problems, "RUN_CHAT_WORKER must differ from ANALYSIS_WORKER: each reply route refuses the other's agent")
	}

	temporal := []string{strings.TrimSpace(getenv("TEMPORAL_ADDRESS")), strings.TrimSpace(getenv("TEMPORAL_NAMESPACE")), strings.TrimSpace(getenv("STATS_TASK_QUEUE"))}
	if set := len(slices.DeleteFunc(slices.Clone(temporal), func(v string) bool { return v == "" })); set != 0 && set != len(temporal) {
		problems = append(problems, "TEMPORAL_ADDRESS, TEMPORAL_NAMESPACE and STATS_TASK_QUEUE are set together or not at all")
	}

	runChatQueue := strings.TrimSpace(getenv("RUN_CHAT_TASK_QUEUE"))
	if (runChatWorker == "") != (runChatQueue == "") {
		problems = append(problems, "RUN_CHAT_WORKER and RUN_CHAT_TASK_QUEUE are set together or not at all")
	}
	if (runChatWorker != "" || runChatQueue != "") && temporal[0] == "" {
		problems = append(problems, "RUN_CHAT_WORKER and RUN_CHAT_TASK_QUEUE need TEMPORAL_ADDRESS: a member's message wakes the agent through Temporal")
	}

	bucket, region := strings.TrimSpace(getenv("FILES_BUCKET")), strings.TrimSpace(getenv("AWS_REGION"))
	if bucket != "" && region == "" {
		problems = append(problems, "AWS_REGION is required with FILES_BUCKET: the bucket's region")
	}

	var key *ecdsa.PrivateKey
	generated := false
	rpID := strings.TrimSpace(getenv("INSTITUTION_RP_ID"))
	if strings.ContainsAny(rpID, "/:") {
		problems = append(problems, fmt.Sprintf("INSTITUTION_RP_ID must be a host, with no scheme, port or path (got %q)", rpID))
		rpID = ""
	}
	if path := strings.TrimSpace(getenv("INSTITUTION_KEY_FILE")); path != "" {
		k, err := readInstitutionKey(path)
		if err != nil {
			problems = append(problems, "INSTITUTION_KEY_FILE: "+err.Error())
		}
		key = k
		if rpID == "" {
			problems = append(problems, "INSTITUTION_RP_ID is required with INSTITUTION_KEY_FILE: the API's host, which each seal binds")
		}
	} else if k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		problems = append(problems, "generating the institution key: "+err.Error())
	} else {
		key, generated = k, true
		if rpID == "" {
			rpID = generatedRPID
		}
	}
	var earlierKeys []*ecdsa.PublicKey
	if raw := strings.TrimSpace(getenv("INSTITUTION_EARLIER_KEYS")); raw != "" {
		if generated {
			problems = append(problems, "INSTITUTION_EARLIER_KEYS is set only with INSTITUTION_KEY_FILE, whose key replaced them")
		}
		for i, entry := range strings.Split(raw, ",") {
			pub, err := signing.DecodePublicKey(strings.TrimSpace(entry))
			if err != nil {
				problems = append(problems, fmt.Sprintf("INSTITUTION_EARLIER_KEYS entry %d must be a P-256 public key as GET /institution/key serves it: %v", i+1, err))
				continue
			}
			earlierKeys = append(earlierKeys, pub)
		}
	}

	store := valkey.Config{
		MasterSet:        strings.TrimSpace(getenv("VALKEY_MASTER_SET")),
		Username:         strings.TrimSpace(getenv("VALKEY_USER")),
		Password:         getenv("VALKEY_PASSWORD"),
		SentinelUsername: strings.TrimSpace(getenv("VALKEY_SENTINEL_USER")),
		SentinelPassword: getenv("VALKEY_SENTINEL_PASSWORD"),
		CAFile:           strings.TrimSpace(getenv("VALKEY_CA_FILE")),
		Prefix:           strings.TrimSpace(getenv("VALKEY_PREFIX")),
	}
	if raw := strings.TrimSpace(getenv("VALKEY_SENTINELS")); raw == "" {
		problems = append(problems, "VALKEY_SENTINELS is required")
	} else {
		for _, s := range strings.Split(raw, ",") {
			s = strings.TrimSpace(s)
			if !isHostPort(s) {
				problems = append(problems, fmt.Sprintf("VALKEY_SENTINELS entry %q must be host:port", s))
				continue
			}
			store.Sentinels = append(store.Sentinels, s)
		}
	}
	if (store.Username == "") != (store.Password == "") {
		problems = append(problems, "VALKEY_USER and VALKEY_PASSWORD are set together or not at all")
	}
	if store.MasterSet == "" {
		problems = append(problems, "VALKEY_MASTER_SET is required: the name the Sentinels know the primary by")
	}
	if store.Prefix == "" {
		store.Prefix = defaultValkeyPrefix
	}
	replicas := 1
	if raw := strings.TrimSpace(getenv("API_REPLICAS")); raw != "" {
		if n, err := strconv.Atoi(raw); err != nil || n < 1 {
			problems = append(problems, "API_REPLICAS must be an integer of at least 1 (got "+strconv.Quote(raw)+")")
		} else {
			replicas = n
		}
	}

	if len(problems) > 0 {
		return nil, &configError{Problems: problems}
	}
	return &Config{Valkey: store, Replicas: replicas, InstitutionKey: key, InstitutionKeyGenerated: generated, EarlierInstitutionKeys: earlierKeys, InstitutionRPID: rpID, TemporalAddress: temporal[0], TemporalNamespace: temporal[1], StatsTaskQueue: temporal[2], FilesBucket: bucket, AWSRegion: region, AnalysisWorker: worker, AnalysisWorkerAudience: audience, RunChatWorker: runChatWorker, RunChatWorkerAudience: runChatAudience, RunChatTaskQueue: runChatQueue, TrustedProxyHops: hops, RateLimitDisabled: disabled, EveryUserMember: everyMember, Port: port, DatabaseURL: dsn, MigrationURL: strings.TrimSpace(getenv("MIGRATION_DATABASE_URL")), AllowedOrigins: origins, NCBIAPIKey: strings.TrimSpace(getenv("NCBI_API_KEY")), ReviewSeed: seed, ReviewSeedAuthor: strings.TrimSpace(getenv("REVIEW_SEED_AUTHOR"))}, nil
}

// workerPair reads the service account name holds and the audience of its
// token, held in name+"_AUDIENCE", and adds to problems what makes the pair
// invalid.
func workerPair(getenv func(string) string, name string, problems *[]string) (worker, audience string) {
	worker = strings.TrimSpace(getenv(name))
	audience = strings.TrimSpace(getenv(name + "_AUDIENCE"))
	switch {
	case worker != "" && !serviceAccount.MatchString(worker):
		*problems = append(*problems, name+" must be system:serviceaccount:<namespace>:<name> (got "+strconv.Quote(worker)+")")
	case (worker == "") != (audience == ""):
		*problems = append(*problems, name+" and "+name+"_AUDIENCE are set together or not at all")
	case strings.HasPrefix(audience, "https://kubernetes.default.svc"):
		// Every pod's automounted token carries the API server's audience.
		*problems = append(*problems, name+"_AUDIENCE must be the API's own, not the cluster API server's")
	}
	return worker, audience
}

// serviceAccount is a Kubernetes service account's username: a namespace and
// a name, each a DNS label or subdomain.
var serviceAccount = regexp.MustCompile(`^system:serviceaccount:[a-z0-9]([-a-z0-9]*[a-z0-9])?:[a-z0-9]([-.a-z0-9]*[a-z0-9])?$`)

// isHostPort reports whether s is host:port, with a host and a port in 1-65535.
func isHostPort(s string) bool {
	host, port, err := net.SplitHostPort(s)
	n, perr := strconv.Atoi(port)
	return err == nil && perr == nil && host != "" && n >= 1 && n <= 65535
}

func isOrigin(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme+"://"+u.Host == s && u.Hostname() != ""
}

// readInstitutionKey reads a P-256 private key from a PEM file, PKCS#8 or SEC1,
// after any EC PARAMETERS block.
func readInstitutionKey(path string) (*ecdsa.PrivateKey, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the operator names the key file
	if err != nil {
		return nil, err
	}
	// openssl ecparam -genkey writes an EC PARAMETERS block before the key.
	var block *pem.Block
	for rest := raw; ; {
		if block, rest = pem.Decode(rest); block == nil {
			return nil, errors.New("holds no PEM private key block")
		}
		if block.Type != "EC PARAMETERS" {
			break
		}
	}
	var key *ecdsa.PrivateKey
	switch block.Type {
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("not a PKCS#8 key: %w", err)
		}
		var ok bool
		if key, ok = parsed.(*ecdsa.PrivateKey); !ok {
			return nil, fmt.Errorf("holds a %T, not an ECDSA key", parsed)
		}
	case "EC PRIVATE KEY":
		if key, err = x509.ParseECPrivateKey(block.Bytes); err != nil {
			return nil, fmt.Errorf("not a SEC1 key: %w", err)
		}
	default:
		return nil, fmt.Errorf("PEM block %q is neither PRIVATE KEY (PKCS#8) nor EC PRIVATE KEY (SEC1)", block.Type)
	}
	if key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("key is on curve %s, want P-256", key.Curve.Params().Name)
	}
	return key, nil
}
