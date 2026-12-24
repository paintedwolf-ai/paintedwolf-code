// Package workermessaging decides what model requests carry of the messages
// between a coordinator and its workers. A worker's instructions are stored in
// its conversation where they were first shown. Of notes, either side is told
// how many are waiting and reads them by query. A message counts as read only once a request
// that carried it whole was answered.
package workermessaging

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/promptassembly"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Transcript stores placed instructions in the worker's conversation.
type Transcript interface {
	Append(ctx context.Context, sessionID string, messages ...api.Message) error
	GetMessage(ctx context.Context, sessionID, messageID string) (api.Message, error)
}

// Delivery places instructions and records reads through the worker records.
type Delivery struct {
	Records    *workerrecords.Store
	Transcript Transcript
	Injects    *prompts.InjectRenderer
	// CarriedSubscriptions lists the subscriptions a round has running.
	CarriedSubscriptions func(ctx context.Context, childSessionID, jobID string) ([]string, error)
}

var _ assembly.MessageDeliveryRecorder = (*Delivery)(nil)

func workerActor(sessionID string) workerrecords.Actor {
	return workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleWorker, PrincipalID: sessionID}
}

func actorFor(sess *api.Session) workerrecords.Actor {
	role := workerrecords.RoleCoordinator
	if sess.IsWorkerChild() {
		role = workerrecords.RoleWorker
	}
	return workerrecords.Actor{SessionID: sess.ID, Role: role, PrincipalID: sess.ID}
}

// reader is the session as a party to its workers' messages.
func (d *Delivery) reader(ctx context.Context, sessionID string) (workerrecords.Actor, error) {
	actor := workerActor(sessionID)
	_, err := d.Records.Self(ctx, actor)
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		actor.Role, err = workerrecords.RoleCoordinator, nil
	}
	return actor, err
}

// CoordinatorStatus reads what a coordinator is told about its workers' messages.
func (d *Delivery) CoordinatorStatus(ctx context.Context, sess *api.Session) (inject.CoordinatorMessageStatus, error) {
	if d == nil || d.Records == nil || sess == nil || sess.IsWorkerChild() {
		return inject.CoordinatorMessageStatus{}, nil
	}
	status, err := d.Records.Messages.CoordinatorStatus(ctx, actorFor(sess))
	return inject.CoordinatorMessageStatus(status), err
}

