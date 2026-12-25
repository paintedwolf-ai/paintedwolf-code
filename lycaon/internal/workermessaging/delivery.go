// Package workermessaging delivers messages between a coordinator and its
// workers into model requests. Each recipient session gets the oldest
// undelivered page before a request; the page commits only after the
// response succeeds, so a failed request replays it.
package workermessaging

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Line and byte bounds across one coordinator or worker request; any remaining
// messages stay queued for later requests.
const (
	maxCoordinatorLines = 32
	maxCoordinatorBytes = workerrecords.MaxHistoryPageBytes
)

// Delivery prepares and commits message pages through the worker records.
type Delivery struct {
	Records *workerrecords.Store
	// CarriedSubscriptions lists the subscriptions a round has running.
	CarriedSubscriptions func(ctx context.Context, childSessionID, jobID string) ([]string, error)
}

var _ assembly.MessageDeliveryRecorder = (*Delivery)(nil)

func workerActor(sess *api.Session) workerrecords.Actor {
	return workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleWorker, PrincipalID: sess.ID}
}

func coordinatorActor(sess *api.Session) workerrecords.Actor {
	return workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
}

// PrepareMessages lists the session's outstanding messages for the next
// request: as a worker, the running round's non-opening instructions; as a
// coordinator, fair byte-bounded slices across the workers this session
// started, ordered by oldest unread message. A worker that has started workers
// of its own shares one request allowance fairly across both sides.
func (d *Delivery) PrepareMessages(ctx context.Context, sess *api.Session) ([]assembly.MessageDelivery, error) {
	if d == nil || d.Records == nil || sess == nil {
		return nil, nil
	}
	pending, err := d.Records.Messages.PendingCoordinatorMessageWorkers(ctx, coordinatorActor(sess))
	if err != nil {
		return nil, err
	}
	if !sess.IsWorkerChild() {
		coordPage, _, ok, err := d.prepareCoordinatorMessages(ctx, sess, pending, maxCoordinatorLines, maxCoordinatorBytes)
		if err != nil || !ok {
			return nil, err
		}
		return []assembly.MessageDelivery{coordPage}, nil
	}
	if len(pending) == 0 {
		workerPage, _, ok, err := d.prepareWorkerMessages(ctx, sess, workerrecords.MaxPageMessages, maxCoordinatorBytes)
		if err != nil || !ok {
			return nil, err
		}
		return []assembly.MessageDelivery{workerPage}, nil
	}
	// Guarantee the oldest message of each side always fits, then share the
	// remainder of the request allowance fairly between both sides.
	wFirst, wFirstBytes, wHasFirst, err := d.prepareWorkerMessages(ctx, sess, 1, maxCoordinatorBytes)
	if err != nil {
		return nil, err
	}
	if !wHasFirst {
		coordPage, _, ok, err := d.prepareCoordinatorMessages(ctx, sess, pending, maxCoordinatorLines, maxCoordinatorBytes)
		if err != nil || !ok {
			return nil, err
		}
		return []assembly.MessageDelivery{coordPage}, nil
	}
	cFirst, cFirstBytes, cHasFirst, err := d.prepareCoordinatorMessages(ctx, sess, pending[:1], 1, maxCoordinatorBytes)
	if err != nil {
		return nil, err
	}
	if !cHasFirst {
		workerPage, _, ok, err := d.prepareWorkerMessages(ctx, sess, workerrecords.MaxPageMessages, maxCoordinatorBytes)
		if err != nil || !ok {
			return nil, err
		}
		return []assembly.MessageDelivery{workerPage}, nil
	}
	remLines := max(0, maxCoordinatorLines-len(wFirst.Lines)-len(cFirst.Lines))
	remBytes := max(0, maxCoordinatorBytes-wFirstBytes-cFirstBytes)
	workerPage, workerBytes, workerOK, err := d.prepareWorkerMessages(ctx, sess, len(wFirst.Lines)+remLines/2, wFirstBytes+remBytes/2)
	if err != nil {
		return nil, err
	}
	coordLineCap := max(len(cFirst.Lines), maxCoordinatorLines-len(workerPage.Lines))
	coordByteCap := max(cFirstBytes, maxCoordinatorBytes-workerBytes)
	coordPage, coordBytes, coordOK, err := d.prepareCoordinatorMessages(ctx, sess, pending, coordLineCap, coordByteCap)
	if err != nil {
		return nil, err
	}
	if workerOK && workerPage.More {
		remLines2 := maxCoordinatorLines - len(coordPage.Lines)
		remBytes2 := maxCoordinatorBytes - coordBytes
		if remLines2 > len(workerPage.Lines) && remBytes2 > workerBytes {
			workerPage, _, workerOK, err = d.prepareWorkerMessages(ctx, sess, remLines2, remBytes2)
			if err != nil {
				return nil, err
			}
		}
	}
	var pages []assembly.MessageDelivery
	if workerOK {
		pages = append(pages, workerPage)
	}
	if coordOK {
		pages = append(pages, coordPage)
	}
	return pages, nil
}

