//go:build artifact

// Package integration exercises the built image, not the handlers.
package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"testing"
	"time"

	contract "github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/protobuf/proto"

	"github.com/metacensus/service-api-standard/internal/signtest"
)

const (
	servicePort = "3001/tcp"

	postgresImage = "postgres:18-alpine"
	// The database's name on the shared network, and its throwaway credentials.
	dbHost = "postgres"
	dbURL  = "postgres://service:service@" + dbHost + ":5432/service?sslmode=disable"

	valkeyImage = "valkey/valkey:9.0.1-alpine"
	// The store's primary and its Sentinel on the shared network, and their
	// throwaway credentials. The Sentinel admits a named user alone.
	valkeyHost       = "valkey"
	sentinelHost     = "sentinel"
	masterSet        = "primary-set"
	valkeyUser       = "service"
	valkeyPassword   = "store-password"
	sentinelUser     = "sentinel"
	sentinelPassword = "sentinel-password"

	rpID   = "integration.invalid"
	origin = "https://" + rpID

	bootTimeout = 90 * time.Second

	// refreshCookieName is go/service's default.
	refreshCookieName = "mc_refresh"
)

// serviceRequest is the container request for the image under test.
func serviceRequest(t *testing.T, env map[string]string, waitFor wait.Strategy) testcontainers.ContainerRequest {
	t.Helper()
	image := os.Getenv("SERVICE_IMAGE")
	if image == "" {
		t.Fatal("SERVICE_IMAGE unset; run make test-artifact")
	}
	return testcontainers.ContainerRequest{
		Image:        image,
		ExposedPorts: []string{servicePort},
		Env:          env,
		WaitingFor:   waitFor,
	}
}

// start runs req, and on failure prints the container's logs before it is
// terminated.
func start(t *testing.T, ctx context.Context, req testcontainers.ContainerRequest) testcontainers.Container {
	t.Helper()
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	if container != nil {
		t.Cleanup(func() {
			if t.Failed() {
				if logs, err := container.Logs(context.Background()); err == nil {
					body, _ := io.ReadAll(logs) //nolint:errcheck // the logs are a best-effort diagnostic
					t.Logf("container logs (%s):\n%s", req.Image, body)
				}
			}
			if err := container.Terminate(context.Background()); err != nil {
				t.Logf("terminate container: %v", err)
			}
		})
	}
	if err != nil {
		t.Fatalf("start container: %v", err)
	}
	return container
}

func newNetwork(t *testing.T, ctx context.Context) string {
	t.Helper()
	net, err := network.New(ctx)
	if err != nil {
		t.Fatalf("create network: %v", err)
	}
	t.Cleanup(func() {
		if err := net.Remove(context.Background()); err != nil {
			t.Logf("remove network: %v", err)
		}
	})
	return net.Name
}

func startPostgres(t *testing.T, ctx context.Context, netName string) {
	t.Helper()
	start(t, ctx, testcontainers.ContainerRequest{
		Image: postgresImage,
		Env: map[string]string{
			"POSTGRES_USER":     "service",
			"POSTGRES_PASSWORD": "service",
			"POSTGRES_DB":       "service",
		},
		Networks:       []string{netName},
		NetworkAliases: map[string][]string{netName: {dbHost}},
		// The image starts a temporary server to initialise, then restarts:
		// ready is the second time it says so.
		WaitingFor: wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(bootTimeout),
	})
}

// startValkey runs the store's primary and a Sentinel watching it on netName.
func startValkey(t *testing.T, ctx context.Context, netName string) {
	t.Helper()
	start(t, ctx, testcontainers.ContainerRequest{
		Image: valkeyImage,
		// The primary, like the Sentinel, admits a named user alone.
		Cmd:            []string{"valkey-server", "--user", "default", "off", "--user", valkeyUser, "on", ">" + valkeyPassword, "~*", "&*", "+@all"},
		Networks:       []string{netName},
		NetworkAliases: map[string][]string{netName: {valkeyHost}},
		WaitingFor:     wait.ForLog("Ready to accept connections").WithStartupTimeout(bootTimeout),
	})
	conf := fmt.Sprintf("port 26379\nuser default off\nuser %s on >%s +@all\n"+
		"sentinel resolve-hostnames yes\nsentinel announce-hostnames yes\n"+
		"sentinel monitor %s %s 6379 1\nsentinel auth-user %s %s\nsentinel auth-pass %s %s\n",
		sentinelUser, sentinelPassword, masterSet, valkeyHost, masterSet, valkeyUser, masterSet, valkeyPassword)
	start(t, ctx, testcontainers.ContainerRequest{
		Image:          valkeyImage,
		Cmd:            []string{"sh", "-c", "printf '" + conf + "' > /tmp/sentinel.conf && exec valkey-sentinel /tmp/sentinel.conf"},
		Networks:       []string{netName},
		NetworkAliases: map[string][]string{netName: {sentinelHost}},
		WaitingFor:     wait.ForLog("+monitor master " + masterSet).WithStartupTimeout(bootTimeout),
	})
}

