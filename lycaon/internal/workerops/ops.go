package workerops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Refusal is an operation the worker's state does not admit.
type Refusal struct {
	Worker string
	Op     workerstate.Operation
	View   workerstate.View
	// AgentChange is set when an agent or scope change was refused.
	AgentChange workerstate.AgentChange
	// ChangedResult is the handle of the newest result whose changes are
	// open, else of the newest changed result unless the worker is closed;
	// WorkflowWorkID is a planned leg's work identity. Recovery steps are
	// built from them.
	ChangedResult, WorkflowWorkID string
	// ResultScoped is true when the refusal came from per-result admission,
	// in which case ResultOps holds the operations admitted on that result
	// and ResultFacts holds the result's own facts.
	ResultScoped bool
	ResultOps    []workerstate.Operation
	ResultFacts  workerstate.ResultFacts
	Recovery     workerstate.RecoveryCause
	// ClearableResults are unreadable results to acknowledge before another round.
	ClearableResults []string
}

func resultRefusal(snap Snapshot, resultID string, rf workerstate.ResultFacts, ops []workerstate.Operation, op workerstate.Operation) *Refusal {
	r := refusal(snap, op)
	if resultID != "" {
		r.ChangedResult = resultID
	}
	r.ResultScoped = true
	r.ResultOps = ops
	r.ResultFacts = rf
	return r
}

func refusal(snap Snapshot, op workerstate.Operation) *Refusal {
	r := &Refusal{Worker: snap.Worker.Name, Op: op, View: snap.View, WorkflowWorkID: snap.Worker.WorkflowWorkID, Recovery: snap.Facts.Recovery, ClearableResults: snap.ClearableResults()}
	// Work on a closed worker goes on in a new one, which can build only on open changes.
	closed := snap.View.State == api.WorkerStateClosed
	for i := len(snap.Rounds) - 1; i >= 0; i-- {
		round := snap.Rounds[i]
		change := snap.RoundChange(round)
		if round.ResultID == "" || change == workerstate.ResultChangeNone {
			continue
		}
		if r.ChangedResult == "" && !closed {
			r.ChangedResult = round.ResultID
		}
		if change == workerstate.ResultChangeOpen {
			r.ChangedResult = round.ResultID
			break
		}
	}
	if last := snap.LatestChangedSettled; r.ChangedResult == "" && last != nil && (!closed || snap.RoundChange(*last) == workerstate.ResultChangeOpen) {
		r.ChangedResult = last.ResultID
	}
	return r
}

func (r *Refusal) Error() string {
	if r.AgentChange != workerstate.AgentChangeAdmitted {
		return "worker " + r.Worker + " cannot change agent: " + string(r.AgentChange)
	}
	return "worker " + r.Worker + " is " + string(r.View.State) + " and does not admit " + string(r.Op)
}

// Instruction is what the coordinator sends.
type Instruction struct {
	CallerProfile string
	Worker        string
	Instructions  string
	AskMode       bool
	// Goal replaces the worker's charter with a charter of this goal.
	Goal string
	// AgentType changes the agent between rounds; scope mode follows its lane.
	AgentType string
	// RoundCheck selects how ExpectedRound is validated under the worker lock.
	RoundCheck RoundCheck
	// ExpectedRound is the worker's latest round ordinal observed when the turn
	// was compiled (0 for a roundless worker under RoundCheckExact). The send
	// checks it again in its own transaction.
	ExpectedRound int64
}

// RoundJob is the job a new round runs on.
type RoundJob struct {
	Worker       workerrecords.Worker
	Instructions string
	Goal         string
	AgentType    string
	ScopeMode    string
}

// JobInsert inserts the round's worker job row inside the workerrecords
// transaction that records the round.
type JobInsert func(ctx context.Context, tx *sql.Tx) error

// JobTxHooks inserts the round's worker job row and stages its outbox event
// inside the workerrecords transaction that records the round.
type JobTxHooks struct {
	Insert   JobInsert
	Announce JobInsert
}

