//go:build integration

package main

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func TestServiceConfig(t *testing.T) {
	var ncbi []url.Values
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ncbi = append(ncbi, r.URL.Query())
		_, _ = io.WriteString(w, `{"esearchresult":{"idlist":[]}}`)
	}))
	t.Cleanup(fake.Close)
	cfg := serviceConfig(pgtest.Fresh(t), &config.Config{AllowedOrigins: []string{origin}, NCBIAPIKey: "test-key"}, fake.URL)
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

	t.Run("error - an unheld publication reaches PubMed, which does not know it", func(t *testing.T) {
		call(t, ts, "/publication", token, &v1.PublicationCreateRequest{Doi: work.GetDoi()}, http.StatusUnprocessableEntity, nil)
		if len(ncbi) != 1 || ncbi[0].Get("api_key") != "test-key" || ncbi[0].Get("term") != `"`+work.GetDoi()+`"[doi]` {
			t.Errorf("NCBI queries = %v, want one DOI search carrying the key", ncbi)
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
