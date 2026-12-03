//go:build !darwin && !linux

package hostpower

import (
	"context"
	"errors"
)

type platformInhibitor struct{}

func (platformInhibitor) Availability(context.Context) error { return &UnavailableError{} }

func (platformInhibitor) Acquire(context.Context) (Lease, error) {
	return nil, errors.New("idle-sleep assertions are unavailable")
}
