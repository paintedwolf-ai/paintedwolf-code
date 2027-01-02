package textutil

import (
	"container/heap"
	"context"
	"errors"
	"io"
	"unsafe"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
)

// SortResources are what a sort may use. Limit reads a catalog limit.
type SortResources struct {
	Memory    *toolcontract.ProgramMemory
	Admission tooloutput.SpillAdmission
	Spills    SpillStorage
	Limit     func(id string) int64
}

// SortValues says how one kind of value is ordered, measured and stored.
type SortValues[T any] struct {
	Compare func(a, b T) (int, error)
	// Size is the working memory of a held value.
	Size func(T) int64
	// Encode appends a value's stored form. Decode reads it back; the result
	// may share the bytes, which change after the value has been visited.
	Encode func([]byte, T) ([]byte, error)
	Decode func([]byte) (T, error)
}

// ExternalSort orders any number of values and keeps equal ones as they came.
// Values collect under sort_memory_bytes. A full chunk is sorted and spilled as
// a run, and runs merge with at most sort_merge_fan_in readers at a time. Every
// spilled byte is admitted first.
type ExternalSort[T any] struct {
	ctx       context.Context
	resources SortResources
	values    SortValues[T]

	chunk      []T
	chunkBytes int64
	runs       []SpillRun
	held       map[SpillRun]spillReservation
	spilled    int64
	widest     int64
}

type spillReservation struct {
	size    int64
	release func()
}

func NewExternalSort[T any](ctx context.Context, resources SortResources, values SortValues[T]) *ExternalSort[T] {
	return &ExternalSort[T]{ctx: ctx, resources: resources, values: values, held: map[SpillRun]spillReservation{}}
}

func slotBytes[T any]() int64 {
	if n := int64(unsafe.Sizeof(*new(T))); n > 8 {
		return n
	}
	return 8
}

// StableSort orders values in place using a stably merging scratch buffer
// charged against memory for the duration of the sort.
func StableSort[T any](ctx context.Context, memory *toolcontract.ProgramMemory, values []T, compare func(a, b T) (int, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(values) < 2 {
		return nil
	}
	scratchBytes := int64(len(values)) * slotBytes[T]()
	var release func()
	if memory != nil {
		var err error
		release, err = memory.Reserve(ctx, scratchBytes)
		if err != nil {
			return err
		}
	}
	scratch := make([]T, len(values))
	defer func() {
		clear(scratch)
		if release != nil {
			release()
		}
	}()
	return mergeSort(values, scratch, compare)
}

// Add takes a value and keeps it.
func (s *ExternalSort[T]) Add(value T) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	size := s.values.Size(value) + 2*slotBytes[T]()
	if s.chunkBytes+size > s.resources.Limit("sort_memory_bytes") {
		if err := s.spill(); err != nil {
			return err
		}
	}
	err := s.resources.Memory.ReserveBytes(s.ctx, size)
	var full *toolcontract.ProgramMemoryLimitError
	if len(s.chunk) > 0 && errors.As(err, &full) {
		if err := s.spill(); err != nil {
			return err
		}
		err = s.resources.Memory.ReserveBytes(s.ctx, size)
	}
	if err != nil {
		return err
	}
	s.chunk = append(s.chunk, value)
	s.chunkBytes += size
	return nil
}

// Visit gives every value in order.
func (s *ExternalSort[T]) Visit(visit func(T) error) error {
	if len(s.runs) == 0 {
		if err := s.sortChunk(); err != nil {
			return err
		}
		for _, value := range s.chunk {
			if err := s.ctx.Err(); err != nil {
				return err
			}
			if err := visit(value); err != nil {
				return err
			}
		}
		return nil
	}
	if err := s.spill(); err != nil {
		return err
	}
	if err := s.reduceRuns(); err != nil {
		return err
	}
	return s.mergeRuns(s.runs, func(value T, _ []byte) error { return visit(value) })
}

