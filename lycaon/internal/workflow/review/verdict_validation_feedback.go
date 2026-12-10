package review

import (
	"fmt"
	"maps"

	"github.com/lycaon/lycaon/internal/toolrejection"
)

func verdictInvalidDetails(outline string, err error) map[string]any {
	data := map[string]any{
		"reason":        err.Error(),
		"expected_call": describeVerdictCall(outline),
	}
	if rejection := toolrejection.AsToolReject(err); rejection != nil {
		maps.Copy(data, rejection.Data)
		data["issues"] = err.Error()
	}
	return data
}

// publishReviewDetail copies a declared observation while preserving the feedback payload.
func publishReviewDetail[T any](data, details map[string]any, detail, fact string) error {
	raw, exists := details[detail]
	if !exists {
		return nil
	}
	value, ok := raw.(T)
	if !ok {
		return fmt.Errorf("review detail %s has type %T, expected %T", detail, raw, value)
	}
	data[fact] = value
	return nil
}
