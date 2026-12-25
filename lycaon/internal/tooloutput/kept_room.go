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

// keptRoom grows with one stream. Its reservations stand for the stored text
// and its copy until the durable record of the text counts them.
type keptRoom struct {
	ctx       context.Context
	admission KeptAdmission
	part      KeptPart
	reserved  int64
	releases  []func()
}

func newKeptRoom(ctx context.Context, admission KeptAdmission, published bool) (*keptRoom, error) {
	room := &keptRoom{ctx: ctx, admission: admission, part: KeptEntry}
	if err := room.reserve(keptFrameBytes(published)); err != nil {
		return nil, err
	}
	if published {
		room.part = KeptText
	}
	room.reserved = 0
	return room, nil
}

// Grow makes room for text bytes beside the fixed cost of the entry.
// Room reserved ahead of bytes comes only from free room; kept output is
// released only for bytes that are already present.
func (r *keptRoom) Grow(bytes int64) error {
	if bytes <= r.reserved {
		return nil
	}
	ahead := max(bytes, min(2*r.reserved, r.reserved+KeptStepBytes), keptFirstStep)
	if ahead > bytes {
		if err := r.reserveWith(ahead-r.reserved, r.admission.ReserveFreeKept); err == nil {
			return nil
		}
	}
	return r.reserve(bytes - r.reserved)
}

func (r *keptRoom) reserve(bytes int64) error {
	return r.reserveWith(bytes, r.admission.ReserveKept)
}

func (r *keptRoom) reserveWith(bytes int64, admit func(context.Context, KeptPart, int64) (func(), error)) error {
	release, err := admit(r.ctx, r.part, bytes)
	if err != nil {
		return err
	}
	if release == nil {
		return fmt.Errorf("kept output admission returned no release")
	}
	r.reserved += bytes
	r.releases = append(r.releases, release)
	return nil
}

func (r *keptRoom) Close() {
	for _, release := range r.releases {
		release()
	}
	r.releases = nil
}

// RetainedFrameBytes covers the framing and filesystem slack of one stored file.
const RetainedFrameBytes = 4096

func keptFrameBytes(published bool) int64 {
	if published {
		return 2 * RetainedFrameBytes
	}
	return RetainedFrameBytes
}
