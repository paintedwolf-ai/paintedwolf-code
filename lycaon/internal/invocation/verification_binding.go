package invocation

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/progress"
)

// VerificationBindingStore persists admitted program objective bindings and
// idempotent verification settlements in the same SQLite store as SQLRecorder.
type VerificationBindingStore struct {
	database db.Handle
}

// NewVerificationBindingStore creates a VerificationBindingStore backed by database.
func NewVerificationBindingStore(database db.Handle) *VerificationBindingStore {
	if database == nil {
		return nil
	}
	return &VerificationBindingStore{database: database}
}

// VerificationBindings returns the verification-objective and settlement store
// backed by the same database as the program recorder.
func (r *SQLRecorder) VerificationBindings() *VerificationBindingStore {
	if r == nil || r.database == nil {
		return nil
	}
	return &VerificationBindingStore{database: r.database}
}

// ProgramObjectiveBinding persists the host-validated binding between an
// admitted command/verify program and a declared progress verification objective.
type ProgramObjectiveBinding struct {
	ProgramID      string
	SessionID      string
	RootSessionID  string
	ToolCallID     string
	ToolName       string
	RunDisposition string // "exact" or "related"
	DisplayName    string
	Objective      progress.VerificationObjective
	DeclaredAt     time.Time
	AdmittedAt     time.Time
}

// VerificationSettlement is one idempotently published terminal or blocked
// verification attempt, keyed by (ProgramID, TerminalOccurrenceID).
type VerificationSettlement struct {
	ProgramID            string
	TerminalOccurrenceID string
	SessionID            string
	RootSessionID        string
	TurnID               string
	ObjectiveID          string
	ToolCallID           string
	ChildReceiptID       string
	RunDisposition       string // exact | related | configured_project_check | observation
	ExecutionState       string // unstarted | running | executed | unknown
	ObservedVerdict      string // "" | passed | failed | unverifiable | skipped
	ObjectiveDecision    string // "" | verified | failed | unverified | skipped
	ExitCode             *int
	AssertionSatisfied   *bool
	SourceRevision       string
	SourceRootDigest     string
	Subject              string
	DetailRef            string
	RefusalCode          string
	DisplayName          string
	SettledAt            time.Time
}

// UnsettledTerminalObjective is a bound program that reached a terminal state
// in invocation_programs without a matching verification_settlements row
// (for example, after an interrupted write).
type UnsettledTerminalObjective struct {
	Binding         ProgramObjectiveBinding
	ProgramState    string
	StatusCode      *int
	StopCode        string
	DetailRef       string
	SettledAt       time.Time
	ExecutedChildNo int
	ChildReceiptID  string
}

