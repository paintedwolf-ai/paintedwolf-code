package commandprogram

import (
	"context"
	"math"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// MappingBuffer collects source attribution, which is optional. Its retained capacity shares program state;
// losing admission removes attribution, never the actual command bytes.
type MappingBuffer struct {
	ctx        context.Context
	memory     *toolcontract.ProgramMemory
	values     []toolcontract.StreamSourceMapping
	maxStrings int64
	release    func()
	disabled   bool
}

func NewMappingBuffer(ctx context.Context, memory *toolcontract.ProgramMemory) *MappingBuffer {
	return &MappingBuffer{ctx: ctx, memory: memory, disabled: memory == nil}
}

// Admission returns the context and memory the buffer reserves its capacity with.
func (b *MappingBuffer) Admission() (context.Context, *toolcontract.ProgramMemory) {
	return b.ctx, b.memory
}

// Values are the collected mappings, valid until the buffer changes.
func (b *MappingBuffer) Values() []toolcontract.StreamSourceMapping { return b.values }

// Closed reports whether the buffer takes no more mappings.
func (b *MappingBuffer) Closed() bool { return b.disabled }

// Append adds a mapping, joined to the last one when it continues it.
func (b *MappingBuffer) Append(m toolcontract.StreamSourceMapping) {
	if b.disabled || m.OutputEndByte <= m.OutputStartByte || m.SourceEndByte <= m.SourceStartByte {
		return
	}
	if n := len(b.values); n > 0 {
		last := &b.values[n-1]
		if last.Source == m.Source && last.OutputEndByte == m.OutputStartByte && last.SourceEndByte == m.SourceStartByte {
			last.OutputEndByte, last.SourceEndByte = m.OutputEndByte, m.SourceEndByte
			return
		}
	}
	stringsBytes := int64(len(m.Source.SourceID)) + int64(len(m.Source.Revision)) + int64(len(m.Source.Representation)) + int64(len(m.Source.SHA256))
	capacity := cap(b.values)
	if len(b.values) == capacity {
		capacity = max(4, capacity*2)
	}
	maxStrings := max(b.maxStrings, stringsBytes)
	if capacity != cap(b.values) || maxStrings != b.maxStrings {
		if maxStrings > math.MaxInt64-256 || int64(capacity) > math.MaxInt64/(256+maxStrings) {
			b.Close()
			return
		}
		release, err := b.memory.ReserveProgramState(b.ctx, int64(capacity)*(256+maxStrings))
		if err != nil {
			b.Close()
			return
		}
		values := make([]toolcontract.StreamSourceMapping, len(b.values), capacity)
		copy(values, b.values)
		if b.release != nil {
			b.release()
		}
		b.values, b.release, b.maxStrings = values, release, maxStrings
	}
	m.Source.SourceID = strings.Clone(m.Source.SourceID)
	m.Source.Revision = strings.Clone(m.Source.Revision)
	m.Source.Representation = toolcontract.SourceRepresentation(strings.Clone(string(m.Source.Representation)))
	m.Source.SHA256 = strings.Clone(m.Source.SHA256)
	b.values = append(b.values, m)
}

// Snapshot projects the mappings of the first length output bytes.
func (b *MappingBuffer) Snapshot(ctx context.Context, length int64) (*MappingLease, error) {
	if b.disabled {
		return &MappingLease{}, nil
	}
	return ProjectStreamMappings(ctx, b.memory, b.values, 0, length, MappingExactSlice)
}

// Close releases the reserved capacity and drops the mappings.
func (b *MappingBuffer) Close() {
	if b.release != nil {
		b.release()
		b.release = nil
	}
	b.values = nil
	b.disabled = true
}
