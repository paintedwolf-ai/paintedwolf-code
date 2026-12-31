package invocation

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ErrVerificationChildNoStatus reports an execution that ended without a status.
var ErrVerificationChildNoStatus = errors.New("child has no process status")

// VerificationReceipts reads scoped execution evidence for checks.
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