// valkeyEnv is the environment that reaches startValkey's store.
var valkeyEnv = map[string]string{
	"VALKEY_SENTINELS":         sentinelHost + ":26379",
	"VALKEY_MASTER_SET":        masterSet,
	"VALKEY_USER":              valkeyUser,
	"VALKEY_PASSWORD":          valkeyPassword,
	"VALKEY_SENTINEL_USER":     sentinelUser,
	"VALKEY_SENTINEL_PASSWORD": sentinelPassword,
}

// TestRefusesToBoot: a service that serves against no database or no Valkey
// would answer every request with a 5xx, so it must fail at startup instead.
func TestRefusesToBoot(t *testing.T) {
	cases := []struct {
		name     string
		env      map[string]string
		postgres bool   // the service boots on a network holding a Postgres
		log      string // what the refusal names, when set
	}{
		{name: "error - no DATABASE_URL", env: map[string]string{}},
		{name: "error - Postgres unreachable", env: map[string]string{
			"DATABASE_URL":    "postgres://service:service@127.0.0.1:1/service?sslmode=disable&connect_timeout=3",
			"ALLOWED_ORIGINS": origin, "TRUSTED_PROXY_HOPS": "1", "VALKEY_SENTINELS": "127.0.0.1:1", "VALKEY_MASTER_SET": masterSet,
		}},
		{name: "error - Valkey unreachable", postgres: true, log: "valkey: connect", env: map[string]string{
			"DATABASE_URL":    dbURL,
			"ALLOWED_ORIGINS": origin, "TRUSTED_PROXY_HOPS": "1", "VALKEY_SENTINELS": "127.0.0.1:1", "VALKEY_MASTER_SET": masterSet,
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			req := serviceRequest(t, tc.env, wait.ForExit().WithExitTimeout(bootTimeout))
			if tc.postgres {
				netName := newNetwork(t, ctx)
				startPostgres(t, ctx, netName)
				req.Networks = []string{netName}
			}
			container := start(t, ctx, req)

			state, err := container.State(ctx)
			if err != nil {
				t.Fatalf("container state: %v", err)
			}
			if state.ExitCode == 0 {
				t.Errorf("exit code = 0, want non-zero")
			}
			if tc.log != "" {
				logs, err := container.Logs(ctx)
				if err != nil {
					t.Fatalf("container logs: %v", err)
				}
				defer logs.Close()
				if body, _ := io.ReadAll(logs); !bytes.Contains(body, []byte(tc.log)) { //nolint:errcheck // a short read fails the check below
					t.Errorf("logs = %s, want %q", body, tc.log)
				}
			}
		})
	}
}

// startService runs the image on netName against the shared Postgres and
// Valkey and returns a client for it.
func startService(t *testing.T, ctx context.Context, netName string) *client {
	t.Helper()
	env := map[string]string{"DATABASE_URL": dbURL, "ALLOWED_ORIGINS": origin, "TRUSTED_PROXY_HOPS": "1"}
	maps.Copy(env, valkeyEnv)
	req := serviceRequest(t, env, wait.ForHTTP("/healthz").WithPort(servicePort).WithStartupTimeout(bootTimeout))
	req.Networks = []string{netName}
	container := start(t, ctx, req)

	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("container host: %v", err)
	}
	port, err := container.MappedPort(ctx, servicePort)
	if err != nil {
		t.Fatalf("mapped port: %v", err)
	}
	return &client{t: t, base: fmt.Sprintf("http://%s:%s", host, port.Port()), container: container}
}

