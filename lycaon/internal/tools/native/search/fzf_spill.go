package search

import (
	"container/heap"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"slices"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
)

const fzfSpillHeaderBytes = 16 // 8-byte sortKey + 8-byte ordinal index

type fzfScoredRecord struct {
	sortKey uint64
	index   int64
	output  []byte
}

func compareFzfRecords(a, b fzfScoredRecord, tac bool) int {
	if a.sortKey < b.sortKey {
		return -1
	}
	if a.sortKey > b.sortKey {
		return 1
	}
	if a.index == b.index {
		return 0
	}
	if (a.index < b.index) != tac {
		return -1
	}
	return 1
}

// fzfSorter buffers scored records up to sortMemoryBytes and spills sorted runs
// to textutil.SpillStorage when memory is exhausted, preserving exact
// (sortKey, index) ordering across duplicates and spill merges.
type fzfSorter struct {
	ctx           context.Context
	memory        *toolcontract.ProgramMemory
	admission     tooloutput.SpillAdmission
	spills        textutil.SpillStorage
	tac           bool
	memLimit      int64
	recordMax     int64
	fanInLimit    int
	memHeld       int64
	spillReleases []func()
	buf           []fzfScoredRecord
	runs          []textutil.SpillRun
}

func newFzfSorter(ctx context.Context, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission, spills textutil.SpillStorage, tac bool, memLimit, recordMax int64, fanInLimit int) *fzfSorter {
	if memLimit <= 0 {
		memLimit = 4 << 20
	}
	if recordMax <= 0 {
		recordMax = 1 << 20
	}
	if fanInLimit <= 0 {
		fanInLimit = 64
	}
	return &fzfSorter{
		ctx:        ctx,
		memory:     memory,
		admission:  admission,
		spills:     spills,
		tac:        tac,
		memLimit:   memLimit,
		recordMax:  recordMax,
		fanInLimit: fanInLimit,
	}
}

func (s *fzfSorter) close() {
	for _, run := range s.runs {
		_ = run.Remove()
	}
	s.runs = nil
	if s.memory != nil && s.memHeld > 0 {
		s.memory.ReleaseBytes(s.memHeld)
		s.memHeld = 0
	}
	for _, release := range s.spillReleases {
		release()
	}
	s.spillReleases = nil
	s.buf = nil
}

func (s *fzfSorter) reserveMem(n int64) error {
	if n <= 0 {
		return nil
	}
	if s.memory != nil {
		if err := s.memory.ReserveBytes(s.ctx, n); err != nil {
			return err
		}
	}
	s.memHeld += n
	return nil
}

func (s *fzfSorter) releaseAllMem() {
	if s.memory != nil && s.memHeld > 0 {
		s.memory.ReleaseBytes(s.memHeld)
	}
	s.memHeld = 0
}

func (s *fzfSorter) add(rec fzfScoredRecord) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	cost := int64(len(rec.output)) + 40
	if len(s.buf) > 0 && s.memHeld+cost > s.memLimit {
		if err := s.spillCurrent(); err != nil {
			return err
		}
	}
	if err := s.reserveMem(cost); err != nil {
		if len(s.buf) == 0 {
			return err
		}
		if spillErr := s.spillCurrent(); spillErr != nil {
			return spillErr
		}
		if retryErr := s.reserveMem(cost); retryErr != nil {
			return retryErr
		}
	}
	copied := make([]byte, len(rec.output))
	copy(copied, rec.output)
	rec.output = copied
	s.buf = append(s.buf, rec)
	return nil
}

func (s *fzfSorter) sortBuffer() {
	slices.SortFunc(s.buf, func(a, b fzfScoredRecord) int {
		return compareFzfRecords(a, b, s.tac)
	})
}

