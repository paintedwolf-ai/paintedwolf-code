package workerops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Instruction is what the coordinator sends.
type Instruction struct {
	CallerProfile string
	// Worker is the worker's id or its name.
	Worker       string
	Instructions string
	AskMode      bool
	// Goal replaces the worker's charter with a charter of this goal.
	Goal string
	// AgentType changes the agent between rounds; scope mode follows its lane.
	AgentType string
	// Observed says which round of a worker the turn was compiled with: its
	// latest ordinal, or 0 for a roundless worker under RoundCheckExact. The send
	// checks it again in its own transaction.
	Observed func(worker string) (RoundCheck, int64)
}

// InstructionPlan is an instruction that nothing has to be worked out for any
// more.
type InstructionPlan struct {
	WorkerID string `json:"worker_id"`
	Worker   string `json:"worker"`
	Text     string `json:"text"`
	Goal     string `json:"goal,omitempty"`
	// AgentType and ScopeMode are set when the next round has another agent.
	AgentType string `json:"agent_type,omitempty"`
	ScopeMode string `json:"scope_mode,omitempty"`
	// Starts says that the worker has no running round, so that the instruction
	// starts one.
	Starts bool `json:"starts,omitempty"`
	// Observed is the round the instruction is about. Nil means the round that
	// an earlier instruction of the same commit starts.
	Observed *int64 `json:"observed,omitempty"`
	// Accounts is the result that the new round answers for.
	Accounts      string          `json:"accounts,omitempty"`
	ReviewSubject json.RawMessage `json:"review_subject,omitempty"`
}

// AgentLane reports whether an agent writes, and whether it is known.
type AgentLane func(agentType string) (write, ok bool)

// Receipt says what an instruction did.
type Receipt struct {
	WorkerID       string                    `json:"worker_id"`
	ChildSessionID string                    `json:"child_session_id,omitempty"`
	Worker         string                    `json:"worker"`
	Outcome        api.WorkerInstructOutcome `json:"outcome"`
	Round          int64                     `json:"round,omitempty"`
	JobID          string                    `json:"job_id,omitempty"`
	AgentType      string                    `json:"agent_type,omitempty"`
	InstructionSeq int64                     `json:"instruction_seq"`
	// Accounted names the result this instruction accounted for, and
	// AccountedJob the job that delivered it.
	Accounted    string `json:"accounted,omitempty"`
	AccountedJob string `json:"accounted_job,omitempty"`
}

// ResolveWorker finds one of the actor's workers by its id or its name.
func ResolveWorker(ctx context.Context, records *workerrecords.Store, actor workerrecords.Actor, ref string) (workerrecords.Worker, error) {
	w, err := records.Worker(ctx, actor, strings.TrimSpace(ref))
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		w, err = records.ResolveIdentity(ctx, actor, ref)
	}
	return w, err
}

func (s *Service) resolveWorker(ctx context.Context, actor workerrecords.Actor, ref string) (Snapshot, error) {
	w, err := ResolveWorker(ctx, s.Reader.Records, actor, ref)
	if err != nil {
		return Snapshot{}, err
	}
	return s.Reader.Read(ctx, actor, w)
}

// PlanInstruction decides what an instruction does: it is queued for a running
// round, or starts a new round for a worker between rounds. An instruction to a
// delivered worker accounts for its latest complete result: the deliverable
// stays open on the checklist. It changes nothing.
func (s *Service) PlanInstruction(ctx context.Context, actor workerrecords.Actor, in Instruction) (InstructionPlan, workerrecords.Worker, error) {
	none := workerrecords.Worker{}
	in.AgentType = strings.TrimSpace(in.AgentType)
	plan := InstructionPlan{Text: strings.TrimSpace(in.Instructions), Goal: strings.TrimSpace(in.Goal)}
	if plan.Text == "" {
		return plan, none, workerrecords.ErrInvalidMessage
	}
	snap, err := s.resolveWorker(ctx, actor, in.Worker)
	if err != nil {
		return plan, none, err
	}
	w, view := snap.Worker, snap.View
	plan.WorkerID, plan.Worker = w.ID, w.Name
	check, expected := in.Observed(w.Name)
	// Known rosters omit closed workers, so check closure before round membership.
	if view.State == api.WorkerStateClosed && (check == RoundCheckExact || check == RoundCheckAbsent) {
		return plan, w, refusal(snap, workerstate.OpInstruct)
	}
	if err := s.validateObservedRound(ctx, snap, check, expected); err != nil {
		return plan, w, err
	}
	plan.Observed = &expected
	if in.AskMode {
		if err := s.checkAskInstruction(w, in.AgentType); err != nil {
			return plan, w, err
		}
	}
	if !view.Admits(workerstate.OpInstruct) {
		return plan, w, refusal(snap, workerstate.OpInstruct)
	}
	agent := w.AgentType
	if in.AgentType != "" && in.AgentType != w.AgentType {
		write, ok := s.Agents(in.AgentType)
		if !ok {
			return plan, w, ErrUnknownAgent
		}
		if change := workerstate.CheckAgentChange(view, snap.Facts, w.ScopeMode == workerrecords.ScopeWrite, write); change != workerstate.AgentChangeAdmitted {
			return plan, w, agentRefusal(snap, change)
		}
		agent, plan.AgentType, plan.ScopeMode = in.AgentType, in.AgentType, workerrecords.ScopeRead
		if write {
			plan.ScopeMode = workerrecords.ScopeWrite
		}
	}
	if err := s.Coordination.Check(ctx, actor.SessionID, in.CallerProfile, agent); err != nil {
		return plan, w, err
	}
	if view.State != api.WorkerStateWorking {
		plan.Starts, plan.Accounts, plan.ReviewSubject = true, answeredResult(snap), reviewSubject(snap)
	}
	return plan, w, nil
}

