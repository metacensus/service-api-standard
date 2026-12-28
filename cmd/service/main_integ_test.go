//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/metacensus/library-api/go/auth"
	contract "github.com/metacensus/library-api/go/contract"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/signing"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/metacensus/service-api-standard/internal/config"
	"github.com/metacensus/service-api-standard/internal/objectstore/s3test"
	"github.com/metacensus/service-api-standard/internal/postgres/pgtest"
	"github.com/metacensus/service-api-standard/internal/server"
	"github.com/metacensus/service-api-standard/internal/signtest"
	"github.com/metacensus/service-api-standard/internal/valkeytest"
	"github.com/metacensus/service-api-standard/internal/worker"
)

const (
	rpID   = "wiring.invalid"
	origin = "https://" + rpID
)

// efetch is the NCBI record for work.
const efetch = `<PubmedArticleSet><PubmedArticle><MedlineCitation><PMID>30348537</PMID><Article><ArticleTitle>DPYD genotyping</ArticleTitle><ELocationID EIdType="doi" ValidYN="Y">10.1200/jco.2018.79.5780</ELocationID></Article></MedlineCitation></PubmedArticle></PubmedArticleSet>`

var (
	workDOI  = &v1.Identifier{Scheme: v1.Identifier_Doi, Value: "10.1200/jco.2018.79.5780"}
	workPMID = &v1.Identifier{Scheme: v1.Identifier_Pmid, Value: "30348537"}
)

// holds reports whether p lists id among its identifiers.
func holds(p *v1.Publication, id *v1.Identifier) bool {
	return slices.ContainsFunc(p.GetIdentifiers(), func(have *v1.Identifier) bool { return proto.Equal(have, id) })
}

// holdPaper adds the work's paper to the topic and answers its id.
func holdPaper(t *testing.T, ts *httptest.Server, token, topicID string) string {
	t.Helper()
	var pub v1.Publication
	call(t, ts, "/publication", token, &v1.PublicationCreateRequest{Identifier: workDOI}, http.StatusOK, &pub)
	var paper v1.Paper
	call(t, ts, "/topic/"+topicID+"/paper", token, &v1.PaperCreateRequest{TopicId: topicID, PublicationId: pub.GetId()}, http.StatusOK, &paper)
	return paper.GetId()
}

// holdRun creates the run an analysis spec selects from: the spec checks
// refuse a selection that names no run the topic holds.
func holdRun(t *testing.T, ts *httptest.Server, token, topicID string) *v1.Run {
	t.Helper()
	var run v1.Run
	call(t, ts, "/topic/"+topicID+"/run", token, &v1.RunCreateRequest{
		TopicId: topicID, Name: "synthetic-r1",
		Engine: &v1.RunEngine{Name: "engine", Version: "abc123", SourceSha256: digest("a")},
		Roles:  []*v1.RunRole{{Name: "extractor", Model: &v1.Model{Provider: "anthropic", Name: "m"}, PromptSha256: digest("b")}},
		Papers: []*v1.RunPaper{{PaperId: holdPaper(t, ts, token, topicID), InputSha256: digest("c"), Outcome: v1.RunPaper_Extracted}},
		Frames: []*v1.RunFrame{{Version: "s001", Sha256: digest("f"), Entities: []*v1.RunFrame_Entity{{
			Name: "arm", Key: []string{"label"},
			Fields: []*v1.RunFrame_Field{
				{Name: "label", Type: "string"},
				{Name: "outcome", Type: "string", Vocabulary: "arm.value"},
				{Name: "exposure", Type: "string", Vocabulary: "arm.value"},
				{Name: "comparator", Type: "string", Vocabulary: "arm.value"},
			},
		}}}},
	}, http.StatusOK, &run)
	call(t, ts, "/topic/"+topicID+"/run/"+url.PathEscape(run.GetId())+"/vocabulary", token, &v1.VocabularyCreateRequest{
		TopicId: topicID, RunId: run.GetId(), Name: "arm.value", Version: "v001", Sha256: digest("7"),
		Entries: []*v1.VocabularyEntry{{Id: "yes", Label: "Yes", Status: v1.VocabularyEntry_Active}},
	}, http.StatusOK, &v1.Vocabulary{})
	return &run
}

func selection(run *v1.Run) *v1.AnalysisSelection {
	in := func(field string) *v1.AnalysisFilter {
		return &v1.AnalysisFilter{Field: field, Operator: v1.AnalysisFilter_In, Values: []string{"yes"}}
	}
	return &v1.AnalysisSelection{
		RunId: run.GetId(), SchemaVersion: "s001",
		Outcome: in("outcome"), Exposure: in("exposure"), Comparator: in("comparator"), Measure: v1.AnalysisMeasure_OddsRatio,
	}
}

// pooled names one study of a paper the run holds, so a spec's analysis has something to pool.
func pooled(run *v1.Run) *v1.AnalysisComparability {
	return &v1.AnalysisComparability{Studies: []*v1.AnalysisComparability_Study{{PaperId: run.GetPapers()[0].GetPaperId()}}}
}

