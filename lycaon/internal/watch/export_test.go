package watch

import "github.com/lycaon/lycaon/internal/watchkind"

// AllConditionKindsForTest returns the sorted list of every watch condition kind.
func AllConditionKindsForTest() []string {
	return watchkind.WatchKinds()
}

// ModelDeliveryDestinationsForTest returns every watch delivery destination
// that shows matches to a model.
func ModelDeliveryDestinationsForTest() []DestinationKind {
	return []DestinationKind{DestinationRequest, DestinationLease, DestinationAmbientWake}
}