// Close removes the runs and returns every admission, however the sort ended.
func (s *ExternalSort[T]) Close() {
	for run := range s.held {
		s.remove(run)
	}
	s.releaseChunk()
}

func (s *ExternalSort[T]) releaseChunk() {
	clear(s.chunk)
	s.resources.Memory.ReleaseBytes(s.chunkBytes)
	s.chunk, s.chunkBytes = nil, 0
}

func (s *ExternalSort[T]) sortChunk() error {
	return mergeSort(s.chunk, make([]T, len(s.chunk)), s.values.Compare)
}

// mergeSort orders values stably and stops at the first failed comparison.
func mergeSort[T any](values, scratch []T, compare func(a, b T) (int, error)) error {
	if len(values) < 2 {
		return nil
	}
	middle := len(values) / 2
	if err := mergeSort(values[:middle], scratch[:middle], compare); err != nil {
		return err
	}
	if err := mergeSort(values[middle:], scratch[middle:], compare); err != nil {
		return err
	}
	copy(scratch, values)
	left, right := scratch[:middle], scratch[middle:]
	for at := range values {
		if len(left) == 0 || len(right) == 0 {
			copy(values[at:], left)
			copy(values[at:], right)
			return nil
		}
		order, err := compare(left[0], right[0])
		if err != nil {
			return err
		}
		if order <= 0 {
			values[at], left = left[0], left[1:]
		} else {
			values[at], right = right[0], right[1:]
		}
	}
	return nil
}

// spill sorts the current chunk into a new run and releases its memory.
func (s *ExternalSort[T]) spill() error {
	if len(s.chunk) == 0 {
		return nil
	}
	if s.resources.Spills == nil || s.resources.Admission == nil {
		return tools.CommandLimitExceeded("sort_memory_bytes", s.resources.Limit("sort_memory_bytes"), s.chunkBytes)
	}
	if err := s.sortChunk(); err != nil {
		return err
	}
	var (
		size   int64
		record []byte
		err    error
	)
	for _, value := range s.chunk {
		if record, err = s.values.Encode(record[:0], value); err != nil {
			return err
		}
		s.widest = max(s.widest, int64(len(record)))
		size += SpilledRecordBytes(record)
	}
	run, err := s.newRun(size)
	if err != nil {
		return err
	}
	s.runs = append(s.runs, run)
	for _, value := range s.chunk {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if record, err = s.values.Encode(record[:0], value); err != nil {
			return err
		}
		if err := run.WriteRecord(record); err != nil {
			return err
		}
	}
	if err := run.Finish(); err != nil {
		return err
	}
	s.releaseChunk()
	return nil
}

// newRun admits the complete known run before creating it. One reservation per
// run keeps admission bookkeeping independent of its number of records.
func (s *ExternalSort[T]) newRun(size int64) (SpillRun, error) {
	if limit := s.resources.Limit("spill_bytes"); s.spilled+size > limit {
		return nil, tools.CommandLimitExceeded("spill_bytes", limit, s.spilled+size)
	}
	hold := s.resources.Admission.NewSpillHold()
	if err := hold.ReserveSpill(s.ctx, size); err != nil {
		hold.Close()
		return nil, err
	}
	run, err := s.resources.Spills.Create(s.ctx)
	if err != nil {
		hold.Close()
		return nil, err
	}
	s.held[run] = spillReservation{size: size, release: hold.Close}
	s.spilled += size
	return run, nil
}

// remove deletes a run and returns its spill admission.
func (s *ExternalSort[T]) remove(run SpillRun) {
	_ = run.Remove()
	s.held[run].release()
	delete(s.held, run)
}

