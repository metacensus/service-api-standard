// Package analysis serves the AnalysisRoutes go/service leaves unimplemented,
// a spec's conversation with its agent, and holds UpdateAnalysisSpec to the
// spec's session. go/service serves the rest of AnalysisRoutes; Mount puts
// the two together.
package analysis

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/metacensus/library-api/go/auth"
	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server"
	"github.com/metacensus/library-api/go/service"
	"github.com/metacensus/library-api/go/store"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The session's refusals, which store.Kind does not name.
const (
	// SandboxRequired: the spec's first message, and its latest revision names
	// no sandbox to open the session in.
	SandboxRequired store.Kind = "sandbox_required"
	// SandboxChanged: a revision or a proposal names a sandbox other than the
	// one the spec's session opened in.
	SandboxChanged store.Kind = "sandbox_changed"
)

// Store is store.Analyses and a spec's conversation. Every message is minted
// above it but its seq; the caller's membership and the message's content are
// checked above it too.
type Store interface {
	store.Analyses

	// SendAnalysisMessage stores a member's message as the spec's next,
	// setting its seq. The first opens the spec's session in its latest
	// revision's sandbox.
	//
	// NotFound if the topic holds no such spec. SandboxRequired if it opens
	// the session and that sandbox is Unspecified.
	SendAnalysisMessage(ctx context.Context, record *v1.AnalysisMessage) error

	// ReplyAnalysisMessage stores the agent's reply as the spec's next
	// message, setting its seq.
	//
	// NotFound if the topic holds no such spec. NotRunner if the spec has no
	// session. Then, for a proposal, StaleRevision if its base_revision is not
	// the spec's latest, and SandboxChanged if its sandbox is not the
	// session's.
	ReplyAnalysisMessage(ctx context.Context, record *v1.AnalysisMessage) error

	// ListAnalysisMessages returns the spec's messages whose seq is greater
	// than after, in seq order. NotFound if the topic holds no such spec.
	ListAnalysisMessages(ctx context.Context, topicID, specID string, after uint32) ([]*v1.AnalysisMessage, error)

	// HoldsCell reports whether the topic's run holds cell.
	HoldsCell(ctx context.Context, topicID, runID string, cell *v1.AnalysisCell) (bool, error)
}

// Config is what Routes needs.
type Config struct {
	// Store holds topics and their members.
	Store store.Store
	// Analyses holds specs and their conversations.
	Analyses Store
	// Handlers serves UpdateAnalysisSpec beneath the session's check.
	Handlers *service.Handlers
	// Now mints recorded; defaults to time.Now.
	Now func() time.Time
	// Worker is the caller the service binds to every spec's session, the one
	// ReplyAnalysisMessage admits; empty binds none.
	Worker string
}

// Routes serves the conversation's routes and UpdateAnalysisSpec; Mount
// mounts only those.
type Routes struct {
	server.UnimplementedAnalysisRoutes
	cfg Config
}

func New(cfg Config) *Routes {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Routes{cfg: cfg}
}

func (r *Routes) SendAnalysisMessage(ctx context.Context, req *v1.AnalysisMessageSendRequest) (*v1.AnalysisMessage, error) {
	caller, merr := r.member(ctx, req.GetTopicId())
	if merr != nil {
		return nil, merr
	}
	if err := checkMessage(req.GetText(), req.GetAbout()); err != nil {
		return nil, err
	}
	if err := r.heldAbout(ctx, req.GetTopicId(), req.GetAnalysisSpecId(), req.GetAbout()); err != nil {
		return nil, err
	}
	record := &v1.AnalysisMessage{
		Recorded:       timestamppb.New(r.cfg.Now()),
		TopicId:        req.GetTopicId(),
		AnalysisSpecId: req.GetAnalysisSpecId(),
		Role:           v1.AnalysisMessage_Member,
		UserId:         caller,
		Text:           req.GetText(),
		About:          req.GetAbout(),
	}
	if err := r.cfg.Analyses.SendAnalysisMessage(ctx, record); err != nil {
		return nil, mapErr(err)
	}
	return record, nil
}

