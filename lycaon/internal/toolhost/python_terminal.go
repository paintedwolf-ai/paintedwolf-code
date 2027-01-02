package toolhost

import (
	"errors"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// refusedPythonFileChange returns the refusal of a file change that ended the
// program's settlement before anything was saved.
func refusedPythonFileChange(resp *portablepython.ToolResponse, tool string) *toolrejection.ToolReject {
	if resp.Settlement == nil || (programChanges{databases: resp.Databases, files: resp.Settlement}).saved() > 0 {
		return nil
	}
	var refused *toolrejection.ChangeRefused
	if !errors.As(resp.Settlement.PartialFailure, &refused) {
		return nil
	}
	reject := toolrejection.AsToolReject(refused.Err)
	if reject == nil {
		return nil
	}
	out := reject.Clone()
	out.Data["tool"], out.Data["program_effects_final"] = tool, true
	return out
}

// pythonTerminalRejectionForTurn answers for a program that did not end well,
// with what it changed all the same. A refused database statement or commit
// stands in the tool result even when the program caught its exception.
func pythonTerminalRejectionForTurn(resp *portablepython.ToolResponse, tc tools.ToolContext, boundary *sandbox.Boundary) *toolrejection.ToolReject {
	if resp == nil {
		return nil
	}
	var reject *toolrejection.ToolReject
	if resp.CopyRefused != nil {
		reject = pythonRecordsStop(tc, boundary, shell.RecordsCopyRefused, resp.CopyRefused)
		reject.Data["program_effects_final"] = true
	} else if reject = pythonRunRejection(resp, tc); reject == nil {
		if len(resp.DatabaseEffects.Refusals) == 0 {
			return nil
		}
		last := resp.DatabaseEffects.Refusals[len(resp.DatabaseEffects.Refusals)-1]
		if last.Reject == nil {
			return nil
		}
		reject = last.Reject.Clone()
		reject.Data["program_effects_final"] = true
	}
	if reject.Code == policycode.PythonDatabaseProtected {
		reject.DatabaseRecovery = projectpaths.DatabaseRecovery(tc, boundary, nil, "")
	}
	completed, uncertain := pythonEffects(resp)
	reject.Data["tool"] = toolcontract.ToolPython
	reject.Data["command_execution"] = string(toolcontract.CommandExecutionObserved)
	reject.Data["program_executed_children"] = int64(1)
	reject.Data["program_completed_effects"] = int64(completed)
	reject.Data["program_uncertain_effects"] = int64(uncertain)
	return reject
}

// pythonEffects counts what a program changed outside itself: files, databases,
// requests that were answered, and its shared temporary folder.
func pythonEffects(resp *portablepython.ToolResponse) (completed, uncertain int) {
	changes := programChanges{databases: resp.Databases, files: resp.Settlement}
	completed, uncertain = int(changes.saved()+changes.held())+resp.DatabaseEffects.Confirmed, int(changes.unresolved())
	for _, ref := range resp.DatabaseEffects.Refusals {
		if ref.Uncertain {
			uncertain++
		}
	}
	// A settlement that discarded its changes ended before it made any.
	if settlement := resp.Settlement; settlement != nil && settlement.PartialFailure != nil && len(settlement.Conflicts) == 0 && len(settlement.Discarded) == 0 && uncertain == 0 {
		uncertain++
	}
	if resp.AdmissionEvidence != nil {
		for _, request := range resp.AdmissionEvidence.HTTPRecords() {
			if request.EffectCertainty == toolcontract.EffectCompleted {
				completed++
			} else if request.Uncertain() {
				uncertain++
			}
		}
	}
	if resp.SharedTempChanged {
		completed++
	}
	return completed, uncertain
}

// The receipt is already finalized. Use the host's typed stop and settled facts
// without interpreting the guest's output or exit status.
func pythonRunRejection(resp *portablepython.ToolResponse, tc tools.ToolContext) *toolrejection.ToolReject {
	if resp.Stop == nil {
		if refusal := refusedPythonFileChange(resp, toolcontract.ToolPython); refusal != nil {
			return refusal
		}
		return PythonChangesStop(resp.Databases, resp.Settlement)
	}
	stop := resp.Stop
	data := map[string]any{
		"tool": "python", "python_guest": true, "runtime_kind": string(resp.Backend), "execution_id": resp.ExecutionID,
		"stopped_operation_id": stop.OperationID, "rejection_reason": stop.Reason, "exit_code": resp.ExitCode,
	}
	if stop.Port != 0 {
		data["port"] = stop.Port
	}
	if stop.InvalidPreparedURL {
		data["python_invalid_prepared_url"] = true
	}
	if stop.ControlledHeader != "" {
		data["controlled_header"] = stop.ControlledHeader
	}
	if len(stop.Redirects) > 0 {
		data["redirects"] = stop.Redirects.Facts()
	}
	if len(stop.RedirectSecretReferences) > 0 {
		data["redirect_secret_references"] = stop.RedirectSecretReferences
	}
	if stop.SecretRequestPosition != "" {
		data["secret_request_position"] = stop.SecretRequestPosition
	}
	if record := stoppedPythonAdmission(resp); record.OperationID != "" {
		data["stopped_operation"] = record.Operation
		data["python_http_request"] = record.Family == pythonruntime.EffectHTTP
	}
	if settlement := resp.Settlement; settlement != nil {
		if stop.Code == policycode.CommandRevisionConflict && len(settlement.Conflicts) > 0 {
			conflict := settlement.Conflicts[0]
			data["stopped_operation"] = "workspace_publication"
			data["path"] = conflict.Target.RelPath
			data["expected_revision"] = conflict.ExpectedRevision
			data["observed_revision"] = conflict.ActualRevision
			data["revision_change_observed"] = true
		}
	}
	code := stop.Code
	if stop.Code == policycode.CommandEffectNotAllowed &&
		tc.ProfileID() == toolcontract.CoordinatorProfileID &&
		surfacecatalog.ExecutionMode(tc.Turn.TurnSurfaceID) == surfacecatalog.ExecutionModeOrchestrate {
		code = policycode.CoordinatorOrchestrateWriteDenied
		data["profile"] = tc.ProfileID()
		data["turn_surface"] = strings.TrimSpace(tc.Turn.TurnSurfaceID)
		data["workers_in_flight"] = tc.Turn.WorkersInFlight
		data["results_pending"] = tc.Turn.ResultsPending
		data["direct_work_returns"] = tc.Turn.DirectWorkReturns
	}
	reject := &toolrejection.ToolReject{Code: code, Data: data}
	if refused := resp.ReadRefused; refused != nil {
		maps.Copy(data, refused.Data)
		reject.FailureClass, reject.OwnerRef = refused.FailureClass, refused.OwnerRef
	}
	return reject
}

func stoppedPythonAdmission(resp *portablepython.ToolResponse) pythonadmission.AdmissionRecord {
	if resp.AdmissionEvidence != nil && resp.Stop != nil {
		for _, admission := range resp.AdmissionEvidence.Admissions() {
			if admission.OperationID == resp.Stop.OperationID {
				return admission
			}
		}
	}
	return pythonadmission.AdmissionRecord{}
}