// Enqueuer prepares and admits a round's job on the worker's child session,
// then runs write with the prepared job id, execution target, and transactional
// hooks, returning the stored worker task (whether freshly written or observed
// as an existing receipt when write was skipped).
type Enqueuer func(ctx context.Context, job RoundJob, write func(ctx context.Context, jobID, executionTarget string, hooks JobTxHooks) error) (api.WorkerTask, error)

// AgentLane reports whether an agent writes, and whether it is known.
type AgentLane func(agentType string) (write, ok bool)

// Receipt says what an instruction did.
type Receipt struct {
	WorkerID       string                    `json:"-"`
	ChildSessionID string                    `json:"-"`
	Worker         string                    `json:"worker"`
	Outcome        api.WorkerInstructOutcome `json:"outcome"`
	State          api.WorkerState           `json:"state"`
	Round          int64                     `json:"round,omitempty"`
	JobID          string                    `json:"-"`
	AgentType      string                    `json:"-"`
	InstructionSeq int64                     `json:"instruction_seq"`
	// Accounted names the result this instruction accounted for.
	Accounted string `json:"accounted,omitempty"`
}

var (
	// ErrRoundCanceled denotes a previously admitted round whose job was canceled.
	ErrRoundCanceled = errors.New("worker round canceled")
	// ErrUnknownAgent reports an agent change to an agent that does not exist.
	ErrUnknownAgent = errors.New("unknown agent type")
	// ErrNoChanges reports a result whose round changed nothing.
	ErrNoChanges = errors.New("result has no changes")
)

// Service carries out coordinator operations on workers.
type Service struct {
	Coordination *workeradmission.Coordination
	Reader       Reader
	Agents       AgentLane
	// Accounted hears of results an operation accounted for, by job, so the
	// checklist latch can release them.
	Accounted func(sessionID string, jobIDs []string)
	// ResumeReadyWaits resumes workers whose waits are over, which an unread
	// instruction makes them. The queue asks on its own; asking after a stored
	// instruction only has the worker read it sooner.
	ResumeReadyWaits func(ctx context.Context) (int, error)

	// locks serializes operations on one worker so admission and result
	// disposition observe one consistent state.
	locks sync.Map
}

