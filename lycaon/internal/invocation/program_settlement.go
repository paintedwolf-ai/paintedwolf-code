package invocation

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func validDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	var target [32]byte
	_, err := hex.Decode(target[:], []byte(s))
	return err == nil
}

// WaitChild preserves one execution identity while approval or an owned job waits.
func (r *SQLRecorder) WaitChild(ctx context.Context, executionID, approvalReference string) error {
	if r == nil || r.database == nil {
		return fmt.Errorf("invocation recorder is not configured")
	}
	if approvalReference == "" {
		return fmt.Errorf("waiting child requires authoritative wait reference")
	}
	tx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var programID string
	if err := tx.QueryRowContext(ctx, `SELECT program_id FROM invocation_program_executions WHERE id=? AND state='prepared'`, executionID).Scan(&programID); err != nil {
		return err
	}
	if err := chargeProgramTrace(ctx, tx, programID, 1, int64(len(approvalReference)), traceChargeNonTerminal); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE invocation_program_executions SET state='waiting',approval_ref=? WHERE id=? AND state='prepared'`, approvalReference, executionID)
	if err != nil {
		return err
	}
	if err := oneProgramTransition(result); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	notifyActivity(ctx, programID, executionID)
	return nil
}

// SettleChild retains the owner outcome separately from a later authority stop.
func (r *SQLRecorder) SettleChild(ctx context.Context, executionID string, in toolcontract.ProgramChildSettlement) error {
	if err := in.Validate(); err != nil {
		return err
	}
	if r == nil || r.database == nil {
		return fmt.Errorf("invocation recorder is not configured")
	}
	tx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	programID, err := settleChildTx(ctx, tx, executionID, in)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	notifyActivity(ctx, programID, executionID)
	return nil
}

func settleChildTx(ctx context.Context, tx *sql.Tx, executionID string, in toolcontract.ProgramChildSettlement) (string, error) {
	var programID, owner, operation string
	var started bool
	if err := tx.QueryRowContext(ctx, `SELECT program_id,owner,operation_id,owner_started FROM invocation_program_executions WHERE id=?`, executionID).Scan(&programID, &owner, &operation, &started); err != nil {
		return "", err
	}
	result := in.Result
	if result.Evidence.Owner != "" && result.Evidence.Owner != owner {
		return "", fmt.Errorf("child settlement cannot replace subsystem owner")
	}
	if in.OwnerInvoked && !started {
		return "", fmt.Errorf("invoked child lacks durable start marker")
	}
	if !in.OwnerInvoked && result.EffectCertainty == toolcontract.EffectCompleted {
		return "", fmt.Errorf("uninvoked child cannot claim completed owner effects")
	}
	if started && !in.OwnerInvoked {
		return "", fmt.Errorf("started child requires explicit owner outcome or recovery reconciliation")
	}
	evidence := result.Evidence
	var conflict toolcontract.RevisionConflict
	if in.Conflict != nil {
		conflict = *in.Conflict
	}
	statements, err := toolcontract.EncodeDatabaseReads(result.DatabaseReads)
	if err != nil {
		return "", err
	}
	settleBytes := int64(len(result.Terminal) + len(result.StopCode.String()) + len(in.HostStopCode) + len(result.EffectCertainty) + len(evidence.Kind) + len(evidence.EvidenceRef) + len(evidence.OwnerRef) + len(evidence.RecoveryRef) + len(evidence.HeldVersionID) + len(in.AcceptedRevision) + len(in.PublishedRevision) + len(in.DetailReference) + len(in.JobHandle) + len(conflict.Path) + len(conflict.ExpectedRevision) + len(conflict.ObservedRevision) + len(statements) + 32)
	settleBytes += int64(len(in.ConsumerClosedExecutions))
	if err := chargeProgramTrace(ctx, tx, programID, 1, settleBytes, traceChargeChildSettlement); err != nil {
		return "", err
	}
	if err := recordConsumerClosures(ctx, tx, programID, executionID, operation, in); err != nil {
		return "", err
	}
	transition, err := tx.ExecContext(ctx, settleChildSQL, string(result.Terminal), in.OwnerInvoked, result.Status, result.StopCode.String(), in.HostStopCode, in.OutputPublishable, result.Complete, result.PublicationEligible, int(result.PublicationBasis), in.FailureHandled, string(result.EffectCertainty), evidence.Kind, evidence.EvidenceRef, evidence.OwnerRef, evidence.RecoveryRef, evidence.HeldVersionID, in.AcceptedRevision, in.PublishedRevision, in.DetailReference, in.JobHandle, conflict.Path, conflict.ExpectedRevision, conflict.ObservedRevision, statements, time.Now().UTC().Format(time.RFC3339Nano), executionID)
	if err != nil {
		return "", err
	}
	if err := oneProgramTransition(transition); err != nil {
		return "", err
	}
	return programID, nil
}

// recordConsumerClosures annotates the pipeline's settled child receipts in the same transaction.
func recordConsumerClosures(ctx context.Context, tx *sql.Tx, program, execution, operation string, in toolcontract.ProgramChildSettlement) error {
	ids := in.ConsumerClosedExecutions
	if len(ids) == 0 {
		return nil
	}
	if operation != toolcontract.ProgramConstructOperation(toolcontract.ConstructPipeline) || !in.Result.Complete || in.Result.Terminal != toolcontract.ProducerCompleted || !in.Result.StopCode.IsZero() || in.HostStopCode != "" {
		return fmt.Errorf("consumer closure requires a complete pipeline settlement")
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, closeConsumersSQL, program, execution, string(encoded))
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != int64(len(ids)) {
		return fmt.Errorf("consumer closure requires unique settled pipeline children")
	}
	return nil
}

func (r *SQLRecorder) SettleProgram(ctx context.Context, programID string, in toolcontract.ProgramSettlement) error {
	if r == nil || r.database == nil {
		return fmt.Errorf("invocation recorder is not configured")
	}
	if err := in.Validate(); err != nil {
		return err
	}
	tx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Outstanding children require owner reconciliation before program settlement.
	var count int
	if err := tx.QueryRowContext(ctx, unsettledChildrenSQL, programID).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return fmt.Errorf("program has %d unsettled children", count)
	}
	if err := chargeProgramTrace(ctx, tx, programID, 1, int64(len(in.State)+len(in.StopCode)+len(in.DetailReference)+32), traceChargeProgramSettlement); err != nil {
		return err
	}
	transition, err := tx.ExecContext(ctx, settleProgramSQL, in.State, in.Status, in.StopCode, in.DetailReference, time.Now().UTC().Format(time.RFC3339Nano), programID)
	if err != nil {
		return err
	}
	if err := oneProgramTransition(transition); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	notifySettled(ctx, programID)
	return nil
}

func oneProgramTransition(result sql.Result) error {
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("program receipt transition refused")
	}
	return nil
}

//go:embed settle_program.sql
var settleProgramSQL string

//go:embed unsettled_children.sql
var unsettledChildrenSQL string

//go:embed close_consumers.sql
var closeConsumersSQL string

//go:embed settle_child.sql
var settleChildSQL string
