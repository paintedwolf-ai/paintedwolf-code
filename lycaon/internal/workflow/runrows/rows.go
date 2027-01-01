// Package runrows applies the records with which a coordinator acts on its
// workflow run: the legs it plans, the exits it takes and the verdicts it gives.
package runrows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// The declared writes of the three relations.
const (
	PlanLeg     = "fanout_legs.insert"
	LeavePhase  = "phase_exits.insert"
	GiveVerdict = "verdicts.insert"
	// RepairVerdict corrects a part of a verdict that was refused.
	RepairVerdict = "verdicts.repair"
)

// Service applies writes to fanout_legs, phase_exits and verdicts. One commit is
// one step of the run: one plan of all its legs, one exit, or one verdict.
//
// Enter decides the step and keeps the run's variables locked, Apply commits what
// was decided, and Committed does what follows. One service has all three
// relations because each of them takes that lock.
type Service struct {
	Fanout   *workflow.Fanout
	Phases   *phases.Service
	Verdicts *review.Verdicts

	mu    sync.Mutex
	steps map[recordcommits.Key]*step
}

// step is the decision about one commit.
type step struct {
	plan    *workflow.FanoutDecision
	exit    *phases.Exit
	verdict *review.VerdictDecision
	// applied means that the commit holds the step, and only Committed forgets it.
	applied bool
}

var (
	_ recordcommits.Service   = (*Service)(nil)
	_ recordcommits.Gated     = (*Service)(nil)
	_ recordcommits.Exclusive = (*Service)(nil)
	_ recordcommits.Notified  = (*Service)(nil)
	_ recordcommits.Preparer  = Preparer{}
)

// prepared is the phase that a row was written for, and its columns in the
// form that the run takes.
type prepared struct {
	RunID      string                  `json:"run_id"`
	Phase      string                  `json:"phase"`
	Ask        bool                    `json:"ask,omitempty"`
	Leg        *runstate.FanoutPlanLeg `json:"leg,omitempty"`
	Plan       planText                `json:"plan,omitzero"`
	Transition string                  `json:"transition,omitempty"`
	Verdict    map[string]any          `json:"verdict,omitempty"`
}

// planText is what the legs of one plan say together.
type planText struct {
	Rationale   string `json:"rationale,omitempty"`
	ThreatModel string `json:"threat_model,omitempty"`
}

// Preparer completes the rows of one tool call.
type Preparer struct {
	Runs Runs
	// Ask says that the call is part of an Ask round.
	Ask bool
}

// Runs finds the run that a session works on.
type Runs interface {
	ActiveBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, error)
}

// Prepare states with each row the run and phase that it is about. A phase that
// the run leaves while the commit waits refuses the row.
func (p Preparer) Prepare(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	if err := oneStep(requests); err != nil {
		return nil, err
	}
	run, err := p.Runs.ActiveBySession(ctx, c.SessionID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, noRun(requests[0])
	}
	out := make([]json.RawMessage, len(requests))
	for i, r := range requests {
		row := prepared{RunID: run.ID, Phase: run.CurrentPhase, Ask: p.Ask}
		if err := row.read(r); err != nil {
			return nil, rowRefusal(r, err)
		}
		if out[i], err = json.Marshal(row); err != nil {
			return nil, fmt.Errorf("encode prepared workflow row: %w", err)
		}
	}
	return out, nil
}

func noRun(r recordrelations.WriteRequest) error {
	code := policycode.WorkflowTransitionInactive
	data := map[string]any{"reason": "no_active_workflow_run"}
	switch r.Operation {
	case PlanLeg:
		code = policycode.WorkflowFanoutUnavailable
	case GiveVerdict, RepairVerdict:
		code = policycode.SubmitVerdictUnavailable
	}
	return &recordrelations.RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: code, Data: data}
}

// oneStep refuses a commit with more than one plan, exit or verdict: the second
// would be about a run that the first has changed.
func oneStep(requests []recordrelations.WriteRequest) error {
	for i, r := range requests {
		if i > 0 && (r.Operation != PlanLeg || requests[0].Operation != PlanLeg) {
			return &recordrelations.RequestRefusedError{
				Relation: r.Relation, Position: r.Position, Code: policycode.WorkflowOneStepPerCommit, Data: map[string]any{},
			}
		}
	}
	return nil
}

