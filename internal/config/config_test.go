package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/valkey"
)

var valid = map[string]string{
	"DATABASE_URL": "postgres://db/x", "ALLOWED_ORIGINS": "http://localhost:5173", "TRUSTED_PROXY_HOPS": "1",
	"VALKEY_SENTINELS": "sentinel:26379", "VALKEY_MASTER_SET": "primary",
}

func TestLoad(t *testing.T) {
	tests := []struct {
		name         string
		override     map[string]string
		want         *Config
		wantProblems []string
	}{
		{
			name: "success - port defaults",
			want: &Config{TrustedProxyHops: 1, Port: 3001, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"http://localhost:5173"}},
		},
		{
			name:     "success - port and url are trimmed",
			override: map[string]string{"PORT": " 8080 ", "DATABASE_URL": " postgres://db/x "},
			want:     &Config{TrustedProxyHops: 1, Port: 8080, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"http://localhost:5173"}},
		},
		{
			name:     "success - several trimmed origins",
			override: map[string]string{"ALLOWED_ORIGINS": "https://a.example, http://localhost:5173"},
			want:     &Config{TrustedProxyHops: 1, Port: 3001, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"https://a.example", "http://localhost:5173"}},
		},
		{
			name:     "success - ncbi key is trimmed",
			override: map[string]string{"NCBI_API_KEY": " k "},
			want:     &Config{TrustedProxyHops: 1, Port: 3001, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"http://localhost:5173"}, NCBIAPIKey: "k"},
		},
		{
			name:     "success - migration url is trimmed",
			override: map[string]string{"MIGRATION_DATABASE_URL": " postgres://owner@db/x "},
			want:     &Config{TrustedProxyHops: 1, Port: 3001, DatabaseURL: "postgres://db/x", MigrationURL: "postgres://owner@db/x", AllowedOrigins: []string{"http://localhost:5173"}},
		},
		{
			name:     "success - review seed is trimmed",
			override: map[string]string{"REVIEW_SEED": " dpyd "},
			want:     &Config{TrustedProxyHops: 1, Port: 3001, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"http://localhost:5173"}, ReviewSeed: "dpyd"},
		},
		{
			name:     "success - review seed author is trimmed",
			override: map[string]string{"REVIEW_SEED_AUTHOR": " user:abc "},
			want:     &Config{TrustedProxyHops: 1, Port: 3001, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"http://localhost:5173"}, ReviewSeedAuthor: "user:abc"},
		},
		{
			name:     "success - the analysis worker and its audience",
			override: map[string]string{"ANALYSIS_WORKER": " system:serviceaccount:staging:stats-agent ", "ANALYSIS_WORKER_AUDIENCE": "service-api-standard"},
			want:     &Config{TrustedProxyHops: 1, Port: 3001, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"http://localhost:5173"}, AnalysisWorker: "system:serviceaccount:staging:stats-agent", AnalysisWorkerAudience: "service-api-standard"},
		},
		{
			name:         "error - the analysis worker without its audience",
			override:     map[string]string{"ANALYSIS_WORKER": "system:serviceaccount:staging:stats-agent"},
			wantProblems: []string{"ANALYSIS_WORKER and ANALYSIS_WORKER_AUDIENCE are set together or not at all"},
		},
		{
			name:         "error - an audience without the analysis worker",
			override:     map[string]string{"ANALYSIS_WORKER_AUDIENCE": "service-api-standard"},
			wantProblems: []string{"ANALYSIS_WORKER and ANALYSIS_WORKER_AUDIENCE are set together or not at all"},
		},
		{
			name:         "error - the cluster API server's audience",
			override:     map[string]string{"ANALYSIS_WORKER": "system:serviceaccount:staging:stats-agent", "ANALYSIS_WORKER_AUDIENCE": "https://kubernetes.default.svc.cluster.local"},
			wantProblems: []string{"ANALYSIS_WORKER_AUDIENCE must be the API's own, not the cluster API server's"},
		},
		{
			name:         "error - an analysis worker that is not a service account",
			override:     map[string]string{"ANALYSIS_WORKER": "user:stats", "ANALYSIS_WORKER_AUDIENCE": "service-api-standard"},
			wantProblems: []string{`ANALYSIS_WORKER must be system:serviceaccount:<namespace>:<name> (got "user:stats")`},
		},
		{
			name: "success - the run chat worker and its audience, beside the analysis worker's",
			override: map[string]string{
				"ANALYSIS_WORKER": "system:serviceaccount:staging:stats-agent", "ANALYSIS_WORKER_AUDIENCE": "service-api-standard",
				"RUN_CHAT_WORKER": " system:serviceaccount:staging:run-chat-agent ", "RUN_CHAT_WORKER_AUDIENCE": "service-api-standard-run-chat",
				"TEMPORAL_ADDRESS": "temporal:7233", "TEMPORAL_NAMESPACE": "app", "STATS_TASK_QUEUE": "stats", "RUN_CHAT_TASK_QUEUE": "run-chat",
			},
			want: &Config{TrustedProxyHops: 1, Port: 3001, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"http://localhost:5173"},
				AnalysisWorker: "system:serviceaccount:staging:stats-agent", AnalysisWorkerAudience: "service-api-standard",
				RunChatWorker: "system:serviceaccount:staging:run-chat-agent", RunChatWorkerAudience: "service-api-standard-run-chat",
				TemporalAddress: "temporal:7233", TemporalNamespace: "app", StatsTaskQueue: "stats", RunChatTaskQueue: "run-chat"},
		},
		{
			name:     "success - the run chat worker alone",
			override: map[string]string{"RUN_CHAT_WORKER": "system:serviceaccount:staging:run-chat-agent", "RUN_CHAT_WORKER_AUDIENCE": "service-api-standard", "TEMPORAL_ADDRESS": "temporal:7233", "TEMPORAL_NAMESPACE": "app", "STATS_TASK_QUEUE": "stats", "RUN_CHAT_TASK_QUEUE": "run-chat"},
			want: &Config{TrustedProxyHops: 1, Port: 3001, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"http://localhost:5173"},
				RunChatWorker: "system:serviceaccount:staging:run-chat-agent", RunChatWorkerAudience: "service-api-standard",
				TemporalAddress: "temporal:7233", TemporalNamespace: "app", StatsTaskQueue: "stats", RunChatTaskQueue: "run-chat"},
		},
		{
			name: "error - the run chat worker without its task queue",
			override: map[string]string{"RUN_CHAT_WORKER": "system:serviceaccount:staging:run-chat-agent", "RUN_CHAT_WORKER_AUDIENCE": "service-api-standard",
				"TEMPORAL_ADDRESS": "temporal:7233", "TEMPORAL_NAMESPACE": "app", "STATS_TASK_QUEUE": "stats"},
			wantProblems: []string{"RUN_CHAT_WORKER and RUN_CHAT_TASK_QUEUE are set together or not at all"},
		},
		{
			name:         "error - a run chat task queue without the worker",
			override:     map[string]string{"RUN_CHAT_TASK_QUEUE": "run-chat", "TEMPORAL_ADDRESS": "temporal:7233", "TEMPORAL_NAMESPACE": "app", "STATS_TASK_QUEUE": "stats"},
			wantProblems: []string{"RUN_CHAT_WORKER and RUN_CHAT_TASK_QUEUE are set together or not at all"},
		},
		{
			name: "error - the run chat worker without temporal",
			override: map[string]string{"RUN_CHAT_WORKER": "system:serviceaccount:staging:run-chat-agent", "RUN_CHAT_WORKER_AUDIENCE": "service-api-standard",
				"RUN_CHAT_TASK_QUEUE": "run-chat"},
			wantProblems: []string{"RUN_CHAT_WORKER and RUN_CHAT_TASK_QUEUE need TEMPORAL_ADDRESS: a member's message wakes the agent through Temporal"},
		},
		{
			name:         "error - the run chat worker without its audience",
			override:     map[string]string{"RUN_CHAT_WORKER": "system:serviceaccount:staging:run-chat-agent", "TEMPORAL_ADDRESS": "temporal:7233", "TEMPORAL_NAMESPACE": "app", "STATS_TASK_QUEUE": "stats", "RUN_CHAT_TASK_QUEUE": "run-chat"},
			wantProblems: []string{"RUN_CHAT_WORKER and RUN_CHAT_WORKER_AUDIENCE are set together or not at all"},
		},
		{
			name:         "error - an audience without the run chat worker",
			override:     map[string]string{"RUN_CHAT_WORKER_AUDIENCE": "service-api-standard"},
			wantProblems: []string{"RUN_CHAT_WORKER and RUN_CHAT_WORKER_AUDIENCE are set together or not at all"},
		},
		{
			name:         "error - the run chat worker's cluster API server audience",
			override:     map[string]string{"RUN_CHAT_WORKER": "system:serviceaccount:staging:run-chat-agent", "RUN_CHAT_WORKER_AUDIENCE": "https://kubernetes.default.svc.cluster.local", "TEMPORAL_ADDRESS": "temporal:7233", "TEMPORAL_NAMESPACE": "app", "STATS_TASK_QUEUE": "stats", "RUN_CHAT_TASK_QUEUE": "run-chat"},
			wantProblems: []string{"RUN_CHAT_WORKER_AUDIENCE must be the API's own, not the cluster API server's"},
		},
		{
			name:         "error - a run chat worker that is not a service account",
			override:     map[string]string{"RUN_CHAT_WORKER": "user:chat", "RUN_CHAT_WORKER_AUDIENCE": "service-api-standard", "TEMPORAL_ADDRESS": "temporal:7233", "TEMPORAL_NAMESPACE": "app", "STATS_TASK_QUEUE": "stats", "RUN_CHAT_TASK_QUEUE": "run-chat"},
			wantProblems: []string{`RUN_CHAT_WORKER must be system:serviceaccount:<namespace>:<name> (got "user:chat")`},
		},
		{
			name: "error - one service account for both workers",
			override: map[string]string{
				"ANALYSIS_WORKER": "system:serviceaccount:staging:agent", "ANALYSIS_WORKER_AUDIENCE": "service-api-standard",
				"RUN_CHAT_WORKER": "system:serviceaccount:staging:agent", "RUN_CHAT_WORKER_AUDIENCE": "service-api-standard-run-chat",
				"TEMPORAL_ADDRESS": "temporal:7233", "TEMPORAL_NAMESPACE": "app", "STATS_TASK_QUEUE": "stats", "RUN_CHAT_TASK_QUEUE": "run-chat",
			},
			wantProblems: []string{"RUN_CHAT_WORKER must differ from ANALYSIS_WORKER: each reply route refuses the other's agent"},
		},
		{
			name:     "success - the stats agent's temporal",
			override: map[string]string{"TEMPORAL_ADDRESS": " temporal-frontend.temporal.svc.cluster.local:7233 ", "TEMPORAL_NAMESPACE": "app-staging", "STATS_TASK_QUEUE": "stats"},
			want:     &Config{TrustedProxyHops: 1, Port: 3001, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"http://localhost:5173"}, TemporalAddress: "temporal-frontend.temporal.svc.cluster.local:7233", TemporalNamespace: "app-staging", StatsTaskQueue: "stats"},
		},
		{
			name:         "error - temporal without its task queue",
			override:     map[string]string{"TEMPORAL_ADDRESS": "temporal:7233", "TEMPORAL_NAMESPACE": "app-staging"},
			wantProblems: []string{"TEMPORAL_ADDRESS, TEMPORAL_NAMESPACE and STATS_TASK_QUEUE are set together or not at all"},
		},
		{
			name:     "success - the files bucket and its region",
			override: map[string]string{"FILES_BUCKET": " metacensus-staging-files ", "AWS_REGION": " us-west-2 "},
			want:     &Config{TrustedProxyHops: 1, Port: 3001, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"http://localhost:5173"}, FilesBucket: "metacensus-staging-files", AWSRegion: "us-west-2"},
		},
		{
			name:         "error - the files bucket without its region",
			override:     map[string]string{"FILES_BUCKET": "metacensus-staging-files"},
			wantProblems: []string{"AWS_REGION is required with FILES_BUCKET: the bucket's region"},
		},
		{
			name:         "error - review seed unknown",
			override:     map[string]string{"REVIEW_SEED": "nope"},
			wantProblems: []string{`REVIEW_SEED must be one of [dpyd] or empty (got "nope")`},
		},
		{
			name:         "error - database url blank",
			override:     map[string]string{"DATABASE_URL": "  "},
			wantProblems: []string{"DATABASE_URL is required"},
		},
		{
			name:         "error - allowed origins blank",
			override:     map[string]string{"ALLOWED_ORIGINS": "  "},
			wantProblems: []string{"ALLOWED_ORIGINS is required"},
		},
		{
			name:         "error - one bad origin among good",
			override:     map[string]string{"ALLOWED_ORIGINS": "https://a.example,https://a.example/app"},
			wantProblems: []string{`ALLOWED_ORIGINS entry "https://a.example/app" must be an origin, scheme://host[:port] with no path`},
		},
		{
			name:         "error - trailing comma",
			override:     map[string]string{"ALLOWED_ORIGINS": "https://a.example,"},
			wantProblems: []string{`ALLOWED_ORIGINS entry "" must be an origin, scheme://host[:port] with no path`},
		},
		{
			name:         "error - port not a number",
			override:     map[string]string{"PORT": "no"},
			wantProblems: []string{`PORT must be an integer in 1-65535 (got "no")`},
		},
		{
			name:         "error - port zero",
			override:     map[string]string{"PORT": "0"},
			wantProblems: []string{`PORT must be an integer in 1-65535 (got "0")`},
		},
		{
			name:         "error - port too large",
			override:     map[string]string{"PORT": "65536"},
			wantProblems: []string{`PORT must be an integer in 1-65535 (got "65536")`},
		},
		{
			name:     "success - hops and the rate limit switch",
			override: map[string]string{"TRUSTED_PROXY_HOPS": " 2 ", "RATE_LIMIT_DISABLED": "true"},
			want:     &Config{Port: 3001, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"http://localhost:5173"}, TrustedProxyHops: 2, RateLimitDisabled: true},
		},
		{
			name:     "success - every user member",
			override: map[string]string{"EVERY_USER_MEMBER": " true "},
			want:     &Config{TrustedProxyHops: 1, Port: 3001, DatabaseURL: "postgres://db/x", AllowedOrigins: []string{"http://localhost:5173"}, EveryUserMember: true},
		},
		{
			name:         "error - every user member not a boolean",
			override:     map[string]string{"EVERY_USER_MEMBER": "yes"},
			wantProblems: []string{`EVERY_USER_MEMBER must be true or false (got "yes")`},
		},
		{
			name:         "error - hops missing",
			override:     map[string]string{"TRUSTED_PROXY_HOPS": ""},
			wantProblems: []string{"TRUSTED_PROXY_HOPS is required"},
		},
		{
			name:         "error - hops zero",
			override:     map[string]string{"TRUSTED_PROXY_HOPS": "0"},
			wantProblems: []string{`TRUSTED_PROXY_HOPS must be an integer of at least 1 (got "0")`},
		},
		{
			name:         "error - rate limit switch not a boolean",
			override:     map[string]string{"RATE_LIMIT_DISABLED": "maybe"},
			wantProblems: []string{`RATE_LIMIT_DISABLED must be true or false (got "maybe")`},
		},
		{
			name:     "error - every problem in one pass",
			override: map[string]string{"PORT": "no", "DATABASE_URL": "", "ALLOWED_ORIGINS": ""},
			wantProblems: []string{
				`PORT must be an integer in 1-65535 (got "no")`,
				"DATABASE_URL is required",
				"ALLOWED_ORIGINS is required",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Load(func(key string) string {
				if v, ok := tt.override[key]; ok {
					return v
				}
				return valid[key]
			})
			if tt.wantProblems != nil {
				var cfgErr *configError
				if !errors.As(err, &cfgErr) {
					t.Fatalf("err = %v, want *configError", err)
				}
				if !reflect.DeepEqual(cfgErr.Problems, tt.wantProblems) {
					t.Errorf("problems = %q, want %q", cfgErr.Problems, tt.wantProblems)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			// The key is made at random and the relying party is checked on its own.
			if got.InstitutionKey == nil || !got.InstitutionKeyGenerated {
				t.Errorf("InstitutionKey = %v, generated = %v, want a generated key", got.InstitutionKey, got.InstitutionKeyGenerated)
			}
			got.InstitutionKey, got.InstitutionKeyGenerated, got.InstitutionRPID = nil, false, ""
			// The store's settings are checked on their own, in TestLoad_Valkey.
			got.Valkey, got.Replicas = valkey.Config{}, 0
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("config = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestLoad_Valkey(t *testing.T) {
	tests := []struct {
		name         string
		override     map[string]string
		want         valkey.Config
		wantReplicas int
		wantProblems []string
	}{
		{
			name:         "success - the prefix and the replicas default",
			want:         valkey.Config{Sentinels: []string{"sentinel:26379"}, MasterSet: "primary", Prefix: "standard:"},
			wantReplicas: 1,
		},
		{
			name: "success - every setting, trimmed but for the passwords",
			override: map[string]string{
				"VALKEY_SENTINELS": " sentinel-0:26379, sentinel-1:26379 ", "VALKEY_MASTER_SET": " primary ",
				"VALKEY_USER": " api ", "VALKEY_PASSWORD": " secret ",
				"VALKEY_SENTINEL_USER": " watcher ", "VALKEY_SENTINEL_PASSWORD": " other ",
				"VALKEY_CA_FILE": " /etc/valkey/ca.pem ", "VALKEY_PREFIX": " api: ", "API_REPLICAS": " 3 ",
			},
			want: valkey.Config{
				Sentinels: []string{"sentinel-0:26379", "sentinel-1:26379"}, MasterSet: "primary",
				Username: "api", Password: " secret ", SentinelUsername: "watcher", SentinelPassword: " other ",
				CAFile: "/etc/valkey/ca.pem", Prefix: "api:",
			},
			wantReplicas: 3,
		},
		{
			name:         "error - no sentinels",
			override:     map[string]string{"VALKEY_SENTINELS": " "},
			wantProblems: []string{"VALKEY_SENTINELS is required"},
		},
		{
			name:         "error - a sentinel with no port",
			override:     map[string]string{"VALKEY_SENTINELS": "sentinel:26379,sentinel"},
			wantProblems: []string{`VALKEY_SENTINELS entry "sentinel" must be host:port`},
		},
		{
			name:         "error - a sentinel with no host",
			override:     map[string]string{"VALKEY_SENTINELS": ":26379"},
			wantProblems: []string{`VALKEY_SENTINELS entry ":26379" must be host:port`},
		},
		{
			name:         "error - a user without a password",
			override:     map[string]string{"VALKEY_USER": "api"},
			wantProblems: []string{"VALKEY_USER and VALKEY_PASSWORD are set together or not at all"},
		},
		{
			name:         "error - a password without a user",
			override:     map[string]string{"VALKEY_PASSWORD": "secret"},
			wantProblems: []string{"VALKEY_USER and VALKEY_PASSWORD are set together or not at all"},
		},
		{
			name:         "error - no master set",
			override:     map[string]string{"VALKEY_MASTER_SET": ""},
			wantProblems: []string{"VALKEY_MASTER_SET is required: the name the Sentinels know the primary by"},
		},
		{
			name:         "error - no replicas",
			override:     map[string]string{"API_REPLICAS": "0"},
			wantProblems: []string{`API_REPLICAS must be an integer of at least 1 (got "0")`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Load(func(key string) string {
				if v, ok := tt.override[key]; ok {
					return v
				}
				return valid[key]
			})
			if tt.wantProblems != nil {
				var cfgErr *configError
				if !errors.As(err, &cfgErr) {
					t.Fatalf("err = %v, want *configError", err)
				}
				if !reflect.DeepEqual(cfgErr.Problems, tt.wantProblems) {
					t.Errorf("problems = %q, want %q", cfgErr.Problems, tt.wantProblems)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if !reflect.DeepEqual(got.Valkey, tt.want) || got.Replicas != tt.wantReplicas {
				t.Errorf("Valkey = %+v, Replicas = %d; want %+v, %d", got.Valkey, got.Replicas, tt.want, tt.wantReplicas)
			}
		})
	}
}

func TestIsOrigin(t *testing.T) {
	for s, want := range map[string]bool{
		"https://a.example": true, "http://localhost:5173": true, "https://[::1]:8080": true,
		"https://a.example/": false, "https://a.example?": false, "https://a.example#": false,
		"https://u@a.example": false, "https://a.example/app": false, "a.example": false, "": false,
		"https://:443": false, "mailto:x@y": false, "HTTPS://a.example": false,
	} {
		if got := isOrigin(s); got != want {
			t.Errorf("isOrigin(%q) = %v, want %v", s, got, want)
		}
	}
}

// pemFile writes a PEM block of the given type to a new file and returns its path.
func pemFile(t *testing.T, blockType string, der []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad_InstitutionKey(t *testing.T) {
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(p256)
	if err != nil {
		t.Fatal(err)
	}
	sec1, err := x509.MarshalECPrivateKey(p256)
	if err != nil {
		t.Fatal(err)
	}
	wrongCurve, err := x509.MarshalPKCS8PrivateKey(p384)
	if err != nil {
		t.Fatal(err)
	}
	params := pem.EncodeToMemory(&pem.Block{Type: "EC PARAMETERS", Bytes: []byte{0x06, 0x08, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x03, 0x01, 0x07}})
	withParams := filepath.Join(t.TempDir(), "params.pem")
	if err := os.WriteFile(withParams, append(params, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: sec1})...), 0o600); err != nil {
		t.Fatal(err)
	}
	onlyParams := filepath.Join(t.TempDir(), "only-params.pem")
	if err := os.WriteFile(onlyParams, params, 0o600); err != nil {
		t.Fatal(err)
	}
	garbage := filepath.Join(t.TempDir(), "garbage.pem")
	if err := os.WriteFile(garbage, []byte("not a pem"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		file      string
		generated bool
		wantKey   bool // the file's key is the loaded one
		wantErr   string
	}{
		{name: "success - a PKCS#8 file", file: pemFile(t, "PRIVATE KEY", pkcs8), wantKey: true},
		{name: "success - a SEC1 file", file: pemFile(t, "EC PRIVATE KEY", sec1), wantKey: true},
		{name: "success - a SEC1 file after an EC PARAMETERS block, as openssl writes it", file: withParams, wantKey: true},
		{name: "success - no file generates a key", generated: true},
		{name: "error - a file that is no PEM", file: garbage, wantErr: "INSTITUTION_KEY_FILE: holds no PEM private key block"},
		{name: "error - a file of only an EC PARAMETERS block", file: onlyParams, wantErr: "holds no PEM private key block"},
		{name: "error - a missing file", file: filepath.Join(t.TempDir(), "absent.pem"), wantErr: "INSTITUTION_KEY_FILE: open"},
		{name: "error - a PEM block of another type", file: pemFile(t, "PUBLIC KEY", pkcs8), wantErr: "neither PRIVATE KEY (PKCS#8) nor EC PRIVATE KEY (SEC1)"},
		{name: "error - a PKCS#8 body under a SEC1 label", file: pemFile(t, "EC PRIVATE KEY", pkcs8), wantErr: "not a SEC1 key"},
		{name: "error - a key on another curve", file: pemFile(t, "PRIVATE KEY", wrongCurve), wantErr: "want P-256"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Load(func(key string) string {
				switch key {
				case "INSTITUTION_KEY_FILE":
					return tt.file
				case "INSTITUTION_RP_ID":
					return "api.example"
				}
				return valid[key]
			})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got.InstitutionKeyGenerated != tt.generated || got.InstitutionKey == nil || got.InstitutionKey.Curve != elliptic.P256() {
				t.Errorf("generated = %v, key = %v, want generated %v and a P-256 key", got.InstitutionKeyGenerated, got.InstitutionKey, tt.generated)
			}
			if tt.wantKey && !got.InstitutionKey.Equal(p256) {
				t.Error("the loaded key is not the file's")
			}
		})
	}
}

func TestLoad_EarlierInstitutionKeys(t *testing.T) {
	newKey := func(curve elliptic.Curve) *ecdsa.PrivateKey {
		t.Helper()
		key, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	encode := func(key *ecdsa.PrivateKey) string {
		t.Helper()
		public, err := signing.EncodePublicKey(&key.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		return public
	}
	current, first, second := newKey(elliptic.P256()), newKey(elliptic.P256()), newKey(elliptic.P256())
	der, err := x509.MarshalPKCS8PrivateKey(current)
	if err != nil {
		t.Fatal(err)
	}
	file := pemFile(t, "PRIVATE KEY", der)

	tests := []struct {
		name    string
		file    string
		earlier string
		want    []*ecdsa.PublicKey
		wantErr string
	}{
		{name: "success - unset", file: file},
		{name: "success - one key", file: file, earlier: encode(first), want: []*ecdsa.PublicKey{&first.PublicKey}},
		{name: "success - two keys in their order", file: file, earlier: encode(second) + " , " + encode(first), want: []*ecdsa.PublicKey{&second.PublicKey, &first.PublicKey}},
		{name: "error - no key file", earlier: encode(first), wantErr: "INSTITUTION_EARLIER_KEYS is set only with INSTITUTION_KEY_FILE"},
		{name: "error - an entry that is no key", file: file, earlier: encode(first) + ",AAAA", wantErr: "INSTITUTION_EARLIER_KEYS entry 2 must be a P-256 public key"},
		{name: "error - an empty entry", file: file, earlier: encode(first) + ",", wantErr: "INSTITUTION_EARLIER_KEYS entry 2 must be a P-256 public key"},
		{name: "error - a key on another curve", file: file, earlier: encode(newKey(elliptic.P384())), wantErr: "want P-256"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Load(func(key string) string {
				switch key {
				case "INSTITUTION_KEY_FILE":
					return tt.file
				case "INSTITUTION_RP_ID":
					return "api.example"
				case "INSTITUTION_EARLIER_KEYS":
					return tt.earlier
				}
				return valid[key]
			})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.EarlierInstitutionKeys, tt.want) {
				t.Errorf("EarlierInstitutionKeys = %v, want %v", got.EarlierInstitutionKeys, tt.want)
			}
		})
	}
}

func TestLoad_InstitutionRPID(t *testing.T) {
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(p256)
	if err != nil {
		t.Fatal(err)
	}
	file := pemFile(t, "PRIVATE KEY", der)

	tests := []struct {
		name    string
		env     map[string]string
		want    string
		wantErr string
	}{
		{name: "success - a key made at start falls back", want: "localhost"},
		{name: "success - a key made at start takes the explicit host", env: map[string]string{"INSTITUTION_RP_ID": " api.example "}, want: "api.example"},
		{name: "success - a key file takes the explicit host", env: map[string]string{"INSTITUTION_KEY_FILE": file, "INSTITUTION_RP_ID": "api.example"}, want: "api.example"},
		{name: "error - a host with a scheme", env: map[string]string{"INSTITUTION_RP_ID": "https://api.example"}, wantErr: "INSTITUTION_RP_ID must be a host"},
		{name: "error - a host with a port", env: map[string]string{"INSTITUTION_RP_ID": "api.example:8443"}, wantErr: "INSTITUTION_RP_ID must be a host"},
		{name: "error - a host with a path", env: map[string]string{"INSTITUTION_RP_ID": "api.example/v1"}, wantErr: "INSTITUTION_RP_ID must be a host"},
		{name: "error - a key file with no host", env: map[string]string{"INSTITUTION_KEY_FILE": file}, wantErr: "INSTITUTION_RP_ID is required with INSTITUTION_KEY_FILE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Load(func(key string) string {
				if v, ok := tt.env[key]; ok {
					return v
				}
				return valid[key]
			})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.InstitutionRPID != tt.want {
				t.Errorf("InstitutionRPID = %q, want %q", got.InstitutionRPID, tt.want)
			}
		})
	}
}
