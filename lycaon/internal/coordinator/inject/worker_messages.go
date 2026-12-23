package inject

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerMessageLine is one delivered message.
type WorkerMessageLine struct {
	Worker      string
	Seq         int64
	ReplyToSeq  int64
	NeedsReply  bool
	Body        string
	ArtifactRef string
}

// WorkerMessageRecipient is the side of a worker conversation a message page
// is delivered to. Its value is also the inject surface the page renders on.
type WorkerMessageRecipient string

// The two recipients of a message page.
const (
	RecipientCoordinator WorkerMessageRecipient = "coordinator"
	RecipientWorker      WorkerMessageRecipient = "worker"
)

// Valid reports one of the declared recipients.
func (r WorkerMessageRecipient) Valid() bool {
	return r == RecipientCoordinator || r == RecipientWorker
}

// WorkerMessagesBlock is a rendered message page: host framing and the
// messages themselves as a separate part, so the bodies keep their sender's
// authority instead of the host's.
type WorkerMessagesBlock struct {
	Header   string
	Messages string
}

// informRenderer renders a reader-free inform of one registry and prompt pack.
type informRenderer func(ctx context.Context, id anchor.ID, surface WorkerMessageRecipient, vars map[string]any) (string, error)

// sessionInforms renders with the bindings in force for sessionID.
func sessionInforms(renderer *prompts.InjectRenderer, sessionID string) informRenderer {
	return func(ctx context.Context, id anchor.ID, surface WorkerMessageRecipient, vars map[string]any) (string, error) {
		return anchor.RenderInform(ctx, id, anchor.MatchContext{Surface: string(surface), SessionID: sessionID}, renderer, vars)
	}
}

// RenderWorkerMessagesBlock renders a page for the coordinator or for a
// worker. An undeclared recipient renders nothing.
func RenderWorkerMessagesBlock(ctx context.Context, renderer *prompts.InjectRenderer, sessionID string, recipient WorkerMessageRecipient, lines []WorkerMessageLine, more bool) (WorkerMessagesBlock, error) {
	if len(lines) == 0 || !recipient.Valid() {
		return WorkerMessagesBlock{}, nil
	}
	needsReply := false
	for _, line := range lines {
		needsReply = needsReply || line.NeedsReply
	}
	render := sessionInforms(renderer, sessionID)
	header, err := render(ctx, anchor.InjectWorkerMessages, recipient, map[string]any{
		"recipient": string(recipient), "message_count": len(lines), "has_needs_reply": needsReply, "more": more,
	})
	if err != nil {
		return WorkerMessagesBlock{}, fmt.Errorf("render worker messages header: %w", err)
	}
	header = strings.TrimSpace(header)
	if header == "" {
		return WorkerMessagesBlock{}, fmt.Errorf("worker messages header rendered empty")
	}
	messages, err := renderMessageContent(ctx, render, recipient, lines)
	if err != nil {
		return WorkerMessagesBlock{}, fmt.Errorf("render worker messages: %w", err)
	}
	return WorkerMessagesBlock{Header: header, Messages: messages}, nil
}

// renderMessageContent renders a page's messages through the pack.
func renderMessageContent(ctx context.Context, render informRenderer, recipient WorkerMessageRecipient, lines []WorkerMessageLine) (string, error) {
	out, err := render(ctx, anchor.InjectWorkerMessageContent, recipient, map[string]any{
		"messages": messageRows(lines, recipient == RecipientCoordinator),
	})
	return strings.TrimRight(out, "\n"), err
}

// messageRows maps messages to template values. Only a coordinator, who has
// several workers, is shown which one wrote each message.
func messageRows(lines []WorkerMessageLine, named bool) []map[string]any {
	rows := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		row := map[string]any{"number": line.Seq, "needs_reply": line.NeedsReply, "body": line.Body}
		if named {
			row["worker"] = line.Worker
		}
		if line.ReplyToSeq > 0 {
			row["reply_to"] = line.ReplyToSeq
		}
		if line.ArtifactRef != "" {
			row["artifact"] = line.ArtifactRef
		}
		rows = append(rows, row)
	}
	return rows
}

// WorkerMessagesParts places a page in a request: trusted host framing, then
// the messages. A worker's words reach its coordinator as untrusted data; a
// coordinator's instructions reach its worker with the coordinator's
// authority over that worker. An undeclared recipient gets no parts.
func WorkerMessagesParts(block WorkerMessagesBlock, recipient WorkerMessageRecipient) []api.MessageContentPart {
	if block.Header == "" || !recipient.Valid() {
		return nil
	}
	parts := []api.MessageContentPart{{
		Content: block.Header, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
	}}
	data := api.MessageContentPart{Content: block.Messages, Origin: api.MessageOriginPeerAgent, Source: "worker_messages"}
	if recipient == RecipientCoordinator {
		data.Authority, data.TrustTier = api.ContentAuthorityNone, api.ContentTrustTierUntrusted
	} else {
		data.Authority, data.TrustTier = api.ContentAuthorityUser, api.ContentTrustTierTrusted
	}
	return append(parts, data)
}