// Act states the arguments of the call that a row stands for.
func (s *Service) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	var row prepared
	if err := row.read(r); err != nil {
		return recordcommits.Act{}, rowRefusal(r, err)
	}
	switch r.Operation {
	case PlanLeg:
		args := map[string]any{"legs": []any{legArgs(*row.Leg)}}
		if row.Plan.Rationale != "" {
			args["rationale"] = row.Plan.Rationale
		}
		if row.Plan.ThreatModel != "" {
			args["threat_model"] = row.Plan.ThreatModel
		}
		return recordcommits.Act{Args: args}, nil
	case LeavePhase:
		args := map[string]any{}
		if row.Transition != "" {
			args["transition_id"] = row.Transition
		}
		return recordcommits.Act{Args: args}, nil
	default:
		return recordcommits.Act{Args: row.Verdict}, nil
	}
}

// Enter decides the step. The run's variables stay locked until leave.
func (s *Service) Enter(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) (leave func(), err error) {
	if err := oneStep(requests); err != nil {
		return nil, err
	}
	first := requests[0]
	rows := make([]prepared, len(requests))
	for i, r := range requests {
		if rows[i], err = decode(r); err != nil {
			return nil, err
		}
	}
	decided := &step{}
	var release func()
	switch first.Operation {
	case PlanLeg:
		decided.plan, err = s.decidePlan(ctx, requests, rows)
		if err == nil {
			release = decided.plan.Release
		}
	case LeavePhase:
		decided.exit, err = s.Phases.DecideCoordinatorExit(ctx, phases.CoordinatorExit{
			RunID: rows[0].RunID, Phase: rows[0].Phase, TransitionID: rows[0].Transition, OperationID: rowID(first), AskRound: rows[0].Ask,
		})
		if err == nil {
			release = decided.exit.Release
		}
	case GiveVerdict, RepairVerdict:
		q := review.CoordinatorVerdict{
			SessionID: c.SessionID, RunID: rows[0].RunID, Phase: rows[0].Phase,
			OperationID: rowID(first), AttemptID: rowID(first), ResponseID: c.ToolCallID, Submission: rows[0].Verdict,
		}
		if first.Operation == RepairVerdict {
			q.Repairs, q.AttemptID = q.OperationID, fmt.Sprintf("%s:%s:%d", q.OperationID, c.OperationID, c.Position)
		}
		decided.verdict, err = s.Verdicts.DecideCoordinatorVerdict(ctx, q)
		if err == nil {
			release = decided.verdict.Release
		}
	default:
		err = unknownOperation(first)
	}
	if err != nil {
		return nil, rowRefusal(first, err)
	}
	return s.keep(c.Key, decided, release), nil
}

func (s *Service) decidePlan(ctx context.Context, requests []recordrelations.WriteRequest, rows []prepared) (*workflow.FanoutDecision, error) {
	q := workflow.FanoutRequest{RunID: rows[0].RunID, Phase: rows[0].Phase, OperationID: rowID(requests[0]), AskRound: rows[0].Ask}
	var text planText
	for i, row := range rows {
		leg := *row.Leg
		leg.RowID = rowID(requests[i])
		q.Legs = append(q.Legs, leg)
		for _, column := range []struct {
			name       string
			said, kept *string
		}{{"rationale", &row.Plan.Rationale, &text.Rationale}, {"threat_model", &row.Plan.ThreatModel, &text.ThreatModel}} {
			if *column.said == "" {
				continue
			}
			if *column.kept != "" && *column.kept != *column.said {
				return nil, &toolrejection.ToolReject{Code: policycode.WorkflowFanoutInvalid, Data: map[string]any{"leg": i + 1, "field": column.name, "reason": "differs"}}
			}
			*column.kept = *column.said
		}
	}
	q.Rationale, q.ThreatModel = text.Rationale, text.ThreatModel
	return s.Fanout.DecidePlan(ctx, q)
}

