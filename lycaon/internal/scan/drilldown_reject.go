package scan

import "github.com/lycaon/lycaon/internal/policycode"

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

func (e *DrilldownReject) RejectCode() policycode.Code {
	if e == nil {
		return policycode.Code{}
	}
	return e.Code
}

func (e *DrilldownReject) RejectData() map[string]any {
	if e == nil {
		return nil
	}
	return e.Data
}
