package tools

import "context"

// HostListing holds a person's yes to listing the host's processes for the
// rest of one call. The call and its steps share it; it allows no signals.
type HostListing struct {
	// turn admits one question at a time, so steps that run together wait for
	// the first answer instead of asking the same again.
	turn     chan struct{}
	approved bool
}

func newHostListing() *HostListing { return &HostListing{turn: make(chan struct{}, 1)} }

// Review runs ask, which learns whether the call may already list the host's
// processes and reports whether a person has now allowed it.
func (l *HostListing) Review(ctx context.Context, ask func(approved bool) (bool, error)) error {
	if l == nil {
		_, err := ask(false)
		return err
	}
	select {
	case l.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-l.turn }()
	allowed, err := ask(l.approved)
	l.approved = l.approved || allowed && err == nil
	return err
}
