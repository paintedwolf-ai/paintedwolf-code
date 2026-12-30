package invocation

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProgramFeedbackAdmission charges retained feedback before SQL strings or JSON
// containers are materialized. The reservation survives the read transaction.
type ProgramFeedbackAdmission interface {
	ReserveProgramState(context.Context, int64) (func(), error)
}

// ProgramFeedbackExecution is the exact requested dynamic execution, distinct
// from the aggregate's most recent stopped child or a later loop iteration.
type ProgramFeedbackExecution struct {
	ID, State, StopCode, HostStopCode string
	OwnerStarted, OwnerInvoked        bool
	StatusCode                        *int
}

type ProgramFeedbackLease struct {
	Binding            ProgramExecutionBinding
	Execution          ProgramFeedbackExecution
	Projection         ProgramProjection
	RequiredStateBytes int64
	release            func()
	once               sync.Once
}

func (l *ProgramFeedbackLease) Close() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		l.Binding = ProgramExecutionBinding{}
		l.Execution = ProgramFeedbackExecution{}
		l.Projection = ProgramProjection{}
		if l.release != nil {
			l.release()
		}
	})
}

// ReadProgramFeedback measures and hydrates the exact same read snapshot. A
// concurrent settlement cannot enlarge the selected rows after admission. No
// retained body, definition JSON or reviewed-argument body is loaded here.
func (r *SQLRecorder) ReadProgramFeedback(ctx context.Context, session, program, execution string, maximum int, admission ProgramFeedbackAdmission) (*ProgramFeedbackLease, error) {
	return r.readProgramFeedback(ctx, session, program, execution, maximum, admission, false)
}

// ReadProgramOutcomeFeedback observes aggregate effects, including live jobs.
func (r *SQLRecorder) ReadProgramOutcomeFeedback(ctx context.Context, session, program string, maximum int, admission ProgramFeedbackAdmission) (*ProgramFeedbackLease, error) {
	return r.readProgramFeedback(ctx, session, program, "", maximum, admission, true)
}

