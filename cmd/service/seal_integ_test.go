//go:build integration

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/proto"

	"github.com/metacensus/service-api-standard/internal/config"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"github.com/metacensus/service-api-standard/internal/server"
	"github.com/metacensus/service-api-standard/internal/signtest"
	"github.com/metacensus/service-api-standard/internal/valkeytest"
)

func digest(hex string) string { return "sha256:" + strings.Repeat(hex, 64) }

// A finished run is sealed with the key the service serves, a change to any
// record of it fails that record's entry, and a run still open is not sealed.
// The configuration is the one a deployment without INSTITUTION_KEY_FILE loads, so the
// key is the one made at start.
func TestRunSeal(t *testing.T) {
	load := func(institution map[string]string) *config.Config {
		t.Helper()
		env := map[string]string{"DATABASE_URL": "postgres://unused", "ALLOWED_ORIGINS": origin, "TRUSTED_PROXY_HOPS": "1", "VALKEY_SENTINELS": "unused:26379", "VALKEY_MASTER_SET": "unused"}
		maps.Copy(env, institution)
		cfg, err := config.Load(func(key string) string { return env[key] })
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := load(nil)
	ncbi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "efetch.fcgi") {
			_, _ = io.WriteString(w, efetch)
			return
		}
		_, _ = io.WriteString(w, `{"esearchresult":{"idlist":["`+workPMID.GetValue()+`"]}}`)
	}))
	t.Cleanup(ncbi.Close)
	pool, valkeyClient := pgtest.Fresh(t), valkeytest.Client(t)
	serve := func(cfg *config.Config) *httptest.Server {
		svc := serviceConfig(pool, valkeyClient, cfg, ncbi.URL, "http://doi.invalid", slog.New(slog.DiscardHandler))
		ts := httptest.NewServer(server.New(0, api(svc, nil, nil, nil, nil, nil, slog.New(slog.DiscardHandler)), slog.New(slog.DiscardHandler)).Handler())
		t.Cleanup(ts.Close)
		return ts
	}
	ts := serve(cfg)

	me := signtest.New(t, rpID, origin)
	user := &v1.User{Name: "Ada", Email: "ada@seal.invalid", Country: "GB"}
	interp, sig := me.Sign(user)
	var session v1.Session
	call(t, ts, "/signup", "", &v1.SignUpRequest{
		Content: user, Interpretation: interp, PublicKey: me.PublicKey, UserSignature: sig, CredentialId: testCredentialID, UserHandle: testUserHandle,
	}, http.StatusOK, &session)
	token := session.GetToken()

	topic := &v1.Topic{Name: "DPYD"}
	interp, sig = me.Sign(topic)
	var held v1.TopicSigned
	call(t, ts, "/topic", token, &v1.TopicCreateRequest{Content: topic, Interpretation: interp, UserSignature: sig}, http.StatusOK, &held)
	var pub v1.Publication
	call(t, ts, "/publication", token, &v1.PublicationCreateRequest{Identifier: workDOI}, http.StatusOK, &pub)
	var heldPaper v1.Paper
	call(t, ts, "/topic/"+held.GetId()+"/paper", token, &v1.PaperCreateRequest{TopicId: held.GetId(), PublicationId: pub.GetId()}, http.StatusOK, &heldPaper)

	topicID, paperID := held.GetId(), heldPaper.GetId()
	runPath := func(runID, rest string) string { return "/topic/" + topicID + "/run/" + url.PathEscape(runID) + rest }
	// openRun records a run on srv with its result and per-paper review set, which leaves it open.
	openRun := func(srv *httptest.Server, name string) *v1.Run {
		var run v1.Run
		call(t, srv, "/topic/"+topicID+"/run", token, &v1.RunCreateRequest{
			TopicId: topicID, Name: name,
			Engine: &v1.RunEngine{Name: "engine", Version: "abc123", SourceSha256: digest("a")},
			Roles:  []*v1.RunRole{{Name: "extractor", Model: &v1.Model{Provider: "anthropic", Name: "m"}, PromptSha256: digest("b")}},
			Papers: []*v1.RunPaper{{PaperId: paperID, InputSha256: digest("c"), Outcome: v1.RunPaper_Extracted}},
			Frames: []*v1.RunFrame{{Version: "s001", Sha256: digest("f"), Entities: []*v1.RunFrame_Entity{{
				Name: "batch", Key: []string{"label"},
				Fields: []*v1.RunFrame_Field{{Name: "label", Type: "string"}, {Name: "material", Type: "string", Vocabulary: "batch.material"}},
			}}}},
		}, http.StatusOK, &run)
		call(t, srv, runPath(run.GetId(), "/vocabulary"), token, &v1.VocabularyCreateRequest{
			TopicId: topicID, RunId: run.GetId(), Name: "batch.material", Version: "v001", Sha256: digest("7"),
			Entries: []*v1.VocabularyEntry{{Id: "foil", Label: "Metal foil", Status: v1.VocabularyEntry_Active}},
		}, http.StatusOK, &v1.Vocabulary{})
		var result v1.Result
		call(t, srv, runPath(run.GetId(), "/result"), token, &v1.ResultCreateRequest{
			TopicId: topicID, RunId: run.GetId(), PaperId: paperID, SchemaVersion: "s001",
			Evidence: []*v1.ResultEvidence{{Key: "counts", Kind: v1.ResultEvidence_Quote, Text: "Batch A, AL-10"}},
			Rows: []*v1.ResultRow{{Entity: "batch", Key: "batch/1", Cells: []*v1.ResultCell{
				{Field: "label", Values: []*v1.Value{{Kind: v1.Value_Text, Text: "A"}}, EvidenceKeys: []string{"counts"}},
				{Field: "material", Values: []*v1.Value{{Kind: v1.Value_Term, Term: &v1.ValueTerm{Vocabulary: "batch.material", Id: "foil", Printed: "AL-10"}}}, EvidenceKeys: []string{"counts"}},
			}}},
		}, http.StatusOK, &result)
		call(t, srv, runPath(run.GetId(), "/review-set"), token, &v1.ReviewSetCreateRequest{TopicId: topicID, RunId: run.GetId(), PaperId: paperID, ReviewItems: []*v1.ReviewItem{
			{Key: `["value","batch/1","label"]`, Kind: "value", Covers: []*v1.ReviewItem_Claim{{RowKey: "batch/1", Field: "label"}}},
		}}, http.StatusOK, &v1.ReviewSet{})
		return &run
	}
	run := openRun(ts, "seal-r1")
	var open v1.Run
	call(t, ts, runPath(run.GetId(), ""), token, nil, http.StatusOK, &open)
	if open.GetSeal() != nil {
		t.Fatalf("a run with no run-wide review set holds a seal: %v", open.GetSeal())
	}
	call(t, ts, runPath(run.GetId(), "/review-set"), token, &v1.ReviewSetCreateRequest{TopicId: topicID, RunId: run.GetId(), ReviewItems: []*v1.ReviewItem{
		{Key: `["vocabEntry","material","foil"]`, Kind: "vocabEntry", Covers: []*v1.ReviewItem_Claim{{RowKey: "batch/1", Field: "material"}}},
	}}, http.StatusOK, &v1.ReviewSet{})

	var sealed v1.Run
	call(t, ts, runPath(run.GetId(), ""), token, nil, http.StatusOK, &sealed)
	seal := sealed.GetSeal()
	if seal == nil {
		t.Fatal("a finished run holds no seal")
	}
	var listed v1.RunList
	call(t, ts, "/topic/"+topicID+"/run", token, nil, http.StatusOK, &listed)
	if len(listed.GetItems()) != 1 || !proto.Equal(listed.GetItems()[0].GetSeal(), seal) {
		t.Errorf("ListRuns = %v, want the sealed run", &listed)
	}

	var keys v1.InstitutionKeyList
	call(t, ts, "/institution/key", "", nil, http.StatusOK, &keys)
	if len(keys.GetItems()) != 1 {
		t.Fatalf("ListInstitutionKeys = %v, want the one key", &keys)
	}
	pubKey, err := signing.DecodePublicKey(keys.GetItems()[0].GetPublicKey())
	if err != nil {
		t.Fatal(err)
	}
	if keys.GetItems()[0].GetKeyId() != seal.GetInstitutionalSignature().GetKeyId() {
		t.Errorf("served key %s, the seal names %s", keys.GetItems()[0].GetKeyId(), seal.GetInstitutionalSignature().GetKeyId())
	}
	if err := signing.VerifyUser(pubKey, seal.GetContent(), seal.GetInterpretation(), seal.GetInstitutionalSignature(), signing.SealPolicy()); err != nil {
		t.Fatalf("the seal does not verify under the served key: %v", err)
	}

	authData, err := base64.RawURLEncoding.DecodeString(seal.GetInstitutionalSignature().GetAssertion().GetAuthenticatorData())
	if err != nil || len(authData) < sha256.Size {
		t.Fatalf("the seal's authenticator data = %q, err %v", seal.GetInstitutionalSignature().GetAssertion().GetAuthenticatorData(), err)
	}
	if want := sha256.Sum256([]byte(cfg.InstitutionRPID)); !bytes.Equal(authData[:sha256.Size], want[:]) {
		t.Errorf("the seal's rpIdHash is not sha256(%q)", cfg.InstitutionRPID)
	}

	var results v1.ResultList
	call(t, ts, runPath(run.GetId(), "/result"), token, nil, http.StatusOK, &results)
	var stored v1.Result
	call(t, ts, runPath(run.GetId(), "/result/"+results.GetItems()[0].GetId()), token, nil, http.StatusOK, &stored)
	// The seal commits to exactly the records the service serves.
	var served v1.ReviewSetList
	call(t, ts, runPath(run.GetId(), "/review-set"), token, nil, http.StatusOK, &served)
	var vocabularies v1.VocabularyList
	call(t, ts, runPath(run.GetId(), "/vocabulary"), token, nil, http.StatusOK, &vocabularies)
	wantSet, err := store.RunSealSet(&sealed, []*v1.Result{&stored}, vocabularies.GetItems(), served.GetItems())
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(seal.GetContent(), wantSet) {
		t.Errorf("the seal commits to %v, want the served records' %v", seal.GetContent(), wantSet)
	}

	// The seal's entry for the result is its digest as stored; a changed result digests otherwise.
	sealedDigest := func() string {
		for _, e := range seal.GetContent().GetEntries() {
			if e.GetContentType() == string(stored.ProtoReflect().Descriptor().FullName()) && e.GetId() == stored.GetId() {
				return e.GetSha256()
			}
		}
		t.Fatalf("the seal holds no entry for result %s", stored.GetId())
		return ""
	}()
	digestOf := func(r *v1.Result) string {
		leaf, err := signing.Leaf(r)
		if err != nil {
			t.Fatal(err)
		}
		return leaf
	}
	if got := digestOf(&stored); got != sealedDigest {
		t.Errorf("the stored result digests to %s, its entry holds %s", got, sealedDigest)
	}
	changed := proto.Clone(&stored).(*v1.Result)
	changed.Rows[0].Cells[0].Values[0].Text = "B"
	if got := digestOf(changed); got == sealedDigest {
		t.Errorf("a changed result still digests to its sealed entry %s", sealedDigest)
	}

	t.Run("error - a run already finished takes no run-wide set again", func(t *testing.T) {
		call(t, ts, runPath(run.GetId(), "/review-set"), token, &v1.ReviewSetCreateRequest{TopicId: topicID, RunId: run.GetId(), ReviewItems: []*v1.ReviewItem{
			{Key: `["vocabEntry","material","other"]`, Kind: "vocabEntry"},
		}}, http.StatusConflict, nil)
	})

	t.Run("success - the seal verifies after its key is replaced and listed as earlier", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(t.TempDir(), "key.pem")
		if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		restarted := serve(load(map[string]string{
			"INSTITUTION_KEY_FILE": file, "INSTITUTION_RP_ID": cfg.InstitutionRPID, "INSTITUTION_EARLIER_KEYS": keys.GetItems()[0].GetPublicKey(),
		}))

		currentID, err := signing.KeyID(&key.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		var served v1.InstitutionKeyList
		call(t, restarted, "/institution/key", "", nil, http.StatusOK, &served)
		if len(served.GetItems()) != 2 || served.GetItems()[0].GetKeyId() != currentID {
			t.Fatalf("ListInstitutionKeys = %v, want the current key %s, then the earlier one", &served, currentID)
		}
		var run v1.Run
		call(t, restarted, runPath(sealed.GetId(), ""), token, nil, http.StatusOK, &run)
		seal := run.GetSeal()
		earlier := served.GetItems()[1]
		if earlier.GetKeyId() != seal.GetInstitutionalSignature().GetKeyId() {
			t.Fatalf("the earlier key is served as %s, the seal names %s", earlier.GetKeyId(), seal.GetInstitutionalSignature().GetKeyId())
		}
		pub, err := signing.DecodePublicKey(earlier.GetPublicKey())
		if err != nil {
			t.Fatal(err)
		}
		if err := signing.VerifyUser(pub, seal.GetContent(), seal.GetInterpretation(), seal.GetInstitutionalSignature(), signing.SealPolicy()); err != nil {
			t.Errorf("the seal does not verify under the earlier key: %v", err)
		}

		// A run finished after the replacement is sealed with the current key alone.
		fresh := openRun(restarted, "seal-r2")
		call(t, restarted, runPath(fresh.GetId(), "/review-set"), token, &v1.ReviewSetCreateRequest{TopicId: topicID, RunId: fresh.GetId(), ReviewItems: []*v1.ReviewItem{
			{Key: `["vocabEntry","material","foil"]`, Kind: "vocabEntry", Covers: []*v1.ReviewItem_Claim{{RowKey: "batch/1", Field: "material"}}},
		}}, http.StatusOK, &v1.ReviewSet{})
		var finished v1.Run
		call(t, restarted, runPath(fresh.GetId(), ""), token, nil, http.StatusOK, &finished)
		freshSeal := finished.GetSeal()
		if freshSeal == nil {
			t.Fatal("the run finished after the replacement holds no seal")
		}
		if got := finished.GetSeal().GetInstitutionalSignature().GetKeyId(); got != currentID {
			t.Errorf("a run finished after the replacement is sealed with %s, want the current key %s", got, currentID)
		}
		if err := signing.VerifyUser(&key.PublicKey, freshSeal.GetContent(), freshSeal.GetInterpretation(), freshSeal.GetInstitutionalSignature(), signing.SealPolicy()); err != nil {
			t.Errorf("the seal does not verify under the current key: %v", err)
		}
	})
}