// signUp enrolls Ada and returns the session's access token and the refresh
// token the service sets as a cookie.
func signUp(t *testing.T, api *client, me *signtest.Participant) (user *v1.User, access, refresh string) {
	t.Helper()
	user = &v1.User{Name: "Ada", Email: "ada@integration.invalid", Country: "GB"}
	interp, sig := me.Sign(user)
	body, err := contract.Marshal(&v1.SignUpRequest{
		Content:        user,
		Interpretation: interp,
		PublicKey:      me.PublicKey,
		UserSignature:  sig,
		CredentialId:   testCredentialID,
		UserHandle:     testUserHandle,
	})
	if err != nil {
		t.Fatalf("marshal sign-up: %v", err)
	}
	status, header, got := api.exchange(http.MethodPost, routes.Prefix+"/signup", "", "", body)
	if status != http.StatusOK {
		t.Fatalf("sign-up: status %d, body %s", status, got)
	}
	var session v1.Session
	if err := contract.Unmarshal(got, &session); err != nil {
		t.Fatalf("decode sign-up: %v", err)
	}
	return user, session.GetToken(), refreshCookie(t, header)
}

// refreshCookie is the refresh token the response sets.
func refreshCookie(t *testing.T, header http.Header) string {
	t.Helper()
	for _, c := range (&http.Response{Header: header}).Cookies() {
		if c.Name == refreshCookieName && c.Value != "" {
			return c.Value
		}
	}
	t.Fatalf("no %s cookie in %v", refreshCookieName, header)
	return ""
}

// TestServes boots the image against a real Postgres and Valkey and drives
// the API over HTTP. The journey only works if migrations ran at boot.
func TestServes(t *testing.T) {
	ctx := context.Background()
	netName := newNetwork(t, ctx)
	startPostgres(t, ctx, netName)
	startValkey(t, ctx, netName)

	api := startService(t, ctx, netName)

	t.Run("success - the liveness probe answers", func(t *testing.T) {
		status, _ := api.send(http.MethodGet, "/healthz", "", nil)
		if status != http.StatusOK {
			t.Errorf("status = %d, want 200", status)
		}
	})

	t.Run("error - the API refuses a caller with no session", func(t *testing.T) {
		status, _ := api.send(http.MethodGet, routes.Prefix+"/self", "", nil)
		if status != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", status)
		}
	})

	t.Run("error - a key request no one made is absent, from the store the service holds them in", func(t *testing.T) {
		status, _ := api.send(http.MethodGet, routes.Prefix+"/key-request/"+base64.RawURLEncoding.EncodeToString(make([]byte, 32)), "", nil)
		if status != http.StatusNotFound {
			t.Errorf("status = %d, want 404", status)
		}
	})

	t.Run("success - sign up, then a topic, a prop and a vote", func(t *testing.T) {
		me := signtest.New(t, rpID, origin)

		user, token, _ := signUp(t, api, me)
		if token == "" {
			t.Fatal("sign-up returned no access token")
		}

		var self v1.UserSigned
		api.call(http.MethodGet, "/self", token, nil, &self)
		if self.GetContent().GetEmail() != user.GetEmail() {
			t.Fatalf("self email = %q, want %q", self.GetContent().GetEmail(), user.GetEmail())
		}

		topic := &v1.Topic{Name: "Elections", Description: "voting reform"}
		interp, sig := me.Sign(topic)
		var topicRec v1.TopicSigned
		api.call(http.MethodPost, "/topic", token, &v1.TopicCreateRequest{
			Content: topic, Interpretation: interp, UserSignature: sig,
		}, &topicRec)
		topicID := topicRec.GetId()

		prop := &v1.Prop{TopicId: topicID, Type: v1.Prop_Statement, Description: "ranked choice"}
		interp, sig = me.Sign(prop)
		var propRec v1.PropSigned
		api.call(http.MethodPost, "/topic/"+topicID+"/prop", token, &v1.PropCreateRequest{
			TopicId: topicID, Content: prop, Interpretation: interp, UserSignature: sig,
		}, &propRec)
		propID := propRec.GetId()

		votePath := "/topic/" + topicID + "/prop/" + propID + "/vote"
		vote := &v1.Vote{TopicId: topicID, PropId: propID, UserId: self.GetId(), Position: v1.Vote_For}
		interp, sig = me.Sign(vote)
		api.call(http.MethodPost, votePath, token, &v1.VoteSetRequest{
			TopicId: topicID, PropId: propID, Content: vote, Interpretation: interp, UserSignature: sig,
		}, &v1.VoteSigned{})

		var votes v1.VoteList
		api.call(http.MethodGet, votePath, token, nil, &votes)
		if len(votes.GetItems()) != 1 {
			t.Fatalf("votes = %d, want 1", len(votes.GetItems()))
		}
		got := votes.GetItems()[0].GetContent()
		if got.GetUserId() != self.GetId() || got.GetPosition() != v1.Vote_For {
			t.Errorf("vote = %v, want a For vote by %s", got, self.GetId())
		}
	})
}

