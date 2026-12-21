package invocation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Sentinel errors returned when a program has no single settled verification child.
var (
	ErrVerificationChildNotFound  = errors.New("declared checker did not execute")
	ErrVerificationChildAmbiguous = errors.New("checker ran more than once; attach the intended execution")
	ErrVerificationChildNoStatus  = errors.New("child has no process status")
)

// VerificationReceipts reads scoped execution evidence for the verify tool.
type VerificationReceipts struct {
	recorder *SQLRecorder
}

// VerificationReceipts reads from the same database as the program recorder.
func (r *SQLRecorder) VerificationReceipts() VerificationReceipts {
	return VerificationReceipts{recorder: r}
}

// VerificationChild is the terminal status of a single scoped invocation.
// Selector is its operation and arguments digest, independent of display text.
type VerificationChild struct {
	Selector  string
	Status    int
	StartedAt time.Time
	Inputs    []toolcontract.ExecutionRevision
}

func (v VerificationReceipts) ReadChild(ctx context.Context, session, intent, execution string) (VerificationChild, error) {
	var result VerificationChild
	var operation, digest, started string
	var status sql.NullInt64
	err := v.recorder.database.QueryRowContext(ctx, `SELECT e.operation_id,e.arguments_digest,e.status_code,e.started_at
 FROM invocation_program_executions e JOIN invocation_programs p ON p.id=e.program_id
 JOIN invocation_receipts r ON r.id=p.parent_receipt_id
 JOIN messages assistant ON assistant.id=r.assistant_message_id AND assistant.session_id=r.session_id
 JOIN messages opening ON opening.id=? AND opening.session_id=r.session_id
 WHERE e.id=? AND r.session_id=? AND assistant.ord >= opening.ord AND opening.role='user'
 AND e.owner_invoked=1 AND e.complete=1 AND e.settled_at IS NOT NULL
 AND e.parent_execution_id<>'' AND e.id<>p.root_execution_id AND e.host_stop_code=''`, intent, execution, session).Scan(&operation, &digest, &status, &started)
	if err != nil {
		return result, err
	}
	if !status.Valid {
		return result, ErrVerificationChildNoStatus
	}
	result.StartedAt, err = time.Parse(time.RFC3339Nano, started)
	if err != nil {
		return result, err
	}
	result.Selector = operation + "@" + digest
	result.Status = int(status.Int64)
	result.Inputs, err = v.recorder.RevisionPins(ctx, session, execution)
	return result, err
}

// SingleChild returns a leaf only when the result stream cannot
// contain output from a different invoked sibling or process.
func (v VerificationReceipts) SingleChild(ctx context.Context, session, program string) (string, error) {
	var n int
	var id string
	err := v.recorder.database.QueryRowContext(ctx, `SELECT count(*),COALESCE(min(e.id),'')
 FROM invocation_program_executions e JOIN invocation_programs p ON p.id=e.program_id
 JOIN invocation_receipts r ON r.id=p.parent_receipt_id
 WHERE e.program_id=? AND r.session_id=? AND e.owner_invoked=1 AND e.id<>p.root_execution_id`, program, session).Scan(&n, &id)
	if err != nil {
		return "", err
	}
	if n != 1 {
		return "", fmt.Errorf("cannot attribute a suite stream to one child")
	}
	return id, nil
}

// MatchingChild compares exact byte spans of actually invoked
// children against the checker declared before launch. Nested source units,
// repeated matches and rendered command labels are never attribution proof.
func (v VerificationReceipts) MatchingChild(ctx context.Context, session, program, source, checker string) (string, error) {
	rows, err := v.recorder.database.QueryContext(ctx, `SELECT e.id,n.start_byte,n.end_byte FROM invocation_program_executions e
 JOIN invocation_programs p ON p.id=e.program_id JOIN invocation_receipts r ON r.id=p.parent_receipt_id
 JOIN invocation_program_nodes n ON n.program_id=e.program_id AND n.node_id=e.node_id AND n.source_unit_id=p.source_unit_id
 JOIN invocation_program_sources s ON s.program_id=n.program_id AND s.source_unit_id=n.source_unit_id
 WHERE e.program_id=? AND r.session_id=? AND s.sha256=? AND e.owner_invoked=1 AND e.id<>p.root_execution_id`, program, session, textfile.StringSHA256(source))
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	match := ""
	for rows.Next() {
		var id string
		var start, end int
		if err := rows.Scan(&id, &start, &end); err != nil {
			return "", err
		}
		if start >= 0 && end >= start && end <= len(source) && textfile.StringSHA256(source[start:end]) == checker {
			if match != "" {
				return "", ErrVerificationChildAmbiguous
			}
			match = id
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if match == "" {
		return "", ErrVerificationChildNotFound
	}
	return match, nil
}
