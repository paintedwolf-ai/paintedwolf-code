package toolhost

import (
	"errors"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// refusedPythonFileChange returns the refusal of a file change that ended the
// program's settlement before any database was saved.
func refusedPythonFileChange(resp *portablepython.ToolResponse) *toolrejection.ToolReject {
	report := resp.Settlement
	if report == nil || committedDatabaseRoots(resp.Databases) > 0 {
		return nil
	}
	var refused *toolrejection.ChangeRefused
	if !errors.As(report.PartialFailure, &refused) {
		return nil
	}
	reject := toolrejection.AsToolReject(refused.Err)
	if reject == nil {
		return nil
	}
	out := *reject
	out.Data = maps.Clone(reject.Data)
	if out.Data == nil {
		out.Data = map[string]any{}
	}
	out.Data["tool"] = "python"
	out.Data["program_completed_effects"] = int64(len(report.Published))
	out.BeforeEffect = reject.BeforeEffect && len(report.Published) == 0
	return &out
}

// The receipt is already finalized. Use the host's typed stop and settled facts
// without interpreting the guest's output or exit status.
func pythonTerminalRejectionForTurn(resp *portablepython.ToolResponse, tc tools.ToolContext) *toolrejection.ToolReject {
	if resp == nil {
		return nil
	}
	if resp.Stop == nil {
		if refusal := refusedPythonFileChange(resp); refusal != nil {
			return refusal
		}
		return PythonDatabaseSettlementStop(resp.Databases, resp.Settlement)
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
	completedEffects := 0
	if receipts := resp.AdmissionEvidence; receipts != nil {
		for _, request := range receipts.HTTPRecords() {
			if request.Status != 0 && request.Error == "" && !request.PartialFailure {
				completedEffects++
			}
		}
	}
	if record := stoppedPythonAdmission(resp); record.OperationID != "" {
		data["stopped_operation"] = record.Operation
		data["python_http_request"] = record.Family == pythonruntime.EffectHTTP
	}
	if settlement := resp.Settlement; settlement != nil {
		completedEffects += len(settlement.Published)
		if stop.Code == policycode.CommandRevisionConflict && len(settlement.Conflicts) > 0 {
			conflict := settlement.Conflicts[0]
			data["stopped_operation"] = "workspace publication"
			data["path"] = conflict.Target.RelPath
			data["expected_revision"] = conflict.ExpectedRevision
			data["observed_revision"] = conflict.ActualRevision
			data["revision_change_observed"] = true
		}
	}
	completedEffects += attachDatabaseSettlementFacts(data, resp.Databases, resp.Settlement)
	data["prior_completed_effects"] = completedEffects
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
	return &toolrejection.ToolReject{Code: code, Data: data}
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
