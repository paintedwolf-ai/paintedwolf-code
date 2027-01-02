package invocation

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// readExecutions reads executions in ordinal order after the given ordinal,
// skipping the first skip matches.
func readExecutions(ctx context.Context, tx *sql.Tx, program string, after int64, skip, limit int, selection executionSelection) ([]api.CommandExecutionReceipt, int64, error) {
	const query = `SELECT e.id,e.program_id,e.node_id,e.parent_execution_id,d.owner,d.lifecycle,e.definition_digest,e.arguments_representation,e.arguments_digest,e.reviewed_arguments_representation,e.reviewed_arguments_digest,e.reviewed_arguments_ref,e.native_command,e.effect_mode,e.effect_classes_json,e.arguments_ref,e.canonical,e.state,e.owner_started,e.owner_invoked,e.status_code,e.stop_code,e.host_stop_code,e.complete,e.publication_eligible,e.output_publishable,e.effect_certainty,e.evidence_kind,e.evidence_ref,e.owner_ref,e.recovery_ref,e.held_version_id,e.accepted_revision,e.published_revision,e.detail_ref,e.approval_ref,e.job_handle,e.conflict_path,e.conflict_expected_revision,e.conflict_observed_revision,e.statements_json,e.ordinal FROM invocation_program_executions e JOIN invocation_program_definitions d ON d.program_id=e.program_id AND d.definition_digest=e.definition_digest WHERE e.program_id=? AND e.ordinal>? ` + activityExecutionFilter + ` ORDER BY e.ordinal LIMIT ? OFFSET ?`
	rows, err := tx.QueryContext(ctx, query, program, after, selection.ids, selection.ids, backgroundOperation, backgroundOperation, limit, skip)
	if err != nil {
		return nil, after, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]api.CommandExecutionReceipt, 0, limit)
	for rows.Next() {
		var value api.CommandExecutionReceipt
		var status sql.NullInt64
		var classes, statements string
		var conflict api.CommandRevisionConflict
		err = rows.Scan(&value.ID, &value.ProgramID, &value.NodeID, &value.ParentExecutionID, &value.Owner, &value.Lifecycle, &value.DefinitionDigest, &value.ArgumentsRepresentation, &value.ArgumentsDigest, &value.ReviewedArgumentsRepresentation, &value.ReviewedArgumentsDigest, &value.ReviewedArgumentsRef, &value.NativeCommand, &value.EffectMode, &classes, &value.ArgumentsRef, &value.Command, &value.State, &value.OwnerStarted, &value.OwnerInvoked, &status, &value.StopCode, &value.HostStopCode, &value.Complete, &value.PublicationEligible, &value.OutputPublishable, &value.EffectCertainty, &value.EvidenceKind, &value.EvidenceRef, &value.OwnerRef, &value.RecoveryRef, &value.HeldVersionID, &value.AcceptedRevision, &value.PublishedRevision, &value.DetailRef, &value.ApprovalRef, &value.JobHandle, &conflict.Path, &conflict.ExpectedRevision, &conflict.ObservedRevision, &statements, &after)
		if err != nil {
			return nil, after, err
		}
		if err := json.Unmarshal([]byte(classes), &value.EffectClasses); err != nil {
			return nil, after, err
		}
		if value.DatabaseReads, err = toolcontract.DecodeDatabaseReads(statements); err != nil {
			return nil, after, err
		}
		value.StatusCode = optionalStatus(status)
		if conflict.Path != "" {
			value.RevisionConflict = &conflict
		}
		out = append(out, value)
	}
	if err := rows.Err(); err != nil {
		return nil, after, err
	}
	if err := rows.Close(); err != nil {
		return nil, after, err
	}
	return out, after, nil
}

// readExecutionOutputs attaches each child's latest retained stdout and stderr
// handle with its stored screened preview. The body stays behind its handle.
func readExecutionOutputs(ctx context.Context, tx *sql.Tx, program string, executions []api.CommandExecutionReceipt) error {
	return readExecutionOutputsWithVisibility(ctx, tx, program, executions, false)
}

func readExecutionOutputsWithVisibility(ctx context.Context, tx *sql.Tx, program string, executions []api.CommandExecutionReceipt, includePending bool) error {
	if len(executions) == 0 {
		return nil
	}
	index := make(map[string]int, len(executions))
	ids := make([]string, len(executions))
	for i := range executions {
		index[executions[i].ID] = i
		ids[i] = executions[i].ID
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	visibility := publishedProgramOutput
	if includePending {
		visibility = ""
	}
	rows, err := tx.QueryContext(ctx, executionOutputsSQL+latestExecutionOutput+visibility+` ORDER BY o.execution_id,o.stream`, program, string(encoded))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var execution string
		var output api.CommandExecutionOutput
		var lines sql.NullInt64
		if err := rows.Scan(&execution, &output.Stream, &output.Ref, &output.SizeBytes, &output.Complete, &output.Redacted, &output.Preview, &output.PreviewTruncated, &output.TailPreview, &lines); err != nil {
			return err
		}
		if lines.Valid {
			output.LineCount = &lines.Int64
		}
		at := index[execution]
		executions[at].Outputs = append(executions[at].Outputs, output)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return readExecutionTransportsWithVisibility(ctx, tx, program, executions, includePending)
}

//go:embed latest_execution_output.sql
var latestExecutionOutput string

//go:embed execution_outputs.sql
var executionOutputsSQL string
