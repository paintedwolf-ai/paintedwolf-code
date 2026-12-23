package toolhost

import (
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

// The receipt is already finalized. Use the host's typed stop and settled facts
// without interpreting the guest's output or exit status.
func pythonTerminalRejectionForTurn(resp *portablepython.ToolResponse, tc tools.ToolContext) *toolrejection.ToolReject {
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
		} else if reject := toolrejection.AsToolReject(settlement.PartialFailure); reject != nil && reject.Code == stop.Code {
			data["stopped_operation"] = "workspace publication"
			for k, v := range reject.Data {
				data[k] = v
			}
		}
	}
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

func mergePythonRuleRejection(base, ruleReject *toolrejection.ToolReject) *toolrejection.ToolReject {
	if ruleReject == nil {
		return base
	}
	merged := *ruleReject
	data := make(map[string]any, len(base.Data)+len(ruleReject.Data)+2)
	if base != nil {
		for k, v := range base.Data {
			data[k] = v
		}
	}
	for k, v := range ruleReject.Data {
		data[k] = v
	}
	data["python_guest"] = true
	data["stopped_operation"] = "workspace publication"
	merged.Data = data
	return &merged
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
