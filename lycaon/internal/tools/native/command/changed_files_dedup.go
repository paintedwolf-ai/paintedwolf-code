package command

import (
	"bufio"
	"container/heap"
	"context"
	"encoding/json"
	"slices"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// Spilled changed-file paths are deduplicated by an external merge sort that
// holds at most spillDedupChunk entries in memory and merges spillMergeFanIn
// runs at a time.
const (
	spillDedupChunk = tools.MaxChangedFiles
	spillMergeFanIn = 16
)

type spilledEntry struct {
	Seq  int    `json:"s"`
	Path string `json:"p"`
}

type runSlice struct {
	offset int64
	length int64
}

type packedRuns struct {
	spool  *scratch.ByteSpool
	slices []runSlice
}

func openPackedRuns() (*packedRuns, error) {
	spool, err := scratch.NewByteSpool()
	if err != nil {
		return nil, err
	}
	return &packedRuns{spool: spool}, nil
}

func (p *packedRuns) close() {
	if p == nil || p.spool == nil {
		return
	}
	_ = p.spool.Close()
	p.spool = nil
	p.slices = nil
}

func (p *packedRuns) appendRun(ctx context.Context, entries []spilledEntry) error {
	start := p.spool.Size()
	for _, entry := range entries {
		encoded, err := literaljson.Marshal(entry)
		if err != nil {
			return err
		}
		if _, err := p.spool.WriteContext(ctx, append(encoded, '\n')); err != nil {
			return err
		}
	}
	p.slices = append(p.slices, runSlice{offset: start, length: p.spool.Size() - start})
	return nil
}

type runReader struct {
	scanner *bufio.Scanner
	current spilledEntry
	ok      bool
	err     error
}

func newSliceRunReader(spool *scratch.ByteSpool, sl runSlice) (*runReader, error) {
	r, err := spool.SliceReader(sl.offset, sl.length)
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 16<<10), 1<<20)
	rr := &runReader{scanner: sc}
	rr.advance()
	return rr, rr.err
}

func (r *runReader) advance() {
	if !r.scanner.Scan() {
		r.ok = false
		r.err = r.scanner.Err()
		return
	}
	var entry spilledEntry
	if err := json.Unmarshal(r.scanner.Bytes(), &entry); err != nil {
		r.ok = false
		r.err = err
		return
	}
	r.current = entry
	r.ok = true
}

type runHeapItem struct {
	entry spilledEntry
	run   int
}

type runMinHeap struct {
	items []runHeapItem
	bySeq bool
}

func (h runMinHeap) Len() int { return len(h.items) }
func (h runMinHeap) Less(i, j int) bool {
	a, b := h.items[i].entry, h.items[j].entry
	if h.bySeq {
		return a.Seq < b.Seq
	}
	if a.Path != b.Path {
		return a.Path < b.Path
	}
	return a.Seq < b.Seq
}
func (h runMinHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *runMinHeap) Push(x any)   { h.items = append(h.items, x.(runHeapItem)) }
func (h *runMinHeap) Pop() any {
	n := len(h.items)
	item := h.items[n-1]
	h.items = h.items[:n-1]
	return item
}

func sortAndDedupPathChunk(chunk []spilledEntry) []spilledEntry {
	slices.SortFunc(chunk, func(a, b spilledEntry) int {
		if a.Path < b.Path {
			return -1
		}
		if a.Path > b.Path {
			return 1
		}
		return a.Seq - b.Seq
	})
	writeIdx := 0
	for i, entry := range chunk {
		if i > 0 && entry.Path == chunk[writeIdx-1].Path {
			continue
		}
		chunk[writeIdx] = entry
		writeIdx++
	}
	return chunk[:writeIdx]
}

// mergeSliceGroup performs one bounded k-way merge over slices of spool.
func mergeSliceGroup(
	spool *scratch.ByteSpool,
	group []runSlice,
	bySeq, dedup bool,
	emit func(spilledEntry) error,
) error {
	readers := make([]*runReader, len(group))
	h := &runMinHeap{bySeq: bySeq}
	for i, sl := range group {
		rr, err := newSliceRunReader(spool, sl)
		if err != nil {
			return err
		}
		readers[i] = rr
		if rr.ok {
			heap.Push(h, runHeapItem{entry: rr.current, run: i})
		}
	}
	var lastPath string
	hasLast := false
	for h.Len() > 0 {
		item := heap.Pop(h).(runHeapItem)
		rr := readers[item.run]
		rr.advance()
		if rr.err != nil {
			return rr.err
		}
		if rr.ok {
			heap.Push(h, runHeapItem{entry: rr.current, run: item.run})
		}
		if dedup && hasLast && item.entry.Path == lastPath {
			continue
		}
		lastPath = item.entry.Path
		hasLast = true
		if err := emit(item.entry); err != nil {
			return err
		}
	}
	return nil
}

