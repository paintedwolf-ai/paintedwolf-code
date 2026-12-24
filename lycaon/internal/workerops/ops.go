package workerops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	r := &Refusal{Worker: snap.Worker.Name, Op: op, View: snap.View, WorkflowWorkID: snap.Worker.WorkflowWorkID}
	for i := len(snap.Rounds) - 1; i >= 0; i-- {
		round := snap.Rounds[i]
		if round.ResultID == "" || round.CheckpointID == "" {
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

// Enqueuer enqueues a round's job on the worker's child session and returns
// its id; a replayed call returns the job it enqueued before.
type Enqueuer func(ctx context.Context, job RoundJob) (jobID, executionTarget string, err error)

// AgentLane reports whether an agent writes, and whether it is known.
type AgentLane func(agentType string) (write, ok bool)

// Receipt says what an instruction did.
type Receipt struct {
	Worker         string                    `json:"worker"`
	Outcome        api.WorkerInstructOutcome `json:"outcome"`
	State          workerstate.State         `json:"state"`
	Round          int64                     `json:"round,omitempty"`
	JobID          string                    `json:"-"`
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
	// Release makes a round's job, enqueued held, claimable once the round
	// is recorded.
	Release func(ctx context.Context, jobID string) error
	// Cancel ends a job queued for a round that was not admitted.
	Cancel func(ctx context.Context, jobID string, result *api.WorkerResult) error
	// WakeParked settles a parked round's wait because an instruction
	// arrived; the worker resumes and reads it at its next model call.
	WakeParked func(ctx context.Context, jobID string) error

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
			latest, _ := snap.Latest()
			if snap.Facts.Latest != nil && snap.Facts.Latest.Parked && m.JobID == latest.JobID {
				if err := s.WakeParked(ctx, m.JobID); err != nil {
					return Receipt{}, err
				}
			}
			return Receipt{
				Worker:         w.Name,
				Outcome:        api.WorkerInstructOutcomeQueued,
				State:          view.State,
				Round:          m.RoundOrdinal,
				JobID:          m.JobID,
				AgentType:      w.AgentType,
				InstructionSeq: m.Seq,
			}, nil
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
	jobID, target, err := enqueue(ctx, RoundJob{Worker: w, Instructions: in.Instructions, Goal: in.Goal, AgentType: in.AgentType, ScopeMode: scope})
	if err != nil {
		return Receipt{}, err
	}
	start, err := s.Reader.Records.AdmitRound(ctx, actor, op, w.ID, workerrecords.RoundSpec{
		JobID: jobID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: target, Instruction: in.Instructions, Goal: in.Goal, AgentType: in.AgentType, ScopeMode: scope,
		ReviewSubject: reviewSubject(snap), Observed: &in.ExpectedRound,
	})
	if err != nil {
		if workerrecords.AdmissionRefused(err) {
			// The job was queued held for this round, so nothing else will end it.
			err = errors.Join(err, s.Cancel(context.WithoutCancel(ctx), jobID, nil))
		}
		return Receipt{}, staleRound(w.Name, err)
	}
	agentType := w.AgentType
	if in.AgentType != "" {
		agentType = in.AgentType
	}
	receipt := Receipt{Worker: w.Name, Outcome: api.WorkerInstructOutcomeStarted, State: workerstate.Working, Round: start.Ordinal, JobID: jobID, AgentType: agentType, InstructionSeq: start.InstructionSeq}
	if err := s.Release(ctx, jobID); err != nil {
		return Receipt{}, err
	}
	if view.Admits(workerstate.OpAccount) {
		if result, ok := snap.LatestResult(); ok && snap.Dispositions[result.ResultID].AccountedAt == "" {
			if _, err := s.Reader.Records.AccountResult(ctx, actor, workerrecords.Op{ID: op.ID + ":account"}, result.ResultID); err != nil && !errors.Is(err, workerrecords.ErrAlreadyAccounted) {
				return Receipt{}, err
			}
			receipt.Accounted = result.ResultID
			s.accounted(actor.SessionID, result.JobID)
		}
	}
	return receipt, nil
}

// replay returns what an instruction already did under this operation
// identity: the worker's state has moved on since, so it is not re-derived.
func (s *Service) replay(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, snap Snapshot) (Receipt, bool, error) {
	name := snap.Worker.Name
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
		receipt := Receipt{Worker: name, Outcome: api.WorkerInstructOutcomeStarted, State: workerstate.Working, Round: start.Ordinal, JobID: start.JobID, AgentType: snap.Worker.AgentType, InstructionSeq: start.InstructionSeq}
		if err := s.Release(ctx, start.JobID); err != nil {
			return Receipt{}, false, err
		}
		if akind, araw, aok, err := s.Reader.Records.Operation(ctx, actor, op.ID+":account"); err != nil {
			return Receipt{}, false, err
		} else if aok && akind == "account_result" {
			var d workerrecords.Disposition
			if err := json.Unmarshal(araw, &d); err != nil {
				return Receipt{}, false, err
			}
			receipt.Accounted = d.ResultID
		}
		return receipt, true, nil
	case "append_message":
		var m workerrecords.MessageReceipt
		if err := json.Unmarshal(raw, &m); err != nil {
			return Receipt{}, false, err
		}
		if m.WorkerID != "" && m.WorkerID != snap.Worker.ID {
			return Receipt{}, false, workerrecords.ErrOperationConflict
		}
		receipt := Receipt{Worker: name, Outcome: api.WorkerInstructOutcomeQueued, State: workerstate.Working, Round: m.RoundOrdinal, JobID: m.JobID, AgentType: snap.Worker.AgentType, InstructionSeq: m.Seq}
		return receipt, true, nil
	}
	return Receipt{}, false, workerrecords.ErrOperationConflict
}

// Shelving is a shelve that the worker's state admits: the named result and the
// earlier pending results that its lane carried into it.
type Shelving struct {
	actor   workerrecords.Actor
	op      workerrecords.Op
	reason  string
	carried []workerrecords.Round
	result  workerrecords.ResultRef
}

// Shelve leaves a result's changes unlanded on purpose and accounts for it.
func (s *Service) Shelve(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, resultID, reason string) (workerrecords.Disposition, error) {
	plan, unlock, err := s.PlanShelving(ctx, actor, op, resultID, reason)
	if err != nil {
		return workerrecords.Disposition{}, err
	}
	defer unlock()
	var out workerrecords.Disposition
	if err := s.Reader.Records.Atomically(ctx, func(bound *workerrecords.Store) error {
		out, err = plan.apply(ctx, bound)
		return err
	}); err != nil {
		return workerrecords.Disposition{}, err
	}
	s.Shelved(plan)
	return out, nil
}

// PlanShelving admits a shelve. The worker stays locked until unlock, which the
// caller holds across ShelveTx. The lock is taken here because taking it inside
// a transaction would wait for an operation that waits for that transaction.
func (s *Service) PlanShelving(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, resultID, reason string) (_ Shelving, unlock func(), err error) {
	plan := Shelving{actor: actor, op: op, reason: strings.TrimSpace(reason)}
	if plan.reason == "" {
		return Shelving{}, nil, workerrecords.ErrReasonRequired
	}
	if plan.result, err = s.Reader.Records.Result(ctx, actor, resultID); err != nil {
		return Shelving{}, nil, err
	}
	unlock = s.lockWorker(plan.result.WorkerID)
	if plan.carried, err = s.admitShelving(ctx, plan); err != nil {
		unlock()
		return Shelving{}, nil, err
	}
	return plan, unlock, nil
}

func (s *Service) admitShelving(ctx context.Context, plan Shelving) ([]workerrecords.Round, error) {
	ref := plan.result
	w, err := s.Reader.Records.Worker(ctx, plan.actor, ref.WorkerID)
	if err != nil {
		return nil, err
	}
	snap, err := s.Reader.Read(ctx, plan.actor, w)
	if err != nil {
		return nil, err
	}
	_, _, replayed, err := s.Reader.Records.Operation(ctx, plan.actor, plan.op.ID)
	if err != nil || replayed {
		return nil, err
	}
	rf, err := s.Reader.ResultFacts(ctx, snap, ref.ResultID)
	if err != nil {
		return nil, err
	}
	var carried []workerrecords.Round
	changed := false
	for _, r := range snap.Rounds {
		if r.ResultID == ref.ResultID {
			changed = r.CheckpointID != ""
			break
		}
		if r.ResultID != "" && r.CheckpointID != "" && snap.Dispositions[r.ResultID].ChangeState == "" {
			carried = append(carried, r)
		}
	}
	ops := workerstate.DeriveResult(snap.Facts, rf)
	admitted := slices.Contains(ops, workerstate.OpShelve)
	switch {
	case !changed && (admitted || snap.View.Admits(workerstate.OpShelve)):
		return nil, ErrNoChanges
	case !admitted:
		return nil, resultRefusal(snap, ref.ResultID, rf, ops, workerstate.OpShelve)
	}
	return carried, nil
}

// ShelveTx records an admitted shelve in the caller's transaction. The caller
// reports it with Shelved once that transaction has committed.
func (s *Service) ShelveTx(ctx context.Context, tx *sql.Tx, plan Shelving) (workerrecords.Disposition, error) {
	return plan.apply(ctx, s.Reader.Records.Within(tx))
}

// Shelved tells the checklist which results a committed shelve accounted for.
func (s *Service) Shelved(plan Shelving) {
	for _, r := range plan.carried {
		s.accounted(plan.actor.SessionID, r.JobID)
	}
	s.accounted(plan.actor.SessionID, plan.result.JobID)
}

func (p Shelving) apply(ctx context.Context, records *workerrecords.Store) (workerrecords.Disposition, error) {
	// The lane carried earlier pending changes into this result; they wait with it.
	for _, r := range p.carried {
		if _, err := p.shelveOne(ctx, records, workerrecords.Op{ID: p.op.ID + ":carried:" + r.ResultID}, r.ResultID); err != nil {
			return workerrecords.Disposition{}, err
		}
	}
	return p.shelveOne(ctx, records, p.op, p.result.ResultID)
}

func (p Shelving) shelveOne(ctx context.Context, records *workerrecords.Store, op workerrecords.Op, resultID string) (workerrecords.Disposition, error) {
	d, err := records.SetChange(ctx, p.actor, op, resultID, workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: p.reason})
	if err != nil || d.AccountedAt != "" {
		return d, err
	}
	return records.AccountResult(ctx, p.actor, workerrecords.Op{ID: op.ID + ":account"}, resultID)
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
}

