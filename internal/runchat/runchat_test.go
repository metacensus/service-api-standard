package runchat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/store"
)

const (
	topicID  = "topic-1"
	runID    = "run-1"
	member   = "user-member"
	runAgent = "system:serviceaccount:run-chat:agent"
)

type fakeStore struct{ store.Store }

func (fakeStore) GetTopic(_ context.Context, id string) (*v1.TopicSigned, error) {
	if id != topicID {
		return nil, store.NotFound
	}
	return &v1.TopicSigned{Id: id}, nil
}

func (fakeStore) GetMember(_ context.Context, _, userID string) (*v1.Member, error) {
	if userID != member {
		return nil, store.NotFound
	}
	return &v1.Member{Id: userID}, nil
}

type fakeRuns struct{ store.Runs }

func (fakeRuns) GetRun(_ context.Context, topic, run string) (*v1.Run, error) {
	if topic != topicID || run != runID {
		return nil, store.NotFound
	}
	return &v1.Run{Id: run, TopicId: topic}, nil
}

// fakeChats numbers the messages sent to it from 1.
type fakeChats struct {
	store.RunChats
	sent    []*v1.RunChatMessage
	sendErr error
}

func (f *fakeChats) SendRunChatMessage(_ context.Context, m *v1.RunChatMessage) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent = append(f.sent, m)
	m.Seq = uint32(len(f.sent))
	return nil
}

// agent records each wake and fails with err.
type agent struct {
	woke []*v1.RunChatMessage
	err  error
}

func (a *agent) Wake(_ context.Context, m *v1.RunChatMessage) error {
	a.woke = append(a.woke, m)
	return a.err
}

// as is ctx carrying caller, as the session middleware leaves it.
func as(t *testing.T, caller string) context.Context {
	t.Helper()
	s := auth.NewMemorySessions()
	tok, err := s.IssueWithKey(t.Context(), caller, "key-1")
	if err != nil {
		t.Fatal(err)
	}
	var ctx context.Context
	auth.Middleware(s)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { ctx = r.Context() })).
		ServeHTTP(nil, &http.Request{Header: http.Header{"Authorization": {"Bearer " + tok.Access}}})
	return ctx
}

func TestRoutes_SendRunChatMessage(t *testing.T) {
	tests := []struct {
		name       string
		runWorker  string
		noAgent    bool
		sendErr    error
		wakeErr    error
		wantStored int
		wantWoke   int
		wantErr    bool
		wantLog    string
	}{
		{name: "error - no agent is bound, so nothing is stored or woken", wantErr: true},
		{name: "error - the store fails, so nothing is woken", runWorker: runAgent, sendErr: store.Unavailable, wantErr: true},
		{name: "success - the stored message wakes the agent", runWorker: runAgent, wantStored: 1, wantWoke: 1},
		{name: "success - no agent client wakes none", runWorker: runAgent, noAgent: true, wantStored: 1},
		{name: "success - a failed wake is logged and the message stands", runWorker: runAgent, wakeErr: errors.New("temporal down"), wantStored: 1, wantWoke: 1, wantLog: "run_chat_agent_unwoken"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			chats := &fakeChats{sendErr: tt.sendErr}
			ag := &agent{err: tt.wakeErr}
			sessions := auth.NewMemorySessions()
			handlers := service.New(service.Config{Store: fakeStore{}, Runs: fakeRuns{}, RunChats: chats, RunWorker: tt.runWorker,
				Sessions: sessions, Challenges: auth.NewMemoryChallenges(auth.ChallengeConfig{})})
			cfg := Config{Handlers: handlers, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
			if !tt.noAgent {
				cfg.Agent = ag
			}
			got, err := New(cfg).SendRunChatMessage(as(t, member), &v1.RunChatMessageSendRequest{TopicId: topicID, RunId: runID, Text: "why?"})
			if (err != nil) != tt.wantErr {
				t.Fatalf("SendRunChatMessage = %v, want error %v", err, tt.wantErr)
			}
			if len(chats.sent) != tt.wantStored || len(ag.woke) != tt.wantWoke {
				t.Fatalf("stored %d, woke %d, want %d and %d", len(chats.sent), len(ag.woke), tt.wantStored, tt.wantWoke)
			}
			if tt.wantErr {
				return
			}
			if got != chats.sent[0] || got.GetSeq() != 1 || got.GetUserId() != member {
				t.Errorf("answered %v, want the stored message", got)
			}
			if tt.wantWoke == 1 && ag.woke[0] != got {
				t.Errorf("woke %v, want the stored message", ag.woke[0])
			}
			var entry map[string]any
			if line := strings.TrimSpace(logs.String()); line != "" {
				if err := json.Unmarshal([]byte(line), &entry); err != nil {
					t.Fatal(err)
				}
			}
			if entry["event"] != nilIfEmpty(tt.wantLog) {
				t.Errorf("logged %v, want event %q", entry, tt.wantLog)
			}
		})
	}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
