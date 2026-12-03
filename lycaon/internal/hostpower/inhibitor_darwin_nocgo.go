//go:build darwin && !cgo

package hostpower

import "context"

type platformInhibitor struct{}

func (platformInhibitor) Availability(context.Context) error {
	return &UnavailableError{Reasons: []ProviderReason{{Provider: "iokit", Code: ReasonPlatform, Reason: "this build has no IOKit bridge"}}}
}

func (platformInhibitor) Acquire(context.Context) (Lease, error) {
	return nil, nil
}
