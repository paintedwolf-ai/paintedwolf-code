package review

import (
	"fmt"
	"maps"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/oar"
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

// publishReviewDetail projects a typed review refusal detail using its generated OAR FactKey
// into the authoritative ReviewDetails payload keyed by published OAR fact name.
func publishReviewDetail[T any](values, details map[string]any, detail string, key oar.FactKey[T]) error {
	raw, exists := details[detail]
	if !exists {
		return nil
	}
	// A fact holds plain text; the sealed call stays with the refusal's details.
	if encoded, sealed := raw.(hostsyntax.Encoded); sealed {
		raw = encoded.String()
	}
	value, ok := raw.(T)
	if !ok {
		return fmt.Errorf("review detail %s (%s) has type %T, expected %T", detail, key.Name, raw, value)
	}
	values[key.Name] = value
	return nil
}
