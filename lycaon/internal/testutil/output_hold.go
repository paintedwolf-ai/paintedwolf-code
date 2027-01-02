package testutil

import (
	"context"
	"errors"
)

// Test reservations report each charge separately and release them together.
type reservations []func()

func (r *reservations) add(release func(), err error) error {
	if err != nil {
		return err
	}
	if release == nil {
		return errors.New("output space admission returned no release")
	}
	*r = append(*r, release)
	return nil
}

func (r *reservations) Close() {
	for _, release := range *r {
		release()
	}
	*r = nil
}

type SpillHold struct {
	reservations
	reserve, free func(context.Context, int64) (func(), error)
}

func NewSpillHold(reserve, free func(context.Context, int64) (func(), error)) *SpillHold {
	return &SpillHold{reserve: reserve, free: free}
}

func (h *SpillHold) ReserveSpill(ctx context.Context, n int64) error {
	return h.add(h.reserve(ctx, n))
}

func (h *SpillHold) ReserveFreeSpill(ctx context.Context, n int64) error {
	return h.add(h.free(ctx, n))
}

type KeptHold[Part any] struct {
	reservations
	reserve, free func(context.Context, Part, int64) (func(), error)
}

func NewKeptHold[Part any](reserve, free func(context.Context, Part, int64) (func(), error)) *KeptHold[Part] {
	return &KeptHold[Part]{reserve: reserve, free: free}
}

func (h *KeptHold[Part]) ReserveKept(ctx context.Context, part Part, n int64) error {
	return h.add(h.reserve(ctx, part, n))
}

func (h *KeptHold[Part]) ReserveFreeKept(ctx context.Context, part Part, n int64) error {
	return h.add(h.free(ctx, part, n))
}

func (h *KeptHold[Part]) Settle(commit func() error) error {
	if err := commit(); err != nil {
		return err
	}
	h.Close()
	return nil
}
