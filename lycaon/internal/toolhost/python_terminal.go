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
	if record := stoppedPythonAdmission(resp); record.OperationID != "" {
		data["stopped_operation"] = record.Operation
		data["python_http_request"] = record.Family == pythonruntime.EffectHTTP
	}
	if settlement := resp.Settlement; settlement != nil {
		if stop.Code == policycode.CommandRevisionConflict && len(settlement.Conflicts) > 0 {
			conflict := settlement.Conflicts[0]
			data["stopped_operation"] = "workspace publication"
			data["path"] = conflict.Target.RelPath
			data["expected_revision"] = conflict.ExpectedRevision
			data["observed_revision"] = conflict.ActualRevision
			data["revision_change_observed"] = true
		}
	}
	data["prior_completed_effects"], _ = pythonEffects(resp)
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

// pythonEffects counts what a run changed outside itself: published files,
// requests that were answered, and its shared temporary folder. An effect is
// uncertain when its operation failed after it may have taken hold, or when its
// record does not say what it did.
func pythonEffects(resp *portablepython.ToolResponse) (completed, uncertain int) {
	if receipts := resp.AdmissionEvidence; receipts != nil {
		for _, request := range receipts.HTTPRecords() {
			if request.EffectCertainty == toolcontract.EffectCompleted {
				completed++
			} else if request.EffectCertainty != toolcontract.EffectNone {
				uncertain++
			}
		}
	}
	if settlement := resp.Settlement; settlement != nil {
		completed += len(settlement.Published)
		if settlement.PartialFailure != nil && len(settlement.Conflicts) == 0 {
			uncertain++
		}
	}
	if resp.SharedTempChanged {
		completed++
	}
	return completed, uncertain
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
