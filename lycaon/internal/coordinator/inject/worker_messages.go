package inject

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerMessageLine is one delivered message.
type WorkerMessageLine struct {
	Worker      string
	Seq         int64
	ReplyTo     []int64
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

// RenderWorkerMessagesBlock renders a page for the coordinator or for a
// worker, who also learns how many of its coordinator's notes it has yet to
// read. An undeclared recipient renders nothing.
func RenderWorkerMessagesBlock(ctx context.Context, renderer *prompts.InjectRenderer, reader prompts.Reader, sessionID string, recipient WorkerMessageRecipient, lines []WorkerMessageLine, more bool, notes int) (WorkerMessagesBlock, error) {
	if len(lines) == 0 && notes == 0 || !recipient.Valid() {
		return WorkerMessagesBlock{}, nil
	}
	if renderer == nil {
		return WorkerMessagesBlock{}, fmt.Errorf("worker messages inject renderer not configured")
	}
	needsReply := false
	for _, line := range lines {
		needsReply = needsReply || line.NeedsReply
	}
	header, err := anchor.RenderInformWithReader(ctx, anchor.InjectWorkerMessages, anchor.MatchContext{Surface: string(recipient), SessionID: sessionID}, renderer, reader, map[string]any{
		"recipient": string(recipient), "message_count": len(lines), "has_needs_reply": needsReply, "more": more,
		"note_count": notes, "read_notes": recordrelations.UnreadNotesCommand(),
	})
	if err != nil {
		return WorkerMessagesBlock{}, fmt.Errorf("render worker messages: %w", err)
	}
	if strings.TrimSpace(header) == "" {
		return WorkerMessagesBlock{}, fmt.Errorf("worker messages header rendered empty")
	}
	return WorkerMessagesBlock{Header: strings.TrimSpace(header), Messages: workerMessageData(lines, recipient == RecipientCoordinator)}, nil
}

func workerMessageData(lines []WorkerMessageLine, named bool) string {
	var out []string
	for _, line := range lines {
		worker := ""
		if named {
			worker = line.Worker
		}
		label := workerrecords.MessageLabel(worker, line.Seq, line.ReplyTo, line.NeedsReply)
		body := strings.TrimSpace(line.Body)
		if ref := strings.TrimSpace(line.ArtifactRef); ref != "" {
			if body != "" {
				body += " "
			}
			body += "[artifact: " + ref + "]"
		}
		out = append(out, label+": "+body)
	}
	return strings.Join(out, "\n")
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
	if block.Messages == "" {
		return parts
	}
	data := api.MessageContentPart{Content: block.Messages, Origin: api.MessageOriginPeerAgent, Source: "worker_messages"}
	if recipient == RecipientCoordinator {
		data.Authority, data.TrustTier = api.ContentAuthorityNone, api.ContentTrustTierUntrusted
	} else {
		data.Authority, data.TrustTier = api.ContentAuthorityUser, api.ContentTrustTierTrusted
	}
	return append(parts, data)
}