// reduceRuns merges neighboring runs until one pass can read those left.
func (s *ExternalSort[T]) reduceRuns() error {
	fanIn := int(s.resources.Limit("sort_merge_fan_in"))
	if fanIn < 2 && len(s.runs) > fanIn {
		return tools.CommandLimitExceeded("sort_merge_fan_in", int64(fanIn), int64(len(s.runs)))
	}
	for len(s.runs) > fanIn {
		var next []SpillRun
		for start := 0; start < len(s.runs); start += fanIn {
			group := s.runs[start:min(start+fanIn, len(s.runs))]
			if len(group) == 1 {
				next = append(next, group[0])
				continue
			}
			var size int64
			for _, run := range group {
				size += s.held[run].size
			}
			run, err := s.newRun(size)
			if err != nil {
				return err
			}
			if err := s.mergeRuns(group, func(_ T, record []byte) error { return run.WriteRecord(record) }); err != nil {
				return err
			}
			if err := run.Finish(); err != nil {
				return err
			}
			for _, done := range group {
				s.remove(done)
			}
			next = append(next, run)
		}
		s.runs = next
	}
	return nil
}

func (s *ExternalSort[T]) mergeRuns(runs []SpillRun, visit func(value T, record []byte) error) (finalErr error) {
	var held int64
	reserve := func(n int64) error {
		err := s.resources.Memory.ReserveBytes(s.ctx, n)
		if err == nil {
			held += n
		}
		return err
	}
	var readers []RunReader
	defer func() {
		for _, reader := range readers {
			finalErr = joinFailure(finalErr, reader.Close())
		}
		s.resources.Memory.ReleaseBytes(held)
	}()
	if err := reserve(int64(len(runs)) * 16); err != nil {
		return err
	}
	openReserve := func(n int64) (func(), error) {
		return s.resources.Memory.Reserve(s.ctx, n)
	}
	h := &mergeHeap[T]{compare: s.values.Compare}
	for index, run := range runs {
		reader, err := run.Open(s.widest, openReserve)
		if err != nil {
			return err
		}
		readers = append(readers, reader)
		cursor := &mergeCursor[T]{reader: reader, decode: s.values.Decode, index: index}
		if ok, err := cursor.advance(); err != nil {
			return err
		} else if ok {
			h.cursors = append(h.cursors, cursor)
		}
	}
	heap.Init(h)
	for h.failure == nil && h.Len() > 0 {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		cursor := h.cursors[0]
		if err := visit(cursor.value, cursor.record); err != nil {
			return err
		}
		ok, err := cursor.advance()
		if err != nil {
			return err
		}
		if ok {
			heap.Fix(h, 0)
		} else {
			heap.Pop(h)
		}
	}
	return h.failure
}

// joinFailure keeps a sole failure as it is, so its cause stays the outermost
// error.
func joinFailure(first, second error) error {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return errors.Join(first, second)
}

type mergeCursor[T any] struct {
	reader RunReader
	decode func([]byte) (T, error)
	record []byte
	value  T
	index  int
}

func (c *mergeCursor[T]) advance() (bool, error) {
	record, err := c.reader.Next()
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	c.record = record
	c.value, err = c.decode(record)
	return err == nil, err
}

// mergeHeap orders cursors by value and then by run, which keeps the merge
// stable across runs spilled in input order.
type mergeHeap[T any] struct {
	compare func(a, b T) (int, error)
	cursors []*mergeCursor[T]
	failure error
}

func (h *mergeHeap[T]) Len() int { return len(h.cursors) }

func (h *mergeHeap[T]) Less(i, j int) bool {
	order, err := h.compare(h.cursors[i].value, h.cursors[j].value)
	if h.failure == nil {
		h.failure = err
	}
	if order != 0 {
		return order < 0
	}
	return h.cursors[i].index < h.cursors[j].index
}

func (h *mergeHeap[T]) Swap(i, j int) { h.cursors[i], h.cursors[j] = h.cursors[j], h.cursors[i] }
func (h *mergeHeap[T]) Push(x any)    { h.cursors = append(h.cursors, x.(*mergeCursor[T])) }

func (h *mergeHeap[T]) Pop() any {
	last := h.cursors[len(h.cursors)-1]
	h.cursors = h.cursors[:len(h.cursors)-1]
	return last
}
