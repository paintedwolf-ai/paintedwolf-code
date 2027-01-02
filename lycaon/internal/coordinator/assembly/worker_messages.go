package assembly

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// MessageDeliveryRecorder prepares the outstanding messages for a session's
// next request and records reads after a successful response.
type MessageDeliveryRecorder interface {
	PrepareMessages(ctx context.Context, sess *api.Session) (MessageDelivery, error)
	CommitMessages(ctx context.Context, sessionID, responseID string, pending []PendingMessageRead) error
	// RoundFrame reads a worker session's running round; ok is false for a
	// coordinator or a worker with no running round.
	RoundFrame(ctx context.Context, sess *api.Session) (frame WorkerRoundDelivery, ok bool, err error)
}

// PendingMessageRead identifies one message whose complete body was placed in
// the current request and will be recorded as read if the provider answers.
type PendingMessageRead struct {
	WorkerID string
	Seq      int64
	// Recipient is empty for a queried message, which its reader's session decides.
	Recipient inject.WorkerMessageRecipient
	// Outcome is how the request settles the message; zero means it was shown.
	Outcome MessageOutcome
}

// MessageOutcome is how an answered request settles a message.
type MessageOutcome int

const (
	// MessagePresented was placed in the request by the host.
	MessagePresented MessageOutcome = iota
	// MessageQueried reached the model whole in a query's output.
	MessageQueried
	// MessageScreened had text replaced by a screening notice in a query's output.
	MessageScreened
)

// QueriedMessages are the messages that command results in this request carry whole
// or screened. Results the request cut or replaced carry none, because their stdout
// no longer matches its receipt.
func QueriedMessages(messages []api.Message) []PendingMessageRead {
	var out []PendingMessageRead
	for _, reads := range transcript.DeliveredMessageReads(messages) {
		item := PendingMessageRead{WorkerID: reads.WorkerID, Seq: reads.Seq}
		switch reads.State {
		case toolcontract.MessageReadComplete:
			item.Outcome = MessageQueried
		case toolcontract.MessageReadBlocked:
			item.Outcome = MessageScreened
		default:
			continue
		}
		out = append(out, item)
	}
	return out
}

// MessageDelivery is one request's outstanding message slice.
type MessageDelivery struct {
	Recipient inject.WorkerMessageRecipient
	Lines     []inject.WorkerMessageLine
	More      bool
	// Notes is how many of its coordinator's notes a worker has yet to read.
	Notes   int
	Pending []PendingMessageRead
}

// WorkerRoundDelivery pairs a worker's running round frame with the opening
// message identities shown in it.
type WorkerRoundDelivery struct {
	Frame   inject.WorkerRoundFrame
	Pending []PendingMessageRead
}

// workerMessagesInject renders the messages the recorder prepared, for a
// coordinator or a worker alike.
func (e *turnContextAssembler) workerMessagesInject(ctx context.Context, sess *api.Session, coordinator bool, frame inject.CoordinatorTurnFrame, history []api.Message, turn *TurnAssemblyScratch) (api.Message, bool, error) {
	recorder := e.deps.Deliveries.Messages
	if recorder == nil || sess == nil {
		return api.Message{}, false, nil
	}
	delivery, err := recorder.PrepareMessages(ctx, sess)
	if err != nil {
		return api.Message{}, false, err
	}
	if len(delivery.Lines) == 0 && delivery.Notes == 0 {
		return api.Message{}, false, nil
	}
	if e.surface == nil {
		return api.Message{}, false, errors.New("worker messages need the turn's tools")
	}
	reader, err := e.surface.recipientReader(ctx, sess, coordinator, frame, history, turn)
	if err != nil {
		return api.Message{}, false, err
	}
	block, err := inject.RenderWorkerMessagesBlock(ctx, e.deps.Injects, reader, sess.ID, delivery.Recipient, delivery.Lines, delivery.More, delivery.Notes)
	if err != nil {
		return api.Message{}, false, err
	}
	if block.Header == "" {
		return api.Message{}, false, nil
	}
	if turn != nil && len(delivery.Pending) > 0 {
		turn.PendingMessages = append(turn.PendingMessages, delivery.Pending...)
	}
	return api.Message{
		Role: api.MessageRoleSystem, Content: strings.TrimSpace(block.Header + "\n\n" + block.Messages),
		Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		ContentParts: inject.WorkerMessagesParts(block, delivery.Recipient),
	}, true, nil
}

// workerRoundInject renders a worker's standing round frame.
func (e *turnContextAssembler) workerRoundInject(ctx context.Context, sess *api.Session, turn *TurnAssemblyScratch) (api.Message, bool, error) {
	recorder := e.deps.Deliveries.Messages
	if recorder == nil || sess == nil || !sess.IsWorkerChild() {
		return api.Message{}, false, nil
	}
	delivery, ok, err := recorder.RoundFrame(ctx, sess)
	if err != nil || !ok {
		return api.Message{}, false, err
	}
	block, err := inject.RenderWorkerRoundBlock(ctx, e.deps.Injects, sess.ID, delivery.Frame)
	if err != nil {
		return api.Message{}, false, err
	}
	if block.Header == "" {
		return api.Message{}, false, nil
	}
	if turn != nil && len(delivery.Pending) > 0 {
		turn.PendingMessages = append(turn.PendingMessages, delivery.Pending...)
	}
	return api.Message{
		Role: api.MessageRoleSystem, Content: strings.TrimSpace(block.Header + "\n\n" + block.Messages),
		ContextPinned: true,
		Origin:        api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		ContentParts: inject.WorkerMessagesParts(block, inject.RecipientWorker),
	}, true, nil
}
