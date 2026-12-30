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

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Refusal is an operation the worker's state does not admit.
type Refusal struct {
	Worker string
	Op     workerstate.Operation
	View   workerstate.View
	Cause  workerstate.RecoveryCause
	// AgentChange is set when an agent or scope change was refused.
	AgentChange workerstate.AgentChange
	// ChangedResult is the handle of the newest result whose changes are
	// open, else of the newest changed result; WorkflowWorkID is a planned
	// leg's work identity. Recovery steps are built from them.
	ChangedResult, WorkflowWorkID string
	// ResultScoped is true when the refusal came from per-result admission,
	// in which case ResultOps holds the operations admitted on that result
	// and ResultFacts holds the result's own facts.
	ResultScoped bool
	ResultOps    []workerstate.Operation
	ResultFacts  workerstate.ResultFacts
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
	r := &Refusal{Worker: snap.Worker.Name, Op: op, View: snap.View, Cause: snap.Facts.Recovery, WorkflowWorkID: snap.Worker.WorkflowWorkID}
	for i := len(snap.Rounds) - 1; i >= 0; i-- {
		round := snap.Rounds[i]
		if round.ResultID == "" || !round.FileResult {
			continue
		}
		if r.ChangedResult == "" {
			r.ChangedResult = round.ResultID
		}
		if snap.Dispositions[round.ResultID].ChangeState == "" {
			r.ChangedResult = round.ResultID
			break
		}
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
	Worker       string
	Instructions string
	AskMode      bool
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
	Worker         string                    `json:"worker"`
	Outcome        api.WorkerInstructOutcome `json:"outcome"`
	State          workerstate.State         `json:"state"`
	Round          int64                     `json:"round,omitempty"`
	JobID          string                    `json:"-"`
	ChildSessionID string                    `json:"-"`
	AgentType      string                    `json:"-"`
	InstructionSeq int64                     `json:"instruction_seq"`
	// Accounted names the result this instruction accounted for.
	Accounted string `json:"accounted,omitempty"`
}

var (
	// ErrUnknownAgent reports an agent change to an agent that does not exist.
	ErrUnknownAgent = errors.New("unknown agent type")
	// ErrNoChanges reports a result whose round changed nothing.
	ErrNoChanges = errors.New("result has no changes")
)

// Service carries out coordinator operations on workers.
type Service struct {
	Reader Reader
	Agents AgentLane
	// Accounted hears of results an operation accounted for, by job, so the
	// checklist latch can release them.
	Accounted func(sessionID string, jobIDs []string)

	// WakeParked ends the wait of a round that is parked with an unread
	// instruction; the worker resumes and reads it at its next model call. It
	// decides from the stored state, so it is asked after every instruction.
	WakeParked func(ctx context.Context, jobID string) error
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

func (s *Service) resolve(ctx context.Context, actor workerrecords.Actor, name string) (Snapshot, error) {
	w, err := s.Reader.Records.Resolve(ctx, actor, strings.TrimSpace(name))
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
	snap, err := s.resolve(ctx, actor, in.Worker)
	if err != nil {
		return Receipt{}, err
	}
	// Read the worker again under its lock: another operation may have
	// changed its state meanwhile.
	defer s.lockWorker(snap.Worker.ID)()
	if snap, err = s.resolve(ctx, actor, in.Worker); err != nil {
		return Receipt{}, err
	}
	subject, err := reviewSubject(snap)
	if err != nil {
		return Receipt{}, err
	}
	if prior, ok, err := s.replay(ctx, actor, op, snap); err != nil || ok {
		return prior, err
	}
	w, view := snap.Worker, snap.View
	// Known rosters omit closed workers, so check closure before round membership.
	if view.State == workerstate.Closed && (in.RoundCheck == RoundCheckExact || in.RoundCheck == RoundCheckAbsent) {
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
	if view.State == workerstate.Working {
		m, err := s.Reader.Records.AppendMessage(ctx, actor, op, w.ID, workerrecords.MessageSpec{
			Body:     in.Instructions,
			Goal:     in.Goal,
			Observed: &in.ExpectedRound,
		})
		if err == nil {
			return s.queuedReceipt(ctx, w, m)
		}
		if !errors.Is(err, workerrecords.ErrNoRunningRound) {
			return Receipt{}, staleRound(w.Name, err)
		}
		// Settlement finished and stopped the worker between resolve and
		// AppendMessage; re-read settled state and start a new round.
		if snap, err = s.resolve(ctx, actor, in.Worker); err != nil {
			return Receipt{}, err
		}
		w, view = snap.Worker, snap.View
		if !view.Admits(workerstate.OpInstruct) {
			return Receipt{}, refusal(snap, workerstate.OpInstruct)
		}
	}
	latest, _ := snap.Latest()
	var (
		receipt Receipt
		wrote   bool
	)
	if _, err := enqueue(ctx, RoundJob{Worker: w, Instructions: in.Instructions, Goal: in.Goal, AgentType: in.AgentType, ScopeMode: scope, LatestJobID: latest.JobID}, func(ctx context.Context, jobID, target string, hooks JobTxHooks) error {
		res, err := s.Reader.Records.StartWorkerRound(ctx, workerrecords.StartWorkerRequest{
			Actor:            actor,
			RoundOp:          op,
			ExistingWorkerID: w.ID,
			RoundSpec: workerrecords.RoundSpec{
				JobID: jobID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: target, Instruction: in.Instructions, Goal: in.Goal, AgentType: in.AgentType, ScopeMode: scope,
				ReviewSubject: reviewSubject(snap), Observed: &in.ExpectedRound, Accounts: answeredResult(snap),
			},
			InsertJob:   hooks.Insert,
			AnnounceJob: hooks.Announce,
		})
		if err != nil {
			return err
		}
		if in.AgentType != "" {
			w.AgentType = in.AgentType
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

// started tells of a round whose job may start.
func (s *Service) started(actor workerrecords.Actor, w workerrecords.Worker, start workerrecords.RoundReceipt) Receipt {
	s.accounted(actor.SessionID, start.AccountedJob)
	return Receipt{
		Worker: w.Name, Outcome: api.WorkerInstructOutcomeStarted, State: workerstate.Working, Round: start.Ordinal,
		JobID: start.JobID, ChildSessionID: w.ChildSessionID, AgentType: w.AgentType, InstructionSeq: start.InstructionSeq, Accounted: start.Accounted,
	}
}

func (s *Service) queuedReceipt(ctx context.Context, w workerrecords.Worker, m workerrecords.MessageReceipt) (Receipt, error) {
	if s.WakeParked != nil {
		if err := s.WakeParked(ctx, m.JobID); err != nil {
			return Receipt{}, err
		}
	}
	s.askForReadyWaits(ctx)
	return Receipt{
		Worker: w.Name, Outcome: api.WorkerInstructOutcomeQueued, State: workerstate.Working,
		Round: m.RoundOrdinal, JobID: m.JobID, AgentType: w.AgentType, InstructionSeq: m.Seq,
	}, nil
}

// replay tells what an instruction did under this operation identity, and the
// worker's state now. A round that was canceled since is refused.
func (s *Service) replay(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, snap Snapshot) (Receipt, bool, error) {
	kind, raw, ok, err := s.Reader.Records.Operation(ctx, actor, op.ID)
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
		return s.asOfNow(ctx, actor, snap.Worker, s.started(actor, snap.Worker, start))
	case "append_message":
		var m workerrecords.MessageReceipt
		if err := json.Unmarshal(raw, &m); err != nil {
			return Receipt{}, false, err
		}
		if m.WorkerID != "" && m.WorkerID != snap.Worker.ID {
			return Receipt{}, false, workerrecords.ErrOperationConflict
		}
		receipt, err := s.queuedReceipt(ctx, snap.Worker, m)
		if err != nil {
			return Receipt{}, false, err
		}
		return s.asOfNow(ctx, actor, snap.Worker, receipt)
	}
	return Receipt{}, false, workerrecords.ErrOperationConflict
}

func (s *Service) asOfNow(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker, receipt Receipt) (Receipt, bool, error) {
	now, err := s.Reader.Read(ctx, actor, w)
	if err != nil {
		return Receipt{}, false, err
	}
	receipt.State = now.View.State
	return receipt, true, nil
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
	_, _, replayed, err := s.Reader.Records.Operation(ctx, actor, op.ID)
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
			if r.ResultID == ref.ResultID {
				changed = r.FileResult
				break
			}
			if r.ResultID != "" && r.FileResult && snap.Dispositions[r.ResultID].ChangeState == "" {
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
	}
	// The lane carried earlier pending changes into this result; they wait with it.
	for _, r := range carried {
		if _, err := s.shelveOne(ctx, actor, workerrecords.Op{ID: op.ID + ":carried:" + r.ResultID}, r.ResultID, r.JobID, reason); err != nil {
			return workerrecords.Disposition{}, err
		}
	}
	return s.shelveOne(ctx, actor, op, ref.ResultID, ref.JobID, reason)
}

func (s *Service) shelveOne(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, resultID, jobID, reason string) (workerrecords.Disposition, error) {
	d, err := s.Reader.Records.SetChange(ctx, actor, op, resultID, workerrecords.Change{
		State:              workerrecords.ChangeShelved,
		ShelveReason:       reason,
		AccountOperationID: op.ID + ":account",
	})
	if err != nil {
		return workerrecords.Disposition{}, err
	}
	s.accounted(actor.SessionID, jobID)
	return d, nil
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
	w, err := s.Reader.Records.Resolve(ctx, actor, strings.TrimSpace(name))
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
	evalSnap := snap
	evalSnap.Rounds = rounds
	evalSnap.Dispositions = make(map[string]workerrecords.Disposition, len(dispositions))
	for _, d := range dispositions {
		evalSnap.Dispositions[d.ResultID] = d
	}
	out := make(map[string][]workerstate.Operation, len(rounds))
	for _, r := range rounds {
		if r.ResultID == "" {
			continue
		}
		ops, err := s.Reader.ResultOps(ctx, evalSnap, r.ResultID)
		if err != nil {
			return nil, err
		}
		out[r.ResultID] = ops
	}
	return out, nil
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
	// Status and Result are populated when a repeated stop replays a job that
	// has already reached a terminal state.
	Status api.WorkerStatus  `json:"status,omitempty"`
	Result *api.WorkerResult `json:"result,omitempty"`
}

// Stop stops a worker for worker_cancel. A working or asking worker's round
// is stopped through cancel and keeps its work. A waiting worker's round is
// cancelled, which settles it, and the worker is closed; a planned worker is
// closed. Repeating the same operation ID finishes or reports the job chosen
// on the first call and never hits a later round.
func (s *Service) Stop(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, name, reason string, cancel func(ctx context.Context, jobID string) error) (Stop, error) {
	snap, err := s.resolve(ctx, actor, name)
	if err != nil {
		return Stop{}, err
	}
	defer s.lockWorker(snap.Worker.ID)()
	if snap, err = s.resolve(ctx, actor, name); err != nil {
		return Stop{}, err
	}
	if replayed, ok, err := s.replayStop(ctx, actor, op, snap, cancel); err != nil || ok {
		return replayed, err
	}
	out := Stop{Worker: snap.Worker.Name}
	latest, hasRound := snap.Latest()
	switch {
	case snap.View.Admits(workerstate.OpCancel):
		jobID, err := s.Reader.Records.RequestStop(ctx, actor, op, snap.Worker.ID, reason)
		if err != nil {
			return Stop{}, err
		}
		if jobID == "" {
			return out, nil
		}
		out.JobID = jobID
		return out, cancel(ctx, jobID)
	case snap.View.Admits(workerstate.OpWithdraw):
		closeOp := op
		if hasRound && latest.SettledAt == "" {
			jobID, err := s.Reader.Records.RequestWithdrawStop(ctx, actor, op, snap.Worker.ID, reason)
			if err != nil {
				return Stop{}, err
			}
			if jobID != "" {
				out.JobID = jobID
				if err := cancel(ctx, jobID); err != nil {
					return Stop{}, err
				}
			}
			closeOp = workerrecords.Op{ID: op.ID + ":close"}
		}
		if strings.TrimSpace(reason) == "" {
			reason = "withdrawn"
		}
		if _, err := s.Reader.Records.Close(ctx, actor, closeOp, snap.Worker.ID, reason); err != nil {
			return Stop{}, err
		}
		out.Withdrawn = true
		return out, nil
	}
	return Stop{}, refusal(snap, workerstate.OpCancel)
}

func (s *Service) replayStop(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, snap Snapshot, cancel func(ctx context.Context, jobID string) error) (Stop, bool, error) {
	kind, raw, ok, err := s.Reader.Records.Operation(ctx, actor, op.ID)
	if err != nil || !ok {
		return Stop{}, false, err
	}
	out := Stop{Worker: snap.Worker.Name}
	switch kind {
	case "request_stop":
		var rec workerrecords.StopReceipt
		if err := json.Unmarshal(raw, &rec); err != nil {
			return Stop{}, false, err
		}
		if rec.WorkerID != "" && rec.WorkerID != snap.Worker.ID {
			return Stop{}, false, workerrecords.ErrOperationConflict
		}
		out.JobID = rec.JobID
		if rec.JobID != "" {
			job, found, err := s.Reader.readJob(ctx, rec.JobID)
			if err != nil {
				return Stop{}, false, err
			}
			if found && job.Status.IsTerminal() {
				out.Status = job.Status
				out.Result = job.Result
			} else if err := cancel(ctx, rec.JobID); err != nil {
				return out, true, err
			}
		}
		if rec.Withdraw {
			closeReason := strings.TrimSpace(rec.Reason)
			if closeReason == "" {
				closeReason = "withdrawn"
			}
			if _, err := s.Reader.Records.Close(ctx, actor, workerrecords.Op{ID: op.ID + ":close"}, snap.Worker.ID, closeReason); err != nil {
				return Stop{}, true, err
			}
			out.Withdrawn = true
		}
		return out, true, nil
	case "close":
		var rec workerrecords.CloseReceipt
		if err := json.Unmarshal(raw, &rec); err != nil {
			return Stop{}, false, err
		}
		if rec.WorkerID != "" && rec.WorkerID != snap.Worker.ID {
			return Stop{}, false, workerrecords.ErrOperationConflict
		}
		out.Withdrawn = true
		return out, true, nil
	}
	return Stop{}, false, workerrecords.ErrOperationConflict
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
	snap, err := s.resolve(ctx, actor, name)
	if err != nil {
		return "", nil, err
	}
	unlock := s.lockWorker(snap.Worker.ID)
	if snap, err = s.resolve(ctx, actor, name); err != nil {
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

// NoteReviewAccounted notifies the in-memory progress latch after the
// reviewer's round and result accounting have committed.
func (s *Service) NoteReviewAccounted(sessionID, jobID string) {
	s.accounted(sessionID, jobID)
}

// ErrReviewNoChanges refuses a review of a result whose round changed nothing:
// there is no sealed checkpoint to read.
var ErrReviewNoChanges = errors.New("review subject has no changes")

// ReviewSettledError refuses a review of a result whose changes were already
// landed or rejected: nothing is left to review.
type ReviewSettledError struct {
	Worker string
	State  workerstate.State
	Change string
}

func (e *ReviewSettledError) Error() string {
	return "result of worker " + e.Worker + " was already " + e.Change
}

// Review names the subject a review of resultID binds: a settled result with
// changes neither landed nor rejected, whatever its worker is doing now. It
// records nothing; ReviewStarted accounts for the result once the reviewer's
// round is admitted.
func (s *Service) Review(ctx context.Context, actor workerrecords.Actor, resultID string) (workerrecords.ReviewSubject, error) {
	ref, err := s.Reader.Records.Result(ctx, actor, resultID)
	if err != nil {
		return workerrecords.ReviewSubject{}, err
	}
	w, err := s.Reader.Records.Worker(ctx, actor, ref.WorkerID)
	if err != nil {
		return workerrecords.ReviewSubject{}, err
	}
	snap, err := s.Reader.Read(ctx, actor, w)
	if err != nil {
		return workerrecords.ReviewSubject{}, err
	}
	subject := workerrecords.ReviewSubject{ResultID: ref.ResultID, WorkerID: ref.WorkerID, JobID: ref.JobID}
	for _, r := range snap.Rounds {
		if r.ResultID == ref.ResultID {
			subject.CheckpointID = r.CheckpointID
		}
	}
	if subject.CheckpointID == "" {
		return workerrecords.ReviewSubject{}, ErrReviewNoChanges
	}
	switch change := snap.Dispositions[ref.ResultID].ChangeState; change {
	case workerrecords.ChangeLanded, workerrecords.ChangeRejected:
		return workerrecords.ReviewSubject{}, &ReviewSettledError{Worker: w.Name, State: snap.View.State, Change: change}
	}
	rf, err := s.Reader.ResultFacts(ctx, snap, ref.ResultID)
	if err != nil {
		return workerrecords.ReviewSubject{}, err
	}
	ops := workerstate.DeriveResult(snap.Facts, rf)
	if !slices.Contains(ops, workerstate.OpReview) {
		return workerrecords.ReviewSubject{}, resultRefusal(snap, ref.ResultID, rf, ops, workerstate.OpReview)
	}
	return subject, nil
}

// ReviewStarted accounts for the reviewed result: starting its review is how
// the coordinator dealt with it. A replay finds it accounted already.
func (s *Service) ReviewStarted(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, subject workerrecords.ReviewSubject) error {
	if _, err := s.Reader.Records.AccountResult(ctx, actor, op, subject.ResultID); err != nil && !errors.Is(err, workerrecords.ErrAlreadyAccounted) {
		return err
	}
	s.accounted(actor.SessionID, subject.JobID)
	return nil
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

// reviewSubject is the sealed subject a reviewer's every round reads.
func reviewSubject(snap Snapshot) (json.RawMessage, error) {
	var subject json.RawMessage
	for _, r := range snap.Rounds {
		if _, review, err := r.Subject(); err != nil {
			return nil, err
		} else if review && subject == nil {
			subject = json.RawMessage(r.ReviewSubject)
		}
	}
	return subject, nil
}
