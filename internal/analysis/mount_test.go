package analysis

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	apiserver "github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/store"

	"github.com/metacensus/service-api-standard/internal/server"
	workers "github.com/metacensus/service-api-standard/internal/worker"
)

// A 5xx the mounted analysis routes answer is logged once, with its route and
// error and nothing of the request; a 4xx is not logged.
func TestMount_LogsTheErrorBehindEach5xx(t *testing.T) {
	const marker = "body-marker-9f3a"
	send := routes.Prefix + "/topic/" + topicID + "/analysis-spec/" + specID + "/message"
	create := routes.Prefix + "/topic/" + topicID + "/analysis"
	sendBody := `{"text":"` + marker + `"}`
	createBody := `{"analysisSpecId":"` + specID + `","specRevision":1}`
	tests := []struct {
		name       string
		path, body string
		err        error
		wantStatus int
		wantRoute  string
		wantCode   string
	}{
		{"error - a send's store error is a 500, logged once", send, sendBody, errors.New("connection refused"), http.StatusInternalServerError, "AnalysisRoutes.SendAnalysisChatMessage", "internal"},
		{"error - a send's unavailable store is a 503, logged once", send, sendBody, store.Unavailable, http.StatusServiceUnavailable, "AnalysisRoutes.SendAnalysisChatMessage", "unavailable"},
		{"error - a send's 4xx is not logged", send, sendBody, store.NotFound, http.StatusNotFound, "", ""},
		{"error - a create's store error is a 500, logged once", create, createBody, errors.New("connection refused"), http.StatusInternalServerError, "AnalysisRoutes.CreateAnalysis", "internal"},
		{"error - a create's 4xx is not logged", create, createBody, store.NotFound, http.StatusNotFound, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			sessions := auth.NewMemorySessions()
			fa := &fakeAnalyses{sendErr: tt.err}
			an := &analyses{createErr: tt.err}
			handlers := service.New(service.Config{Store: fakeStore{}, Analyses: fa, Sessions: sessions, Challenges: auth.NewMemoryChallenges(auth.ChallengeConfig{})})
			mount := Mount{
				Handlers: handlers,
				Sessions: sessions,
				Routes:   New(Config{Store: fakeStore{}, Analyses: an, Handlers: handlers, Worker: worker, Runner: &runner{}, Logger: logger}),
			}
			mux := http.NewServeMux()
			mount.Register(apiserver.StdMux{ServeMux: mux}, &apiserver.Runtime{Prefix: routes.Prefix, PathValue: apiserver.StdPathValue, OnError: server.LogFault(logger)})

			tok, err := sessions.Issue(t.Context(), member)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(tt.body))
			req.Header.Set("Authorization", "Bearer "+tok.Access)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.wantStatus, rec.Body.String())
			}

			var failed []map[string]any
			for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				if line == "" {
					continue
				}
				var entry map[string]any
				if err := json.Unmarshal([]byte(line), &entry); err != nil {
					t.Fatalf("log line %q: %v", line, err)
				}
				if entry["event"] == "request_failed" {
					failed = append(failed, entry)
				}
			}
			if tt.wantRoute == "" {
				if len(failed) != 0 {
					t.Fatalf("request_failed lines = %v, want none", failed)
				}
				return
			}
			if len(failed) != 1 {
				t.Fatalf("request_failed lines = %v, want exactly one", failed)
			}
			got := failed[0]
			if got["route"] != tt.wantRoute || got["status"] != float64(tt.wantStatus) || got["code"] != tt.wantCode {
				t.Errorf("line = %v, want %s, status %d, code %s", got, tt.wantRoute, tt.wantStatus, tt.wantCode)
			}
			line, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(line), marker) {
				t.Errorf("line carries the request body: %s", line)
			}
		})
	}
}

// runChat records the sends it serves.
type runChat struct {
	apiserver.UnimplementedRunChatRoutes
	sent []string
}

func (r *runChat) SendRunChatMessage(_ context.Context, req *v1.RunChatMessageSendRequest) (*v1.RunChatMessage, error) {
	r.sent = append(r.sent, req.GetText())
	return &v1.RunChatMessage{Text: req.GetText()}, nil
}

