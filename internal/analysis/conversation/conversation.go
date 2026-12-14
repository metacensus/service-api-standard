// Package conversation is the store port for a spec's conversation with its
// agent, which store.Analyses does not yet carry (metacensus/library-api#325).
package conversation

import (
	"context"

	v1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/store"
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
	// setting its seq, and returns the sandbox of the spec's session. The
	// first opens the session in its latest revision's sandbox.
	//
	// NotFound if the topic holds no such spec. SandboxRequired if it opens
	// the session and that sandbox is Unspecified.
	SendAnalysisMessage(ctx context.Context, record *v1.AnalysisMessage) (v1.AnalysisSandbox_Kind, error)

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
