//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	contract "github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/signing"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/metacensus/service-api-standard/internal/config"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"github.com/metacensus/service-api-standard/internal/server"
)

const (
	rpID   = "wiring.invalid"
	origin = "https://" + rpID
)

// work is the one work the test's provider knows.
var work = &v1.Publication{Doi: "10.1200/jco.2018.79.5780", Pmid: "30348537", Title: "DPYD genotyping"}

// resolver stands in for PubMed, the one seam serviceConfig leaves to a test:
// the process has no provider to configure yet.
type resolver struct{}

func (resolver) Resolve(_ context.Context, doi, pmid string) (*v1.Publication, error) {
	if doi == work.GetDoi() || pmid == work.GetPmid() {
		return proto.Clone(work).(*v1.Publication), nil
	}
	return nil, service.ErrUnresolved
}

// TestServiceConfig serves serviceConfig's composition over a real Postgres:
// an unsigned write needs no signature, and a signed one has its signature
// verified. It fails if the process stops passing Unsigned, or stops passing
// the verifying Store.
func TestServiceConfig(t *testing.T) {
	cfg := serviceConfig(pgtest.Fresh(t), &config.Config{AllowedOrigins: []string{origin}})
	cfg.Resolver = resolver{}
	cfg.BcryptCost = bcrypt.MinCost
	ts := httptest.NewServer(server.New(0, service.New(cfg), slog.New(slog.DiscardHandler)).Handler())
	t.Cleanup(ts.Close)

	me := newParticipant(t)
	user := &v1.User{Name: "Ada", Email: "ada@wiring.invalid", Country: "GB"}
	interp, sig := me.sign(user)
	var session v1.Session
	call(t, ts, "/signup", "", &v1.SignUpRequest{
		Content: user, Password: "correct horse battery staple", Interpretation: interp, PublicKey: me.publicKey, UserSignature: sig,
	}, http.StatusOK, &session)
	token := session.GetToken()

	t.Run("success - an unsigned write carries no signature", func(t *testing.T) {
		var created v1.Publication
		call(t, ts, "/publication", token, &v1.PublicationCreateRequest{Doi: work.GetDoi()}, http.StatusOK, &created)
		if created.GetId() == "" || created.GetPmid() != work.GetPmid() {
			t.Fatalf("created = %v, want the resolved work with an id", &created)
		}
		var got v1.Publication
		call(t, ts, "/publication/"+created.GetId(), token, nil, http.StatusOK, &got)
		if got.GetDoi() != work.GetDoi() {
			t.Errorf("stored doi = %q, want %q", got.GetDoi(), work.GetDoi())
		}
	})

	topic := &v1.Topic{Name: "Elections", Description: "voting reform"}
	create := func(interp *v1.Interpretation, sig *v1.Signature) *v1.TopicCreateRequest {
		return &v1.TopicCreateRequest{Content: topic, Interpretation: interp, UserSignature: sig}
	}

	t.Run("success - a signed write has its signature verified", func(t *testing.T) {
		interp, sig := me.sign(topic)
		call(t, ts, "/topic", token, create(interp, sig), http.StatusOK, &v1.TopicSigned{})
	})

	t.Run("error - a forged signature is refused", func(t *testing.T) {
		forger := newParticipant(t)
		interp, sig := forger.sign(topic)
		sig.KeyId = me.keyID
		call(t, ts, "/topic", token, create(interp, sig), http.StatusBadRequest, nil)
	})

	t.Run("error - a missing signature is refused", func(t *testing.T) {
		call(t, ts, "/topic", token, create(signing.Interpretation(topic), nil), http.StatusBadRequest, nil)
	})
}

// call posts in (a GET when nil) as protojson, requires status, and decodes
// the answer into out when it is non-nil.
func call(t *testing.T, ts *httptest.Server, path, token string, in proto.Message, status int, out proto.Message) {
	t.Helper()
	method, body := http.MethodGet, []byte(nil)
	if in != nil {
		var err error
		if body, err = contract.Marshal(in); err != nil {
			t.Fatalf("marshal %s: %v", path, err)
		}
		method = http.MethodPost
	}
	req, err := http.NewRequest(method, ts.URL+routes.Prefix+path, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	if resp.StatusCode != status {
		t.Fatalf("%s %s: status %d, want %d, body %s", method, path, resp.StatusCode, status, got)
	}
	if out != nil {
		if err := contract.Unmarshal(got, out); err != nil {
			t.Fatalf("decode %s %s: %v", method, path, err)
		}
	}
}

type participant struct {
	t         *testing.T
	key       *ecdsa.PrivateKey
	keyID     string
	publicKey string // as SignUpRequest.public_key carries it
}

func newParticipant(t *testing.T) *participant {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	keyID, err := signing.KeyID(&key.PublicKey)
	if err != nil {
		t.Fatalf("thumbprint key: %v", err)
	}
	publicKey, err := signing.EncodePublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("encode key: %v", err)
	}
	return &participant{t: t, key: key, keyID: keyID, publicKey: publicKey}
}

// sign produces the interpretation and a signature over content, shaped like
// a user-verified passkey assertion.
func (p *participant) sign(content proto.Message) (*v1.Interpretation, *v1.Signature) {
	p.t.Helper()
	interp := signing.Interpretation(content)
	at := timestamppb.Now()
	challenge, err := signing.UserChallenge(content, interp, p.keyID, at)
	if err != nil {
		p.t.Fatalf("compute challenge: %v", err)
	}
	authData := signing.AuthenticatorData(rpID, signing.FlagUP|signing.FlagUV)
	assertion, err := signing.Assert(p.key, challenge, authData, signing.ClientData{Type: signing.TypeGet, Origin: origin})
	if err != nil {
		p.t.Fatalf("assert: %v", err)
	}
	return interp, &v1.Signature{KeyId: p.keyID, Time: at, Assertion: assertion}
}
