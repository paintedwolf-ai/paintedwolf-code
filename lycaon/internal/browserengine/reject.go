package browserengine

import "fmt"

// RejectError is a typed browser reject. It lives here because the engine's own
// refusals carry it and internal/browser builds the rest on top, so both layers
// and every caller that branches on Code share one type.
type RejectError struct {
	Code  string
	Data  map[string]any
	Cause error
}

func (e *RejectError) Error() string {
	if e == nil {
		return ""
	}
	if len(e.Data) == 0 {
		return e.Code
	}
	return fmt.Sprintf("%s %v", e.Code, e.Data)
}

func (e *RejectError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Reject builds a typed reject.
func Reject(code string, data map[string]any) error {
	return &RejectError{Code: code, Data: data}
}

// RejectCause builds a typed reject while preserving its underlying cause.
func RejectCause(code string, data map[string]any, cause error) error {
	return &RejectError{Code: code, Data: data, Cause: cause}
}