func (s *fzfSorter) spillCurrent() error {
	if len(s.buf) == 0 {
		return nil
	}
	if s.spills == nil {
		return tools.CommandLimitExceeded("sort_memory_bytes", s.memLimit, s.memHeld)
	}
	if len(s.runs) >= s.fanInLimit {
		return tools.CommandLimitExceeded("sort_merge_fan_in", int64(s.fanInLimit), int64(len(s.runs)+1))
	}
	s.sortBuffer()
	run, err := s.spills.Create(s.ctx)
	if err != nil {
		return err
	}
	var encoded []byte
	for _, rec := range s.buf {
		if err := s.ctx.Err(); err != nil {
			_ = run.Remove()
			return err
		}
		need := fzfSpillHeaderBytes + len(rec.output)
		if cap(encoded) < need {
			encoded = make([]byte, need)
		} else {
			encoded = encoded[:need]
		}
		binary.BigEndian.PutUint64(encoded[0:8], rec.sortKey)
		binary.BigEndian.PutUint64(encoded[8:16], uint64(rec.index))
		copy(encoded[16:], rec.output)
		frameBytes := textutil.SpillRecordEncodedBytes(need)
		if s.admission != nil {
			release, err := s.admission.ReserveSpill(s.ctx, frameBytes)
			if err != nil {
				_ = run.Remove()
				return err
			}
			s.spillReleases = append(s.spillReleases, release)
		}
		if err := run.WriteRecord(encoded); err != nil {
			_ = run.Remove()
			return err
		}
	}
	if err := run.Finish(); err != nil {
		_ = run.Remove()
		return err
	}
	s.runs = append(s.runs, run)
	s.buf = s.buf[:0]
	s.releaseAllMem()
	return nil
}

func (s *fzfSorter) emit(write func(output []byte) error) error {
	if len(s.runs) == 0 {
		s.sortBuffer()
		for _, rec := range s.buf {
			if err := s.ctx.Err(); err != nil {
				return err
			}
			if err := write(rec.output); err != nil {
				return err
			}
		}
		return nil
	}
	if len(s.buf) > 0 {
		if err := s.spillCurrent(); err != nil {
			return err
		}
	}
	return s.mergeRuns(write)
}

type fzfMergeCursor struct {
	reader textutil.RunReader
	rec    fzfScoredRecord
}

func (c *fzfMergeCursor) advance() (bool, error) {
	raw, err := c.reader.Next()
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(raw) < fzfSpillHeaderBytes {
		return false, errors.New("corrupt fzf spill record")
	}
	c.rec = fzfScoredRecord{
		sortKey: binary.BigEndian.Uint64(raw[0:8]),
		index:   int64(binary.BigEndian.Uint64(raw[8:16])),
		output:  raw[16:],
	}
	return true, nil
}

type fzfMergeHeap struct {
	tac     bool
	cursors []*fzfMergeCursor
}

func (h *fzfMergeHeap) Len() int { return len(h.cursors) }
func (h *fzfMergeHeap) Less(i, j int) bool {
	return compareFzfRecords(h.cursors[i].rec, h.cursors[j].rec, h.tac) < 0
}
func (h *fzfMergeHeap) Swap(i, j int) { h.cursors[i], h.cursors[j] = h.cursors[j], h.cursors[i] }
func (h *fzfMergeHeap) Push(x any)    { h.cursors = append(h.cursors, x.(*fzfMergeCursor)) }
func (h *fzfMergeHeap) Pop() any {
	n := len(h.cursors)
	last := h.cursors[n-1]
	h.cursors = h.cursors[:n-1]
	return last
}

func (s *fzfSorter) mergeRuns(write func(output []byte) error) error {
	maxEncoded := s.recordMax + fzfSpillHeaderBytes
	var readers []textutil.RunReader
	defer func() {
		for _, r := range readers {
			_ = r.Close()
		}
	}()

	mh := &fzfMergeHeap{tac: s.tac}
	for _, run := range s.runs {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		reader, err := run.Open(maxEncoded, s.reserveMem)
		if err != nil {
			return err
		}
		readers = append(readers, reader)
		cursor := &fzfMergeCursor{reader: reader}
		ok, err := cursor.advance()
		if err != nil {
			return err
		}
		if ok {
			mh.cursors = append(mh.cursors, cursor)
		}
	}
	heap.Init(mh)

	for mh.Len() > 0 {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		top := mh.cursors[0]
		if err := write(top.rec.output); err != nil {
			return err
		}
		ok, err := top.advance()
		if err != nil {
			return err
		}
		if ok {
			heap.Fix(mh, 0)
		} else {
			heap.Pop(mh)
		}
	}
	return nil
}
