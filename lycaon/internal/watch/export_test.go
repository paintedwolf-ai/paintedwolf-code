package watch

import "slices"

// AllConditionKindsForTest returns the sorted list of every watch condition kind
// declared by the watch package.
func AllConditionKindsForTest() []string {
	out := make([]string, 0, len(allWatchConditionKinds))
	for k := range allWatchConditionKinds {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// ModelDeliveryDestinationsForTest returns every watch delivery destination
// that shows matches to a model.
func ModelDeliveryDestinationsForTest() []DestinationKind {
	return []DestinationKind{DestinationRequest, DestinationLease, DestinationAmbientWake}
}
