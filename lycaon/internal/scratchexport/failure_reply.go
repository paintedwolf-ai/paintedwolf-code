package scratchexport

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
)

// operationRanFact tells the failure copy that the tool itself ran and only its
// result could not be saved. A call refused before it ran leaves it unset.
const operationRanFact = "save_as_operation_ran"

// exportFailure is the export_error of a reply whose result was not saved.
type exportFailure struct {
	Code               string `json:"code"`
	Destination        string `json:"destination"`
	Path               string `json:"path"`
	OperationCompleted bool   `json:"operation_completed"`
	RerunOperation     bool   `json:"rerun_operation"`
	Detail             string `json:"detail,omitempty"`
	Fix                string `json:"fix,omitempty"`
}

// AttachExportFailure adds to the result of a completed operation that it was
// not saved, and why.
func AttachExportFailure(originalResult, dest string, exportErr error) string {
	return attachFailure(originalResult, dest, exportErr, true)
}

// AttachPendingExportFailure does the same for an operation that still runs.
func AttachPendingExportFailure(raw, dest string, exportErr error) string {
	return attachFailure(raw, dest, exportErr, false)
}

func attachFailure(result, dest string, exportErr error, completed bool) string {
	display := SafeScratchDestDisplay(dest)
	failure := exportFailure{
		Code:               ErrorCode(exportErr).String(),
		Destination:        display,
		Path:               display,
		OperationCompleted: completed && !errors.Is(exportErr, ErrOperationUnfinished),
	}
	failure.Detail, failure.Fix = failureCopy(ErrorCode(exportErr))
	var reply map[string]any
	if json.Unmarshal([]byte(result), &reply) != nil || reply == nil {
		reply = map[string]any{"result": result}
	}
	reply["export_error"] = failure
	encoded, err := json.Marshal(reply)
	if err != nil {
		return result
	}
	return string(encoded)
}

// failureCopy renders what a failure code's policy says once the operation ran.
func failureCopy(code policycode.Code) (what, fix string) {
	cfg, err := guidance.LoadHintConfigStock()
	if err != nil || cfg == nil {
		return "", ""
	}
	entry, ok := cfg.HintCodes[code.String()]
	if !ok {
		return "", ""
	}
	view := guidance.NormalizeRejectCodeView(code.String(), entry)
	facts := oarcopy.FactsFromData(map[string]any{operationRanFact: true})
	render := func(copyText string) string {
		return strings.TrimSpace(oarcore.RenderCopy(strings.TrimSpace(copyText), facts))
	}
	return render(view.What), render(view.Fix)
}

// SafeScratchDestDisplay returns the normalized destination when
// valid, or a static placeholder without reflecting invalid raw input or host paths.
func SafeScratchDestDisplay(raw string) string {
	if norm, err := scratch.NormalizeDestination(raw); err == nil && norm.DisplayPath != "" {
		return norm.DisplayPath
	}
	return projectroot.ScratchAddress("<invalid>")
}