func TestServiceConfig(t *testing.T) {
	var mu sync.Mutex
	var ncbi []url.Values
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		ncbi = append(ncbi, q)
		mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "efetch.fcgi"):
			_, _ = io.WriteString(w, efetch)
		case strings.Contains(q.Get("term"), workDOI.GetValue()):
			_, _ = io.WriteString(w, `{"esearchresult":{"idlist":["`+workPMID.GetValue()+`"]}}`)
		default:
			_, _ = io.WriteString(w, `{"esearchresult":{"idlist":[]}}`)
		}
	}))
	t.Cleanup(fake.Close)
	var doiPaths []string
	doiFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		doiPaths = append(doiPaths, r.URL.Path)
		mu.Unlock()
		http.NotFound(w, r)
	}))
	t.Cleanup(doiFake.Close)
	institution, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pool, sessions := pgtest.Fresh(t), valkeytest.Client(t)
	cfg := serviceConfig(pool, sessions, &config.Config{AllowedOrigins: []string{origin}, NCBIAPIKey: "test-key", InstitutionKey: institution, InstitutionRPID: rpID}, fake.URL, doiFake.URL, slog.New(slog.DiscardHandler))
	client, bucket := s3test.Bucket(t)
	filesBucket(&cfg, pool, &config.Config{FilesBucket: bucket}, client)
	ts := httptest.NewServer(server.New(0, api(cfg, nil, nil, nil, nil, nil, slog.New(slog.DiscardHandler)), slog.New(slog.DiscardHandler)).Handler())
	t.Cleanup(ts.Close)

	me := signtest.New(t, rpID, origin)
	user := &v1.User{Name: "Ada", Email: "ada@wiring.invalid", Country: "GB"}
	interp, sig := me.Sign(user)
	var session v1.Session
	call(t, ts, "/signup", "", &v1.SignUpRequest{
		Content: user, Interpretation: interp, PublicKey: me.PublicKey, UserSignature: sig, CredentialId: testCredentialID, UserHandle: testUserHandle,
	}, http.StatusOK, &session)
	token := session.GetToken()

	queries := func() []url.Values {
		mu.Lock()
		defer mu.Unlock()
		return append([]url.Values(nil), ncbi...)
	}

	t.Run("success - a login by challenge and assertion opens a session, and spends the challenge", func(t *testing.T) {
		var ch v1.LoginChallenge
		call(t, ts, "/login-challenge", "", &v1.LoginChallengeCreateRequest{}, http.StatusOK, &ch)
		raw, err := base64.RawURLEncoding.DecodeString(ch.GetChallenge())
		if err != nil {
			t.Fatalf("decode challenge: %v", err)
		}
		login := &v1.LoginRequest{Assertion: me.Login(raw)}
		var in v1.Session
		call(t, ts, "/login", "", login, http.StatusOK, &in)
		call(t, ts, "/self", in.GetToken(), nil, http.StatusOK, &v1.UserSigned{})
		call(t, ts, "/login", "", login, http.StatusUnauthorized, nil)
	})

	t.Run("error - a publication no provider knows is not found", func(t *testing.T) {
		call(t, ts, "/publication", token, &v1.PublicationCreateRequest{Identifier: &v1.Identifier{Scheme: v1.Identifier_Doi, Value: "10.1000/unknown"}}, http.StatusNotFound, nil)
		got := queries()
		if len(got) != 1 || got[0].Get("api_key") != "test-key" || got[0].Get("term") != `"10.1000/unknown"[doi]` {
			t.Errorf("NCBI queries = %v, want one DOI search carrying the key", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(doiPaths) != 1 || doiPaths[0] != "/10.1000/unknown" {
			t.Errorf("doi.org requests = %v, want the one DOI PubMed missed", doiPaths)
		}
	})

	t.Run("success - an unsigned write carries no signature", func(t *testing.T) {
		var created v1.Publication
		call(t, ts, "/publication", token, &v1.PublicationCreateRequest{Identifier: workDOI}, http.StatusOK, &created)
		if created.GetId() == "" || !holds(&created, workPMID) {
			t.Fatalf("created = %v, want the resolved work with an id", &created)
		}
		var got v1.Publication
		call(t, ts, "/publication/"+created.GetId(), token, nil, http.StatusOK, &got)
		if !holds(&got, workDOI) {
			t.Errorf("stored identifiers = %v, want %v among them", got.GetIdentifiers(), workDOI)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(doiPaths) != 1 {
			t.Errorf("doi.org requests = %v, want none beyond the earlier miss: PubMed holds this work", doiPaths)
		}
	})

	t.Run("success - a PDF uploaded to a version is held at its hash's key and reads back, with its name and uploader kept on a repeat", func(t *testing.T) {
		var pub v1.Publication
		call(t, ts, "/publication", token, &v1.PublicationCreateRequest{Identifier: workDOI}, http.StatusOK, &pub)
		var version v1.PublicationVersion
		call(t, ts, "/publication/"+pub.GetId()+"/version", token,
			&v1.PublicationVersionCreateRequest{PublicationId: pub.GetId(), Stage: v1.PublicationVersion_AcceptedManuscript}, http.StatusOK, &version)

		pdf := []byte("%PDF-1.7\n1 0 obj << >> endobj\n%%EOF\n")
		sum := sha256.Sum256(pdf)
		sha := hex.EncodeToString(sum[:])
		var file v1.PublicationFile
		upload := func(tok, name string, out *v1.PublicationFile) {
			t.Helper()
			call(t, ts, "/publication-version/"+version.GetId()+"/file", tok, &v1.PublicationFileCreateRequest{
				PublicationVersionId: version.GetId(), Name: wrapperspb.String(name), Bytes: pdf,
			}, http.StatusOK, out)
		}
		upload(token, "Smith 2021 accepted.pdf", &file)
		var self v1.UserSigned
		call(t, ts, "/self", token, nil, http.StatusOK, &self)
		if file.GetAuthorId() == "" || file.GetAuthorId() != self.GetId() {
			t.Errorf("authorId = %q, want the caller %q", file.GetAuthorId(), self.GetId())
		}
		if file.GetSha256() != sha || file.GetName().GetValue() != "Smith 2021 accepted.pdf" || file.GetSeal() == nil {
			t.Errorf("file = %v, want the uploader's name and sha256 %s, sealed", &file, sha)
		}
		if err := store.CheckFileSeal(&file); err != nil {
			t.Errorf("CheckFileSeal = %v, want the seal to commit to the file", err)
		}
		obj, err := client.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("publication-file/sha256/" + sha)})
		if err != nil {
			t.Fatalf("GetObject at the hash's key: %v", err)
		}
		held, err := io.ReadAll(obj.Body)
		if err != nil {
			t.Fatal(err)
		}
		_ = obj.Body.Close()
		if !bytes.Equal(held, pdf) {
			t.Errorf("object = %q, want the PDF", held)
		}

		other := signtest.New(t, rpID, origin)
		bob := &v1.User{Name: "Bob", Email: "bob@wiring.invalid", Country: "GB"}
		bobInterp, bobSig := other.Sign(bob)
		var bobSession v1.Session
		call(t, ts, "/signup", "", &v1.SignUpRequest{
			Content: bob, Interpretation: bobInterp, PublicKey: other.PublicKey, UserSignature: bobSig, CredentialId: testCredentialID + "Qg", UserHandle: testUserHandle + "Qg",
		}, http.StatusOK, &bobSession)
		var again v1.PublicationFile
		upload(bobSession.GetToken(), "bobs copy.pdf", &again)
		if !proto.Equal(&again, &file) {
			t.Errorf("a second user's repeat upload answered %v, want the first file %v: first name and uploader kept", &again, &file)
		}

		req, err := http.NewRequest(http.MethodGet, ts.URL+routes.Prefix+"/publication/"+pub.GetId()+"/file/"+file.GetId(), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || !bytes.Equal(got, pdf) || resp.Header.Get("Content-Type") != "application/pdf" {
			t.Errorf("GET file = %d %q (%s), want the PDF back", resp.StatusCode, got, resp.Header.Get("Content-Type"))
		}
	})

	t.Run("error - without a files bucket, the file routes answer 503", func(t *testing.T) {
		unbucketed := serviceConfig(pool, sessions, &config.Config{AllowedOrigins: []string{origin}, InstitutionKey: institution, InstitutionRPID: rpID}, fake.URL, doiFake.URL, slog.New(slog.DiscardHandler))
		if unbucketed.Bytes != nil {
			t.Fatalf("serviceConfig(...).Bytes = %v, want nil", unbucketed.Bytes)
		}
		nts := httptest.NewServer(server.New(0, api(unbucketed, nil, nil, nil, nil, nil, slog.New(slog.DiscardHandler)), slog.New(slog.DiscardHandler)).Handler())
		t.Cleanup(nts.Close)
		var pub v1.Publication
		call(t, nts, "/publication", token, &v1.PublicationCreateRequest{Identifier: workDOI}, http.StatusOK, &pub)
		var version v1.PublicationVersion
		call(t, nts, "/publication/"+pub.GetId()+"/version", token,
			&v1.PublicationVersionCreateRequest{PublicationId: pub.GetId(), Stage: v1.PublicationVersion_VersionOfRecord}, http.StatusOK, &version)
		call(t, nts, "/publication-version/"+version.GetId()+"/file", token, &v1.PublicationFileCreateRequest{
			PublicationVersionId: version.GetId(), Name: wrapperspb.String("a.pdf"), Bytes: []byte("%PDF-1.7\n%%EOF\n"),
		}, http.StatusServiceUnavailable, nil)
	})

	topic := &v1.Topic{Name: "Elections", Description: "voting reform"}
	create := func(interp *v1.Interpretation, sig *v1.Signature) *v1.TopicCreateRequest {
		return &v1.TopicCreateRequest{Content: topic, Interpretation: interp, UserSignature: sig}
	}

	t.Run("success - a signed write has its signature verified", func(t *testing.T) {
		interp, sig := me.Sign(topic)
		call(t, ts, "/topic", token, create(interp, sig), http.StatusOK, &v1.TopicSigned{})
	})

	t.Run("success - a protocol created on a topic reads back", func(t *testing.T) {
		interp, sig := me.Sign(topic)
		var held v1.TopicSigned
		call(t, ts, "/topic", token, create(interp, sig), http.StatusOK, &held)
		path := "/topic/" + url.PathEscape(held.GetId()) + "/protocol"
		var created, got v1.Protocol
		call(t, ts, path, token, &v1.ProtocolCreateRequest{TopicId: held.GetId(), Sections: []*v1.ProtocolSection{{
			Title:    "Study",
			Elements: []*v1.ProtocolElement{{Type: v1.ProtocolElement_Text, Name: "first_author", Label: "First author"}},
		}}}, http.StatusOK, &created)
		call(t, ts, path, token, nil, http.StatusOK, &got)
		if !proto.Equal(&got, &created) {
			t.Errorf("read back %v, want the created %v", &got, &created)
		}
	})

	t.Run("success - an analysis spec created on a topic reads back, and an analysis waits for its runner", func(t *testing.T) {
		interp, sig := me.Sign(topic)
		var held v1.TopicSigned
		call(t, ts, "/topic", token, create(interp, sig), http.StatusOK, &held)
		topicPath := "/topic/" + url.PathEscape(held.GetId())
		run := holdRun(t, ts, token, held.GetId())
		var created, got v1.AnalysisSpec
		call(t, ts, topicPath+"/analysis-spec", token, &v1.AnalysisSpecCreateRequest{TopicId: held.GetId(), Selection: selection(run), Comparability: pooled(run), Plan: []*v1.AnalysisStep{{Step: "s1", Call: "pool"}}}, http.StatusOK, &created)
		specPath := topicPath + "/analysis-spec/" + url.PathEscape(created.GetId())
		call(t, ts, specPath, token, nil, http.StatusOK, &got)
		if !proto.Equal(&got, &created) {
			t.Errorf("read back %v, want the created %v", &got, &created)
		}
		var confirmation v1.AnalysisConfirmation
		call(t, ts, specPath+"/confirmation", token, &v1.AnalysisConfirmationSetRequest{
			TopicId: held.GetId(), AnalysisSpecId: created.GetId(), Revision: 1,
		}, http.StatusOK, &confirmation)
		call(t, ts, specPath, token, nil, http.StatusOK, &got)
		if !proto.Equal(got.GetConfirmation(), &confirmation) {
			t.Errorf("read back confirmation %v, want %v", got.GetConfirmation(), &confirmation)
		}
		call(t, ts, topicPath+"/analysis", token, &v1.AnalysisCreateRequest{
			TopicId: held.GetId(), AnalysisSpecId: created.GetId(), SpecRevision: 1, Sandbox: v1.AnalysisSandbox_StatsPython,
		}, http.StatusServiceUnavailable, nil)
	})

	t.Run("error - an analysis spec naming a run of another topic is refused", func(t *testing.T) {
		interp, sig := me.Sign(topic)
		var held, other v1.TopicSigned
		call(t, ts, "/topic", token, create(interp, sig), http.StatusOK, &held)
		interp, sig = me.Sign(topic)
		call(t, ts, "/topic", token, create(interp, sig), http.StatusOK, &other)
		sel := selection(holdRun(t, ts, token, other.GetId()))
		body, err := contract.Marshal(&v1.AnalysisSpecCreateRequest{TopicId: held.GetId(), Selection: sel})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, ts.URL+routes.Prefix+"/topic/"+url.PathEscape(held.GetId())+"/analysis-spec", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(got), "invalid_content") || !strings.Contains(string(got), "run_id") {
			t.Errorf("status %d, body %s, want 422 invalid_content naming run_id", resp.StatusCode, got)
		}
	})

	t.Run("success - a member's message is stored and listed with no worker deployed", func(t *testing.T) {
		interp, sig := me.Sign(topic)
		var held v1.TopicSigned
		call(t, ts, "/topic", token, create(interp, sig), http.StatusOK, &held)
		topicPath := "/topic/" + url.PathEscape(held.GetId())
		run := holdRun(t, ts, token, held.GetId())
		spec := func(sandbox v1.AnalysisSandbox_Kind) string {
			var created v1.AnalysisSpec
			call(t, ts, topicPath+"/analysis-spec", token, &v1.AnalysisSpecCreateRequest{TopicId: held.GetId(), Sandbox: sandbox, Selection: selection(run)}, http.StatusOK, &created)
			return created.GetId()
		}
		specID := spec(v1.AnalysisSandbox_StatsPython)
		specPath := topicPath + "/analysis-spec/" + url.PathEscape(specID)

		var sent v1.AnalysisChatMessage
		call(t, ts, specPath+"/message", token, &v1.AnalysisChatMessageSendRequest{TopicId: held.GetId(), AnalysisSpecId: specID, Text: "why these studies?"}, http.StatusOK, &sent)
		var self v1.UserSigned
		call(t, ts, "/self", token, nil, http.StatusOK, &self)
		if sent.GetSeq() != 1 || sent.GetRole() != v1.AnalysisChatMessage_Member || sent.GetUserId() != self.GetId() {
			t.Errorf("sent = %v, want seq 1 from the member %s", &sent, self.GetId())
		}
		var listed v1.AnalysisChatMessageList
		call(t, ts, specPath+"/message", token, nil, http.StatusOK, &listed)
		if len(listed.GetItems()) != 1 || !proto.Equal(listed.GetItems()[0], &sent) {
			t.Errorf("listed = %v, want the sent message alone", &listed)
		}
		call(t, ts, specPath+"/message?after=1", token, nil, http.StatusOK, &listed)
		if len(listed.GetItems()) != 0 {
			t.Errorf("listed after 1 = %v, want none", &listed)
		}

		call(t, ts, specPath+"/message", "", nil, http.StatusUnauthorized, nil)
		call(t, ts, specPath+"/reply", token, &v1.AnalysisChatMessageReplyRequest{TopicId: held.GetId(), AnalysisSpecId: specID, Text: "posing as the agent"}, http.StatusForbidden, nil)
		call(t, ts, specPath+"/message", token, &v1.AnalysisChatMessageSendRequest{TopicId: held.GetId(), AnalysisSpecId: specID, Text: " "}, http.StatusBadRequest, nil)
		call(t, ts, specPath, token, &v1.AnalysisSpecUpdateRequest{TopicId: held.GetId(), AnalysisSpecId: specID, ExpectedRevision: 1, Sandbox: v1.AnalysisSandbox_StatsR, Selection: selection(run)}, http.StatusConflict, nil)

		bare := spec(v1.AnalysisSandbox_Unspecified)
		call(t, ts, topicPath+"/analysis-spec/"+url.PathEscape(bare)+"/message", token, &v1.AnalysisChatMessageSendRequest{TopicId: held.GetId(), AnalysisSpecId: bare, Text: "hello"}, http.StatusConflict, nil)
	})

	t.Run("success - a review route is served behind a session", func(t *testing.T) {
		call(t, ts, "/methodology", "", nil, http.StatusUnauthorized, nil)
		call(t, ts, "/methodology", token, nil, http.StatusOK, &v1.MethodologyList{})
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

// reviewer authenticates token as identity and refuses the rest.
type reviewer struct{ token, identity string }

func (r reviewer) Review(_ context.Context, token string) (string, error) {
	if token == r.token {
		return r.identity, nil
	}
	return "", worker.ErrRefused
}

const (
	statsAgent   = "system:serviceaccount:staging:stats-agent"
	audience     = "service-api-standard"
	runChatAgent = "system:serviceaccount:staging:run-chat-agent"
	chatAudience = "service-api-standard-run-chat"
)

// projected is a worker's projected token for audience, unsigned: a reviewer
// stands in for the signature's check.
func projected(identity, audience string) string {
	claims, _ := json.Marshal(map[string]any{"aud": []string{audience}, "sub": identity, "exp": time.Now().Add(time.Hour).Unix()}) //nolint:errcheck // a map of strings and numbers always marshals
	return "h." + base64.RawURLEncoding.EncodeToString(claims) + ".s"
}

// The two agents' tokens, and the bindings that admit them.
var (
	workerToken  = projected(statsAgent, audience)
	runChatToken = projected(runChatAgent, chatAudience)
)

func analysisWorker(scope worker.Scope) *worker.Binding {
	b := worker.AnalysisBinding(statsAgent, audience, reviewer{workerToken, statsAgent}, scope)
	return &b
}

func runChatWorker() *worker.Binding {
	b := worker.RunChatBinding(runChatAgent, chatAudience, reviewer{runChatToken, runChatAgent})
	return &b
}

// runner runs every sandbox, and records each Analysis it starts.
type runner struct{ started []string }

func (*runner) Runs(v1.AnalysisSandbox_Kind) bool { return true }

func (r *runner) Start(_ context.Context, a *v1.Analysis) error {
	r.started = append(r.started, a.GetId())
	return nil
}

// The worker bound to every spec's session reads the conversation and
// replies; bound to an Analysis, it reads what that Analysis runs on until it
// posts; and it reaches nothing its bindings do not name.
func TestWorkerAdmission(t *testing.T) {
	ncbi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "efetch.fcgi") {
			_, _ = io.WriteString(w, efetch)
			return
		}
		_, _ = io.WriteString(w, `{"esearchresult":{"idlist":["`+workPMID.GetValue()+`"]}}`)
	}))
	t.Cleanup(ncbi.Close)
	cfg := serviceConfig(pgtest.Fresh(t), valkeytest.Client(t), &config.Config{AllowedOrigins: []string{origin}}, ncbi.URL, "http://doi.invalid", slog.New(slog.DiscardHandler))
	rn := &runner{}
	ts := httptest.NewServer(server.New(0, api(cfg, analysisWorker(cfg.Analyses.(worker.Scope)), nil, nil, rn, nil, slog.New(slog.DiscardHandler)), slog.New(slog.DiscardHandler)).Handler())
	t.Cleanup(ts.Close)

	me := signtest.New(t, rpID, origin)
	user := &v1.User{Name: "Ada", Email: "ada@worker.invalid", Country: "GB"}
	interp, sig := me.Sign(user)
	var session v1.Session
	call(t, ts, "/signup", "", &v1.SignUpRequest{
		Content: user, Interpretation: interp, PublicKey: me.PublicKey, UserSignature: sig, CredentialId: testCredentialID, UserHandle: testUserHandle,
	}, http.StatusOK, &session)
	token := session.GetToken()
	topic := &v1.Topic{Name: "Elections", Description: "voting reform"}
	interp, sig = me.Sign(topic)
	var held v1.TopicSigned
	call(t, ts, "/topic", token, &v1.TopicCreateRequest{Content: topic, Interpretation: interp, UserSignature: sig}, http.StatusOK, &held)
	topicPath := "/topic/" + url.PathEscape(held.GetId())
	run := holdRun(t, ts, token, held.GetId())
	var spec v1.AnalysisSpec
	call(t, ts, topicPath+"/analysis-spec", token, &v1.AnalysisSpecCreateRequest{TopicId: held.GetId(), Sandbox: v1.AnalysisSandbox_StatsPython, Selection: selection(run)}, http.StatusOK, &spec)
	specPath := topicPath + "/analysis-spec/" + url.PathEscape(spec.GetId())
	call(t, ts, specPath+"/message", token, &v1.AnalysisChatMessageSendRequest{TopicId: held.GetId(), AnalysisSpecId: spec.GetId(), Text: "why?"}, http.StatusOK, nil)

	t.Run("success - the worker reads the conversation and the spec", func(t *testing.T) {
		var listed v1.AnalysisChatMessageList
		call(t, ts, specPath+"/message", workerToken, nil, http.StatusOK, &listed)
		if len(listed.GetItems()) != 1 {
			t.Errorf("listed = %v, want the member's message", &listed)
		}
		call(t, ts, specPath, workerToken, nil, http.StatusOK, &v1.AnalysisSpec{})
	})

	t.Run("success - the worker's reply is the agent's", func(t *testing.T) {
		var reply v1.AnalysisChatMessage
		call(t, ts, specPath+"/reply", workerToken, &v1.AnalysisChatMessageReplyRequest{TopicId: held.GetId(), AnalysisSpecId: spec.GetId(), InReplyTo: 1, Text: "two studies pool"}, http.StatusOK, &reply)
		if reply.GetSeq() != 2 || reply.GetRole() != v1.AnalysisChatMessage_Agent || reply.GetUserId() != "" {
			t.Errorf("reply = %v, want seq 2 from the agent, naming no user", &reply)
		}
	})

	t.Run("success - the worker bound to an Analysis reads what it runs on, until it posts", func(t *testing.T) {
		var bound v1.AnalysisSpec
		call(t, ts, topicPath+"/analysis-spec", token, &v1.AnalysisSpecCreateRequest{TopicId: held.GetId(), Sandbox: v1.AnalysisSandbox_StatsPython, Selection: selection(run), Comparability: pooled(run), Plan: []*v1.AnalysisStep{{Step: "s1", Call: "pool"}}}, http.StatusOK, &bound)
		if err := cfg.Analyses.SetAnalysisConfirmation(t.Context(), &v1.AnalysisConfirmation{TopicId: held.GetId(), AnalysisSpecId: bound.GetId(), Revision: 1}); err != nil {
			t.Fatal(err)
		}
		var started v1.Analysis
		call(t, ts, topicPath+"/analysis", token, &v1.AnalysisCreateRequest{TopicId: held.GetId(), AnalysisSpecId: bound.GetId(), SpecRevision: 1}, http.StatusOK, &started)
		if started.GetStatus() != v1.Analysis_Running || len(rn.started) != 1 || rn.started[0] != started.GetId() {
			t.Fatalf("created %v, started %v, want it Running and started", &started, rn.started)
		}
		analysisPath := topicPath + "/analysis/" + url.PathEscape(started.GetId())
		boundPath := topicPath + "/analysis-spec/" + url.PathEscape(bound.GetId())
		call(t, ts, analysisPath, workerToken, nil, http.StatusOK, &v1.Analysis{})
		call(t, ts, boundPath+"?revision=1", workerToken, nil, http.StatusOK, &v1.AnalysisSpec{})
		call(t, ts, boundPath, workerToken, nil, http.StatusForbidden, nil)
		call(t, ts, boundPath+"/message", workerToken, nil, http.StatusForbidden, nil)
		post := &v1.AnalysisUpdateRequest{TopicId: held.GetId(), AnalysisId: started.GetId(), Status: v1.Analysis_Failed, Error: "no studies"}
		call(t, ts, analysisPath, workerToken, post, http.StatusOK, nil)
		call(t, ts, analysisPath, workerToken, nil, http.StatusForbidden, nil)
		call(t, ts, boundPath+"?revision=1", workerToken, nil, http.StatusForbidden, nil)
		call(t, ts, analysisPath, workerToken, post, http.StatusConflict, nil)
	})

	t.Run("success - a fit is marked after a seen result only when its revision was recorded after one", func(t *testing.T) {
		var versioned v1.AnalysisSpec
		call(t, ts, topicPath+"/analysis-spec", token, &v1.AnalysisSpecCreateRequest{TopicId: held.GetId(), Sandbox: v1.AnalysisSandbox_StatsPython, Selection: selection(run), Comparability: pooled(run), Plan: []*v1.AnalysisStep{{Step: "s1", Call: "pool"}}}, http.StatusOK, &versioned)
		specPath := topicPath + "/analysis-spec/" + url.PathEscape(versioned.GetId())
		// start confirms revision rev and starts an Analysis of it as the member.
		start := func(rev uint32) *v1.Analysis {
			call(t, ts, specPath+"/confirmation", token, &v1.AnalysisConfirmationSetRequest{TopicId: held.GetId(), AnalysisSpecId: versioned.GetId(), Revision: rev}, http.StatusOK, nil)
			var a v1.Analysis
			call(t, ts, topicPath+"/analysis", token, &v1.AnalysisCreateRequest{TopicId: held.GetId(), AnalysisSpecId: versioned.GetId(), SpecRevision: rev}, http.StatusOK, &a)
			return &a
		}
		// finish posts as the worker a Complete analysis whose fits are of revs, each posted as seen,
		// and returns the fits' after_result_seen.
		finish := func(a *v1.Analysis, revs ...uint32) []bool {
			req := &v1.AnalysisUpdateRequest{
				TopicId: held.GetId(), AnalysisId: a.GetId(), Status: v1.Analysis_Complete,
				Receipt:  &v1.AnalysisReceipt{Manifest: "sha256:00", Library: "stats-0.1.0", Values: []*v1.AnalysisReceipt_Value{{Ref: "s1/estimate", Value: "3.2"}}},
				Findings: []*v1.AnalysisFinding{{Kind: v1.AnalysisFinding_Narrative, Narrative: &v1.AnalysisNarrative{Text: "The estimate is {s1/estimate}."}}},
			}
			for _, rev := range revs {
				req.Receipt.Fits = append(req.Receipt.Fits, &v1.AnalysisReceipt_Fit{SpecRevision: rev, AfterResultSeen: true})
			}
			var done v1.Analysis
			call(t, ts, topicPath+"/analysis/"+url.PathEscape(a.GetId()), workerToken, req, http.StatusOK, &done)
			var seen []bool
			for _, f := range done.GetReceipt().GetFits() {
				seen = append(seen, f.GetAfterResultSeen())
			}
			return seen
		}
		if got := finish(start(1), 1); !slices.Equal(got, []bool{false}) {
			t.Errorf("first analysis after_result_seen = %v, want [false]", got)
		}
		call(t, ts, specPath, token, &v1.AnalysisSpecUpdateRequest{TopicId: held.GetId(), AnalysisSpecId: versioned.GetId(), ExpectedRevision: 1, Sandbox: v1.AnalysisSandbox_StatsPython, Selection: selection(run), Comparability: pooled(run), Plan: []*v1.AnalysisStep{{Step: "s1", Call: "pool"}, {Step: "s2", Call: "heterogeneity"}}}, http.StatusOK, nil)
		if got := finish(start(2), 1, 2); !slices.Equal(got, []bool{false, true}) {
			t.Errorf("second analysis after_result_seen = %v, want [false true]", got)
		}
	})

	t.Run("error - the worker outside its binding", func(t *testing.T) {
		var closed v1.AnalysisSpec
		call(t, ts, topicPath+"/analysis-spec", token, &v1.AnalysisSpecCreateRequest{TopicId: held.GetId(), Sandbox: v1.AnalysisSandbox_StatsPython, Selection: selection(run)}, http.StatusOK, &closed)
		call(t, ts, topicPath+"/analysis-spec/"+url.PathEscape(closed.GetId())+"/message", workerToken, nil, http.StatusForbidden, nil)
		if err := cfg.Analyses.SetAnalysisConfirmation(t.Context(), &v1.AnalysisConfirmation{TopicId: held.GetId(), AnalysisSpecId: closed.GetId(), Revision: 1}); err != nil {
			t.Fatal(err)
		}
		unopened := store.NewID(store.AnalysisID)
		if err := cfg.Analyses.CreateAnalysis(t.Context(), &v1.Analysis{Id: unopened, TopicId: held.GetId(), AnalysisSpecId: closed.GetId(), SpecRevision: 1, Status: v1.Analysis_Running}, "system:serviceaccount:staging:other"); err != nil {
			t.Fatal(err)
		}
		call(t, ts, topicPath+"/analysis/"+url.PathEscape(unopened), workerToken, &v1.AnalysisUpdateRequest{TopicId: held.GetId(), AnalysisId: unopened}, http.StatusForbidden, nil)
		call(t, ts, topicPath+"/run/"+url.PathEscape(store.NewID(store.RunID))+"/result", workerToken, nil, http.StatusForbidden, nil)
		call(t, ts, specPath+"/message", workerToken, &v1.AnalysisChatMessageSendRequest{TopicId: held.GetId(), AnalysisSpecId: spec.GetId(), Text: "hi"}, http.StatusForbidden, nil)
		call(t, ts, topicPath+"/analysis-spec", workerToken, nil, http.StatusForbidden, nil)
		call(t, ts, topicPath+"/run", workerToken, nil, http.StatusForbidden, nil)
		call(t, ts, "/self", workerToken, nil, http.StatusUnauthorized, nil)
	})

	t.Run("error - a token the review refuses", func(t *testing.T) {
		call(t, ts, specPath+"/message", strings.TrimSuffix(workerToken, ".s")+".forged", nil, http.StatusUnauthorized, nil)
	})

	t.Run("error - a member's reply", func(t *testing.T) {
		call(t, ts, specPath+"/reply", token, &v1.AnalysisChatMessageReplyRequest{TopicId: held.GetId(), AnalysisSpecId: spec.GetId(), Text: "posing"}, http.StatusForbidden, nil)
	})
}

