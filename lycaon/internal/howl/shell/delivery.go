package shell

import (
	"bytes"
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Reports from a dirty transaction (including RETURNING and changes()) can
// claim work that is later rolled back. Hold only this output until commit.
// Normal SELECT output retains direct backpressure and first-row cancellation.
type pendingOutput struct {
	data    []byte
	sources rowSources
	deps    proof
	release func()
	rows    int
}

// outputQueue holds what waits for commit and counts it with what the caller
// received, because both limits cover the two together. Only delivered bytes
// advance the source mapping offset.
type outputQueue struct {
	pending         []pendingOutput
	delivered, held outputSize
}
type outputSize struct{ bytes, rows int }

func (o *outputQueue) room() int { return maxOutput - o.delivered.bytes - o.held.bytes }

func (o *outputQueue) rowsLeft() int { return maxRows - o.delivered.rows - o.held.rows }

// Packets may span rows or split a single row. Savepoints are between
// statements, so the last packet can carry the whole statement's row count.
func (o *outputQueue) countRows(rows int) {
	if n := len(o.pending); n > 0 {
		o.pending[n-1].rows += rows
		o.held.rows += rows
	} else {
		o.delivered.rows += rows
	}
}

// rowSources ties delivered bytes to the records they came from and to the
// root whose database served them.
type rowSources struct {
	root     string
	mappings []toolcontract.StreamSourceMapping
}

func (o *outputQueue) hold(ctx context.Context, budget relation.Budget, root string, deps proof, b []byte, sources rowSources) error {
	// Account for the slice, reservation and frame alongside the bytes.
	release, err := budget.Reserve(ctx, root, int64(len(b)+192))
	if err != nil {
		return err
	}
	sources.mappings = slices.Clone(sources.mappings)
	o.pending = append(o.pending, pendingOutput{
		data:    bytes.Clone(b),
		sources: sources,
		deps:    deps,
		release: release,
	})
	o.held.bytes += len(b)
	return nil
}

func (o *outputQueue) unhold(i int) pendingOutput {
	packet := o.pending[i]
	o.held.bytes -= len(packet.data)
	o.held.rows -= packet.rows
	o.pending[i].data = nil
	o.pending[i].rows = 0
	return packet
}

func (o *outputQueue) discard(start int) {
	for i := start; i < len(o.pending); i++ {
		o.unhold(i).release()
		o.pending[i] = pendingOutput{}
	}
	o.pending = o.pending[:start]
}

func (s *session) flush(ctx context.Context) error {
	defer s.output.discard(0)
	for i := range s.output.pending {
		packet := s.output.unhold(i)
		if err := s.emit(ctx, packet.deps, packet.data, packet.sources); err != nil {
			return err
		}
		s.output.delivered.rows += packet.rows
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