func (r *Routes) ReplyAnalysisMessage(ctx context.Context, req *v1.AnalysisMessageReplyRequest) (*v1.AnalysisMessage, error) {
	caller, cerr := callerOf(ctx)
	if cerr != nil {
		return nil, cerr
	}
	if _, err := r.cfg.Store.GetTopic(ctx, req.GetTopicId()); err != nil {
		return nil, mapErr(err)
	}
	if r.cfg.Worker == "" || caller != r.cfg.Worker {
		return nil, mapErr(store.NotRunner)
	}
	if err := checkMessage(req.GetText(), req.GetAbout()); err != nil {
		return nil, err
	}
	if p := req.GetProposal(); p != nil {
		if err := checkSpec(&v1.AnalysisSpec{
			Question: p.GetQuestion(), Selection: p.GetSelection(), Comparability: p.GetComparability(),
			Plan: p.GetPlan(), Sandbox: p.GetSandbox(),
		}); err != nil {
			return nil, messageInvalid("the proposal: " + err.Error())
		}
	}
	if err := r.heldAbout(ctx, req.GetTopicId(), req.GetAnalysisSpecId(), req.GetAbout()); err != nil {
		return nil, err
	}
	record := &v1.AnalysisMessage{
		Recorded:       timestamppb.New(r.cfg.Now()),
		TopicId:        req.GetTopicId(),
		AnalysisSpecId: req.GetAnalysisSpecId(),
		Role:           v1.AnalysisMessage_Agent,
		Text:           req.GetText(),
		About:          req.GetAbout(),
		Proposal:       req.GetProposal(),
	}
	if err := r.cfg.Analyses.ReplyAnalysisMessage(ctx, record); err != nil {
		return nil, mapErr(err)
	}
	return record, nil
}

func (r *Routes) ListAnalysisMessages(ctx context.Context, req *v1.AnalysisMessageListRequest) (*v1.AnalysisMessageList, error) {
	if _, merr := r.member(ctx, req.GetTopicId()); merr != nil {
		return nil, merr
	}
	items, err := r.cfg.Analyses.ListAnalysisMessages(ctx, req.GetTopicId(), req.GetAnalysisSpecId(), req.GetAfter())
	if err != nil {
		return nil, mapErr(err)
	}
	return &v1.AnalysisMessageList{Items: items}, nil
}

// UpdateAnalysisSpec is go/service's, with the store's SandboxChanged
// answered as the contract's 409.
func (r *Routes) UpdateAnalysisSpec(ctx context.Context, req *v1.AnalysisSpecUpdateRequest) (*v1.AnalysisSpec, error) {
	spec, err := r.cfg.Handlers.UpdateAnalysisSpec(ctx, req)
	var e *server.Error
	if errors.As(err, &e) && store.KindOf(e.Err) == SandboxChanged {
		return nil, mapErr(e.Err)
	}
	return spec, err
}

// checkMessage refuses what the contract answers 400 message_invalid.
func checkMessage(text string, about *v1.AnalysisMessage_About) *server.Error {
	switch {
	case strings.TrimSpace(text) == "":
		return messageInvalid("a message needs text")
	case about == nil:
		return nil
	case about.GetCell() == nil && about.GetAnalysisId() == "" && about.GetQuote() == "":
		return messageInvalid("an about needs a cell, an analysis or a quote")
	case (about.GetStep() != "" || about.GetRef() != "") && about.GetAnalysisId() == "":
		return messageInvalid("an about with a step or a ref needs its analysis")
	case about.GetRef() != "" && !strings.HasPrefix(about.GetRef(), about.GetStep()+"/"):
		return messageInvalid("an about's ref does not start with its step")
	}
	return nil
}

