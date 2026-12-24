package assembly

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// MessageDeliveryRecorder reads what a session's next request says about its
// worker messages and records reads after a successful response.
type MessageDeliveryRecorder interface {
	// CoordinatorStatus counts what a coordinator has not read and names who
	// waits for its reply.
	CoordinatorStatus(ctx context.Context, sess *api.Session) (inject.CoordinatorMessageStatus, error)
	// LeftOut counts the instructions of a worker's running round, beside those
	// its frame shows, that a request built from history may lack.
	LeftOut(ctx context.Context, sess *api.Session, history []api.Message) (round int64, count int, err error)
	// UnreadNotes counts the coordinator's notes that a worker has not read.
	UnreadNotes(ctx context.Context, sess *api.Session) (int64, error)
	CommitMessages(ctx context.Context, sessionID, responseID string, reads MessageReads) error
	// RoundFrame reads a worker session's running round; ok is false for a
	// coordinator or a worker with no running round.
	RoundFrame(ctx context.Context, sess *api.Session) (frame WorkerRoundDelivery, ok bool, err error)
}

// MessageReads is what one answered request carried of worker messages.
type MessageReads struct {
	Pending []PendingMessageRead
	// Placed are the stored instructions the request contained.
	Placed []DeliveredInstruction
}

// DeliveredInstruction is a stored instruction as a request carried it.
type DeliveredInstruction struct {
	MessageID string
	Content   string
}

// DeliveredInstructions are the stored worker instructions in messages.
func DeliveredInstructions(messages []api.Message) []DeliveredInstruction {
	var out []DeliveredInstruction
	for _, msg := range messages {
		if msg.Kind == api.MessageKindWorkerInstruction {
			out = append(out, DeliveredInstruction{MessageID: msg.ID, Content: msg.Content})
		}
	}
	return out
}

// PendingMessageRead identifies one message whose complete body was placed in
// the current request and will be recorded as read if the provider answers.
type PendingMessageRead struct {
	WorkerID string
	Seq      int64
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

// QueriedMessages are the messages that command results in this
// request carry whole or screened. Results the request cut or replaced carry
// none, because their stdout no longer matches its receipt.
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

// WorkerRoundDelivery pairs a worker's running round frame with the opening
// message identities shown in it.
type WorkerRoundDelivery struct {
	Frame   inject.WorkerRoundFrame
	Pending []PendingMessageRead
}

// workerMessagesInject tells a coordinator what its workers sent, and a worker
// how many instructions its conversation may lack and how many notes it has not
// read. It carries no message.
func (e *turnContextAssembler) workerMessagesInject(ctx context.Context, sess *api.Session, coordinator bool, frame inject.CoordinatorTurnFrame, history []api.Message, turn *TurnAssemblyScratch) (api.Message, bool, error) {
	recorder := e.deps.Deliveries.Messages
	if recorder == nil || sess == nil {
		return api.Message{}, false, nil
	}
	var render func(prompts.Reader) (string, error)
	if sess.IsWorkerChild() {
		var status inject.WorkerMessageStatus
		var err error
		if status.Round, status.LeftOut, err = recorder.LeftOut(ctx, sess, history); err != nil {
			return api.Message{}, false, err
		}
		if status.UnreadNotes, err = recorder.UnreadNotes(ctx, sess); err != nil || status.Empty() {
			return api.Message{}, false, err
		}
		render = func(reader prompts.Reader) (string, error) {
			return inject.RenderWorkerMessageStatus(ctx, e.deps.Injects, reader, sess.ID, status)
		}
	} else {
		status, err := recorder.CoordinatorStatus(ctx, sess)
		if err != nil || status.Empty() {
			return api.Message{}, false, err
		}
		render = func(reader prompts.Reader) (string, error) {
			return inject.RenderCoordinatorMessageStatus(ctx, e.deps.Injects, reader, sess.ID, status)
		}
	}
	var reader prompts.Reader
	if e.surface != nil {
		var err error
		if reader, _, err = e.surface.commandJobsReader(ctx, sess, coordinator, frame, history, turn); err != nil {
			return api.Message{}, false, err
		}
	}
	text, err := render(reader)
	if err != nil {
		return api.Message{}, false, err
	}
	return api.Message{
		Role: api.MessageRoleSystem, Content: text,
		Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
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
		ContentParts: inject.WorkerMessagesParts(block),
	}, true, nil
}