// keep remembers the decision until Committed. It returns what ends the step:
// it unlocks the run, and forgets a decision that nobody applied.
func (s *Service) keep(key recordcommits.Key, decided *step, release func()) (leave func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steps == nil {
		s.steps = map[recordcommits.Key]*step{}
	}
	s.steps[key] = decided
	return func() {
		release()
		s.mu.Lock()
		defer s.mu.Unlock()
		if !decided.applied && s.steps[key] == decided {
			delete(s.steps, key)
		}
	}
}

func (s *Service) decided(key recordcommits.Key) *step {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steps[key]
}

func (s *Service) markApplied(decided *step) {
	s.mu.Lock()
	defer s.mu.Unlock()
	decided.applied = true
}

func (s *Service) take(key recordcommits.Key) *step {
	s.mu.Lock()
	defer s.mu.Unlock()
	decided := s.steps[key]
	delete(s.steps, key)
	return decided
}

// Hold takes nothing: Enter has the run's lock already.
func (s *Service) Hold(context.Context, string) (release func(), err error) {
	return func() {}, nil
}

// Validate refuses a row that was never completed. Enter decides the rest.
func (s *Service) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := decode(r); err != nil {
			return err
		}
	}
	return nil
}

// Apply commits the decided step.
func (s *Service) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	decided := s.decided(c.Key)
	if decided == nil {
		return nil, errors.New("workflow row was applied without a decision")
	}
	var outcome string
	var err error
	// named is what the outcome names for each row: the leg's work, or the phase.
	named := make([]string, len(requests))
	switch {
	case decided.plan != nil:
		outcome, err = "planned", decided.plan.CommitTx(ctx, tx)
		for i := range min(len(named), len(decided.plan.Plan.Legs)) {
			named[i] = decided.plan.Plan.Legs[i].ID
		}
	case decided.exit != nil:
		outcome, err = "left", decided.exit.CommitTx(ctx, tx)
		if decided.exit.AlreadyAdvanced {
			outcome = "already_left"
		}
		named[0] = decided.exit.Run.CurrentPhase
	default:
		err = decided.verdict.CommitTx(ctx, tx)
		outcome = "continues"
		if decided.verdict.Outcome.Terminal {
			outcome = "accepted"
		}
	}
	if errors.Is(err, runstate.ErrRevisionConflict) {
		return nil, rowRefusal(requests[0], &toolrejection.ToolReject{Code: policycode.WorkflowRunChanged, Data: map[string]any{}})
	}
	if err != nil {
		return nil, rowRefusal(requests[0], err)
	}
	s.markApplied(decided)
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		out[i] = recordcommits.RowResult{RowID: rowID(r), Changed: true, Outcome: outcome, Other: named[i]}
	}
	return out, nil
}

// Committed does what follows from the step. What it does not reach is recorded
// with the run, and the recovery of open runs and of verdicts picks it up.
func (s *Service) Committed(ctx context.Context, c recordcommits.Commit, _ []recordcommits.RowResult) {
	decided := s.take(c.Key)
	if decided == nil {
		return
	}
	var err error
	switch {
	case decided.plan != nil:
		err = decided.plan.Announce(ctx)
	case decided.exit != nil:
		decided.exit.Announce()
		_, err = decided.exit.FollowUp(ctx)
	default:
		decided.verdict.Announce()
		err = decided.verdict.FollowUp(ctx)
	}
	if err != nil {
		slog.WarnContext(ctx, "workflow row was not followed up", "component", "workflow_rows", "session_id", c.SessionID, "error", err)
	}
}

func rowID(r recordrelations.WriteRequest) string {
	id, _ := r.ID.(string)
	if r.Op == recordrelations.RequestUpdate {
		id, _ = r.Before["id"].(string)
	}
	return id
}

func unknownOperation(r recordrelations.WriteRequest) error {
	return &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: string(recordrelations.ReasonUnknownOperation)}
}

// rowRefusal makes a decision about a step one about its row. An error that
// decides nothing stays as it is.
func rowRefusal(r recordrelations.WriteRequest, err error) error {
	reject := toolrejection.AsToolReject(err)
	if reject == nil {
		return err
	}
	return &recordrelations.RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: reject.Code, Data: reject.Data, Review: reject.ReviewDetails}
}
