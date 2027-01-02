package invocation

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/pkg/api"
)

// VerificationBindingStore records which check a program runs for and how the
// run ended.
type VerificationBindingStore struct {
	database db.Handle
}

// VerificationBindings returns the store of the runs of checks, in the database
// of the program recorder.
func (r *SQLRecorder) VerificationBindings() *VerificationBindingStore {
	if r == nil || r.database == nil {
		return nil
	}
	return &VerificationBindingStore{database: r.database}
}

//go:embed verification_program_standings.sql
var verificationProgramStandingsSQL string

// ProgramObjectiveBinding is the host-validated binding between an admitted
// program and a declared progress verification objective.
type ProgramObjectiveBinding struct {
	ProgramID      string
	SessionID      string
	RootSessionID  string
	ToolCallID     string
	ToolName       string
	RunDisposition api.VerificationRunDisposition // exact or related
	DisplayName    string
	// CheckID is the check the run was started for.
	CheckID    uint64
	Objective  progress.VerificationObjective
	DeclaredAt time.Time
	AdmittedAt time.Time
}

// RunStart is the binding as the start of a run.
func (b ProgramObjectiveBinding) RunStart() progress.RunStart {
	return progress.RunStart{
		ProgramID: b.ProgramID, SessionID: b.SessionID, ToolCallID: b.ToolCallID, ToolName: b.ToolName,
		Disposition: b.RunDisposition, DisplayName: b.DisplayName,
	}
}

func bindingOf(run progress.Run) ProgramObjectiveBinding {
	return ProgramObjectiveBinding{
		ProgramID: run.Start.ProgramID, SessionID: run.Start.SessionID, RootSessionID: run.Objective.SessionID,
		ToolCallID: run.Start.ToolCallID, ToolName: run.Start.ToolName, RunDisposition: run.Start.Disposition,
		DisplayName: run.Start.DisplayName, CheckID: run.CheckID, Objective: run.Objective,
		DeclaredAt: run.DeclaredAt, AdmittedAt: run.StartedAt,
	}
}

// VerificationSettlement is how one run of a check ended.
type VerificationSettlement struct {
	// ProgramID is the tool call for a run that was refused before it had a
	// program.
	ProgramID          string
	SessionID          string
	RootSessionID      string
	TurnID             string
	ObjectiveID        string
	CheckID            uint64
	ToolCallID         string
	ChildReceiptID     string
	RunDisposition     api.VerificationRunDisposition
	ExecutionState     api.VerificationExecutionState
	ObservedVerdict    api.VerificationObservedVerdict // empty until a verdict is observed
	ObjectiveDecision  api.VerificationDecision        // empty unless the run made the decision in force
	ExitCode           *int
	AssertionSatisfied *bool
	SourceRevision     string
	SourceRootDigest   string
	Subject            string
	DetailRef          string
	RefusalCode        string
	DisplayName        string
	SettledAt          time.Time
}

// ProgramStanding is what the host knows of a program whose run has no recorded
// end.
type ProgramStanding struct {
	State      db.InvocationProgramState
	StatusCode *int
	StopCode   string
	DetailRef  string
	SettledAt  time.Time
	// Executed is whether the program ran anything of its own.
	Executed       bool
	ChildReceiptID string
}

// VerificationRun is a run of a check. Program is given while the run's end is
// not recorded, and nil when its program is gone.
type VerificationRun struct {
	progress.Run
	Program *ProgramStanding
}

// Running reports whether the run's program can still end.
func (r VerificationRun) Running() bool {
	return r.EndedAt.IsZero() && r.Program != nil && r.Program.State.IsActive()
}

// unstarted reports whether the run ended before the host ran anything of it.
func (r VerificationRun) unstarted() bool {
	if r.End != nil {
		return r.End.ExecutionState == api.VerificationExecutionStateUnstarted
	}
	return r.Program != nil && r.Program.State == db.InvocationProgramStateRejected && !r.Program.Executed
}

// Task is the run as a task. A run that ended without a record of its end
// decided nothing.
func (r VerificationRun) Task() (questionledgers.TaskMapping, error) {
	switch {
	case r.Attempt != nil:
		return r.Attempt.Task()
	case r.Running() && r.Program.State == db.InvocationProgramStateWaiting:
		return questionledgers.TaskMapping{State: questionledgers.TaskWaiting, SubState: "parked"}, nil
	case r.Running():
		return questionledgers.TaskMapping{State: questionledgers.TaskRunning, SubState: "executing"}, nil
	}
	return questionledgers.MapVerification(api.VerificationDecisionUnverified, r.unstarted())
}