func (r *SQLRecorder) readProgramFeedback(ctx context.Context, session, program, execution string, maximum int, admission ProgramFeedbackAdmission, aggregate bool) (*ProgramFeedbackLease, error) {
	if r == nil || r.database == nil || admission == nil || ctx == nil || maximum < 1 || maximum > 16 {
		return nil, fmt.Errorf("feedback requires bounded snapshot and state admission")
	}
	baseRelease, err := admission.ReserveProgramState(ctx, 64<<10)
	if err != nil {
		return nil, err
	}
	if baseRelease == nil {
		return nil, fmt.Errorf("feedback base admission returned no release")
	}
	baseOwned := true
	defer func() {
		if baseOwned {
			baseRelease()
		}
	}()
	var tx *sql.Tx
	if reader, ok := r.database.(db.ReadHandle); ok {
		tx, err = reader.BeginReadTx(ctx)
	} else {
		tx, err = r.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	required, err := feedbackStateBytes(ctx, tx, session, program, execution, maximum)
	if err != nil {
		return nil, err
	}
	release, err := admission.ReserveProgramState(ctx, required-(64<<10))
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("feedback admission returned no release")
	}
	out := &ProgramFeedbackLease{release: func() { release(); baseRelease() }, RequiredStateBytes: required}
	baseOwned = false
	accepted := false
	defer func() {
		if !accepted {
			out.Close()
		}
	}()
	if execution != "" {
		out.Binding, err = readProgramExecutionBinding(ctx, tx, session, execution)
		if err != nil {
			return nil, err
		}
		if out.Binding.Invocation.Identity.ProgramID != program {
			return nil, fmt.Errorf("feedback binding belongs to another program")
		}
		var status sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT id,state,stop_code,host_stop_code,owner_started,owner_invoked,status_code FROM invocation_program_executions WHERE id=? AND program_id=?`, execution, program).Scan(&out.Execution.ID, &out.Execution.State, &out.Execution.StopCode, &out.Execution.HostStopCode, &out.Execution.OwnerStarted, &out.Execution.OwnerInvoked, &status)
		if err != nil {
			return nil, err
		}
		out.Execution.StatusCode = optionalStatus(status)
	}
	out.Projection, err = projectProgram(ctx, tx, session, program, maximum, false)
	if err != nil {
		return nil, err
	}
	if !aggregate && execution == "" && (out.Projection.Program.State != api.CommandProgramStateRejected || out.Projection.Program.ProgressState != api.CommandProgramProgressStateRejected || out.Projection.Program.StopCode == "") {
		return nil, fmt.Errorf("program feedback without execution requires rejected progress envelope")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	accepted = true
	return out, nil
}

// SQL length on BLOB measures bytes without returning field contents to Go.
// The factor32 covers driver copies, decoded JSON string slots and both selected
// row and final projection containers; fixed slack covers scalar structs/rows.
func feedbackStateBytes(ctx context.Context, tx *sql.Tx, session, program, execution string, maximum int) (int64, error) {
	var total int64
	add := func(query string, args ...any) error {
		var n int64
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
			return err
		}
		if n < 0 || n > 1<<30 || total > 1<<30-n {
			return fmt.Errorf("feedback metadata exceeds supported byte ceiling")
		}
		total += n
		return nil
	}
	if err := add(`SELECT `+sqlByteSum("p.id,p.parent_receipt_id,p.catalog_digest,p.source_unit_id,p.source_digest,p.source_ref,p.state,p.stop_code,p.detail_ref,p.progress_state,p.progress_ref,p.started_at,p.settled_at,r.tool_call_id,r.tool_name,r.session_id")+` FROM invocation_programs p JOIN invocation_receipts r ON r.id=p.parent_receipt_id WHERE p.id=? AND r.session_id=?`, program, session); err != nil {
		return 0, err
	}
	if err := add(`SELECT COALESCE(sum(`+sqlByteSum("execution_id,program_id,root_session_id,state,arguments_representation,arguments_digest,arguments_ref,detail_ref")+`),0) FROM invocation_program_progress WHERE program_id=?`, program); err != nil {
		return 0, err
	}
	if execution != "" {
		if err := add(`SELECT `+sqlByteSum("e.id,e.program_id,e.node_id,e.parent_execution_id,e.actor_id,e.scope_json,e.definition_digest,e.state,e.stop_code,e.host_stop_code,n.source_unit_id,s.source_id,s.revision,s.representation,s.sha256")+` FROM invocation_program_executions e JOIN invocation_programs p ON p.id=e.program_id JOIN invocation_receipts r ON r.id=p.parent_receipt_id JOIN invocation_program_nodes n ON n.program_id=e.program_id AND n.node_id=e.node_id JOIN invocation_program_sources s ON s.program_id=n.program_id AND s.source_unit_id=n.source_unit_id WHERE e.id=? AND e.program_id=? AND r.session_id=?`, execution, program, session); err != nil {
			return 0, err
		}
	}
	columns := "e.id,e.program_id,e.node_id,e.parent_execution_id,e.owner,e.lifecycle,e.definition_digest,e.arguments_representation,e.arguments_digest,e.reviewed_arguments_representation,e.reviewed_arguments_digest,e.reviewed_arguments_ref,e.native_command,e.effect_mode,e.effect_classes_json,e.arguments_ref,e.canonical,e.state,e.stop_code,e.host_stop_code,e.effect_certainty,e.evidence_kind,e.evidence_ref,e.owner_ref,e.recovery_ref,e.held_version_id,e.accepted_revision,e.published_revision,e.detail_ref,e.approval_ref,e.job_handle,e.conflict_path,e.conflict_expected_revision,e.conflict_observed_revision,e.statements_json,n.source_unit_id"
	for _, kind := range []string{"completed", "uncertain", "stopped", "nonzero"} {
		limit := maximum
		if kind == "stopped" {
			limit = 1
		}
		if err := validateExecutionProjectionKind(kind); err != nil {
			return 0, err
		}
		outputBytes := `COALESCE((SELECT sum(` + sqlByteSum("o.stream,o.reference,o.preview") + `) FROM invocation_program_outputs o WHERE o.program_id=e.program_id AND o.execution_id=e.id AND ` + latestExecutionOutput + `),0)`
		query := `SELECT COALESCE(sum(bytes),0) FROM (SELECT ` + sqlByteSum(columns) + `+` + outputBytes + ` AS bytes FROM invocation_program_executions e JOIN invocation_program_nodes n ON n.program_id=e.program_id AND n.node_id=e.node_id WHERE e.program_id=? AND ` + executionProjectionSelection + ` ORDER BY e.ordinal DESC LIMIT ?)`
		if err := add(query, program, kind, kind, kind, kind, limit); err != nil {
			return 0, err
		}
	}
	return 64<<10 + total*32 + int64(3*maximum+2)*4096, nil
}

func sqlByteSum(columns string) string {
	parts := strings.Split(columns, ",")
	for i, column := range parts {
		parts[i] = "COALESCE(length(CAST(" + column + " AS BLOB)),0)"
	}
	return strings.Join(parts, "+")
}
