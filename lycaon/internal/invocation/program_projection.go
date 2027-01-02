package invocation

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProgramProjection contains bounded ledger facts for operation-aware feedback.
// OAR owns dispositions and copy; workflow owners supply outstanding obligations.
// Static counts never predict future loop or function invocations.
// Nonzero lists each failure once, at the command that failed.
type ProgramProjection struct {
	ParentToolCallID  string
	ParentTool        string
	ParentSessionID   string
	RootSourceUnitID  string
	Program           api.CommandProgramReceipt
	Effects           []ExecutionProjection
	Unknown           []ExecutionProjection
	Stopped           *ExecutionProjection
	Nonzero           []ExecutionProjection
	NonzeroExecutions int
	OmittedNonzero    int
	// LostFailures counts unhandled failures that were neither consumer-closed
	// pipes nor complete catalog comparison/nothing-found exits.
	LostFailures     int
	CompletedEffects int
	UncertainEffects int
	// Unsettled executions have not recorded their effect yet.
	Unsettled           int
	ExecutedChildren    int
	StartedChildren     int
	HasAdmittedActivity bool
	// NativeGaps counts native names this program ran as installed programs.
	NativeGaps                int
	ExecutedReads             int
	OmittedEffects            int
	OmittedUnknown            int
	DetailReference           string
	FreshInvocationReference  string
	FreshInvocationLimitation string
}

// ChangedNothing reports whether the program ended and no execution had, or may
// have had, an effect.
func (p ProgramProjection) ChangedNothing() bool {
	return p.Program.State == api.CommandProgramStateCompleted && p.Unsettled == 0 && p.CompletedEffects == 0 && p.UncertainEffects == 0
}

// ExecutionProjection keeps the real dynamic identity beside its static span.
type ExecutionProjection struct {
	Receipt      api.CommandExecutionReceipt
	SourceUnitID string
	Span         toolcontract.SourceSpan
}

// ProjectProgram does not infer effects from a command, stdout or utility status.
// A completed allowed read excludes whole-program resubmission even with EffectNone.
func (r *SQLRecorder) ProjectProgram(ctx context.Context, sessionID, programID string, maximum int) (ProgramProjection, error) {
	return projectProgramWithVisibility(ctx, r, sessionID, programID, maximum, false)
}

// ProjectProgramForPublication projects the post-publication receipt shape
// (including retained child outputs and transport before publication commits)
// so settlement can fit delivery windows once before CommitProgramPublication.
// External readers must use ProjectProgram so pending outputs stay invisible.
func ProjectProgramForPublication(ctx context.Context, r *SQLRecorder, sessionID, programID string, maximum int) (ProgramProjection, error) {
	return projectProgramWithVisibility(ctx, r, sessionID, programID, maximum, true)
}

func projectProgramWithVisibility(ctx context.Context, r *SQLRecorder, sessionID, programID string, maximum int, includePending bool) (ProgramProjection, error) {
	var out ProgramProjection
	if r == nil || r.database == nil {
		return out, fmt.Errorf("invocation recorder is not configured")
	}
	if maximum < 1 || maximum > 16 {
		return out, fmt.Errorf("program projection limit must be 1..16")
	}
	tx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()
	out, err = projectProgram(ctx, tx, sessionID, programID, maximum, includePending)
	if err != nil {
		return out, err
	}
	return out, tx.Commit()
}

