package commandprogram

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"sync"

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

// MappingTransform must be selected by the implementing operation, never by
// inspecting output text or paths. Unspecified and arbitrary transforms drop
// candidate mappings; only an exact byte slice can use the projection below.
type MappingTransform uint8

const (
	MappingUnspecified MappingTransform = iota
	MappingExactSlice
	MappingArbitrary
)

// MappingLease retains candidate metadata until its last consumer is done.
// Closing this lease is not a model-delivery event or source-owner settlement.
type MappingLease struct {
	Mappings []toolcontract.StreamSourceMapping
	release  func()
	once     sync.Once
}

func (m *MappingLease) Close() error {
	m.once.Do(func() {
		m.Mappings = nil
		if m.release != nil {
			m.release()
		}
	})
	return nil
}

// ProjectStreamMappings clips only exact source bytes into an explicitly exact
// presentation slice. Retaining full output, printing paths or inspecting a
// preview creates no mapping and no delivery evidence. Callers keep input
// immutable until this projection returns.
func ProjectStreamMappings(ctx context.Context, admission *toolcontract.ProgramMemory, input []toolcontract.StreamSourceMapping, start, length int64, transform MappingTransform) (*MappingLease, error) {
	if ctx == nil || admission == nil {
		return nil, fmt.Errorf("source mapping projection requires context and state admission")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if transform != MappingExactSlice {
		return &MappingLease{}, nil
	}
	if start < 0 || length < 0 || start > math.MaxInt64-length {
		return nil, fmt.Errorf("invalid exact presentation range")
	}
	end := start + length
	count := 0
	charge := int64(256)
	for _, m := range input {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := validStreamMapping(m); err != nil {
			return nil, err
		}
		if max(start, m.OutputStartByte) >= min(end, m.OutputEndByte) {
			continue
		}
		extra := int64(256) + int64(len(m.Source.SourceID)) + int64(len(m.Source.Revision)) + int64(len(m.Source.Representation)) + int64(len(m.Source.SHA256))
		if extra > math.MaxInt64-charge {
			return nil, fmt.Errorf("source mapping state size overflow")
		}
		charge += extra
		count++
	}
	if count == 0 {
		return &MappingLease{}, nil
	}
	release, err := admission.ReserveProgramState(ctx, charge)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	out := &MappingLease{Mappings: make([]toolcontract.StreamSourceMapping, 0, count), release: release}
	for _, m := range input {
		if err := ctx.Err(); err != nil {
			_ = out.Close()
			return nil, err
		}
		left, right := max(start, m.OutputStartByte), min(end, m.OutputEndByte)
		if left >= right {
			continue
		}
		m.SourceStartByte += left - m.OutputStartByte
		m.SourceEndByte = m.SourceStartByte + (right - left)
		m.OutputStartByte = left - start
		m.OutputEndByte = right - start
		m.Source.SourceID = strings.Clone(m.Source.SourceID)
		m.Source.Revision = strings.Clone(m.Source.Revision)
		m.Source.Representation = toolcontract.SourceRepresentation(strings.Clone(string(m.Source.Representation)))
		m.Source.SHA256 = strings.Clone(m.Source.SHA256)
		out.Mappings = append(out.Mappings, m)
	}
	return out, nil
}

func validStreamMapping(m toolcontract.StreamSourceMapping) error {
	s := m.Source
	if s.SourceID == "" || s.Revision == "" || len(s.SHA256) != 64 || s.StartByte < 0 || s.EndByte < s.StartByte || m.OutputStartByte < 0 || m.OutputEndByte < m.OutputStartByte || m.SourceStartByte < s.StartByte || m.SourceEndByte > s.EndByte || m.SourceEndByte < m.SourceStartByte || m.SourceEndByte-m.SourceStartByte != m.OutputEndByte-m.OutputStartByte {
		return fmt.Errorf("invalid exact source mapping")
	}
	var digest [32]byte
	if _, err := hex.Decode(digest[:], []byte(s.SHA256)); err != nil {
		return fmt.Errorf("invalid source mapping digest")
	}
	switch s.Representation {
	case toolcontract.UTF8SourceBytes, toolcontract.LogicalUTF8LF, toolcontract.OriginalEncodedBytes:
	default:
		return fmt.Errorf("invalid source mapping representation")
	}
	return nil
}