// heldAbout refuses an about naming what the spec does not hold: 404 for an
// unknown spec or analysis, 422 for a cell its latest revision's run does not
// hold, another spec's analysis, or a ref that analysis's receipt does not
// hold.
func (r *Routes) heldAbout(ctx context.Context, topicID, specID string, about *v1.AnalysisMessage_About) *server.Error {
	spec, err := r.cfg.Analyses.GetAnalysisSpec(ctx, topicID, specID, 0)
	if err != nil {
		return mapErr(err)
	}
	if cell := about.GetCell(); cell != nil {
		held, err := r.cfg.Analyses.HoldsCell(ctx, topicID, spec.GetSelection().GetRunId(), cell)
		if err != nil {
			return mapErr(err)
		}
		if !held {
			return invalidContent("the latest revision's run holds no such cell")
		}
	}
	if id := about.GetAnalysisId(); id != "" {
		a, err := r.cfg.Analyses.GetAnalysis(ctx, topicID, id)
		if err != nil {
			return mapErr(err)
		}
		if a.GetAnalysisSpecId() != specID {
			return invalidContent("the analysis is another spec's")
		}
		if ref := about.GetRef(); ref != "" && !holdsRef(a.GetReceipt(), ref) {
			return invalidContent("the analysis's receipt holds no such ref")
		}
	}
	return nil
}

func holdsRef(receipt *v1.AnalysisReceipt, ref string) bool {
	for _, v := range receipt.GetValues() {
		if v.GetRef() == ref {
			return true
		}
	}
	return false
}

// member is the caller, once the caller is a member of the topic, as
// go/service checks it.
func (r *Routes) member(ctx context.Context, topicID string) (string, *server.Error) {
	caller, cerr := callerOf(ctx)
	if cerr != nil {
		return "", cerr
	}
	if _, err := r.cfg.Store.GetTopic(ctx, topicID); err != nil {
		return "", mapErr(err)
	}
	_, err := r.cfg.Store.GetMember(ctx, topicID, caller)
	if store.KindOf(err) == store.NotFound {
		return "", &server.Error{Status: http.StatusForbidden, Code: "not_member", Message: "only a topic's member may use this route"}
	}
	if err != nil {
		return "", mapErr(err)
	}
	return caller, nil
}

func callerOf(ctx context.Context) (string, *server.Error) {
	id, ok := auth.CallerFrom(ctx)
	if !ok || id == "" {
		return "", &server.Error{Status: http.StatusUnauthorized, Code: "unauthenticated", Message: "authentication required"}
	}
	return id, nil
}

func messageInvalid(msg string) *server.Error {
	return &server.Error{Status: http.StatusBadRequest, Code: "message_invalid", Message: msg}
}

func invalidContent(msg string) *server.Error {
	return &server.Error{Status: http.StatusUnprocessableEntity, Code: "invalid_content", Message: msg}
}

// mapErr turns a store error into the contract's response, as go/service's
// does, and the session's refusals besides.
func mapErr(err error) *server.Error {
	e := func(status int, code, msg string) *server.Error {
		return &server.Error{Status: status, Code: code, Message: msg, Err: err}
	}
	switch store.KindOf(err) {
	case store.NotFound:
		return e(http.StatusNotFound, "not_found", "not found")
	case store.InvalidContent:
		return e(http.StatusUnprocessableEntity, "invalid_content", "the request cannot be satisfied against current state")
	case store.Unavailable:
		return e(http.StatusServiceUnavailable, "unavailable", "the backend is temporarily unavailable")
	case store.StaleRevision:
		return e(http.StatusConflict, "stale_revision", "the revision is not the record's latest")
	case store.NotRunner:
		return e(http.StatusForbidden, "not_runner", "the caller is not the worker bound to the write")
	case SandboxRequired:
		return e(http.StatusConflict, "sandbox_required", "the spec's latest revision names no sandbox")
	case SandboxChanged:
		return e(http.StatusConflict, "sandbox_changed", "the sandbox is not the one the spec's session opened in")
	default:
		return e(http.StatusInternalServerError, "internal", "internal error")
	}
}