func projectProgram(ctx context.Context, tx *sql.Tx, sessionID, programID string, maximum int, includePending bool) (ProgramProjection, error) {
	var out ProgramProjection
	var err error
	out.Program, err = readProgram(ctx, tx, sessionID, programID)
	if err != nil {
		return out, err
	}
	out.DetailReference = out.Program.DetailRef
	if err := tx.QueryRowContext(ctx, `SELECT r.tool_call_id,r.tool_name,r.session_id,p.source_unit_id FROM invocation_programs p JOIN invocation_receipts r ON r.id=p.parent_receipt_id WHERE p.id=? AND r.session_id=?`, programID, sessionID).Scan(&out.ParentToolCallID, &out.ParentTool, &out.ParentSessionID, &out.RootSourceUnitID); err != nil {
		return out, err
	}
	err = tx.QueryRowContext(ctx, programCountsSQL+admittedProgramExecution+`),0) FROM invocation_program_executions WHERE program_id=?`, programID).Scan(&out.CompletedEffects, &out.UncertainEffects, &out.ExecutedChildren, &out.ExecutedReads, &out.StartedChildren, &out.Unsettled, &out.NativeGaps, &out.HasAdmittedActivity)
	if err != nil {
		return out, err
	}
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM invocation_program_executions e WHERE e.program_id=? AND `+failedExecution, programID).Scan(&out.NonzeroExecutions)
	if err != nil {
		return out, err
	}
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM invocation_program_executions e WHERE e.program_id=? AND `+lostFailure, programID).Scan(&out.LostFailures)
	if err != nil {
		return out, err
	}
	if out.CompletedEffects > 0 {
		out.Effects, err = selectExecutionProjection(ctx, tx, programID, "completed", maximum, includePending)
		if err != nil {
			return out, err
		}
	} else {
		out.Effects = []ExecutionProjection{}
	}
	if out.UncertainEffects > 0 {
		out.Unknown, err = selectExecutionProjection(ctx, tx, programID, "uncertain", maximum, includePending)
		if err != nil {
			return out, err
		}
	} else {
		out.Unknown = []ExecutionProjection{}
	}
	stopped, err := selectExecutionProjection(ctx, tx, programID, "stopped", 1, includePending)
	if err != nil {
		return out, err
	}
	if len(stopped) > 0 {
		out.Stopped = &stopped[0]
	}
	if out.NonzeroExecutions > 0 {
		out.Nonzero, err = selectExecutionProjection(ctx, tx, programID, "nonzero", maximum, includePending)
		if err != nil {
			return out, err
		}
	} else {
		out.Nonzero = []ExecutionProjection{}
	}
	out.OmittedNonzero = out.NonzeroExecutions - len(out.Nonzero)
	out.OmittedEffects = out.CompletedEffects - len(out.Effects)
	out.OmittedUnknown = out.UncertainEffects - len(out.Unknown)
	var exact bool
	if err := tx.QueryRowContext(ctx, `SELECT source_exact FROM invocation_programs WHERE id=?`, programID).Scan(&exact); err != nil {
		return out, err
	}
	switch {
	case out.StartedChildren > 0:
		out.FreshInvocationLimitation = "reached_execution_requires_specific_remaining_action"
	case out.Unsettled > 0 || out.UncertainEffects > 0 || out.CompletedEffects > 0:
		out.FreshInvocationLimitation = "outcome_requires_owner_reconciliation"
	case !exact:
		out.FreshInvocationLimitation = "exact_source_not_retained"
	case out.Program.State != api.CommandProgramStateRejected:
		out.FreshInvocationLimitation = "program_is_not_a_zero_execution_rejection"
	default:
		out.FreshInvocationReference = out.Program.SourceRef
	}
	return out, nil
}

func selectExecutionProjection(ctx context.Context, tx *sql.Tx, program, kind string, maximum int, includePending bool) ([]ExecutionProjection, error) {
	if err := validateExecutionProjectionKind(kind); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, executionProjectionSitesSQL+executionProjectionSelection+` ORDER BY e.ordinal DESC LIMIT ?`, program, kind, kind, kind, kind, maximum)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type selected struct {
		ordinal    int64
		projection ExecutionProjection
	}
	entries := make([]selected, 0, maximum)
	for rows.Next() {
		var entry selected
		p := &entry.projection
		err = rows.Scan(&entry.ordinal, &p.SourceUnitID, &p.Span.StartByte, &p.Span.EndByte, &p.Span.Line, &p.Span.Column)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		entries = append(entries, entry)
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	out := make([]ExecutionProjection, 0, len(entries))
	for _, entry := range entries {
		values, _, err := readExecutions(ctx, tx, program, entry.ordinal-1, 0, 1, executionSelection{})
		if err != nil {
			return nil, err
		}
		if len(values) != 1 {
			return nil, fmt.Errorf("selected execution disappeared")
		}
		if err := readExecutionOutputsWithVisibility(ctx, tx, program, values, includePending); err != nil {
			return nil, err
		}
		entry.projection.Receipt = values[0]
		out = append(out, entry.projection)
	}
	return out, nil
}

//go:embed execution_projection_selection.sql
var executionProjectionKinds string

// failedExecution selects each failure once, at the command that failed.
//
//go:embed failed_execution.sql
var failedExecution string

// lostFailure selects each unhandled failure that was neither closed early by
// its reader nor a complete catalog comparison/nothing-found exit.
//
//go:embed lost_failure.sql
var lostFailure string

// executionProjectionSelection takes the program first and then the kind once
// for each kind it knows.
var executionProjectionSelection = "(" + executionProjectionKinds + " OR (?='nonzero' AND " + failedExecution + "))"

func validateExecutionProjectionKind(kind string) error {
	switch kind {
	case "completed", "uncertain", "stopped", "nonzero":
		return nil
	default:
		return fmt.Errorf("unknown execution projection selector")
	}
}

//go:embed program_counts.sql
var programCountsSQL string

//go:embed execution_projection_sites.sql
var executionProjectionSitesSQL string

// StartedProgramExecutions counts the executions the program has begun.
func (r *SQLRecorder) StartedProgramExecutions(ctx context.Context, programID string) (int64, error) {
	if r == nil || r.database == nil {
		return 0, fmt.Errorf("invocation recorder is not configured")
	}
	var started int64
	err := r.database.QueryRowContext(ctx, `SELECT COALESCE(MAX(ordinal),0) FROM invocation_program_executions WHERE program_id=?`, programID).Scan(&started)
	return started, err
}

// CountProgramLostFailures counts unhandled failures in the program that were
// neither closed early by a reader nor complete catalog comparison exits.
func CountProgramLostFailures(ctx context.Context, r *SQLRecorder, programID string) (int, error) {
	if r == nil || r.database == nil {
		return 0, fmt.Errorf("invocation recorder is not configured")
	}
	var count int
	err := r.database.QueryRowContext(ctx, `SELECT count(*) FROM invocation_program_executions e WHERE e.program_id=? AND `+lostFailure, programID).Scan(&count)
	return count, err
}