// FollowsInstruction makes an instruction one for the round that an earlier
// instruction of the same commit starts.
func (s *Service) FollowsInstruction(ctx context.Context, actor workerrecords.Actor, plan InstructionPlan) (InstructionPlan, error) {
	if plan.AgentType != "" {
		snap, err := s.resolveWorker(ctx, actor, plan.WorkerID)
		if err != nil {
			return plan, err
		}
		return plan, agentRefusal(snap, workerstate.AgentChangeBusy)
	}
	plan.Starts, plan.Observed, plan.Accounts, plan.ReviewSubject = false, nil, "", nil
	return plan, nil
}

func agentRefusal(snap Snapshot, change workerstate.AgentChange) *Refusal {
	r := refusal(snap, workerstate.OpInstruct)
	r.AgentChange = change
	return r
}

// RoundJob is the job a new round runs on, written in the transaction that
// records the round.
type RoundJob struct {
	ID              string
	ExecutionTarget string
	Insert          func(ctx context.Context, tx *sql.Tx) error
	Announce        func(ctx context.Context, tx *sql.Tx) error
}

// InstructTx records a planned instruction under id in the caller's transaction. job is
// the job of the round that it starts, if it starts one. copied says that its
// text may hold text that somebody else wrote.
func (s *Service) InstructTx(ctx context.Context, tx *sql.Tx, actor workerrecords.Actor, op workerrecords.Op, id string, plan InstructionPlan, job *RoundJob, copied bool) (Receipt, error) {
	records := s.Reader.Records.Within(tx)
	if !plan.Starts {
		m, err := records.AppendMessage(ctx, actor, op, plan.WorkerID, workerrecords.MessageSpec{ID: id, Body: plan.Text, Goal: plan.Goal, Observed: plan.Observed})
		if errors.Is(err, workerrecords.ErrNoRunningRound) {
			return Receipt{}, s.endedRound(ctx, tx, actor, plan)
		}
		if err != nil {
			return Receipt{}, staleRound(plan.Worker, err)
		}
		if copied {
			if err := records.MarkTextCopied(ctx, plan.WorkerID); err != nil {
				return Receipt{}, err
			}
		}
		return Receipt{
			Worker: plan.Worker, Outcome: api.WorkerInstructOutcomeQueued, Round: m.RoundOrdinal,
			WorkerID: m.WorkerID, JobID: m.JobID, AgentType: m.AgentType, InstructionSeq: m.Seq,
		}, nil
	}
	if job == nil {
		return Receipt{}, workerrecords.ErrJobBinding
	}
	res, err := records.StartWorkerRound(ctx, workerrecords.StartWorkerRequest{
		Actor: actor, RoundOp: op, ExistingWorkerID: plan.WorkerID,
		RoundSpec: workerrecords.RoundSpec{
			StartedBy: api.WorkerRoundStartedByInstruction,
			JobID:     job.ID, ExecutionTarget: job.ExecutionTarget, InstructionID: id, Instruction: plan.Text, Goal: plan.Goal,
			AgentType: plan.AgentType, ScopeMode: plan.ScopeMode, Copied: copied,
			ReviewSubject: plan.ReviewSubject, Observed: plan.Observed, Accounts: plan.Accounts,
		},
		InsertJob: job.Insert, AnnounceJob: job.Announce,
	})
	if err != nil {
		return Receipt{}, staleRound(plan.Worker, err)
	}
	start := res.Round
	return Receipt{
		Worker: plan.Worker, Outcome: api.WorkerInstructOutcomeStarted, Round: start.Ordinal,
		WorkerID: start.WorkerID, JobID: start.JobID, ChildSessionID: start.ChildSessionID, AgentType: start.AgentType,
		InstructionSeq: start.InstructionSeq, Accounted: start.Accounted, AccountedJob: start.AccountedJob,
	}, nil
}

// endedRound refuses an instruction for a round that ended after it was planned.
func (s *Service) endedRound(ctx context.Context, tx *sql.Tx, actor workerrecords.Actor, plan InstructionPlan) error {
	out := &StaleRoundError{Worker: plan.Worker, Reason: StaleRoundChanged}
	if plan.Observed != nil {
		out.ExpectedRound = *plan.Observed
	}
	rounds, err := s.Reader.Records.Within(tx).RoundsBefore(ctx, actor, plan.WorkerID, 0, 1)
	if err != nil {
		return err
	}
	if len(rounds) > 0 {
		out.ActualRound = rounds[0].Ordinal
	}
	return out
}

// Instructed carries out what follows from a recorded instruction. Each part is
// found again by itself when this does not run.
func (s *Service) Instructed(ctx context.Context, sessionID string, receipt Receipt) {
	s.accounted(sessionID, receipt.AccountedJob)
	if receipt.Outcome == api.WorkerInstructOutcomeQueued {
		s.askForReadyWaits(ctx)
	}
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