// RecordProgramObjective persists an admitted program's objective binding.
func (s *VerificationBindingStore) RecordProgramObjective(ctx context.Context, b ProgramObjectiveBinding) error {
	if s == nil || s.database == nil {
		return nil
	}
	admittedAt := b.AdmittedAt
	if admittedAt.IsZero() {
		admittedAt = time.Now().UTC()
	}
	rootID := strings.TrimSpace(b.RootSessionID)
	if rootID == "" {
		rootID = b.SessionID
	}
	_, err := s.database.ExecContext(ctx, `
		INSERT INTO invocation_program_objectives (
			program_id, session_id, root_session_id, turn_id, objective_id,
			tool_call_id, tool_name, run_disposition,
			artifact_kind, artifact_identity, artifact_version,
			predicate_kind, predicate_checker, predicate_selector, predicate_expected,
			display_name, declared_at, admitted_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(program_id) DO NOTHING`,
		b.ProgramID, b.SessionID, rootID, b.Objective.TurnID, b.Objective.ItemID,
		b.ToolCallID, b.ToolName, b.RunDisposition,
		b.Objective.Artifact.Kind, b.Objective.Artifact.Identity, b.Objective.Artifact.Version,
		b.Objective.Predicate.Kind, b.Objective.Predicate.Checker, b.Objective.Predicate.Selector, b.Objective.Predicate.Expected,
		b.DisplayName, b.DeclaredAt.UTC().Format(time.RFC3339Nano), admittedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

// ReadProgramObjective recovers the persisted objective binding for a program.
func (s *VerificationBindingStore) ReadProgramObjective(ctx context.Context, sessionID, programID string) (ProgramObjectiveBinding, bool, error) {
	if s == nil || s.database == nil || strings.TrimSpace(programID) == "" {
		return ProgramObjectiveBinding{}, false, nil
	}
	var b ProgramObjectiveBinding
	var declaredAt, admittedAt string
	err := s.database.QueryRowContext(ctx, `
		SELECT program_id, session_id, root_session_id, turn_id, objective_id,
		       tool_call_id, tool_name, run_disposition,
		       artifact_kind, artifact_identity, artifact_version,
		       predicate_kind, predicate_checker, predicate_selector, predicate_expected,
		       display_name, declared_at, admitted_at
		FROM invocation_program_objectives
		WHERE program_id = ? AND (? = '' OR session_id = ? OR root_session_id = ?)`,
		programID, sessionID, sessionID, sessionID,
	).Scan(
		&b.ProgramID, &b.SessionID, &b.RootSessionID, &b.Objective.TurnID, &b.Objective.ItemID,
		&b.ToolCallID, &b.ToolName, &b.RunDisposition,
		&b.Objective.Artifact.Kind, &b.Objective.Artifact.Identity, &b.Objective.Artifact.Version,
		&b.Objective.Predicate.Kind, &b.Objective.Predicate.Checker, &b.Objective.Predicate.Selector, &b.Objective.Predicate.Expected,
		&b.DisplayName, &declaredAt, &admittedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ProgramObjectiveBinding{}, false, nil
	}
	if err != nil {
		return ProgramObjectiveBinding{}, false, err
	}
	b.Objective.SessionID = b.RootSessionID
	if parsed, parseErr := time.Parse(time.RFC3339Nano, declaredAt); parseErr == nil {
		b.DeclaredAt = parsed
	}
	if parsed, parseErr := time.Parse(time.RFC3339Nano, admittedAt); parseErr == nil {
		b.AdmittedAt = parsed
	}
	return b, true, nil
}

// ListPendingProgramObjectives returns bound programs that are still running
// or waiting and have not yet produced a terminal verification settlement.
func (s *VerificationBindingStore) ListPendingProgramObjectives(ctx context.Context, rootSessionID string) ([]ProgramObjectiveBinding, error) {
	if s == nil || s.database == nil || strings.TrimSpace(rootSessionID) == "" {
		return nil, nil
	}
	rows, err := s.database.QueryContext(ctx, `
		SELECT o.program_id, o.session_id, o.root_session_id, o.turn_id, o.objective_id,
		       o.tool_call_id, o.tool_name, o.run_disposition,
		       o.artifact_kind, o.artifact_identity, o.artifact_version,
		       o.predicate_kind, o.predicate_checker, o.predicate_selector, o.predicate_expected,
		       o.display_name, o.declared_at, o.admitted_at
		FROM invocation_program_objectives o
		JOIN invocation_programs p ON p.id = o.program_id
		WHERE (o.root_session_id = ? OR o.session_id = ?)
		  AND p.state IN ('running', 'waiting')
		  AND NOT EXISTS (SELECT 1 FROM verification_settlements s WHERE s.program_id = o.program_id)
		ORDER BY o.admitted_at ASC, o.program_id ASC`,
		rootSessionID, rootSessionID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ProgramObjectiveBinding
	for rows.Next() {
		var b ProgramObjectiveBinding
		var declaredAt, admittedAt string
		if err := rows.Scan(
			&b.ProgramID, &b.SessionID, &b.RootSessionID, &b.Objective.TurnID, &b.Objective.ItemID,
			&b.ToolCallID, &b.ToolName, &b.RunDisposition,
			&b.Objective.Artifact.Kind, &b.Objective.Artifact.Identity, &b.Objective.Artifact.Version,
			&b.Objective.Predicate.Kind, &b.Objective.Predicate.Checker, &b.Objective.Predicate.Selector, &b.Objective.Predicate.Expected,
			&b.DisplayName, &declaredAt, &admittedAt,
		); err != nil {
			return nil, err
		}
		b.Objective.SessionID = b.RootSessionID
		if parsed, parseErr := time.Parse(time.RFC3339Nano, declaredAt); parseErr == nil {
			b.DeclaredAt = parsed
		}
		if parsed, parseErr := time.Parse(time.RFC3339Nano, admittedAt); parseErr == nil {
			b.AdmittedAt = parsed
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// RecordVerificationSettlement inserts a settlement keyed by
// (program_id, terminal_occurrence_id). Provisional "reconciled:" rows never
// overwrite existing rows; authoritative settlements atomically replace any
// provisional reconciled row for the same program.
func (s *VerificationBindingStore) RecordVerificationSettlement(ctx context.Context, rec VerificationSettlement) (bool, error) {
	if s == nil || s.database == nil {
		return true, nil
	}
	settledAt := rec.SettledAt
	if settledAt.IsZero() {
		settledAt = time.Now().UTC()
	}
	rootID := strings.TrimSpace(rec.RootSessionID)
	if rootID == "" {
		rootID = rec.SessionID
	}
	var exitCode sql.NullInt64
	if rec.ExitCode != nil {
		exitCode = sql.NullInt64{Int64: int64(*rec.ExitCode), Valid: true}
	}
	var assertionSatisfied sql.NullInt64
	if rec.AssertionSatisfied != nil {
		v := int64(0)
		if *rec.AssertionSatisfied {
			v = 1
		}
		assertionSatisfied = sql.NullInt64{Int64: v, Valid: true}
	}
	return s.recordVerificationSettlementTx(ctx, rec, rootID, exitCode, assertionSatisfied, settledAt)
}

func (s *VerificationBindingStore) recordVerificationSettlementTx(
	ctx context.Context,
	rec VerificationSettlement,
	rootID string,
	exitCode, assertionSatisfied sql.NullInt64,
	settledAt time.Time,
) (bool, error) {
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if strings.HasPrefix(rec.TerminalOccurrenceID, "reconciled:") {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO verification_settlements (
				program_id, terminal_occurrence_id, session_id, root_session_id,
				turn_id, objective_id, tool_call_id, child_receipt_id,
				run_disposition, execution_state, observed_verdict, objective_decision,
				exit_code, assertion_satisfied,
				source_revision, source_root_digest, subject, detail_ref, refusal_code, display_name,
				settled_at
			) SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
			WHERE NOT EXISTS (SELECT 1 FROM verification_settlements WHERE program_id = ?)`,
			rec.ProgramID, rec.TerminalOccurrenceID, rec.SessionID, rootID,
			rec.TurnID, rec.ObjectiveID, rec.ToolCallID, rec.ChildReceiptID,
			rec.RunDisposition, rec.ExecutionState, rec.ObservedVerdict, rec.ObjectiveDecision,
			exitCode, assertionSatisfied,
			rec.SourceRevision, rec.SourceRootDigest, rec.Subject, rec.DetailRef, rec.RefusalCode, rec.DisplayName,
			settledAt.UTC().Format(time.RFC3339Nano),
			rec.ProgramID,
		)
		if err != nil {
			return false, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return affected > 0, nil
	}
	if strings.TrimSpace(rec.ProgramID) != "" {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM verification_settlements
			WHERE program_id = ? AND terminal_occurrence_id LIKE 'reconciled:%'`,
			rec.ProgramID,
		); err != nil {
			return false, err
		}
	}
	res, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO verification_settlements (
			program_id, terminal_occurrence_id, session_id, root_session_id,
			turn_id, objective_id, tool_call_id, child_receipt_id,
			run_disposition, execution_state, observed_verdict, objective_decision,
			exit_code, assertion_satisfied,
			source_revision, source_root_digest, subject, detail_ref, refusal_code, display_name,
			settled_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ProgramID, rec.TerminalOccurrenceID, rec.SessionID, rootID,
		rec.TurnID, rec.ObjectiveID, rec.ToolCallID, rec.ChildReceiptID,
		rec.RunDisposition, rec.ExecutionState, rec.ObservedVerdict, rec.ObjectiveDecision,
		exitCode, assertionSatisfied,
		rec.SourceRevision, rec.SourceRootDigest, rec.Subject, rec.DetailRef, rec.RefusalCode, rec.DisplayName,
		settledAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return affected > 0, nil
}

// ListVerificationSettlements reads all verification settlements for a root session
// ordered from oldest to newest.
func (s *VerificationBindingStore) ListVerificationSettlements(ctx context.Context, rootSessionID string) ([]VerificationSettlement, error) {
	if s == nil || s.database == nil || strings.TrimSpace(rootSessionID) == "" {
		return nil, nil
	}
	rows, err := s.database.QueryContext(ctx, `
		SELECT program_id, terminal_occurrence_id, session_id, root_session_id,
		       turn_id, objective_id, tool_call_id, child_receipt_id,
		       run_disposition, execution_state, observed_verdict, objective_decision,
		       exit_code, assertion_satisfied,
		       source_revision, source_root_digest, subject, detail_ref, refusal_code, display_name,
		       settled_at
		FROM verification_settlements
		WHERE root_session_id = ? OR session_id = ?
		ORDER BY settled_at ASC, program_id ASC, terminal_occurrence_id ASC`,
		rootSessionID, rootSessionID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []VerificationSettlement
	for rows.Next() {
		var rec VerificationSettlement
		var exitCode, assertionSatisfied sql.NullInt64
		var settledAt string
		if err := rows.Scan(
			&rec.ProgramID, &rec.TerminalOccurrenceID, &rec.SessionID, &rec.RootSessionID,
			&rec.TurnID, &rec.ObjectiveID, &rec.ToolCallID, &rec.ChildReceiptID,
			&rec.RunDisposition, &rec.ExecutionState, &rec.ObservedVerdict, &rec.ObjectiveDecision,
			&exitCode, &assertionSatisfied,
			&rec.SourceRevision, &rec.SourceRootDigest, &rec.Subject, &rec.DetailRef, &rec.RefusalCode, &rec.DisplayName,
			&settledAt,
		); err != nil {
			return nil, err
		}
		if exitCode.Valid {
			v := int(exitCode.Int64)
			rec.ExitCode = &v
		}
		if assertionSatisfied.Valid {
			v := assertionSatisfied.Int64 != 0
			rec.AssertionSatisfied = &v
		}
		if parsed, parseErr := time.Parse(time.RFC3339Nano, settledAt); parseErr == nil {
			rec.SettledAt = parsed
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// executedChildWhere is the single durable rule for whether a program executed
// a non-root child operation. Prepared/uninvoked rows (owner_invoked = 0) and
// the program root row itself are excluded across both live settlement and
// reopen reconciliation.
const executedChildWhere = `e.owner_invoked = 1 AND e.id <> p.root_execution_id`

// ListUnsettledTerminalObjectives finds terminal bound programs that lack a
// verification_settlements row so reopen/projection can durably reconcile them
// without re-executing anything.
func (s *VerificationBindingStore) ListUnsettledTerminalObjectives(ctx context.Context, rootSessionID string) ([]UnsettledTerminalObjective, error) {
	if s == nil || s.database == nil || strings.TrimSpace(rootSessionID) == "" {
		return nil, nil
	}
	rows, err := s.database.QueryContext(ctx, `
		SELECT o.program_id, o.session_id, o.root_session_id, o.turn_id, o.objective_id,
		       o.tool_call_id, o.tool_name, o.run_disposition,
		       o.artifact_kind, o.artifact_identity, o.artifact_version,
		       o.predicate_kind, o.predicate_checker, o.predicate_selector, o.predicate_expected,
		       o.display_name, o.declared_at, o.admitted_at,
		       p.state, p.status_code, p.stop_code, p.detail_ref, COALESCE(p.settled_at, ''),
		       (SELECT COUNT(*) FROM invocation_program_executions e
		         WHERE e.program_id = o.program_id AND `+executedChildWhere+`),
		       COALESCE((SELECT e.id FROM invocation_program_executions e
		         WHERE e.program_id = o.program_id AND `+executedChildWhere+`
		         ORDER BY e.ordinal DESC LIMIT 1), '')
		FROM invocation_program_objectives o
		JOIN invocation_programs p ON p.id = o.program_id
		WHERE (o.root_session_id = ? OR o.session_id = ?)
		  AND p.state NOT IN ('running', 'waiting')
		  AND NOT EXISTS (SELECT 1 FROM verification_settlements s WHERE s.program_id = o.program_id)
		ORDER BY COALESCE(p.settled_at, o.admitted_at) ASC, o.program_id ASC`,
		rootSessionID, rootSessionID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []UnsettledTerminalObjective
	for rows.Next() {
		var u UnsettledTerminalObjective
		var declaredAt, admittedAt, settledAt string
		var statusCode sql.NullInt64
		if err := rows.Scan(
			&u.Binding.ProgramID, &u.Binding.SessionID, &u.Binding.RootSessionID, &u.Binding.Objective.TurnID, &u.Binding.Objective.ItemID,
			&u.Binding.ToolCallID, &u.Binding.ToolName, &u.Binding.RunDisposition,
			&u.Binding.Objective.Artifact.Kind, &u.Binding.Objective.Artifact.Identity, &u.Binding.Objective.Artifact.Version,
			&u.Binding.Objective.Predicate.Kind, &u.Binding.Objective.Predicate.Checker, &u.Binding.Objective.Predicate.Selector, &u.Binding.Objective.Predicate.Expected,
			&u.Binding.DisplayName, &declaredAt, &admittedAt,
			&u.ProgramState, &statusCode, &u.StopCode, &u.DetailRef, &settledAt, &u.ExecutedChildNo, &u.ChildReceiptID,
		); err != nil {
			return nil, err
		}
		u.Binding.Objective.SessionID = u.Binding.RootSessionID
		if statusCode.Valid {
			v := int(statusCode.Int64)
			u.StatusCode = &v
		}
		if parsed, parseErr := time.Parse(time.RFC3339Nano, declaredAt); parseErr == nil {
			u.Binding.DeclaredAt = parsed
		}
		if parsed, parseErr := time.Parse(time.RFC3339Nano, admittedAt); parseErr == nil {
			u.Binding.AdmittedAt = parsed
		}
		if parsed, parseErr := time.Parse(time.RFC3339Nano, settledAt); parseErr == nil {
			u.SettledAt = parsed
		} else {
			u.SettledAt = u.Binding.AdmittedAt
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// HasProgramExecutions reports whether programID recorded any owner-invoked
// non-root child execution using the same durable rule as reconciliation.
func (s *VerificationBindingStore) HasProgramExecutions(ctx context.Context, programID string) (bool, error) {
	if s == nil || s.database == nil || programID == "" {
		return false, nil
	}
	var exists int
	err := s.database.QueryRowContext(ctx,
		`SELECT EXISTS(
			SELECT 1
			FROM invocation_program_executions e
			JOIN invocation_programs p ON p.id = e.program_id
			WHERE e.program_id = ? AND `+executedChildWhere+`
		)`,
		programID,
	).Scan(&exists)
	return exists != 0, err
}
