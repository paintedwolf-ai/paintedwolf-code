// Package call defines inter-agent file reservations (handoff_* reservation tools).
package call

import "context"

// ReservationResult is the outcome of file reservation.
type ReservationResult struct {
	Reserved []string
	Blocked  []string
	// Files are the same paths in order, by folder.
	Files []FileReservation `json:"-"`
}

// FileReservation is the answer for one file. Holder is the job that holds it
// against the caller, and is empty when the caller has it. Nested is the
// path that job holds, as the caller names it, when that is not this file but a
// folder above it or something below it. Added marks a hold that the caller did not have before.
type FileReservation struct {
	RootID, Path, Holder, Nested string
	Added                        bool
}

// ActiveReservation is one held path on the parent session handoff plane. Path
// is written as the holding worker names it; RootID is the folder it is in.
type ActiveReservation struct {
	RootID string
	Path   string
	Agent  string // job id
}

// CallManager manages handoff_reserve/release/release_all holds.
type CallManager interface {
	Reserve(ctx context.Context, sessionID string, paths []string, agent string) (*ReservationResult, error)
	Release(ctx context.Context, sessionID string, paths []string, agent string) error
	ReleaseAll(ctx context.Context, sessionID string, agent string) error
	ListActiveReservations(ctx context.Context, sessionID string) ([]ActiveReservation, error)
}
