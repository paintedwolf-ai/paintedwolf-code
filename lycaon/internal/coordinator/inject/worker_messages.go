package inject

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerMessageLine is one instruction as its worker is shown it.
type WorkerMessageLine struct {
	Seq         int64
	ReplyToSeq  int64
	Body        string
	ArtifactRef string
}

// WorkerMessageRecipient is the side of a worker conversation a message is
// addressed to. Its value is also the inject surface its text renders on.
type WorkerMessageRecipient string

// The two recipients of a message.
const (
	RecipientCoordinator WorkerMessageRecipient = "coordinator"
	RecipientWorker      WorkerMessageRecipient = "worker"
)

// WorkerMessagesBlock is host framing and the coordinator's own words as a
// separate part, so the words keep the coordinator's authority.
type WorkerMessagesBlock struct {
	Header   string
	Messages string
}

// maxNamedWaitingWorkers bounds the waiting workers a coordinator is told by name.
const maxNamedWaitingWorkers = 3

// CoordinatorMessageStatus is what a coordinator's request says about its
// workers' messages. It carries counts and names, never a message.
type CoordinatorMessageStatus struct {
	UnreadMessages int64
	UnreadWorkers  int64
	AwaitingReply  []string
}

// Empty reports that there is nothing to tell the coordinator.
func (s CoordinatorMessageStatus) Empty() bool {
	return s.UnreadMessages == 0 && len(s.AwaitingReply) == 0
}

// RenderCoordinatorMessageStatus renders the coordinator's line. The read
// commands appear only when the reader can run them.
func RenderCoordinatorMessageStatus(ctx context.Context, renderer *prompts.InjectRenderer, reader prompts.Reader, sessionID string, status CoordinatorMessageStatus) (string, error) {
	if status.Empty() {
		return "", nil
	}
	named := status.AwaitingReply[:min(len(status.AwaitingReply), maxNamedWaitingWorkers)]
	return renderMessageStatus(ctx, renderer, reader, sessionID, RecipientCoordinator, map[string]any{
		"unread_messages": status.UnreadMessages, "unread_workers": status.UnreadWorkers,
		"waiting_names": named, "waiting_others": len(status.AwaitingReply) - len(named),
	})
}

// WorkerMessageStatus is what a worker's request says about its coordinator's
// messages. It carries counts, never a message.
type WorkerMessageStatus struct {
	// LeftOut counts the instructions of Round that its conversation may lack.
	Round   int64
	LeftOut int
	// UnreadNotes counts the notes it has not read.
	UnreadNotes int64
}

// Empty reports that there is nothing to tell the worker.
func (s WorkerMessageStatus) Empty() bool { return s.LeftOut == 0 && s.UnreadNotes == 0 }

// RenderWorkerMessageStatus renders the worker's line. The read commands appear
// only when the reader can run them.
func RenderWorkerMessageStatus(ctx context.Context, renderer *prompts.InjectRenderer, reader prompts.Reader, sessionID string, status WorkerMessageStatus) (string, error) {
	if status.Empty() {
		return "", nil
	}
	return renderMessageStatus(ctx, renderer, reader, sessionID, RecipientWorker, map[string]any{
		"round": status.Round, "left_out": status.LeftOut, "unread_notes": status.UnreadNotes,
	})
}

func renderMessageStatus(ctx context.Context, renderer *prompts.InjectRenderer, reader prompts.Reader, sessionID string, recipient WorkerMessageRecipient, vars map[string]any) (string, error) {
	if renderer == nil {
		return "", fmt.Errorf("worker messages inject renderer not configured")
	}
	vars["recipient"] = string(recipient)
	vars["can_read"] = reader.CanReadRecordRelation(recordrelations.WorkerRounds)
	text, err := anchor.RenderInform(ctx, anchor.InjectWorkerMessages, anchor.MatchContext{Surface: string(recipient), SessionID: sessionID}, renderer, vars)
	if err != nil {
		return "", fmt.Errorf("render worker message status: %w", err)
	}
	if text = strings.TrimSpace(text); text == "" {
		return "", fmt.Errorf("worker message status rendered empty")
	}
	return text, nil
}

// RenderWorkerInstruction renders one instruction for the worker's
// conversation. shownBefore marks one the worker has already been shown.
func RenderWorkerInstruction(ctx context.Context, renderer *prompts.InjectRenderer, sessionID string, line WorkerMessageLine, shownBefore bool) (WorkerMessagesBlock, error) {
	if renderer == nil {
		return WorkerMessagesBlock{}, fmt.Errorf("worker instruction inject renderer not configured")
	}
	header, err := anchor.RenderInform(ctx, anchor.InjectWorkerInstruction, anchor.MatchContext{Surface: string(RecipientWorker), SessionID: sessionID}, renderer, map[string]any{"shown_before": shownBefore})
	if err != nil {
		return WorkerMessagesBlock{}, fmt.Errorf("render worker instruction: %w", err)
	}
	if header = strings.TrimSpace(header); header == "" {
		return WorkerMessagesBlock{}, fmt.Errorf("worker instruction header rendered empty")
	}
	return WorkerMessagesBlock{Header: header, Messages: workerMessageData([]WorkerMessageLine{line})}, nil
}

func workerMessageData(lines []WorkerMessageLine) string {
	var out []string
	for _, line := range lines {
		label := fmt.Sprintf("#%d", line.Seq)
		if line.ReplyToSeq > 0 {
			label += fmt.Sprintf(" (reply to #%d)", line.ReplyToSeq)
		}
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

// WorkerMessagesParts separates host framing from what the coordinator wrote,
// which reaches the worker with the coordinator's authority over it.
func WorkerMessagesParts(block WorkerMessagesBlock) []api.MessageContentPart {
	if block.Header == "" {
		return nil
	}
	parts := []api.MessageContentPart{{
		Content: block.Header, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
	}}
	if block.Messages == "" {
		return parts
	}
	return append(parts, api.MessageContentPart{
		Content: block.Messages, Origin: api.MessageOriginPeerAgent, Source: "worker_messages",
		Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
	})
}
