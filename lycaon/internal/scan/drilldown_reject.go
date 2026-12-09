package scan

import (
	"errors"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/guidance"
)

// DrilldownReject is a structured scan drill-down validation failure.
type DrilldownReject struct {
	Code policycode.Code
	Data map[string]any
}

func (e *DrilldownReject) Error() string {
	if e == nil {
		return ""
	}
	return e.Code.String()
}

// FormatDrilldownReject maps DrilldownReject to a structured reject block for the model.
func FormatDrilldownReject(err error, formatter *guidance.StaticRejectFormatter) error {
	if err == nil {
		return nil
	}
	var reject *DrilldownReject
	if !errors.As(err, &reject) || reject == nil || (reject.Code).IsZero() {
		return err
	}
	return toolrejection.FormatDecisionReject(reject.Code, reject.Data, formatter)
}

func MapDrilldownReject(err error, rejectFmt *guidance.StaticRejectFormatter) error {
	var reject *DrilldownReject
	if errors.As(err, &reject) {
		return FormatDrilldownReject(reject, rejectFmt)
	}
	return err
}
