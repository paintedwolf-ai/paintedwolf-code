package tooloutput

import (
	"context"
	"fmt"
)

// KeptAdmission admits what a stream leaves on disk before it is written.
type KeptAdmission interface {
	// ReserveKept admits bytes that are present, making room if needed.
	ReserveKept(ctx context.Context, part KeptPart, bytes int64) (release func(), err error)
	// ReserveFreeKept admits bytes in advance from free room only, never
	// releasing kept output.
	ReserveFreeKept(ctx context.Context, part KeptPart, bytes int64) (release func(), err error)
}

// KeptPart says what becomes of a stream that finds no room.
type KeptPart int

const (
	// KeptEntry is the fixed cost of a kept text, or a text that must be whole.
	// Without it the call that keeps it cannot go on.
	KeptEntry KeptPart = iota
	// KeptText is text that is cut where the room ends.
	KeptText
)

const (
	keptFirstStep = 64 << 10
	// KeptStepBytes is the most a stream reserves ahead of what it has read.
	KeptStepBytes = 1 << 20
	// codecBlockBytes bounds what the compressor holds back before it writes.
	codecBlockBytes = 256 << 10
)

// Room grows a reservation with one file or stream. Room reserved ahead of
// present bytes comes only from free room; kept output is released only for
// bytes that are already present.
type Room struct {
	ctx         context.Context
	reserve     func(context.Context, int64) (func(), error)
	reserveFree func(context.Context, int64) (func(), error)
	reserved    int64
	releases    []func()
}

// NewSpillRoom accounts for one growing working file of a running program.
func NewSpillRoom(ctx context.Context, admission SpillAdmission) *Room {
	return &Room{
		ctx:         ctx,
		reserve:     admission.ReserveSpill,
		reserveFree: admission.ReserveFreeSpill,
	}
}

func newKeptRoom(ctx context.Context, admission KeptAdmission, published bool) (*Room, error) {
	part := KeptEntry
	room := &Room{
		ctx:         ctx,
		reserve:     func(ctx context.Context, bytes int64) (func(), error) { return admission.ReserveKept(ctx, part, bytes) },
		reserveFree: func(ctx context.Context, bytes int64) (func(), error) { return admission.ReserveFreeKept(ctx, part, bytes) },
	}
	if err := room.admit(keptFrameBytes(published), room.reserve); err != nil {
		return nil, err
	}
	if published {
		part = KeptText
	}
	room.reserved = 0
	return room, nil
}

// Grow makes room for present bytes. Room reserved ahead of bytes comes only
// from free room; kept output is released only for bytes that are already
// present.
func (r *Room) Grow(bytes int64) error {
	if bytes <= r.reserved {
		return nil
	}
	ahead := max(bytes, min(2*r.reserved, r.reserved+KeptStepBytes), keptFirstStep)
	if ahead > bytes {
		if err := r.admit(ahead-r.reserved, r.reserveFree); err == nil {
			return nil
		}
	}
	return r.admit(bytes-r.reserved, r.reserve)
}

func (r *Room) admit(bytes int64, fn func(context.Context, int64) (func(), error)) error {
	release, err := fn(r.ctx, bytes)
	if err != nil {
		return err
	}
	if release == nil {
		return fmt.Errorf("output space admission returned no release")
	}
	r.reserved += bytes
	r.releases = append(r.releases, release)
	return nil
}

// Close releases every reservation held by the room.
func (r *Room) Close() {
	for _, release := range r.releases {
		release()
	}
	r.releases = nil
	r.reserved = 0
}

// RetainedFrameBytes covers the framing and filesystem slack of one stored file.
const RetainedFrameBytes = 4096

func keptFrameBytes(published bool) int64 {
	if published {
		return 2 * RetainedFrameBytes
	}
	return RetainedFrameBytes
}