// VerificationRuns reads every run of the checks that sessionID declared.
func VerificationRuns(ctx context.Context, q db.DBTX, sessionID string) ([]VerificationRun, error) {
	runs, err := progress.RunsTx(ctx, q, sessionID)
	if err != nil {
		return nil, err
	}
	var open []string
	for _, run := range runs {
		if run.EndedAt.IsZero() && run.Start != nil {
			open = append(open, run.Start.ProgramID)
		}
	}
	standings, err := programStandings(ctx, q, open)
	if err != nil {
		return nil, err
	}
	out := make([]VerificationRun, len(runs))
	for i, run := range runs {
		out[i].Run = run
		if run.EndedAt.IsZero() && run.Start != nil {
			out[i].Program = standings[run.Start.ProgramID]
		}
	}
	return out, nil
}

func programStandings(ctx context.Context, q db.DBTX, programs []string) (map[string]*ProgramStanding, error) {
	if len(programs) == 0 {
		return nil, nil
	}
	ids, err := json.Marshal(programs)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, verificationProgramStandingsSQL, string(ids))
	if err != nil {
		return nil, fmt.Errorf("read the programs of checks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]*ProgramStanding{}
	for rows.Next() {
		var id, settledAt string
		var status sql.NullInt64
		var p ProgramStanding
		if err := rows.Scan(&id, &p.State, &status, &p.StopCode, &p.DetailRef, &settledAt, &p.ChildReceiptID); err != nil {
			return nil, err
		}
		if status.Valid {
			p.StatusCode = new(int(status.Int64))
		}
		p.Executed = p.ChildReceiptID != ""
		if settledAt != "" {
			if p.SettledAt, err = time.Parse(time.RFC3339Nano, settledAt); err != nil {
				return nil, err
			}
		}
		out[id] = &p
	}
	return out, rows.Err()
}

// RecordProgramObjective records that a program runs for a check.
func (s *VerificationBindingStore) RecordProgramObjective(ctx context.Context, b ProgramObjectiveBinding) error {
	if s == nil || s.database == nil {
		return nil
	}
	return db.InTx(ctx, s.database, nil, nil, func(_ *db.Queries, tx *sql.Tx) error {
		return progress.StartRunTx(ctx, tx, b.Objective.SessionID, b.CheckID, b.RunStart(), b.AdmittedAt)
	})
}

// EndRun records the end of a run that observed nothing that can decide its
// check.
func (s *VerificationBindingStore) EndRun(ctx context.Context, b ProgramObjectiveBinding, end progress.RunEnd) error {
	if s == nil || s.database == nil {
		return nil
	}
	return db.InTx(ctx, s.database, nil, nil, func(_ *db.Queries, tx *sql.Tx) error {
		return progress.EndRunTx(ctx, tx, b.Objective.SessionID, b.CheckID, end)
	})
}

// ReadProgramObjective returns the binding of a program that sessionID started,
// or that runs for one of its checks.
func (s *VerificationBindingStore) ReadProgramObjective(ctx context.Context, sessionID, programID string) (ProgramObjectiveBinding, bool, error) {
	if s == nil || s.database == nil || programID == "" {
		return ProgramObjectiveBinding{}, false, nil
	}
	root, err := progress.StartedRunSession(ctx, s.database, programID)
	if err != nil || root == "" {
		return ProgramObjectiveBinding{}, false, err
	}
	runs, err := progress.RunsTx(ctx, s.database, root)
	if err != nil {
		return ProgramObjectiveBinding{}, false, err
	}
	at := slices.IndexFunc(runs, func(run progress.Run) bool { return run.Start != nil && run.Start.ProgramID == programID })
	if at < 0 || (sessionID != root && sessionID != runs[at].Start.SessionID) {
		return ProgramObjectiveBinding{}, false, nil
	}
	return bindingOf(runs[at]), true, nil
}

// Outcome returns the run's end facts, from its recorded end or from its
// program when the end was never recorded. It returns false while the run is
// active or has neither a recorded end nor a program record.
func (r VerificationRun) Outcome() (VerificationSettlement, bool) {
	switch {
	case r.End != nil:
		return recordedSettlement(r), true
	case r.EndedAt.IsZero() && r.Program != nil && !r.Running():
		return unrecordedSettlement(r), true
	default:
		return VerificationSettlement{}, false
	}
}

// ReadCheckLedger reads the session's progress snapshot together with its open
// and settled check runs in one read-only transaction so the decision on a
// check and its runs cannot disagree across a concurrent settlement.
func (s *VerificationBindingStore) ReadCheckLedger(ctx context.Context, rootSessionID string) (snapshot progress.Snapshot, pending []ProgramObjectiveBinding, settled []VerificationSettlement, err error) {
	if s == nil || s.database == nil || rootSessionID == "" {
		return progress.Snapshot{}, nil, nil, nil
	}
	tx, err := s.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return progress.Snapshot{}, nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	snapshot, err = progress.SnapshotTx(ctx, tx, rootSessionID)
	if err != nil {
		return progress.Snapshot{}, nil, nil, err
	}
	runs, err := VerificationRuns(ctx, tx, rootSessionID)
	if err != nil {
		return progress.Snapshot{}, nil, nil, err
	}
	pending, settled = splitCheckRuns(runs)
	return snapshot, pending, settled, nil
}

// ListCheckRuns returns, from one read, the bindings of the session's runs that
// can still end and how each finished program run of its checks ended. A run
// whose program ended without a record of it is told from the program's own state.
func (s *VerificationBindingStore) ListCheckRuns(ctx context.Context, rootSessionID string) (pending []ProgramObjectiveBinding, settled []VerificationSettlement, err error) {
	if s == nil || s.database == nil || rootSessionID == "" {
		return nil, nil, nil
	}
	tx, err := s.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	runs, err := VerificationRuns(ctx, tx, rootSessionID)
	if err != nil {
		return nil, nil, err
	}
	pending, settled = splitCheckRuns(runs)
	return pending, settled, nil
}

func splitCheckRuns(runs []VerificationRun) (pending []ProgramObjectiveBinding, settled []VerificationSettlement) {
	for _, run := range runs {
		if run.Running() {
			pending = append(pending, bindingOf(run.Run))
		} else if ended, ok := run.Outcome(); ok {
			settled = append(settled, ended)
		}
	}
	slices.SortStableFunc(settled, func(a, b VerificationSettlement) int { return a.SettledAt.Compare(b.SettledAt) })
	return pending, settled
}

func settlementOf(run VerificationRun) VerificationSettlement {
	return VerificationSettlement{
		ProgramID: run.Start.ProgramID, SessionID: run.Start.SessionID, RootSessionID: run.Objective.SessionID,
		TurnID: run.Objective.TurnID, ObjectiveID: run.Objective.ItemID, CheckID: run.CheckID,
		ToolCallID: run.Start.ToolCallID, RunDisposition: run.Disposition(),
		Subject: run.Objective.Artifact.Identity, DisplayName: run.Start.DisplayName,
	}
}

func recordedSettlement(run VerificationRun) VerificationSettlement {
	out, end := settlementOf(run), run.End
	if out.ProgramID == "" {
		out.ProgramID = out.ToolCallID
	}
	if end.TurnID != "" {
		out.TurnID = end.TurnID
	}
	out.ExecutionState, out.ObservedVerdict, out.ExitCode = end.ExecutionState, end.ObservedVerdict, end.ExitCode
	out.SourceRevision, out.SourceRootDigest = end.SourceRevision, end.SourceRootDigest
	out.DetailRef, out.RefusalCode, out.SettledAt = end.DetailRef, end.RefusalCode, run.EndedAt
	if run.Attempt != nil {
		out.ChildReceiptID = run.Attempt.Observation.ReceiptID
		// A decision that an earlier run made is not this run's.
		if run.InForce.ReceiptID == out.ChildReceiptID {
			out.ObjectiveDecision = run.InForce.Status
		}
		if run.Attempt.Observation.Executed {
			out.AssertionSatisfied = new(run.Attempt.Decision.Status == api.VerificationDecisionVerified)
		}
	}
	return out
}

// unrecordedSettlement never says that a check passed: an exit status of zero
// alone is unverifiable.
func unrecordedSettlement(run VerificationRun) VerificationSettlement {
	out, program := settlementOf(run), run.Program
	out.ChildReceiptID, out.DetailRef, out.RefusalCode = program.ChildReceiptID, program.DetailRef, program.StopCode
	out.ExecutionState = api.VerificationExecutionStateExecuted
	out.ObservedVerdict = api.VerificationObservedVerdictUnverifiable
	out.ExitCode, out.SettledAt = program.StatusCode, program.SettledAt
	if out.SettledAt.IsZero() {
		out.SettledAt = run.StartedAt
	}
	switch program.State {
	case db.InvocationProgramStateRejected:
		if run.unstarted() {
			out.ExecutionState, out.ObservedVerdict, out.ExitCode = api.VerificationExecutionStateUnstarted, "", nil
		}
	case db.InvocationProgramStateInterrupted:
		if program.StatusCode == nil {
			out.ExecutionState = api.VerificationExecutionStateUnknown
		}
	case db.InvocationProgramStateRunning, db.InvocationProgramStateWaiting,
		db.InvocationProgramStateCompleted, db.InvocationProgramStateFailed:
		if program.StatusCode != nil && *program.StatusCode != 0 {
			out.ObservedVerdict = api.VerificationObservedVerdictFailed
		}
	}
	return out
}

// HasProgramExecutions reports whether programID ran anything of its own. What
// was only prepared does not count, nor does the program itself.
func (s *VerificationBindingStore) HasProgramExecutions(ctx context.Context, programID string) (bool, error) {
	if s == nil || s.database == nil || programID == "" {
		return false, nil
	}
	standings, err := programStandings(ctx, s.database, []string{programID})
	if err != nil {
		return false, err
	}
	program := standings[programID]
	return program != nil && program.Executed, nil
}
