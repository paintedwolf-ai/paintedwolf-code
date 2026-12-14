package toolhost

import (
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type pythonEffectSummary struct {
	completed, uncertain int
	certainty            toolcontract.EffectCertainty
	beforeEffect         bool
}

func pythonEffects(resp *portablepython.ToolResponse) pythonEffectSummary {
	var effects pythonEffectSummary
	if settlement := resp.Settlement; settlement != nil {
		effects.completed = len(settlement.Published)
		if settlement.PartialFailure != nil || settlement.PartialFailureError != "" {
			effects.uncertain++
		}
	}
	if receipts := resp.AdmissionEvidence; receipts != nil {
		for _, request := range receipts.HTTPRecords() {
			if request.Status == 0 || request.Error != "" || request.PartialFailure {
				effects.uncertain++
			} else {
				effects.completed++
			}
		}
	}
	switch {
	case effects.uncertain > 0:
		effects.certainty = toolcontract.EffectUnknown
	case effects.completed > 0:
		effects.certainty = toolcontract.EffectCompleted
	default:
		effects.certainty = toolcontract.NoEffect
		effects.beforeEffect = resp.Usage.GuestWork == 0 && resp.Settlement == nil &&
			(resp.AdmissionEvidence == nil || len(resp.AdmissionEvidence.Admissions()) == 0) &&
			(resp.DocumentEvidence == nil || len(resp.DocumentEvidence.Reads()) == 0 && len(resp.DocumentEvidence.Publications()) == 0)
	}
	return effects
}

// Project the host decision without interpreting guest output or exit text.
func pythonTerminalRejectionForTurn(resp *portablepython.ToolResponse, tc tools.ToolContext) *toolrejection.ToolReject {
	code, reason := commandPythonSettlementStop(resp)
	if resp.Stop != nil {
		code, reason = string(resp.Stop.Code), resp.Stop.Reason
	} else if code == "" {
		return nil
	}
	reject := toolrejection.ToolReject{Code: code}
	data := make(map[string]any)
	if resp.Stop != nil {
		addPythonStopFacts(data, resp)
	}
	if settlement := resp.Settlement; settlement != nil {
		if cause := toolrejection.AsToolReject(settlement.PartialFailure); cause != nil && cause.Code == code {
			reject = *cause
			maps.Copy(data, cause.Data)
			data["stopped_operation"] = "workspace publication"
		}
		if len(settlement.Published) > 0 {
			data["published_count"] = len(settlement.Published)
		}
		if code == string(pythonruntime.StopRevisionConflict) && len(settlement.Conflicts) > 0 {
			conflict := settlement.Conflicts[0]
			data["stopped_operation"] = "workspace publication"
			data["path"] = conflict.Target.RelPath
			data["expected_revision"] = conflict.ExpectedRevision
			data["observed_revision"] = conflict.ActualRevision
			data["revision_change_observed"] = true
		}
	}
	reject.Data = data

	data["python_guest"] = true
	data["runtime_kind"] = string(resp.Backend)
	data["exit_code"] = resp.ExitCode
	if reason != "" {
		data["reason"] = reason
		if _, ok := data["rejection_reason"]; !ok {
			data["rejection_reason"] = reason
		}
	}

	if code == string(pythonruntime.StopEffectNotAllowed) &&
		tc.ProfileID() == toolcontract.CoordinatorProfileID &&
		surface.ExecutionModeFamily(tc.Turn.TurnSurfaceID) == surface.ExecutionModeFamilyOrchestrate {
		reject.Code = "COORDINATOR_ORCHESTRATE_WRITE_DENIED"
		data["profile"] = tc.ProfileID()
		data["turn_surface"] = strings.TrimSpace(tc.Turn.TurnSurfaceID)
		data["workers_in_flight"] = tc.Turn.WorkersInFlight
		data["results_pending"] = tc.Turn.ResultsPending
		data["direct_work_returns"] = tc.Turn.DirectWorkReturns
	}
	return &reject
}

func addPythonStopFacts(data map[string]any, resp *portablepython.ToolResponse) {
	stop := resp.Stop
	if stop.OperationID != "" {
		data["stopped_operation_id"] = stop.OperationID
		if record := stoppedPythonAdmission(resp); record.OperationID != "" {
			data["stopped_operation"] = record.Operation
			data["python_http_request"] = record.Family == pythonruntime.EffectHTTP
		}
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
		data["redirect_secret_references"] = slices.Clone(stop.RedirectSecretReferences)
	}
	if stop.SecretRequestPosition != "" {
		data["secret_request_position"] = stop.SecretRequestPosition
	}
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