// reducePackedRuns performs fixed-width multi-level k-way merges so at most
// spillMergeFanIn slices remain, keeping <= 2 live packed spools and <=
// spillMergeFanIn live scanners at any point in time.
func reducePackedRuns(ctx context.Context, in *packedRuns, bySeq, dedup bool) (*packedRuns, error) {
	for len(in.slices) > spillMergeFanIn {
		out, err := openPackedRuns()
		if err != nil {
			return in, err
		}
		for start := 0; start < len(in.slices); start += spillMergeFanIn {
			end := min(start+spillMergeFanIn, len(in.slices))
			runStart := out.spool.Size()
			err := mergeSliceGroup(in.spool, in.slices[start:end], bySeq, dedup, func(entry spilledEntry) error {
				encoded, err := literaljson.Marshal(entry)
				if err != nil {
					return err
				}
				_, err = out.spool.WriteContext(ctx, append(encoded, '\n'))
				return err
			})
			if err != nil {
				out.close()
				return in, err
			}
			out.slices = append(out.slices, runSlice{offset: runStart, length: out.spool.Size() - runStart})
		}
		in.close()
		in = out
	}
	return in, nil
}

// dedupSpilledChangedFiles performs a 3-pass external merge-sort deduplication
// over spilled paths using packed single-spool runs and fixed-width multi-level
// merges (<= 2 live packed spools, O(spillDedupChunk + spillMergeFanIn)
// memory), canonicalizing each path once and emitting unique paths in exact
// first-seen order.
func dedupSpilledChangedFiles(
	ctx context.Context,
	walkSpilled func(func(string) error) error,
	displayFn func(string) string,
	prefixSeen map[string]struct{},
	emit func(display string) error,
) (int, error) {
	var pathRuns *packedRuns
	var seqRuns *packedRuns
	defer func() {
		pathRuns.close()
		seqRuns.close()
	}()

	// Pass 1: canonicalize once, sort and locally dedup chunks by (path, seq)
	// into a single packed spool.
	chunk := make([]spilledEntry, 0, min(spillDedupChunk, 256))
	seq := 0
	flushPathChunk := func() error {
		if len(chunk) == 0 {
			return nil
		}
		if pathRuns == nil {
			var err error
			pathRuns, err = openPackedRuns()
			if err != nil {
				return err
			}
		}
		deduped := sortAndDedupPathChunk(chunk)
		if err := pathRuns.appendRun(ctx, deduped); err != nil {
			return err
		}
		chunk = chunk[:0]
		return nil
	}
	if err := walkSpilled(func(absPath string) error {
		display := displayFn(absPath)
		if display == "" {
			return nil
		}
		if _, inPrefix := prefixSeen[display]; inPrefix {
			return nil
		}
		chunk = append(chunk, spilledEntry{Seq: seq, Path: display})
		seq++
		if len(chunk) >= spillDedupChunk {
			return flushPathChunk()
		}
		return nil
	}); err != nil {
		return 0, err
	}

	// Single-chunk fast path: dedup and restore first-seen order in memory.
	if pathRuns == nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if len(chunk) == 0 {
			return 0, nil
		}
		deduped := sortAndDedupPathChunk(chunk)
		slices.SortFunc(deduped, func(a, b spilledEntry) int { return a.Seq - b.Seq })
		for _, entry := range deduped {
			if err := emit(entry.Path); err != nil {
				return 0, err
			}
		}
		return len(deduped), nil
	}
	if err := flushPathChunk(); err != nil {
		return 0, err
	}

	// Pass 2: fixed-width multi-level merge by (path, seq), then final merge
	// into seq-sorted chunks packed into one seqRuns spool.
	var err error
	pathRuns, err = reducePackedRuns(ctx, pathRuns, false, true)
	if err != nil {
		return 0, err
	}

	seqChunk := make([]spilledEntry, 0, min(spillDedupChunk, 256))
	flushSeqChunk := func() error {
		if len(seqChunk) == 0 {
			return nil
		}
		if seqRuns == nil {
			seqRuns, err = openPackedRuns()
			if err != nil {
				return err
			}
		}
		slices.SortFunc(seqChunk, func(a, b spilledEntry) int { return a.Seq - b.Seq })
		if err := seqRuns.appendRun(ctx, seqChunk); err != nil {
			return err
		}
		seqChunk = seqChunk[:0]
		return nil
	}

	if err := mergeSliceGroup(pathRuns.spool, pathRuns.slices, false, true, func(entry spilledEntry) error {
		seqChunk = append(seqChunk, entry)
		if len(seqChunk) >= spillDedupChunk {
			return flushSeqChunk()
		}
		return nil
	}); err != nil {
		return 0, err
	}
	pathRuns.close()

	if seqRuns == nil {
		slices.SortFunc(seqChunk, func(a, b spilledEntry) int { return a.Seq - b.Seq })
		for _, entry := range seqChunk {
			if err := emit(entry.Path); err != nil {
				return 0, err
			}
		}
		return len(seqChunk), nil
	}
	if err := flushSeqChunk(); err != nil {
		return 0, err
	}

	// Pass 3: fixed-width multi-level merge by seq, then emit in exact first-seen order.
	seqRuns, err = reducePackedRuns(ctx, seqRuns, true, false)
	if err != nil {
		return 0, err
	}
	uniqueCount := 0
	if err := mergeSliceGroup(seqRuns.spool, seqRuns.slices, true, false, func(entry spilledEntry) error {
		if err := emit(entry.Path); err != nil {
			return err
		}
		uniqueCount++
		return nil
	}); err != nil {
		return 0, err
	}
	return uniqueCount, nil
}
