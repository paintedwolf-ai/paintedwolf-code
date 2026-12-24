// Package workermessaging decides what model requests carry of the messages
// between a coordinator and its workers. A worker's instructions are stored in
// its conversation where they were first shown; a coordinator is told what is
// waiting and reads it by query. A message counts as read only once a request
// that carried it whole was answered.
package workermessaging

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordreads"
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

var (
	_ assembly.MessageDeliveryRecorder = (*Delivery)(nil)
	_ recordreads.Ledger               = (*Delivery)(nil)
)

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

// CommitMessages records the instructions the host placed in a worker's
// answered request.
func (d *Delivery) CommitMessages(ctx context.Context, sessionID, responseID string, reads assembly.MessageReads) error {
	if d == nil || d.Records == nil || len(reads.Pending)+len(reads.Placed) == 0 {
		return nil
	}
	actor := workerActor(sessionID)
	var outcomes workerrecords.MessageOutcomes
	if err := d.placedOutcomes(ctx, actor, reads.Placed, &outcomes); err != nil {
		return err
	}
	for _, item := range reads.Pending {
		outcomes.Presented = append(outcomes.Presented, workerrecords.MessageRef{WorkerID: item.WorkerID, Seq: item.Seq})
	}
	_, err := d.Records.Messages.RecordOutcomes(ctx, actor, outcomes, responseID)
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

// A worker reads its instructions from its round, so only the coordinator's
// messages are read by query.
func queryReader(sessionID string) workerrecords.Actor {
	return workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
}

// messageRefs names the messages of worker_rounds identities: worker, round
// and sequence, of which the sequence is unique within the worker.
func messageRefs(identities [][]string) ([]workerrecords.MessageRef, error) {
	refs := make([]workerrecords.MessageRef, 0, len(identities))
	for _, identity := range identities {
		if len(identity) != 3 {
			return nil, fmt.Errorf("worker message identity has %d values", len(identity))
		}
		seq, err := strconv.ParseInt(identity[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("worker message sequence: %w", err)
		}
		refs = append(refs, workerrecords.MessageRef{WorkerID: identity[0], Seq: seq})
	}
	return refs, nil
}

// NotReadRecords keeps the messages that a coordinator session receives and
// has yet to read.
func (d *Delivery) NotReadRecords(ctx context.Context, sessionID string, identities [][]string) ([][]string, error) {
	refs, err := messageRefs(identities)
	if err != nil || len(refs) == 0 {
		return nil, err
	}
	unread, err := d.Records.Messages.NotRead(ctx, queryReader(sessionID), refs)
	if err != nil {
		return nil, err
	}
	var out [][]string
	for i, ref := range refs {
		if slices.Contains(unread, ref) {
			out = append(out, identities[i])
		}
	}
	return out, nil
}

// SettleRecords records the messages an answered request carried by query.
func (d *Delivery) SettleRecords(ctx context.Context, sessionID, responseID string, outcomes recordreads.Outcomes) error {
	whole, err := messageRefs(outcomes.Whole)
	if err != nil {
		return err
	}
	screened, err := messageRefs(outcomes.Screened)
	if err != nil {
		return err
	}
	_, err = d.Records.Messages.RecordOutcomes(ctx, queryReader(sessionID), workerrecords.MessageOutcomes{Queried: whole, Screened: screened}, responseID)
	return err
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
