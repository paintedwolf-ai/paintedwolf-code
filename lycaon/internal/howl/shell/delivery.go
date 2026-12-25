package shell

import (
	"bytes"
	"context"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Reports from a dirty transaction (including RETURNING and changes()) can
// claim work that is later rolled back. Hold only this output until commit.
// Normal SELECT output retains direct backpressure and first-row cancellation.
type pendingOutput struct {
	data     []byte
	mappings []toolcontract.StreamSourceMapping
	deps     proof
	release  func()
}

// outputBytes separates what the caller has received, which is the position of
// the next byte, from what waits for a commit. The output limit covers both.
type outputBytes struct{ delivered, held int }

func (o outputBytes) room() int { return maxOutput - o.delivered - o.held }

func (s *session) hold(ctx context.Context, deps proof, b []byte, mappings []toolcontract.StreamSourceMapping) error {
	// Account for the slice, reservation and frame alongside the bytes.
	release, err := s.store.in.Budget.Reserve(ctx, s.store.leases["main"].RootID, int64(len(b)+192))
	if err != nil {
		return err
	}
	s.pending = append(s.pending, pendingOutput{bytes.Clone(b), append([]toolcontract.StreamSourceMapping(nil), mappings...), deps, release})
	s.output.held += len(b)
	return nil
}

func (s *session) discard(start int) {
	for i := start; i < len(s.pending); i++ {
		s.output.held -= len(s.pending[i].data)
		s.pending[i].release()
		s.pending[i] = pendingOutput{}
	}
	s.pending = s.pending[:start]
}

func (s *session) flush(ctx context.Context) error {
	defer s.discard(0)
	for i, packet := range s.pending {
		s.output.held -= len(packet.data)
		s.pending[i].data = nil
		if err := s.emit(ctx, packet.deps, packet.data, packet.mappings); err != nil {
			return err
		}
	}
	return nil
}

// A renderer owns one batch per statement and dependency proof. Emit the
// first row immediately (including for infinite queries piped to head), then
// amortize authorization and stream writes. The session holds the batch's
// memory. The buffer confers no read authority: emit rechecks every chunk,
// including deferred commit output.
const (
	deliveryRows  = 256
	deliveryBytes = 32 << 10
)

type rowDelivery struct {
	emit            func([]byte, []toolcontract.StreamSourceMapping) error
	started         bool
	rows            int
	pending         []byte
	pendingMappings []toolcontract.StreamSourceMapping
}

func (d *rowDelivery) row(data []byte, mappings ...toolcontract.StreamSourceMapping) error {
	if d.rows > 0 && len(d.pending)+len(data) > deliveryBytes {
		if err := d.flush(); err != nil {
			return err
		}
	}
	if !d.started || len(data) >= deliveryBytes {
		d.started = true
		emitted := int64(0)
		for len(data) > 0 {
			n := min(len(data), deliveryBytes)
			var chunkMappings []toolcontract.StreamSourceMapping
			if n == len(data) && len(mappings) > 0 {
				chunkMappings = make([]toolcontract.StreamSourceMapping, len(mappings))
				for i, m := range mappings {
					m.OutputStartByte -= emitted
					m.OutputEndByte -= emitted
					chunkMappings[i] = m
				}
			}
			if err := d.emit(data[:n], chunkMappings); err != nil {
				return err
			}
			emitted += int64(n)
			data = data[n:]
		}
		return nil
	}
	if d.pending == nil {
		d.pending = make([]byte, 0, deliveryBytes)
	}
	base := int64(len(d.pending))
	d.pending = append(d.pending, data...)
	for _, m := range mappings {
		m.OutputStartByte += base
		m.OutputEndByte += base
		d.pendingMappings = append(d.pendingMappings, m)
	}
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
	mappings := d.pendingMappings
	d.pending = d.pending[:0]
	d.pendingMappings = d.pendingMappings[:0]
	d.rows = 0
	return d.emit(data, mappings)
}
