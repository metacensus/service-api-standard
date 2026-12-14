//go:build integration

package main

import (
	"bytes"
	"context"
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

	"github.com/metacensus/service-api-standard/internal/config"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"github.com/metacensus/service-api-standard/internal/server"
	"github.com/metacensus/service-api-standard/internal/signtest"
)

const (
	rpID   = "wiring.invalid"
	origin = "https://" + rpID
)

var work = &v1.Publication{Doi: "10.1200/jco.2018.79.5780", Pmid: "30348537", Title: "DPYD genotyping"}

type resolver struct{}

func (resolver) Resolve(_ context.Context, doi, pmid string) (*v1.Publication, error) {
	if doi == work.GetDoi() || pmid == work.GetPmid() {
		return proto.Clone(work).(*v1.Publication), nil
	}
	return nil, service.ErrUnresolved
}

func TestServiceConfig(t *testing.T) {
	cfg := serviceConfig(pgtest.Fresh(t), &config.Config{AllowedOrigins: []string{origin}})
	cfg.Resolver = resolver{}
	cfg.BcryptCost = bcrypt.MinCost
	ts := httptest.NewServer(server.New(0, service.New(cfg), slog.New(slog.DiscardHandler)).Handler())
	t.Cleanup(ts.Close)

	me := signtest.New(t, rpID, origin)
	user := &v1.User{Name: "Ada", Email: "ada@wiring.invalid", Country: "GB"}
	interp, sig := me.Sign(user)
	var session v1.Session
	call(t, ts, "/signup", "", &v1.SignUpRequest{
		Content: user, Password: "correct horse battery staple", Interpretation: interp, PublicKey: me.PublicKey, UserSignature: sig,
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
		interp, sig := me.Sign(topic)
		call(t, ts, "/topic", token, create(interp, sig), http.StatusOK, &v1.TopicSigned{})
	})

	t.Run("error - a forged signature is refused", func(t *testing.T) {
		forger := signtest.New(t, rpID, origin)
		interp, sig := forger.Sign(topic)
		sig.KeyId = me.KeyID
		call(t, ts, "/topic", token, create(interp, sig), http.StatusBadRequest, nil)
	})

	t.Run("error - a missing signature is refused", func(t *testing.T) {
		call(t, ts, "/topic", token, create(signing.Interpretation(topic), nil), http.StatusBadRequest, nil)
	})
}

// call is a GET when in is nil.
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