// runWorld is a member's topic holding a finished run of one paper, which
// extracted one row with one cell.
type runWorld struct {
	ts      *httptest.Server
	cfg     service.Config
	token   string // the member's
	userID  string
	topicID string
	runID   string
	paperID string
	cell    *v1.AnalysisCell
}

// newRunWorld serves the API with the analysis agent bound, the run chat agent
// bound, both or neither.
func newRunWorld(t *testing.T, analysis, runChat bool) *runWorld {
	t.Helper()
	pool := pgtest.Fresh(t)
	institution, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg := serviceConfig(pool, valkeytest.Client(t), &config.Config{AllowedOrigins: []string{origin}, InstitutionKey: institution, InstitutionRPID: rpID}, "http://pubmed.invalid", "http://doi.invalid", slog.New(slog.DiscardHandler))
	var analysisBinding, runChatBinding *worker.Binding
	if analysis {
		analysisBinding = analysisWorker(cfg.Analyses.(worker.Scope))
	}
	if runChat {
		runChatBinding = runChatWorker()
	}
	ts := httptest.NewServer(server.New(0, api(cfg, analysisBinding, runChatBinding, nil, &runner{}, nil, slog.New(slog.DiscardHandler)), slog.New(slog.DiscardHandler)).Handler())
	t.Cleanup(ts.Close)

	me := signtest.New(t, rpID, origin)
	user := &v1.User{Name: "Ada", Email: "ada@runchat.invalid", Country: "GB"}
	interp, sig := me.Sign(user)
	var session v1.Session
	call(t, ts, "/signup", "", &v1.SignUpRequest{
		Content: user, Interpretation: interp, PublicKey: me.PublicKey, UserSignature: sig, CredentialId: testCredentialID, UserHandle: testUserHandle,
	}, http.StatusOK, &session)
	topic := &v1.Topic{Name: "Elections", Description: "voting reform"}
	interp, sig = me.Sign(topic)
	var held v1.TopicSigned
	call(t, ts, "/topic", session.GetToken(), &v1.TopicCreateRequest{Content: topic, Interpretation: interp, UserSignature: sig}, http.StatusOK, &held)
	var self v1.UserSigned
	call(t, ts, "/self", session.GetToken(), nil, http.StatusOK, &self)

	w := &runWorld{ts: ts, cfg: cfg, token: session.GetToken(), userID: self.GetId(), topicID: held.GetId(),
		runID: store.NewID(store.RunID), paperID: store.NewID(store.PaperID), cell: &v1.AnalysisCell{RowId: "batch/1", Field: "label"}}
	ctx := t.Context()
	run := &v1.Run{Id: w.runID, TopicId: w.topicID, Papers: []*v1.RunPaper{{PaperId: w.paperID, Outcome: v1.RunPaper_Extracted}}}
	if err := cfg.Runs.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	result := &v1.Result{Id: store.NewID(store.ResultID), TopicId: w.topicID, RunId: w.runID, PaperId: w.paperID,
		Rows: []*v1.ResultRow{{Entity: "batch", Key: w.cell.GetRowId(), Cells: []*v1.ResultCell{{Field: w.cell.GetField()}}}}}
	if err := cfg.Runs.CreateResult(ctx, result); err != nil {
		t.Fatal(err)
	}
	runWide := &v1.ReviewSet{Id: store.NewID(store.ReviewSetID), TopicId: w.topicID, RunId: w.runID}
	set, err := store.RunSealSet(run, []*v1.Result{result}, nil, []*v1.ReviewSet{runWide})
	if err != nil {
		t.Fatal(err)
	}
	seal, err := signing.Seal(institution, rpID, set, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Runs.CompleteRun(ctx, runWide, seal); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *runWorld) path(rest string) string {
	return "/topic/" + url.PathEscape(w.topicID) + "/run/" + url.PathEscape(w.runID) + rest
}

// removal is the proposed removal of the run's paper, acted by the member.
func (w *runWorld) removal(acts ...v1.Provenance_Act) *v1.ApprovedRun_Removal {
	r := &v1.ApprovedRun_Removal{PaperId: w.paperID, Why: "A different population."}
	for _, act := range acts {
		r.Acts = append(r.Acts, &v1.Provenance{Producer: &v1.Producer{UserId: w.userID}, Act: act, Time: timestamppb.Now()})
	}
	return r
}

// With no agent bound to the run's conversations, a send answers 503 and the
// conversation stays empty.
func TestRunChat_NoWorker(t *testing.T) {
	w := newRunWorld(t, false, false)
	call(t, w.ts, w.path("/message"), w.token, &v1.RunChatMessageSendRequest{TopicId: w.topicID, RunId: w.runID, Text: "why?"}, http.StatusServiceUnavailable, nil)
	var listed v1.RunChatMessageList
	call(t, w.ts, w.path("/message"), w.token, nil, http.StatusOK, &listed)
	if len(listed.GetItems()) != 0 {
		t.Errorf("listed = %v, want an empty conversation", &listed)
	}
}

// Served with no analysis agent bound, the run chat agent still holds its
// side of a conversation, and the analysis agent's token is no session.
func TestRunChat_AgentAlone(t *testing.T) {
	w := newRunWorld(t, false, true)
	call(t, w.ts, w.path("/message"), w.token, &v1.RunChatMessageSendRequest{TopicId: w.topicID, RunId: w.runID, Text: "why?"}, http.StatusOK, nil)
	var listed v1.RunChatMessageList
	call(t, w.ts, w.path("/message?userId="+url.QueryEscape(w.userID)), runChatToken, nil, http.StatusOK, &listed)
	if len(listed.GetItems()) != 1 {
		t.Errorf("the agent listed %v, want the member's message", &listed)
	}
	call(t, w.ts, w.path("/reply"), runChatToken, &v1.RunChatMessageReplyRequest{TopicId: w.topicID, RunId: w.runID, UserId: w.userID, InReplyTo: 1, Text: "Because."}, http.StatusOK, nil)
	call(t, w.ts, w.path("/reply"), workerToken, &v1.RunChatMessageReplyRequest{TopicId: w.topicID, RunId: w.runID, UserId: w.userID, Text: "posing"}, http.StatusUnauthorized, nil)
}

// A member and the run chat agent hold a conversation, the agent proposing a
// removal the member saves; and each agent reaches only its own routes.
func TestRunChat_RoundTrip(t *testing.T) {
	w := newRunWorld(t, true, true)
	asked := &v1.RunChatMessageSendRequest{TopicId: w.topicID, RunId: w.runID, Text: "why is this paper in?", About: w.cell}
	var sent v1.RunChatMessage
	call(t, w.ts, w.path("/message"), w.token, asked, http.StatusOK, &sent)
	if sent.GetSeq() != 1 || sent.GetRole() != v1.AnalysisChatMessage_Member || sent.GetUserId() != w.userID {
		t.Errorf("sent = %v, want seq 1 from the member %s", &sent, w.userID)
	}

	agentList := w.path("/message?userId=" + url.QueryEscape(w.userID))
	var listed v1.RunChatMessageList
	call(t, w.ts, agentList, runChatToken, nil, http.StatusOK, &listed)
	if len(listed.GetItems()) != 1 || !proto.Equal(listed.GetItems()[0], &sent) {
		t.Errorf("the agent listed %v, want the member's message", &listed)
	}
	for _, rest := range []string{"", "/result", "/vocabulary", "/review-set", "/judgment", "/approved-run"} {
		call(t, w.ts, w.path(rest), runChatToken, nil, http.StatusOK, nil)
	}

	proposal := &v1.RunChatMessage_Proposal{Removed: []*v1.ApprovedRun_Removal{w.removal(v1.Provenance_Produced)}}
	reply := &v1.RunChatMessageReplyRequest{TopicId: w.topicID, RunId: w.runID, UserId: w.userID, InReplyTo: 1, Text: "It studies another population.",
		Cites: []*v1.AnalysisCell{w.cell}, Proposal: proposal}
	var replied v1.RunChatMessage
	call(t, w.ts, w.path("/reply"), runChatToken, reply, http.StatusOK, &replied)
	if replied.GetSeq() != 2 || replied.GetRole() != v1.AnalysisChatMessage_Agent || replied.GetUserId() != w.userID {
		t.Errorf("replied = %v, want seq 2 from the agent in the member's conversation", &replied)
	}
	call(t, w.ts, w.path("/message?after=1"), w.token, nil, http.StatusOK, &listed)
	if len(listed.GetItems()) != 1 || !proto.Equal(listed.GetItems()[0], &replied) {
		t.Errorf("the member listed %v after 1, want the reply with its cite and proposal", &listed)
	}

	var saved v1.ApprovedRun
	call(t, w.ts, w.path("/approved-run"), w.token, &v1.ApprovedRunUpdateRequest{TopicId: w.topicID, RunId: w.runID,
		Removed: []*v1.ApprovedRun_Removal{w.removal(v1.Provenance_Produced, v1.Provenance_Confirmed)}}, http.StatusOK, &saved)
	if saved.GetRevision() != 1 || len(saved.GetRemoved()) != 1 {
		t.Errorf("saved = %v, want revision 1 holding the removal", &saved)
	}
	var read v1.ApprovedRun
	call(t, w.ts, w.path("/approved-run"), runChatToken, nil, http.StatusOK, &read)
	if !proto.Equal(&read, &saved) {
		t.Errorf("the agent read %v, want the saved %v", &read, &saved)
	}
	call(t, w.ts, w.path("/reply"), runChatToken, reply, http.StatusConflict, nil)

	t.Run("error - each agent is refused the other's reply route", func(t *testing.T) {
		call(t, w.ts, w.path("/reply"), workerToken, reply, http.StatusForbidden, nil)
		call(t, w.ts, w.path("/message?userId="+url.QueryEscape(w.userID)), workerToken, nil, http.StatusForbidden, nil)
		specPath := "/topic/" + url.PathEscape(w.topicID) + "/analysis-spec/" + url.PathEscape(store.NewID(store.AnalysisSpecID))
		call(t, w.ts, specPath+"/reply", runChatToken, &v1.AnalysisChatMessageReplyRequest{TopicId: w.topicID, Text: "posing"}, http.StatusForbidden, nil)
		call(t, w.ts, specPath+"/message", runChatToken, nil, http.StatusForbidden, nil)
	})

	t.Run("error - the run chat agent outside its list", func(t *testing.T) {
		call(t, w.ts, w.path("/approved-run"), runChatToken, &v1.ApprovedRunUpdateRequest{TopicId: w.topicID, RunId: w.runID, ExpectedRevision: 1}, http.StatusForbidden, nil)
		call(t, w.ts, w.path("/judgment"), runChatToken, &v1.JudgmentCreateRequest{TopicId: w.topicID, RunId: w.runID}, http.StatusForbidden, nil)
		call(t, w.ts, w.path("/message"), runChatToken, asked, http.StatusForbidden, nil)
		call(t, w.ts, "/topic/"+url.PathEscape(w.topicID)+"/analysis-spec", runChatToken, nil, http.StatusForbidden, nil)
		call(t, w.ts, "/topic/"+url.PathEscape(w.topicID)+"/run", runChatToken, nil, http.StatusForbidden, nil)
		call(t, w.ts, "/self", runChatToken, nil, http.StatusUnauthorized, nil)
	})

	t.Run("error - the analysis agent on the run chat's routes", func(t *testing.T) {
		call(t, w.ts, w.path("/approved-run"), workerToken, nil, http.StatusForbidden, nil)
		call(t, w.ts, w.path(""), workerToken, nil, http.StatusForbidden, nil)
	})

	t.Run("error - a member's reply", func(t *testing.T) {
		call(t, w.ts, w.path("/reply"), w.token, reply, http.StatusForbidden, nil)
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

func TestServiceConfig_HoldsDeviceLinks(t *testing.T) {
	cfg := serviceConfig(pgtest.Fresh(t), valkeytest.Client(t), &config.Config{AllowedOrigins: []string{origin}}, "http://pubmed.invalid", "http://doi.invalid", slog.New(slog.DiscardHandler))
	if cfg.DeviceLinks == nil {
		t.Error("serviceConfig(...).DeviceLinks = nil, want the Postgres store")
	}
}

// TestServiceConfigCarriesRateLimits: the limits' switch and the proxy hop
// count reach the handlers, and every replica counts them in the store.
func TestServiceConfigCarriesRateLimits(t *testing.T) {
	cfg := serviceConfig(nil, valkeytest.Client(t), &config.Config{TrustedProxyHops: 1, RateLimitDisabled: true}, "http://pubmed.invalid", "http://doi.invalid", slog.New(slog.DiscardHandler))
	if want := (service.RateLimits{Disabled: true, TrustedProxyHops: 1}); cfg.RateLimits != want {
		t.Errorf("RateLimits = %+v, want %+v", cfg.RateLimits, want)
	}
	if cfg.Counters == nil {
		t.Error("Counters = nil, want the store's")
	}
}

// TestServiceConfig_StoreDown: sessions and challenges fail closed. With the
// store down a request behind a session, and a login, answer 503, while a
// request needing no session is served.
func TestServiceConfig_StoreDown(t *testing.T) {
	institution, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	valkeyClient, stop := valkeytest.Outage(t)
	pool := pgtest.Fresh(t)
	cfg := serviceConfig(pool, valkeyClient, &config.Config{AllowedOrigins: []string{origin}, InstitutionKey: institution, InstitutionRPID: rpID}, "http://pubmed.invalid", "http://doi.invalid", slog.New(slog.DiscardHandler))
	ts := httptest.NewServer(server.New(0, api(cfg, nil, nil, nil, nil, nil, slog.New(slog.DiscardHandler)), slog.New(slog.DiscardHandler), postgresReady(pool)).Handler())
	t.Cleanup(ts.Close)

	me := signtest.New(t, rpID, origin)
	user := &v1.User{Name: "Ada", Email: "ada@wiring.invalid", Country: "GB"}
	interp, sig := me.Sign(user)
	var session v1.Session
	call(t, ts, "/signup", "", &v1.SignUpRequest{Content: user, Interpretation: interp, PublicKey: me.PublicKey, UserSignature: sig, CredentialId: testCredentialID, UserHandle: testUserHandle}, http.StatusOK, &session)
	stop()

	tests := []struct {
		name  string
		path  string
		token string
		in    proto.Message
		want  int
	}{
		{name: "error - a request behind a session", path: "/self", token: session.GetToken(), want: http.StatusServiceUnavailable},
		{name: "error - a login challenge", path: "/login-challenge", in: &v1.LoginChallengeCreateRequest{}, want: http.StatusServiceUnavailable},
		{name: "success - the institution's keys need no session", path: "/institution/key", want: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			call(t, ts, tt.path, tt.token, tt.in, tt.want, nil)
		})
	}
	t.Run("success - the liveness probe", func(t *testing.T) {
		resp, err := ts.Client().Get(ts.URL + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET /healthz = %d, want 200", resp.StatusCode)
		}
	})
	t.Run("success - ready while Postgres answers", func(t *testing.T) {
		resp, err := ts.Client().Get(ts.URL + "/readyz")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET /readyz = %d, want 200", resp.StatusCode)
		}
	})
}

// TestServiceConfig_KeyRevocationEndsSessions: a revocation through
// CreateKeyRevocation ends every session of the account in Valkey, its
// sign-up's and a later login's alike.
func TestServiceConfig_KeyRevocationEndsSessions(t *testing.T) {
	institution, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg := serviceConfig(pgtest.Fresh(t), valkeytest.Client(t), &config.Config{AllowedOrigins: []string{origin}, InstitutionKey: institution, InstitutionRPID: rpID}, "http://pubmed.invalid", "http://doi.invalid", slog.New(slog.DiscardHandler))
	ts := httptest.NewServer(server.New(0, api(cfg, nil, nil, nil, nil, nil, slog.New(slog.DiscardHandler)), slog.New(slog.DiscardHandler)).Handler())
	t.Cleanup(ts.Close)

	me := signtest.New(t, rpID, origin)
	user := &v1.User{Name: "Ada", Email: "ada@wiring.invalid", Country: "GB"}
	interp, sig := me.Sign(user)
	var signedUp v1.Session
	call(t, ts, "/signup", "", &v1.SignUpRequest{Content: user, Interpretation: interp, PublicKey: me.PublicKey, UserSignature: sig, CredentialId: testCredentialID, UserHandle: testUserHandle}, http.StatusOK, &signedUp)
	var self v1.UserSigned
	call(t, ts, "/self", signedUp.GetToken(), nil, http.StatusOK, &self)

	// An account keeps two live keys, so it enrols two more before it revokes one.
	var keyIDs []string // as Signature.key_id
	for range 2 {
		device := signtest.New(t, rpID, origin)
		content := &v1.Key{PublicKey: device.PublicKey, CredentialId: "credential", UserId: self.GetId()}
		interp, sig := me.Sign(content)
		_, possession := device.Sign(content)
		call(t, ts, "/self/key", signedUp.GetToken(), &v1.KeyCreateRequest{Content: content, Interpretation: interp, UserSignature: sig, Possession: possession}, http.StatusOK, &v1.KeySigned{})
		keyIDs = append(keyIDs, possession.GetKeyId())
	}
	var ch v1.LoginChallenge
	call(t, ts, "/login-challenge", "", &v1.LoginChallengeCreateRequest{}, http.StatusOK, &ch)
	raw, err := base64.RawURLEncoding.DecodeString(ch.GetChallenge())
	if err != nil {
		t.Fatal(err)
	}
	var loggedIn v1.Session
	call(t, ts, "/login", "", &v1.LoginRequest{Assertion: me.Login(raw)}, http.StatusOK, &loggedIn)

	revocation := &v1.KeyRevocation{KeyIds: keyIDs[:1], UserId: self.GetId()}
	interp, sig = me.Sign(revocation)
	call(t, ts, "/self/key-revocation", loggedIn.GetToken(), &v1.KeyRevocationCreateRequest{Content: revocation, Interpretation: interp, UserSignature: sig}, http.StatusOK, &v1.KeyRevocationSigned{})

	for name, token := range map[string]string{"the sign-up's": signedUp.GetToken(), "the login's": loggedIn.GetToken()} {
		t.Run("error - "+name+" session has ended", func(t *testing.T) {
			call(t, ts, "/self", token, nil, http.StatusUnauthorized, nil)
		})
	}
}

// TestServiceConfig_RevokeCallerConcurrentRefresh races the served sessions'
// RevokeCaller with a Refresh of each of the caller's lineages and a logout of
// one more of its lineages: once all return, no token of the caller resolves
// or refreshes, whichever won each race.
func TestServiceConfig_RevokeCallerConcurrentRefresh(t *testing.T) {
	ctx := t.Context()
	cfg := serviceConfig(nil, valkeytest.Client(t), &config.Config{}, "http://pubmed.invalid", "http://doi.invalid", slog.New(slog.DiscardHandler))
	s, ok := cfg.Sessions.(auth.AccountSessions)
	if !ok {
		t.Fatalf("Sessions = %T, want an auth.AccountSessions, which revocation needs", cfg.Sessions)
	}
	const lineages = 16
	for round := range 20 {
		caller := fmt.Sprintf("user:revoke-%d", round)
		var toks []auth.Tokens
		for range lineages + 1 {
			tok, err := s.Issue(ctx, caller)
			if err != nil {
				t.Fatal(err)
			}
			toks = append(toks, tok)
		}
		start := make(chan struct{})
		var mu sync.Mutex
		var errs []error
		minted := slices.Clone(toks)
		var wg sync.WaitGroup
		for _, tok := range toks[:lineages] {
			wg.Go(func() {
				<-start
				_, next, err := s.Refresh(ctx, tok.Refresh)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case errors.Is(err, auth.ErrUnavailable):
					errs = append(errs, err)
				case err == nil:
					minted = append(minted, next)
				}
			})
		}
		wg.Go(func() {
			<-start
			if err := s.Revoke(ctx, toks[lineages].Refresh); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
		close(start)
		if err := s.RevokeCaller(ctx, caller); err != nil {
			t.Fatalf("RevokeCaller: %v", err)
		}
		wg.Wait()
		for _, err := range errs {
			t.Errorf("a racing Refresh or Revoke = %v, want nil or a refusal", err)
		}
		for _, tok := range minted {
			if _, err := s.Resolve(ctx, tok.Access); err == nil {
				t.Fatalf("round %d: an access token resolves after RevokeCaller", round)
			}
			if _, _, err := s.Refresh(ctx, tok.Refresh); err == nil {
				t.Fatalf("round %d: a refresh token refreshes after RevokeCaller", round)
			}
		}
	}
}

// A passkey's credential id and the account's user handle, base64url as
// SignUpRequest carries them; the handle decodes to 1 to 64 bytes.
const (
	testCredentialID = "dGVzdC1jcmVkZW50aWFs"
	testUserHandle   = "dGVzdC11c2VyLWhhbmRsZQ"
)