// Mount serves SendRunChatMessage from RunChat when it is set, and go/service's
// otherwise; every other run chat route stays go/service's.
func TestMount_ServesSendRunChatMessage(t *testing.T) {
	send := routes.Prefix + "/topic/" + topicID + "/run/run-1/message"
	tests := []struct {
		name       string
		runChat    *runChat
		wantServed bool
	}{
		{"success - RunChat serves the send", &runChat{}, true},
		{"success - go/service serves the send without RunChat", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sessions := auth.NewMemorySessions()
			handlers := service.New(service.Config{Store: fakeStore{}, Analyses: &fakeAnalyses{}, Sessions: sessions, Challenges: auth.NewMemoryChallenges(auth.ChallengeConfig{})})
			mount := Mount{Handlers: handlers, Sessions: sessions, Routes: New(Config{Store: fakeStore{}, Analyses: &analyses{}, Handlers: handlers})}
			if tt.runChat != nil {
				mount.RunChat = tt.runChat
			}
			mux := http.NewServeMux()
			mount.Register(apiserver.StdMux{ServeMux: mux}, &apiserver.Runtime{Prefix: routes.Prefix, PathValue: apiserver.StdPathValue})
			tok, err := sessions.Issue(t.Context(), member)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, send, strings.NewReader(`{"text":"why?"}`))
			req.Header.Set("Authorization", "Bearer "+tok.Access)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			served := tt.runChat != nil && len(tt.runChat.sent) == 1
			if served != tt.wantServed {
				t.Errorf("served by RunChat = %v, want %v (status %d: %s)", served, tt.wantServed, rec.Code, rec.Body.String())
			}
			if tt.wantServed && rec.Code != http.StatusOK {
				t.Errorf("status = %d, want 200", rec.Code)
			}
		})
	}
}

// reviewsAs authenticates every token as one identity.
type reviewsAs string

func (r reviewsAs) Review(context.Context, string) (string, error) { return string(r), nil }

// The run chat worker's token is admitted on the routes its binding names and
// not on SendRunChatMessage, which Admit refuses before RunChat serves it.
func TestMount_RefusesTheRunChatWorkerOnSendRunChatMessage(t *testing.T) {
	const (
		identity = "system:serviceaccount:run-chat:agent"
		audience = "service-api-standard"
	)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"aud":["` + audience + `"],"sub":"` + identity + `","exp":` + strconv.FormatInt(now.Add(time.Hour).Unix(), 10) + `}`))
	workerToken := "h." + payload + ".s"
	send := routes.Prefix + "/topic/" + topicID + "/run/run-1/message"
	tests := []struct {
		name       string
		method     string
		path       string
		wantStatus int
		wantCode   string
		wantSent   int
	}{
		{"error - the run chat worker on SendRunChatMessage", http.MethodPost, send, http.StatusForbidden, "not_member", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sessions := auth.NewMemorySessions()
			handlers := service.New(service.Config{Store: fakeStore{}, Analyses: &fakeAnalyses{}, Sessions: sessions, RunWorker: identity, Challenges: auth.NewMemoryChallenges(auth.ChallengeConfig{})})
			admission := &workers.Admission{
				Bindings: []workers.Binding{workers.RunChatBinding(identity, audience, reviewsAs(identity))},
				Users:    sessions,
				Now:      func() time.Time { return now },
			}
			chat := &runChat{}
			mount := Mount{Handlers: handlers, Sessions: sessions, RunChat: chat, Admit: admission.Middleware, Routes: New(Config{Store: fakeStore{}, Analyses: &analyses{}, Handlers: handlers})}
			mux := http.NewServeMux()
			mount.Register(apiserver.StdMux{ServeMux: mux}, &apiserver.Runtime{Prefix: routes.Prefix, PathValue: apiserver.StdPathValue})
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(`{"text":"why?"}`))
			req.Header.Set("Authorization", "Bearer "+workerToken)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			var failure struct{ Code string }
			_ = json.Unmarshal(rec.Body.Bytes(), &failure) //nolint:errcheck // a body with no error leaves Code empty, which the case compares
			if rec.Code != tt.wantStatus || failure.Code != tt.wantCode || len(chat.sent) != tt.wantSent {
				t.Errorf("= %d %q, sent %d, want %d %q, sent %d (%s)", rec.Code, failure.Code, len(chat.sent), tt.wantStatus, tt.wantCode, tt.wantSent, rec.Body.String())
			}
		})
	}
}