// TakeInstructions stores, before a worker's next model call, the instructions
// its conversation does not contain yet, in the order they were sent. Each
// takes its own id, so it is stored once; after a rewind removed it, it is
// stored again. What does not fit follows before the next call.
func (d *Delivery) TakeInstructions(ctx context.Context, sessionID string) ([]api.Message, error) {
	if d == nil || d.Records == nil {
		return nil, nil
	}
	_, instructions, err := d.Records.Messages.InstructionsToPlace(ctx, workerActor(sessionID))
	if err != nil || len(instructions) == 0 {
		return nil, err
	}
	if d.Transcript == nil || d.Injects == nil {
		return nil, errors.New("worker instructions have no conversation to go into")
	}
	rows := make([]api.Message, 0, len(instructions))
	for _, instruction := range instructions {
		row, err := d.instructionMessage(ctx, sessionID, instruction)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	var out []api.Message
	for i, chosen := range chooseInstructions(instructions, rows) {
		if !chosen {
			continue
		}
		if _, err := d.Transcript.GetMessage(ctx, sessionID, rows[i].ID); err == nil {
			continue
		} else if !errors.Is(err, store.ErrMessageNotFound) {
			return nil, err
		}
		stored := rows[i : i+1]
		if err := d.Transcript.Append(ctx, sessionID, stored...); err != nil {
			return nil, err
		}
		out = append(out, stored[0])
	}
	return out, nil
}

// chooseInstructions marks the instructions the conversation should contain
// now: the oldest ones not shown yet and then the newest shown ones, within the bound
// that keeps them pinned. One always fits, because a body is capped when sent.
func chooseInstructions(instructions []workerrecords.PlacedInstruction, rows []api.Message) []bool {
	left := workerrecords.MaxFrameInstructionBytes
	chosen := make([]bool, len(instructions))
	take := func(i int) bool {
		if len(rows[i].Content) > left {
			return false
		}
		left -= len(rows[i].Content)
		chosen[i] = true
		return true
	}
	for i := range instructions {
		if !instructions[i].Shown && !take(i) {
			return chosen
		}
	}
	for i := len(instructions) - 1; i >= 0; i-- {
		if instructions[i].Shown && !take(i) {
			break
		}
	}
	return chosen
}

func (d *Delivery) instructionMessage(ctx context.Context, sessionID string, instruction workerrecords.PlacedInstruction) (api.Message, error) {
	block, err := inject.RenderWorkerInstruction(ctx, d.Injects, sessionID, instructionLine(instruction.Message), instruction.Shown)
	if err != nil {
		return api.Message{}, err
	}
	return api.Message{
		ID: instruction.ID, Role: api.MessageRoleUser, Kind: api.MessageKindWorkerInstruction,
		Content: block.Header + "\n\n" + block.Messages, ContentParts: inject.WorkerMessagesParts(block),
		Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		Visibility: api.MessageVisibilityInternal, CreatedAt: time.Now().UTC(),
	}, nil
}

func instructionLine(m workerrecords.Message) inject.WorkerMessageLine {
	return inject.WorkerMessageLine{Seq: m.Seq, ReplyToSeq: m.ReplyTarget(), Body: m.Body, ArtifactRef: m.ArtifactRef}
}

// UnreadNotes counts the coordinator's notes that a worker has yet to read.
func (d *Delivery) UnreadNotes(ctx context.Context, sess *api.Session) (int64, error) {
	if d == nil || d.Records == nil || sess == nil || !sess.IsWorkerChild() {
		return 0, nil
	}
	return d.Records.Messages.UnreadNotes(ctx, actorFor(sess))
}

// LeftOut counts the running round's instructions that history is not sure to
// keep: those it lacks and those fitting the request may still remove. Counting
// before the request is fitted, it never misses one that fitting then drops.
func (d *Delivery) LeftOut(ctx context.Context, sess *api.Session, history []api.Message) (int64, int, error) {
	if d == nil || d.Records == nil || sess == nil || !sess.IsWorkerChild() {
		return 0, 0, nil
	}
	round, instructions, err := d.Records.Messages.InstructionsToPlace(ctx, actorFor(sess))
	if err != nil {
		return 0, 0, err
	}
	kept := promptassembly.PinnedInstructions(history)
	leftOut := 0
	for _, instruction := range instructions {
		if !kept[instruction.ID] {
			leftOut++
		}
	}
	return round, leftOut, nil
}

// CommitMessages records read facts for the exact messages shown in an
// answered request.
func (d *Delivery) CommitMessages(ctx context.Context, sessionID, responseID string, reads assembly.MessageReads) error {
	if d == nil || d.Records == nil || len(reads.Pending)+len(reads.Placed) == 0 {
		return nil
	}
	actor, err := d.reader(ctx, sessionID)
	if err != nil {
		return err
	}
	var outcomes workerrecords.MessageOutcomes
	if err := d.placedOutcomes(ctx, actor, reads.Placed, &outcomes); err != nil {
		return err
	}
	for _, item := range reads.Pending {
		ref := workerrecords.MessageRef{WorkerID: item.WorkerID, Seq: item.Seq}
		switch item.Outcome {
		case assembly.MessagePresented:
			outcomes.Presented = append(outcomes.Presented, ref)
		case assembly.MessageQueried:
			outcomes.Queried = append(outcomes.Queried, ref)
		case assembly.MessageScreened:
			outcomes.Screened = append(outcomes.Screened, ref)
		}
	}
	// A command result stays in later requests, so most repeat settled messages.
	if outcomes.Queried, err = d.Records.Messages.NotRead(ctx, actor, outcomes.Queried); err != nil {
		return err
	}
	if outcomes.Screened, err = d.Records.Messages.NotRead(ctx, actor, outcomes.Screened); err != nil {
		return err
	}
	_, err = d.Records.Messages.RecordOutcomes(ctx, actor, outcomes, responseID)
	return err
}

// placedOutcomes settles the stored instructions a request carried. One whose
// words the request altered, as screening does, was not shown whole.
func (d *Delivery) placedOutcomes(ctx context.Context, actor workerrecords.Actor, placed []assembly.DeliveredInstruction, outcomes *workerrecords.MessageOutcomes) error {
	if len(placed) == 0 {
		return nil
	}
	_, instructions, err := d.Records.Messages.InstructionsToPlace(ctx, actor)
	if err != nil {
		return err
	}
	content := make(map[string]string, len(placed))
	for _, item := range placed {
		content[item.MessageID] = item.Content
	}
	for _, instruction := range instructions {
		shown, delivered := content[instruction.ID]
		if !delivered || instruction.Shown {
			continue
		}
		ref := workerrecords.MessageRef{WorkerID: instruction.WorkerID, Seq: instruction.Seq}
		if strings.Contains(shown, strings.TrimSpace(instruction.Body)) {
			outcomes.Presented = append(outcomes.Presented, ref)
		} else {
			outcomes.Screened = append(outcomes.Screened, ref)
		}
	}
	return nil
}

// Unread keeps the notes that a session receives and has yet to read. A worker
// reads its instructions from its round, never by query.
func (d *Delivery) Unread(ctx context.Context, sessionID string, messages []api.CommandMessageRead) ([]api.CommandMessageRead, error) {
	if d == nil || d.Records == nil || len(messages) == 0 {
		return nil, nil
	}
	refs := make([]workerrecords.MessageRef, 0, len(messages))
	for _, message := range messages {
		refs = append(refs, workerrecords.MessageRef{WorkerID: message.WorkerID, Seq: message.Seq})
	}
	actor, err := d.reader(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	unread, err := d.Records.Messages.NotRead(ctx, actor, refs)
	if err != nil {
		return nil, err
	}
	var out []api.CommandMessageRead
	for _, message := range messages {
		if slices.Contains(unread, workerrecords.MessageRef{WorkerID: message.WorkerID, Seq: message.Seq}) {
			out = append(out, message)
		}
	}
	return out, nil
}

// RoundFrame reads a worker session's running round for its every request.
func (d *Delivery) RoundFrame(ctx context.Context, sess *api.Session) (assembly.WorkerRoundDelivery, bool, error) {
	if d == nil || d.Records == nil || sess == nil || !sess.IsWorkerChild() {
		return assembly.WorkerRoundDelivery{}, false, nil
	}
	frame, ok, err := d.Records.RoundFrame(ctx, actorFor(sess))
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		return assembly.WorkerRoundDelivery{}, false, nil
	}
	if err != nil || !ok {
		return assembly.WorkerRoundDelivery{}, false, err
	}
	out := assembly.WorkerRoundDelivery{
		Frame: inject.WorkerRoundFrame{
			Ordinal:          frame.Ordinal,
			StartedBy:        string(frame.StartedBy),
			Charter:          frame.Charter,
			Workspace:        frame.Workspace,
			PriorChange:      frame.PriorChange,
			EarlierResults:   frame.EarlierResults,
			DeliveredResult:  frame.DeliveredResult,
			PriorLegStatus:   frame.PriorLegStatus,
			ResultsAhead:     frame.ResultsAhead,
			UnhandledResults: frame.UnhandledResults,
		},
	}
	if d.CarriedSubscriptions != nil {
		jobID := strings.TrimSpace(workercontext.Job(ctx))
		if jobID == "" {
			jobID = strings.TrimSpace(frame.JobID)
		}
		out.Frame.CarriedSubscriptions, err = d.CarriedSubscriptions(ctx, sess.ID, jobID)
		if err != nil {
			return assembly.WorkerRoundDelivery{}, false, err
		}
	}
	for _, m := range frame.Instructions {
		out.Frame.Instructions = append(out.Frame.Instructions, instructionLine(m))
		out.Pending = append(out.Pending, assembly.PendingMessageRead{
			WorkerID: frame.WorkerID,
			Seq:      m.Seq,
		})
	}
	return out, true, nil
}
