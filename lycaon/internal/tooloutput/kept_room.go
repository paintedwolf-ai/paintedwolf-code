package tooloutput

import "context"

// KeptHold is a multi-part reservation for one kept text. All parts are given
// back together on Close or atomically with a durable commit in Settle.
type KeptHold interface {
	ReserveKept(ctx context.Context, part KeptPart, bytes int64) error
	ReserveFreeKept(ctx context.Context, part KeptPart, bytes int64) error
	Settle(commit func() error) error
	Close()
}

// SpillHold is a multi-part reservation for one working file of a running
// program. All parts are given back together on Close.
type SpillHold interface {
	ReserveSpill(ctx context.Context, bytes int64) error
	ReserveFreeSpill(ctx context.Context, bytes int64) error
	Close()
}

// KeptAdmission admits what a stream leaves on disk before it is written.
type KeptAdmission interface {
	// NewKeptHold opens a multi-part reservation whose parts settle or release together.
	NewKeptHold() KeptHold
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
	reserve     func(context.Context, int64) error
	reserveFree func(context.Context, int64) error
	settle      func(func() error) error
	closeHold   func()
	reserved    int64
}

// NewSpillRoom accounts for one growing working file of a running program.
func NewSpillRoom(ctx context.Context, admission SpillAdmission) *Room {
	hold := admission.NewSpillHold()
	return &Room{
		ctx:         ctx,
		reserve:     hold.ReserveSpill,
		reserveFree: hold.ReserveFreeSpill,
		closeHold:   hold.Close,
	}
}

func newKeptRoom(ctx context.Context, admission KeptAdmission, published bool) (*Room, error) {
	part := KeptEntry
	hold := admission.NewKeptHold()
	room := &Room{
		ctx:         ctx,
		reserve:     func(ctx context.Context, bytes int64) error { return hold.ReserveKept(ctx, part, bytes) },
		reserveFree: func(ctx context.Context, bytes int64) error { return hold.ReserveFreeKept(ctx, part, bytes) },
		settle:      hold.Settle,
		closeHold:   hold.Close,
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
// Probe checks that room admission is available without reserving bytes.
func (r *Room) Probe() error { return r.admit(0, r.reserve) }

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

func (r *Room) admit(bytes int64, fn func(context.Context, int64) error) error {
	if err := fn(r.ctx, bytes); err != nil {
		return err
	}
	r.reserved += bytes
	return nil
}

// Settle commits the durable record and releases every reservation held by the
// room in one step. On commit failure, all reservations stay intact.
func (r *Room) Settle(commit func() error) error {
	if r.settle == nil {
		if err := commit(); err != nil {
			return err
		}
		r.Close()
		return nil
	}
	if err := r.settle(commit); err != nil {
		return err
	}
	r.reserved = 0
	return nil
}

// Close releases every reservation held by the room in one step.
func (r *Room) Close() {
	if r.closeHold != nil {
		r.closeHold()
	}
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
