package watch

import (
	"slices"

	"github.com/lycaon/lycaon/pkg/api"
)

// AllConditionKindsForTest returns the sorted list of every watch condition kind.
func AllConditionKindsForTest() []string {
	values := api.AllWatchConditionKindValues()
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = string(v)
	}
	slices.Sort(out)
	return out
}

// ModelDeliveryDestinationsForTest returns every watch delivery destination
// that shows matches to a model.
func ModelDeliveryDestinationsForTest() []DestinationKind {
	return []DestinationKind{DestinationRequest, DestinationLease, DestinationAmbientWake}
}
