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

// A renderer owns one batch per statement and dependency proof. Emit the
// first row immediately (including for infinite queries piped to head), then
// amortize authorization and stream writes. The buffer confers no read
// authority: emit rechecks every chunk, including deferred commit output.
const (
	deliveryRows  = 256
	deliveryBytes = 32 << 10
)

type rowDelivery struct {
	reserve func() (func(), error)
	release func()
	emit    func([]byte) error
	started bool
	rows    int
	pending []byte
}

func (d *rowDelivery) row(data []byte) error {
	if d.rows > 0 && len(d.pending)+len(data) > deliveryBytes {
		if err := d.flush(); err != nil {
			return err
		}
	}
	if !d.started || len(data) >= deliveryBytes {
		d.started = true
		for len(data) > 0 {
			n := min(len(data), deliveryBytes)
			if err := d.emit(data[:n]); err != nil {
				return err
			}
			data = data[n:]
		}
		return nil
	}
	if d.pending == nil {
		release, err := d.reserve()
		if err != nil {
			return err
		}
		d.release = release
		d.pending = make([]byte, 0, deliveryBytes)
	}
	d.pending = append(d.pending, data...)
	d.rows++
	if d.rows == deliveryRows || len(d.pending) == deliveryBytes {
		return d.flush()
	}
	return nil
}

func (d *rowDelivery) flush() error {
	if d.rows == 0 {
		return nil
	}
	data := d.pending
	d.pending = d.pending[:0]
	d.rows = 0
	return d.emit(data)
}

func (d *rowDelivery) close() {
	if d.release != nil {
		d.release()
	}
}