func (s *Service) lockWorker(workerID string) func() {
	mu, _ := s.locks.LoadOrStore(workerID, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

func (s *Service) accounted(sessionID, jobID string) {
	if s.Accounted != nil && jobID != "" {
		s.Accounted(sessionID, []string{jobID})
	}
}

func (s *Service) resolveIdentity(ctx context.Context, actor workerrecords.Actor, name string) (Snapshot, error) {
	w, err := s.Reader.Records.ResolveIdentity(ctx, actor, strings.TrimSpace(name))
	if err != nil {
		return Snapshot{}, err
	}
	return s.Reader.Read(ctx, actor, w)
}

// Instruct queues an instruction for a running round, or starts a new round
// for a worker between rounds. An instruction to a delivered worker accounts
// for its latest complete result: the deliverable stays open on the checklist.
func (s *Service) Instruct(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, in Instruction, enqueue Enqueuer) (Receipt, error) {
	in.Instructions = strings.TrimSpace(in.Instructions)
	in.Goal = strings.TrimSpace(in.Goal)
	in.AgentType = strings.TrimSpace(in.AgentType)
	if in.Instructions == "" {
		return Receipt{}, workerrecords.ErrInvalidMessage
	}
	snap, err := s.resolveIdentity(ctx, actor, in.Worker)
	if err != nil {
		return Receipt{}, err
	}
	// Read the worker again under its lock: another operation may have
	// changed its state meanwhile.
	defer s.lockWorker(snap.Worker.ID)()
	if snap, err = s.resolveIdentity(ctx, actor, in.Worker); err != nil {
		return Receipt{}, err
	}
	op.Instruction = &workerrecords.InstructionRequest{
		WorkerID: snap.Worker.ID, Body: in.Instructions, Goal: in.Goal, AgentType: in.AgentType, AskMode: in.AskMode,
	}
	if prior, ok, err := s.replay(ctx, actor, op, snap); err != nil || ok {
		return prior, err
	}
	w, view := snap.Worker, snap.View
	// Known rosters omit closed workers, so check closure before round membership.
	if view.State == api.WorkerStateClosed && (in.RoundCheck == RoundCheckExact || in.RoundCheck == RoundCheckAbsent) {
		return Receipt{}, refusal(snap, workerstate.OpInstruct)
	}
	if err := s.validateObservedRound(ctx, snap, in); err != nil {
		return Receipt{}, err
	}
	if in.AskMode {
		if err := s.checkAskInstruction(w, in.AgentType); err != nil {
			return Receipt{}, err
		}
	}
	if !view.Admits(workerstate.OpInstruct) {
		return Receipt{}, refusal(snap, workerstate.OpInstruct)
	}
	scope := ""
	if in.AgentType != "" && in.AgentType != w.AgentType {
		write, ok := s.Agents(in.AgentType)
		if !ok {
			return Receipt{}, ErrUnknownAgent
		}
		scope = workerrecords.ScopeRead
		if write {
			scope = workerrecords.ScopeWrite
		}
		if change := workerstate.CheckAgentChange(view, snap.Facts, w.ScopeMode == workerrecords.ScopeWrite, write); change != workerstate.AgentChangeAdmitted {
			r := refusal(snap, workerstate.OpInstruct)
			r.AgentChange = change
			return Receipt{}, r
		}
	} else {
		in.AgentType = ""
	}
	agent := w.AgentType
	if in.AgentType != "" {
		agent = in.AgentType
	}
	if err := s.Coordination.Check(ctx, "instruct_worker", actor.SessionID, in.CallerProfile, agent); err != nil {
		return Receipt{}, err
	}
	if view.State == api.WorkerStateWorking {
		m, err := s.Reader.Records.AppendMessage(ctx, actor, op, w.ID, workerrecords.MessageSpec{
			Body:     in.Instructions,
			Goal:     in.Goal,
			Observed: &in.ExpectedRound,
		})
		if err == nil {
			return s.queued(ctx, w, m), nil
		}
		if !errors.Is(err, workerrecords.ErrNoRunningRound) {
			return Receipt{}, staleRound(w.Name, err)
		}
		// Settlement finished and stopped the worker between resolve and
		// AppendMessage; re-read settled state and start a new round.
		if snap, err = s.resolveIdentity(ctx, actor, in.Worker); err != nil {
			return Receipt{}, err
		}
		w, view = snap.Worker, snap.View
		if !view.Admits(workerstate.OpInstruct) {
			return Receipt{}, refusal(snap, workerstate.OpInstruct)
		}
	}
	var (
		receipt Receipt
		wrote   bool
	)
	if _, err := enqueue(ctx, RoundJob{Worker: w, Instructions: in.Instructions, Goal: in.Goal, AgentType: in.AgentType, ScopeMode: scope}, func(ctx context.Context, jobID, target string, hooks JobTxHooks) error {
		res, err := s.Reader.Records.StartWorkerRound(ctx, workerrecords.StartWorkerRequest{
			Actor:            actor,
			RoundOp:          op,
			ExistingWorkerID: w.ID,
			RoundSpec: workerrecords.RoundSpec{
				StartedBy: api.WorkerRoundStartedByInstruction,
				JobID:     jobID, ExecutionTarget: target, Instruction: in.Instructions, Goal: in.Goal, AgentType: in.AgentType, ScopeMode: scope,
				ReviewSubject: reviewSubject(snap), Observed: &in.ExpectedRound, Accounts: answeredResult(snap),
			},
			InsertJob:   hooks.Insert,
			AnnounceJob: hooks.Announce,
		})
		if err != nil {
			return err
		}
		receipt = s.started(actor, w, res.Round)
		wrote = true
		return nil
	}); err != nil {
		return Receipt{}, staleRound(w.Name, err)
	}
	if !wrote {
		prior, ok, err := s.replay(ctx, actor, op, snap)
		if err != nil {
			return Receipt{}, err
		}
		if !ok {
			return Receipt{}, workerrecords.ErrOperationConflict
		}
		return prior, nil
	}
	return receipt, nil
}

// answeredResult is the unaccounted result an instruction to a delivered
// worker answers, or empty.
func answeredResult(snap Snapshot) string {
	result, ok := snap.LatestResult()
	if !ok || !snap.View.Admits(workerstate.OpAccount) || snap.Dispositions[result.ResultID].AccountedAt != "" {
		return ""
	}
	return result.ResultID
}

// Replaying a commit also finishes its checklist notification.
func (s *Service) started(actor workerrecords.Actor, w workerrecords.Worker, start workerrecords.RoundReceipt) Receipt {
	s.accounted(actor.SessionID, start.AccountedJob)
	return Receipt{
		Worker: w.Name, Outcome: api.WorkerInstructOutcomeStarted, State: api.WorkerStateWorking, Round: start.Ordinal,
		WorkerID: start.WorkerID, JobID: start.JobID, ChildSessionID: start.ChildSessionID, AgentType: start.AgentType, InstructionSeq: start.InstructionSeq, Accounted: start.Accounted,
	}
}

// queued carries out what follows from an instruction recorded on a running
// round, on the terms of started.
func (s *Service) queued(ctx context.Context, w workerrecords.Worker, m workerrecords.MessageReceipt) Receipt {
	s.askForReadyWaits(ctx)
	return Receipt{
		Worker: w.Name, Outcome: api.WorkerInstructOutcomeQueued, State: api.WorkerStateWorking, Round: m.RoundOrdinal,
		WorkerID: m.WorkerID, JobID: m.JobID, AgentType: m.AgentType, InstructionSeq: m.Seq,
	}
}

// Replay preserves the instruction and profile, but reports the current worker state.
func (s *Service) replay(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, snap Snapshot) (Receipt, bool, error) {
	kind, raw, ok, err := s.Reader.Records.Operation(ctx, actor, op)
	if err != nil || !ok {
		return Receipt{}, false, err
	}
	switch kind {
	case "admit_round":
		var start workerrecords.RoundReceipt
		if err := json.Unmarshal(raw, &start); err != nil {
			return Receipt{}, false, err
		}
		if start.WorkerID != "" && start.WorkerID != snap.Worker.ID {
			return Receipt{}, false, workerrecords.ErrOperationConflict
		}
		job, found, err := s.Reader.Jobs.ReadTask(ctx, start.JobID)
		if err != nil {
			return Receipt{}, false, err
		}
		if !found || job == nil {
			return Receipt{}, false, workerrecords.ErrJobBinding
		}
		if job.Status == api.WorkerStatusCanceled {
			return Receipt{}, false, ErrRoundCanceled
		}
		receipt := s.started(actor, snap.Worker, start)
		receipt.State = snap.View.State
		return receipt, true, nil
	case "append_message":
		var m workerrecords.MessageReceipt
		if err := json.Unmarshal(raw, &m); err != nil {
			return Receipt{}, false, err
		}
		if m.WorkerID != "" && m.WorkerID != snap.Worker.ID {
			return Receipt{}, false, workerrecords.ErrOperationConflict
		}
		receipt := s.queued(ctx, snap.Worker, m)
		receipt.State = snap.View.State
		return receipt, true, nil
	}
	return Receipt{}, false, workerrecords.ErrOperationConflict
}

// askForReadyWaits follows a stored instruction. The instruction stands whether
// or not the queue can answer now.
func (s *Service) askForReadyWaits(ctx context.Context) {
	if _, err := s.ResumeReadyWaits(ctx); err != nil {
		slog.WarnContext(ctx, "waits not checked after an instruction; the queue asks again", "error", err)
	}
}

// Shelve leaves a result's changes unlanded on purpose and accounts for it.
func (s *Service) Shelve(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, resultID, reason string) (workerrecords.Disposition, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return workerrecords.Disposition{}, workerrecords.ErrReasonRequired
	}
	ref, err := s.Reader.Records.Result(ctx, actor, resultID)
	if err != nil {
		return workerrecords.Disposition{}, err
	}
	defer s.lockWorker(ref.WorkerID)()
	w, err := s.Reader.Records.Worker(ctx, actor, ref.WorkerID)
	if err != nil {
		return workerrecords.Disposition{}, err
	}
	snap, err := s.Reader.Read(ctx, actor, w)
	if err != nil {
		return workerrecords.Disposition{}, err
	}
	_, _, replayed, err := s.Reader.Records.Operation(ctx, actor, op)
	if err != nil {
		return workerrecords.Disposition{}, err
	}
	var carried []workerrecords.Round
	if !replayed {
		rf, err := s.Reader.ResultFacts(ctx, snap, ref.ResultID)
		if err != nil {
			return workerrecords.Disposition{}, err
		}
		ops := workerstate.DeriveResult(snap.Facts, rf)
		changed := false
		for _, r := range snap.Rounds {
			change := snap.RoundChange(r)
			if r.ResultID == ref.ResultID {
				changed = change != workerstate.ResultChangeNone
				break
			}
			if r.ResultID != "" && change == workerstate.ResultChangeOpen {
				carried = append(carried, r)
			}
		}
		if !slices.Contains(ops, workerstate.OpShelve) {
			if !changed && snap.View.Admits(workerstate.OpShelve) {
				return workerrecords.Disposition{}, ErrNoChanges
			}
			return workerrecords.Disposition{}, resultRefusal(snap, ref.ResultID, rf, ops, workerstate.OpShelve)
		}
		if !changed {
			return workerrecords.Disposition{}, ErrNoChanges
		}
	} else {
		for _, r := range snap.Rounds {
			if r.ResultID == ref.ResultID {
				break
			}
			if r.ResultID == "" || !r.FileResult {
				continue
			}
			_, _, carriedReplayed, err := s.Reader.Records.Operation(ctx, actor, workerrecords.Op{ID: op.ID + ":carried:" + r.ResultID})
			if err != nil {
				return workerrecords.Disposition{}, err
			}
			if carriedReplayed {
				carried = append(carried, r)
			}
		}
	}
	// The lane carried earlier pending changes into this result; they wait with it.
	items := make([]workerrecords.ChangeItem, 0, len(carried)+1)
	jobIDs := make([]string, 0, len(carried)+1)
	for _, r := range carried {
		carriedOp := workerrecords.Op{ID: op.ID + ":carried:" + r.ResultID}
		items = append(items, workerrecords.ChangeItem{
			Op:       carriedOp,
			ResultID: r.ResultID,
			Change: workerrecords.Change{
				State:              workerrecords.ChangeShelved,
				ShelveReason:       reason,
				AccountOperationID: carriedOp.ID + ":account",
			},
		})
		if r.JobID != "" {
			jobIDs = append(jobIDs, r.JobID)
		}
	}
	items = append(items, workerrecords.ChangeItem{
		Op:       op,
		ResultID: ref.ResultID,
		Change: workerrecords.Change{
			State:              workerrecords.ChangeShelved,
			ShelveReason:       reason,
			AccountOperationID: op.ID + ":account",
		},
	})
	if ref.JobID != "" {
		jobIDs = append(jobIDs, ref.JobID)
	}
	dispositions, err := s.Reader.Records.SetChanges(ctx, actor, items)
	if err != nil {
		return workerrecords.Disposition{}, err
	}
	if s.Accounted != nil && len(jobIDs) > 0 {
		s.Accounted(actor.SessionID, jobIDs)
	}
	return dispositions[len(dispositions)-1], nil
}

// MaxHistoryRounds bounds how many rounds one worker_history page carries.
const MaxHistoryRounds = workerrecords.MaxPageRounds

// HistoryQuery selects a bounded page of rounds and messages.
type HistoryQuery struct {
	BeforeSeq   int64
	BeforeRound int64
	Limit       int
	MaxBytes    int
}

// HistoryPage is one page of a worker's story, newest first.
type HistoryPage struct {
	Worker    workerrecords.Worker
	State     workerstate.View
	Rounds    []workerrecords.Round
	ResultOps map[string][]workerstate.Operation
	Messages  []workerrecords.Message
	// Before continues to older messages; zero when none are left.
	Before int64
	// BeforeRound continues to older rounds; zero when none are left.
	BeforeRound int64
}

// HistoryPaged reads a bounded page of rounds and messages without scanning
// full round or message history. Reading resolves and acknowledges nothing.
func (s *Service) HistoryPaged(ctx context.Context, actor workerrecords.Actor, name string, q HistoryQuery) (HistoryPage, error) {
	w, err := s.Reader.Records.ResolveIdentity(ctx, actor, name)
	if err != nil {
		return HistoryPage{}, err
	}
	return s.ReadHistoryPage(ctx, actor, w, q)
}

// ReadHistoryPage reads one bounded history page for a resolved worker.
func (s *Service) ReadHistoryPage(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker, q HistoryQuery) (HistoryPage, error) {
	if q.Limit <= 0 || q.Limit >= workerrecords.MaxPageMessages {
		q.Limit = workerrecords.MaxPageMessages - 1
	}
	snap, err := s.Reader.ReadBounded(ctx, actor, w, 0)
	if err != nil {
		return HistoryPage{}, err
	}
	rounds, err := s.Reader.Records.RoundsBefore(ctx, actor, w.ID, q.BeforeRound, MaxHistoryRounds+1)
	if err != nil {
		return HistoryPage{}, err
	}
	var beforeRound int64
	if len(rounds) > MaxHistoryRounds {
		rounds = rounds[:MaxHistoryRounds]
		beforeRound = rounds[len(rounds)-1].Ordinal
	}
	slices.Reverse(rounds)
	resultOps, err := s.historyResultOps(ctx, actor, snap, rounds)
	if err != nil {
		return HistoryPage{}, err
	}
	msgs, nextBefore, err := s.Reader.Records.Messages.HistoryBounded(ctx, actor, w.ID, q.BeforeSeq, q.Limit, q.MaxBytes)
	if err != nil {
		return HistoryPage{}, err
	}
	return HistoryPage{
		Worker:      snap.Worker,
		State:       snap.View,
		Rounds:      rounds,
		ResultOps:   resultOps,
		Messages:    msgs,
		Before:      nextBefore,
		BeforeRound: beforeRound,
	}, nil
}

func (s *Service) historyResultOps(ctx context.Context, actor workerrecords.Actor, snap Snapshot, rounds []workerrecords.Round) (map[string][]workerstate.Operation, error) {
	hasResult := false
	for _, r := range rounds {
		if r.ResultID != "" {
			hasResult = true
			break
		}
	}
	if !hasResult {
		return nil, nil
	}
	dispositions, err := s.Reader.Records.Dispositions(ctx, actor, snap.Worker.ID)
	if err != nil {
		return nil, err
	}
	allRounds, err := s.Reader.Records.Rounds(ctx, actor, snap.Worker.ID)
	if err != nil {
		return nil, err
	}
	evalSnap := snap
	evalSnap.Rounds = allRounds
	evalSnap.Dispositions = make(map[string]workerrecords.Disposition, len(dispositions))
	for _, d := range dispositions {
		evalSnap.Dispositions[d.ResultID] = d
	}
	opsOut := make(map[string][]workerstate.Operation, len(rounds))
	for _, r := range rounds {
		if r.ResultID == "" {
			continue
		}
		ops, err := s.Reader.ResultOps(ctx, evalSnap, r.ResultID)
		if err != nil {
			return nil, err
		}
		opsOut[r.ResultID] = ops
	}
	return opsOut, nil
}

// Result resolves a result handle for an operation on its changes while
// holding the worker's lock. A handle of a worker whose state does not admit
// op is refused without holding the lock.
func (s *Service) Result(ctx context.Context, actor workerrecords.Actor, handle string, op workerstate.Operation) (workerrecords.ResultRef, func(), error) {
	ref, err := s.Reader.Records.Result(ctx, actor, strings.TrimSpace(handle))
	if err != nil {
		return workerrecords.ResultRef{}, nil, err
	}
	unlock := s.lockWorker(ref.WorkerID)
	w, err := s.Reader.Records.Worker(ctx, actor, ref.WorkerID)
	if err != nil {
		unlock()
		return workerrecords.ResultRef{}, nil, err
	}
	snap, err := s.Reader.Read(ctx, actor, w)
	if err != nil {
		unlock()
		return workerrecords.ResultRef{}, nil, err
	}
	rf, err := s.Reader.ResultFacts(ctx, snap, ref.ResultID)
	if err != nil {
		unlock()
		return workerrecords.ResultRef{}, nil, err
	}
	ops := workerstate.DeriveResult(snap.Facts, rf)
	if !slices.Contains(ops, op) {
		unlock()
		return workerrecords.ResultRef{}, nil, resultRefusal(snap, ref.ResultID, rf, ops, op)
	}
	return ref, unlock, nil
}

// Stop is what stopping a worker did.
type Stop struct {
	Worker string `json:"worker"`
	// JobID is the round stopped, or the held job withdrawn.
	JobID string `json:"job_id,omitempty"`
	// Withdrawn closes a planned or waiting worker that never started.
	Withdrawn bool `json:"withdrawn,omitempty"`
}

// Stop stops a worker for worker_cancel. A working or asking worker's round
// is stopped through cancel and keeps its work. A waiting or planned worker is
// withdrawn: it closes with the settlement of the round that cancel ends, or
// at once without one. Repeating an operation finishes what it asked for.
func (s *Service) Stop(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, name, reason string, cancel func(ctx context.Context, jobID string) error) (Stop, error) {
	snap, err := s.resolveIdentity(ctx, actor, name)
	if err != nil {
		return Stop{}, err
	}
	defer s.lockWorker(snap.Worker.ID)()
	if snap, err = s.resolveIdentity(ctx, actor, name); err != nil {
		return Stop{}, err
	}
	records := s.Reader.Records
	out, err := recordStop(ctx, records, actor, op, snap, reason)
	if err != nil {
		return Stop{}, err
	}
	if out.JobID != "" {
		round, found, err := records.RoundByJob(ctx, out.JobID)
		if err != nil {
			return Stop{}, err
		}
		if found && round.SettledAt == "" {
			if err := cancel(ctx, out.JobID); err != nil {
				return Stop{}, err
			}
		}
	}
	if out.Withdrawn {
		current, err := records.WorkerIdentity(ctx, actor, snap.Worker.ID)
		if err != nil {
			return Stop{}, err
		}
		out.Withdrawn = current.ClosedAt != ""
	}
	return out, nil
}

// StopTx records the same stop in the caller's transaction. The caller ends the
// stopped round after its commit; Withdrawn then says that the worker closes
// with that round.
func (s *Service) StopTx(ctx context.Context, tx *sql.Tx, actor workerrecords.Actor, op workerrecords.Op, workerID, reason string) (Stop, error) {
	reader := s.Reader
	reader.Records = reader.Records.Within(tx)
	w, err := reader.Records.WorkerIdentity(ctx, actor, workerID)
	if err != nil {
		return Stop{}, err
	}
	snap, err := reader.Read(ctx, actor, w)
	if err != nil {
		return Stop{}, err
	}
	return recordStop(ctx, reader.Records, actor, op, snap, reason)
}

// recordStop records what a stop asks for. A repeated operation asks for the
// same again, whatever the worker's state is by then.
func recordStop(ctx context.Context, records *workerrecords.Store, actor workerrecords.Actor, op workerrecords.Op, snap Snapshot, reason string) (Stop, error) {
	prior, repeated, err := records.RecordedStop(ctx, actor, op)
	if err != nil {
		return Stop{}, err
	}
	withdraw := snap.View.Admits(workerstate.OpWithdraw)
	if repeated {
		withdraw = prior.Withdraw
	} else if !withdraw && !snap.View.Admits(workerstate.OpCancel) {
		return Stop{}, refusal(snap, workerstate.OpCancel)
	}
	out := Stop{Worker: snap.Worker.Name, Withdrawn: withdraw}
	if out.JobID, err = records.RequestStop(ctx, actor, op, snap.Worker.ID, reason, withdraw); err != nil {
		return Stop{}, err
	}
	return out, nil
}

// AdjustReceipt confirms an updated results_ahead bound on a worker.
type AdjustReceipt struct {
	Worker       string `json:"worker"`
	ResultsAhead int64  `json:"results_ahead"`
}

// SetResultsAhead changes how many unhandled results a worker may deliver
// before automatic continuation stops. Admitted in any worker state; sends no
// message, starts and stops no round, accounts for nothing, and changes
// nothing about wakes.
func (s *Service) SetResultsAhead(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, name string, resultsAhead int64) (AdjustReceipt, error) {
	if resultsAhead < 0 {
		return AdjustReceipt{}, workerrecords.ErrInvalidResultsAhead
	}
	w, err := s.Reader.Records.Resolve(ctx, actor, strings.TrimSpace(name))
	if err != nil {
		return AdjustReceipt{}, err
	}
	defer s.lockWorker(w.ID)()
	receipt, err := s.Reader.Records.SetResultsAhead(ctx, actor, op, w.ID, resultsAhead)
	if err != nil {
		return AdjustReceipt{}, err
	}
	return AdjustReceipt{Worker: receipt.Name, ResultsAhead: receipt.ResultsAhead}, nil
}

// Asking returns the job of the round a worker's pending question suspended
// while holding the worker's lock; a worker that is not asking is refused.
func (s *Service) Asking(ctx context.Context, actor workerrecords.Actor, name string) (string, func(), error) {
	snap, err := s.resolveIdentity(ctx, actor, name)
	if err != nil {
		return "", nil, err
	}
	unlock := s.lockWorker(snap.Worker.ID)
	if snap, err = s.resolveIdentity(ctx, actor, name); err != nil {
		unlock()
		return "", nil, err
	}
	if !snap.View.Admits(workerstate.OpAnswer) {
		unlock()
		return "", nil, refusal(snap, workerstate.OpAnswer)
	}
	latest, _ := snap.Latest()
	return latest.JobID, unlock, nil
}

// Publish the whole accepted set to the progress latch after all receipts are durable.
func (s *Service) AccountVerdictJobs(ctx context.Context, sessionID, toolCallID string, jobIDs []string) error {
	if len(jobIDs) == 0 {
		return nil
	}
	if s == nil || s.Reader.Records == nil {
		return fmt.Errorf("verdict worker accounting unavailable")
	}
	sessionID = strings.TrimSpace(sessionID)
	toolCallID = strings.TrimSpace(toolCallID)
	if sessionID == "" || toolCallID == "" {
		return fmt.Errorf("verdict worker accounting requires session and tool call identity")
	}
	actor := workerrecords.Actor{
		SessionID:   sessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: sessionID,
	}
	var accounted []string
	for _, jobID := range jobIDs {
		jobID = strings.TrimSpace(jobID)
		if jobID == "" {
			return fmt.Errorf("verdict worker accounting received empty job id")
		}
		names, ok, err := s.Reader.Records.NamesByJob(ctx, jobID)
		if err != nil {
			return err
		}
		if !ok || names.Handle == "" {
			return fmt.Errorf("accepted verdict worker job %s has no settled worker result", jobID)
		}
		op := workerrecords.Op{ID: "verdict:" + toolCallID + ":" + jobID}
		if _, err := s.Reader.Records.AccountResult(ctx, actor, op, names.Handle); err != nil && !errors.Is(err, workerrecords.ErrAlreadyAccounted) {
			return err
		}
		accounted = append(accounted, jobID)
	}
	if s.Accounted != nil {
		s.Accounted(sessionID, accounted)
	}
	return nil
}

// WorkerStoppedWithWorkLeft reports whether the worker that produced resultID
// is stopped with work left.
func (s *Service) WorkerStoppedWithWorkLeft(ctx context.Context, actor workerrecords.Actor, resultID string) (string, bool, error) {
	return s.Reader.WorkerStoppedWithWorkLeft(ctx, actor, resultID)
}

// WorkerView reads the state of the worker with this name and the operations
// it admits.
func (s *Service) WorkerView(ctx context.Context, actor workerrecords.Actor, name string) (workerstate.View, error) {
	return s.Reader.WorkerView(ctx, actor, name)
}

// reviewSubject is the sealed subject a reviewer's every round reads.
func reviewSubject(snap Snapshot) json.RawMessage {
	for _, r := range snap.Rounds {
		if r.ReviewSubject != "" {
			return json.RawMessage(r.ReviewSubject)
		}
	}
	return nil
}

// ResultOps lists what can be done now with each result of the given rounds.
func (s *Service) ResultOps(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker, rounds []workerrecords.Round) (map[string][]workerstate.Operation, error) {
	snap, err := s.Reader.ReadBounded(ctx, actor, w, 0)
	if err != nil {
		return nil, err
	}
	return s.historyResultOps(ctx, actor, snap, rounds)
}
