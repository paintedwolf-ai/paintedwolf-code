package shell

import (
	"bytes"
	"context"
)

// Reports from a dirty transaction (including RETURNING and changes()) can
// claim work that is later rolled back. Hold only this output until commit.
// Normal SELECT output retains direct backpressure and first-row cancellation.
type pendingOutput struct {
	data    []byte
	deps    proof
	release func()
}

func (s *session) hold(ctx context.Context, deps proof, b []byte) error {
	// Account for the slice, reservation and frame alongside the bytes.
	release, err := s.store.in.Budget.Reserve(ctx, s.store.leases["main"].RootID, int64(len(b)+192))
	if err != nil {
		return err
	}
	s.pending = append(s.pending, pendingOutput{bytes.Clone(b), deps, release})
	s.bytes += len(b)
	return nil
}

func (s *session) discard(start int) {
	for i := start; i < len(s.pending); i++ {
		s.bytes -= len(s.pending[i].data)
		s.pending[i].release()
		s.pending[i] = pendingOutput{}
	}
	s.pending = s.pending[:start]
}

func (s *session) flush(ctx context.Context) error {
	defer s.discard(0)
	for i, packet := range s.pending {
		s.bytes -= len(packet.data)
		s.pending[i].data = nil
		if err := s.emit(ctx, packet.deps, packet.data); err != nil {
			return err
		}
	}
	return nil
}
