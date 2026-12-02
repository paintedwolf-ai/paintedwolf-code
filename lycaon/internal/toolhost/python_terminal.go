package toolhost

import (
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// The receipt is already finalized. Use the host's typed stop and settled facts
// without interpreting the guest's output or exit status.
func pythonTerminalRejection(resp *portablepython.ToolResponse) *toolrejection.ToolReject {
	stop := resp.Stop
	data := map[string]any{
		"tool": "python", "python_guest": true, "runtime_kind": string(resp.Backend), "execution_id": resp.ExecutionID,
		"stopped_operation_id": stop.OperationID, "rejection_reason": stop.Reason, "exit_code": resp.ExitCode,
	}
	if stop.Port != 0 {
		data["port"] = stop.Port
	}
	if stop.ControlledHeader != "" {
		data["controlled_header"] = stop.ControlledHeader
	}
	if len(stop.Redirects) > 0 {
		data["redirects"] = stop.Redirects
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
		for _, record := range receipts.Admissions() {
			if record.OperationID == stop.OperationID {
				data["stopped_operation"] = record.Operation
				if record.ApprovalLeaseID != "" {
					// This synchronous call has already left the approval broker.
					data["approval_lease_id"] = record.ApprovalLeaseID
				}
				break
			}
		}
	}
	if settlement := resp.Settlement; settlement != nil {
		completedEffects += len(settlement.Published)
		if stop.Code == pythonruntime.StopRevisionConflict && len(settlement.Conflicts) > 0 {
			conflict := settlement.Conflicts[0]
			data["stopped_operation"] = "workspace publication"
			data["path"] = conflict.Target.RelPath
			data["expected_revision"] = conflict.ExpectedRevision
			data["observed_revision"] = conflict.ActualRevision
			data["revision_change_observed"] = true
		}
	}
	data["prior_completed_effects"] = completedEffects
	return &toolrejection.ToolReject{Code: string(stop.Code), Data: data}
}