// TestSessionSurvivesRestart: sessions live in Valkey, so a fresh service on
// the same store resolves and rotates what the first one issued.
func TestSessionSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	netName := newNetwork(t, ctx)
	startPostgres(t, ctx, netName)
	startValkey(t, ctx, netName)

	a := startService(t, ctx, netName)
	_, access, refresh := signUp(t, a, signtest.New(t, rpID, origin))
	if err := a.container.Terminate(ctx); err != nil {
		t.Fatalf("terminate the first service: %v", err)
	}

	b := startService(t, ctx, netName)
	if status, body := b.send(http.MethodGet, routes.Prefix+"/self", access, nil); status != http.StatusOK {
		t.Fatalf("/self with the old access token = %d, body %s, want 200", status, body)
	}

	status, header, body := b.exchange(http.MethodPost, routes.Prefix+"/refresh", "", refresh, []byte("{}"))
	if status != http.StatusOK {
		t.Fatalf("refresh with the old refresh token = %d, body %s, want 200", status, body)
	}
	var next v1.Session
	if err := contract.Unmarshal(body, &next); err != nil {
		t.Fatalf("decode refresh: %v", err)
	}
	if next.GetToken() == "" || refreshCookie(t, header) == refresh {
		t.Fatalf("refresh returned the pair %q, %q, want a new one", next.GetToken(), refreshCookie(t, header))
	}

	if status, _, _ := b.exchange(http.MethodPost, routes.Prefix+"/refresh", "", refresh, []byte("{}")); status != http.StatusUnauthorized {
		t.Errorf("the old refresh token again = %d, want 401", status)
	}
	if status, body := b.send(http.MethodGet, routes.Prefix+"/self", next.GetToken(), nil); status != http.StatusOK {
		t.Errorf("/self with the new access token = %d, body %s, want 200", status, body)
	}
}

type client struct {
	t         *testing.T
	base      string
	container testcontainers.Container
}

func (c *client) send(method, path, token string, body []byte) (int, []byte) {
	c.t.Helper()
	status, _, out := c.exchange(method, path, token, "", body)
	return status, out
}

// exchange is send with a refresh cookie out and the response headers back.
func (c *client) exchange(method, path, token, refresh string, body []byte) (int, http.Header, []byte) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		c.t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if refresh != "" {
		req.AddCookie(&http.Cookie{Name: refreshCookieName, Value: refresh})
	}
	resp, err := (&http.Client{}).Do(req) // bounded by the request's context
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("read %s %s: %v", method, path, err)
	}
	return resp.StatusCode, resp.Header, out
}

// call sends in as protojson, requires 200, decodes into out.
func (c *client) call(method, path, token string, in, out proto.Message) {
	c.t.Helper()
	var body []byte
	if in != nil {
		var err error
		if body, err = contract.Marshal(in); err != nil {
			c.t.Fatalf("marshal %s %s: %v", method, path, err)
		}
	}
	status, got := c.send(method, routes.Prefix+path, token, body)
	if status != http.StatusOK {
		c.t.Fatalf("%s %s: status %d, body %s", method, path, status, got)
	}
	if err := contract.Unmarshal(got, out); err != nil {
		c.t.Fatalf("decode %s %s: %v", method, path, err)
	}
}

// A passkey's credential id and the account's user handle, base64url as
// SignUpRequest carries them; the handle decodes to 1 to 64 bytes.
const (
	testCredentialID = "dGVzdC1jcmVkZW50aWFs"
	testUserHandle   = "dGVzdC11c2VyLWhhbmRsZQ"
)