// Stop stops a worker for worker_cancel. A working or asking worker's round
// keeps its work. A waiting worker's round is cancelled and the worker is
// closed; a planned worker is closed. cancel carries out the recorded stop.
func (s *Service) Stop(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, name, reason string, cancel func(ctx context.Context, jobID string) error) (Stop, error) {
	w, err := s.Reader.Records.Resolve(ctx, actor, strings.TrimSpace(name))
	if err != nil {
		return Stop{}, err
	}
	defer s.lockWorker(w.ID)()
	out, err := s.recordStop(ctx, s.Reader.Records, actor, op, w.ID, reason)
	if err != nil || out.JobID == "" {
		return out, err
	}
	return out, cancel(ctx, out.JobID)
}

// StopTx records the same stop in the caller's transaction. The caller cancels
// the round it returns after the commit; recovery does when the host ends
// before that.
func (s *Service) StopTx(ctx context.Context, tx *sql.Tx, actor workerrecords.Actor, op workerrecords.Op, workerID, reason string) (Stop, error) {
	return s.recordStop(ctx, s.Reader.Records.Within(tx), actor, op, workerID, reason)
}

func (s *Service) recordStop(ctx context.Context, records *workerrecords.Store, actor workerrecords.Actor, op workerrecords.Op, workerID, reason string) (Stop, error) {
	w, err := records.Worker(ctx, actor, workerID)
	if err != nil {
		return Stop{}, err
	}
	snap, err := s.Reader.Read(ctx, actor, w)
	if err != nil {
		return Stop{}, err
	}
	out := Stop{Worker: w.Name}
	switch {
	case snap.View.Admits(workerstate.OpCancel):
		out.JobID, err = records.RequestStop(ctx, actor, w.ID, reason)
	case snap.View.Admits(workerstate.OpWithdraw):
		out.Withdrawn = true
		out.JobID, err = records.Withdraw(ctx, actor, op, w.ID, reason)
	default:
		err = refusal(snap, workerstate.OpCancel)
	}
	if err != nil {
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

// ErrReviewNoChanges refuses a review of a result whose round changed nothing:
// there is no sealed checkpoint to read.
var ErrReviewNoChanges = errors.New("review subject has no changes")

// ReviewSettledError refuses a review of a result whose changes were already
// landed or rejected: nothing is left to review.
type ReviewSettledError struct {
	Worker string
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
		return workerrecords.ReviewSubject{}, &ReviewSettledError{Worker: w.Name, Change: change}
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

// AccountReviewedTx accounts for the reviewed result in the transaction that
// starts its review: that is how the coordinator dealt with it. ReviewStarted
// follows once the transaction has committed.
func (s *Service) AccountReviewedTx(ctx context.Context, tx *sql.Tx, actor workerrecords.Actor, op workerrecords.Op, subject workerrecords.ReviewSubject) error {
	_, err := s.Reader.Records.Within(tx).AccountResult(ctx, actor, op, subject.ResultID)
	if errors.Is(err, workerrecords.ErrAlreadyAccounted) {
		return nil
	}
	return err
}

// ReviewStarted tells the progress latch that the reviewed result is dealt with.
func (s *Service) ReviewStarted(actor workerrecords.Actor, subject workerrecords.ReviewSubject) {
	s.accounted(actor.SessionID, subject.JobID)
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
func reviewSubject(snap Snapshot) json.RawMessage {
	for _, r := range snap.Rounds {
		if r.ReviewSubject != "" {
			return json.RawMessage(r.ReviewSubject)
		}
	}
	return nil
}