func (d *Delivery) prepareWorkerMessages(ctx context.Context, sess *api.Session, maxLines, maxBytes int) (assembly.MessageDelivery, int, bool, error) {
	actor := workerActor(sess)
	w, err := d.Records.Self(ctx, actor)
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		return assembly.MessageDelivery{}, 0, false, nil
	}
	if err != nil {
		return assembly.MessageDelivery{}, 0, false, err
	}
	out := assembly.MessageDelivery{Recipient: inject.RecipientWorker}
	addedBytes, err := d.collectOutstanding(ctx, actor, w.ID, w.Name, workerrecords.OutstandingOptions{
		Limit:                maxLines,
		MaxBytes:             maxBytes,
		ExcludeRoundOpenings: true,
	}, &out)
	if err != nil {
		return assembly.MessageDelivery{}, 0, false, err
	}
	return out, addedBytes, len(out.Lines) > 0 || out.More, nil
}

func (d *Delivery) prepareCoordinatorMessages(ctx context.Context, sess *api.Session, pending []workerrecords.PendingMessageWorker, maxLines, maxBytes int) (assembly.MessageDelivery, int, bool, error) {
	actor := coordinatorActor(sess)
	out := assembly.MessageDelivery{Recipient: inject.RecipientCoordinator}
	usedBytes := 0
	for i, w := range pending {
		remLines := maxLines - len(out.Lines)
		remBytes := maxBytes - usedBytes
		if remLines <= 0 || remBytes <= 0 {
			out.More = true
			break
		}
		sep := 0
		if len(out.Lines) > 0 {
			sep = 1
		}
		avail := remBytes - sep
		if avail <= 0 {
			out.More = true
			break
		}
		remWorkers := len(pending) - i
		lineQuota := max(1, remLines/remWorkers)
		byteQuota := min(max(1, remBytes/remWorkers), avail)
		prevMore := out.More
		addedBytes, err := d.collectOutstanding(ctx, actor, w.ID, w.Name, workerrecords.OutstandingOptions{
			Limit:    lineQuota,
			MaxBytes: byteQuota,
		}, &out)
		if err != nil {
			return assembly.MessageDelivery{}, 0, false, err
		}
		if addedBytes == 0 && byteQuota < avail {
			out.More = prevMore
			addedBytes, err = d.collectOutstanding(ctx, actor, w.ID, w.Name, workerrecords.OutstandingOptions{
				Limit:    lineQuota,
				MaxBytes: avail,
			}, &out)
			if err != nil {
				return assembly.MessageDelivery{}, 0, false, err
			}
		}
		if addedBytes > 0 {
			usedBytes += sep + addedBytes
		}
	}
	return out, usedBytes, len(out.Lines) > 0 || out.More, nil
}

func (d *Delivery) collectOutstanding(ctx context.Context, actor workerrecords.Actor, workerID, workerName string, opts workerrecords.OutstandingOptions, out *assembly.MessageDelivery) (int, error) {
	page, err := d.Records.Messages.ListOutstanding(ctx, actor, workerID, opts)
	if err != nil {
		return 0, err
	}
	if page.More {
		out.More = true
	}
	if len(page.Messages) == 0 {
		return 0, nil
	}
	framedName := ""
	if out.Recipient == inject.RecipientCoordinator {
		framedName = workerName
	}
	addedBytes := 0
	for i, m := range page.Messages {
		if i > 0 {
			addedBytes++
		}
		addedBytes += workerrecords.FramedMessageBytes(m, framedName)
		out.Lines = append(out.Lines, inject.WorkerMessageLine{
			Worker: workerName, Seq: m.Seq, ReplyToSeq: m.ReplyTarget(), NeedsReply: m.NeedsReply,
			Body: m.Body, ArtifactRef: m.ArtifactRef,
		})
		out.Pending = append(out.Pending, assembly.PendingMessageRead{
			WorkerID:  workerID,
			Seq:       m.Seq,
			Recipient: out.Recipient,
		})
	}
	return addedBytes, nil
}

// CommitMessages records read facts for the exact messages shown in an
// answered request in a single transaction, checking the recipient for each side.
func (d *Delivery) CommitMessages(ctx context.Context, sessionID, responseID string, pending []assembly.PendingMessageRead) error {
	if d == nil || d.Records == nil {
		return nil
	}
	var batches []workerrecords.ActorOutcomes
	for _, side := range []struct {
		recipient inject.WorkerMessageRecipient
		role      workerrecords.Role
	}{{inject.RecipientWorker, workerrecords.RoleWorker}, {inject.RecipientCoordinator, workerrecords.RoleCoordinator}} {
		actor := workerrecords.Actor{SessionID: sessionID, Role: side.role, PrincipalID: sessionID}
		outcomes, err := d.outcomesForRecipient(ctx, actor, side.recipient, pending)
		if err != nil {
			return err
		}
		if len(outcomes.Presented)+len(outcomes.Queried)+len(outcomes.Screened) > 0 {
			batches = append(batches, workerrecords.ActorOutcomes{Actor: actor, Outcomes: outcomes})
		}
	}
	_, err := d.Records.Messages.RecordActorOutcomes(ctx, batches, responseID)
	return err
}

func (d *Delivery) outcomesForRecipient(ctx context.Context, actor workerrecords.Actor, recipient inject.WorkerMessageRecipient, pending []assembly.PendingMessageRead) (workerrecords.MessageOutcomes, error) {
	var outcomes workerrecords.MessageOutcomes
	for _, item := range pending {
		if item.Recipient != recipient {
			continue
		}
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
	var err error
	if outcomes.Queried, err = d.Records.Messages.NotRead(ctx, actor, outcomes.Queried); err != nil {
		return workerrecords.MessageOutcomes{}, err
	}
	if outcomes.Screened, err = d.Records.Messages.NotRead(ctx, actor, outcomes.Screened); err != nil {
		return workerrecords.MessageOutcomes{}, err
	}
	return outcomes, nil
}

// Unread keeps the messages that sessionID receives as a coordinator and has
// yet to read. A worker reads its instructions from its round, never by query.
func (d *Delivery) Unread(ctx context.Context, sessionID string, messages []api.CommandMessageRead) ([]api.CommandMessageRead, error) {
	if d == nil || d.Records == nil || len(messages) == 0 {
		return nil, nil
	}
	refs := make([]workerrecords.MessageRef, 0, len(messages))
	for _, message := range messages {
		refs = append(refs, workerrecords.MessageRef{WorkerID: message.WorkerID, Seq: message.Seq})
	}
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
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
	frame, ok, err := d.Records.RoundFrame(ctx, workerActor(sess))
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
			StartRejected:    frame.StartRejected,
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
		out.Frame.Instructions = append(out.Frame.Instructions, inject.WorkerMessageLine{
			Seq: m.Seq, ReplyToSeq: m.ReplyTarget(), Body: m.Body, ArtifactRef: m.ArtifactRef,
		})
		out.Pending = append(out.Pending, assembly.PendingMessageRead{
			WorkerID:  frame.WorkerID,
			Seq:       m.Seq,
			Recipient: inject.RecipientWorker,
		})
	}
	return out, true, nil
}
