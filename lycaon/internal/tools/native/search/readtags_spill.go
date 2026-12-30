package search

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
)

const (
	tagEntryOverheadBytes  int64 = 128
	defaultSortMemoryBytes int64 = 16 << 20
	defaultSpillBytesLimit int64 = 128 << 20
	defaultMaxSpillFanIn         = 64
	defaultMaxSpillRecord  int64 = 4 << 20
)

// tagEntryBytes estimates the logical working memory footprint of one tagEntry.
func tagEntryBytes(e tagEntry) int64 {
	n := tagEntryOverheadBytes + int64(len(e.Name)+len(e.File)+len(e.AddressPattern)+len(e.Kind)+len(e.RawPseudo))
	for _, f := range e.Fields {
		n += 32 + int64(len(f.Key)+len(f.Value))
	}
	return n
}

// rtMemoryLedger meters working-memory allocations against ProgramMemory before
// growth and guarantees every reservation is released on exit.
type rtMemoryLedger struct {
	ctx      context.Context
	mem      *toolcontract.ProgramMemory
	releases []func()
	held     int64
}

func newRTMemoryLedger(ctx context.Context, mem *toolcontract.ProgramMemory) *rtMemoryLedger {
	return &rtMemoryLedger{ctx: ctx, mem: mem}
}

// reserve admits n working bytes before growth.
func (l *rtMemoryLedger) reserve(n int64) (func(), error) {
	if n <= 0 {
		return func() {}, nil
	}
	if err := l.ctx.Err(); err != nil {
		return nil, err
	}
	if l.mem == nil {
		l.held += n
		released := false
		return func() {
			if !released {
				released = true
				l.held -= n
			}
		}, nil
	}
	rel, err := l.mem.Reserve(l.ctx, n)
	if err != nil {
		return nil, err
	}
	l.held += n
	released := false
	wrapped := func() {
		if !released {
			released = true
			l.held -= n
			rel()
		}
	}
	return wrapped, nil
}

// reserveHeld admits n working bytes held for the lifetime of the ledger.
func (l *rtMemoryLedger) reserveHeld(n int64) error {
	rel, err := l.reserve(n)
	if err != nil {
		return err
	}
	l.releases = append(l.releases, rel)
	return nil
}

func (l *rtMemoryLedger) close() {
	for i := len(l.releases) - 1; i >= 0; i-- {
		l.releases[i]()
	}
	l.releases = nil
}

const spillOrdinalBytes = 8

func (inv *invocation) readtagsSortMemoryLimit() int64 {
	if v := inv.owners.overrides["sort_memory_bytes"]; v > 0 {
		return v
	}
	if v := inv.owners.limit("sort_memory_bytes"); v > 0 {
		return v
	}
	return defaultSortMemoryBytes
}

func (inv *invocation) readtagsSpillBytesLimit() int64 {
	if v := inv.owners.overrides["spill_bytes"]; v > 0 {
		return v
	}
	if v := inv.owners.limit("spill_bytes"); v > 0 {
		return v
	}
	return defaultSpillBytesLimit
}

func (inv *invocation) readtagsSpillFanInLimit() int {
	if v := inv.owners.overrides["sort_merge_fan_in"]; v > 0 {
		return int(v)
	}
	if v := inv.owners.limit("sort_merge_fan_in"); v > 0 {
		return int(v)
	}
	return defaultMaxSpillFanIn
}

// sortAndEmitTags sorts items using cmp (preserving input ordinal on ties) and
// streams each sorted entry to emit. When the in-memory working-copy footprint
// exceeds sort_memory_bytes or ProgramMemory availability, it spills sorted
// runs through managed textutil.SpillStorage and performs a stable k-way merge.
func sortAndEmitTags(
	inv *invocation,
	ledger *rtMemoryLedger,
	items []tagEntry,
	cmp func(a, b tagEntry) (int, error),
	emit func(tagEntry) error,
) error {
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		return emit(items[0])
	}

	var totalBytes int64
	for _, e := range items {
		totalBytes += tagEntryBytes(e)
	}
	sortLimit := inv.readtagsSortMemoryLimit()
	// Stable merge sort needs 2x slice working buffers.
	inMemNeed := totalBytes * 2

	canInMem := inMemNeed <= sortLimit
	if canInMem && ledger.mem != nil {
		canInMem = inMemNeed <= ledger.mem.AvailableWorking()
	}

	if canInMem {
		rel, err := ledger.reserve(inMemNeed)
		if err == nil {
			defer rel()
			sorted, sortErr := stableSortTags(items, cmp)
			if sortErr != nil {
				return sortErr
			}
			for _, e := range sorted {
				if err := inv.ctx.Err(); err != nil {
					return err
				}
				if err := emit(e); err != nil {
					return err
				}
			}
			return nil
		}
		// Only fall through to spill on ProgramMemoryLimitError; propagate cancellation/other errors.
		var memErr *toolcontract.ProgramMemoryLimitError
		if !errors.As(err, &memErr) {
			return err
		}
	}

	return spillSortAndEmitTags(inv, ledger, items, sortLimit, cmp, emit)
}

func spillSortAndEmitTags(
	inv *invocation,
	ledger *rtMemoryLedger,
	items []tagEntry,
	sortLimit int64,
	cmp func(a, b tagEntry) (int, error),
	emit func(tagEntry) error,
) error {
	spills := inv.owners.Spills
	var ownedSpills *textutil.Spills
	if spills == nil {
		ownedSpills = &textutil.Spills{}
		spills = ownedSpills
		defer func() { _ = ownedSpills.Close() }()
	}

	spillLimit := inv.readtagsSpillBytesLimit()
	maxFanIn := inv.readtagsSpillFanInLimit()
	chunkLimit := sortLimit / 2
	if ledger.mem != nil {
		avail := ledger.mem.AvailableWorking()
		if avail <= 0 {
			chunkLimit = 0
		} else if avail/2 < chunkLimit {
			chunkLimit = avail / 2
		}
	}

	var (
		runs          []textutil.SpillRun
		spilledSize   int64
		spillReleases []func()
		admission     = inv.owners.Admission
	)

	defer func() {
		for _, r := range runs {
			_ = r.Remove()
		}
		for i := len(spillReleases) - 1; i >= 0; i-- {
			spillReleases[i]()
		}
	}()

	chargeSpill := func(n int64) error {
		if n <= 0 {
			return nil
		}
		if spillLimit > 0 && spilledSize+n > spillLimit {
			return tools.CommandLimitExceeded("spill_bytes", spillLimit, spilledSize+n)
		}
		if admission != nil {
			rel, err := admission.ReserveSpill(inv.ctx, n)
			if err != nil {
				return err
			}
			spillReleases = append(spillReleases, rel)
		}
		spilledSize += n
		return nil
	}

	// Phase 1: partition items into bounded chunks, stable-sort each chunk, and write a spill run.
	idx := 0
	for idx < len(items) {
		if err := inv.ctx.Err(); err != nil {
			return err
		}
		if maxFanIn > 0 && len(runs) >= maxFanIn {
			return tools.CommandLimitExceeded("sort_merge_fan_in", int64(maxFanIn), int64(len(runs)+1))
		}

		// Determine chunk bounds without allocating, reserve both merge buffers
		// first, and hold the reservation until the sorted run has been written.
		end := idx
		var chunkBytes int64
		for end < len(items) {
			eb := tagEntryBytes(items[end])
			if end > idx && chunkBytes+eb > chunkLimit {
				break
			}
			chunkBytes += eb
			end++
		}

		relChunk, err := ledger.reserve(chunkBytes * 2)
		if err != nil {
			return err
		}
		chunk := make([]indexedTagEntry, end-idx)
		for i := idx; i < end; i++ {
			chunk[i-idx] = indexedTagEntry{ordinal: i, entry: items[i]}
		}
		idx = end

		sortedChunk, sortErr := stableSortIndexedTags(chunk, cmp)
		if sortErr != nil {
			relChunk()
			return sortErr
		}

		run, err := spills.Create(inv.ctx)
		if err != nil {
			relChunk()
			return err
		}
		runs = append(runs, run)

		var ordinalBuf [spillOrdinalBytes]byte
		recordBytes := textutil.SpillRecordEncodedBytes(spillOrdinalBytes)
		for _, item := range sortedChunk {
			if err := inv.ctx.Err(); err != nil {
				relChunk()
				return err
			}
			binary.BigEndian.PutUint64(ordinalBuf[:], uint64(item.ordinal))
			if err := chargeSpill(recordBytes); err != nil {
				relChunk()
				return err
			}
			if err := run.WriteRecord(ordinalBuf[:]); err != nil {
				relChunk()
				return err
			}
		}
		relChunk()
		if err := run.Finish(); err != nil {
			return err
		}
	}

	// Phase 2: stable k-way merge across all spill runs.
	return mergeSpillRuns(inv.ctx, ledger, items, runs, cmp, emit)
}

func mergeSpillRuns(
	ctx context.Context,
	ledger *rtMemoryLedger,
	items []tagEntry,
	runs []textutil.SpillRun,
	cmp func(a, b tagEntry) (int, error),
	emit func(tagEntry) error,
) error {
	type mergeHead struct {
		reader  textutil.RunReader
		ordinal int
		valid   bool
	}
	heads := make([]mergeHead, len(runs))
	var readerReleases []func()
	defer func() {
		for _, h := range heads {
			if h.reader != nil {
				_ = h.reader.Close()
			}
		}
		for i := len(readerReleases) - 1; i >= 0; i-- {
			readerReleases[i]()
		}
	}()

	growReader := func(n int64) error {
		rel, err := ledger.reserve(n)
		if err != nil {
			return err
		}
		readerReleases = append(readerReleases, rel)
		return nil
	}

	readNext := func(i int) error {
		raw, err := heads[i].reader.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				heads[i].valid = false
				return nil
			}
			return err
		}
		if len(raw) != spillOrdinalBytes {
			return fmt.Errorf("corrupt readtags spill ordinal record: got %d bytes", len(raw))
		}
		ord := int(binary.BigEndian.Uint64(raw))
		if ord < 0 || ord >= len(items) {
			return fmt.Errorf("readtags spill ordinal %d out of range [0,%d)", ord, len(items))
		}
		heads[i].ordinal = ord
		heads[i].valid = true
		return nil
	}

	for i, run := range runs {
		if err := ctx.Err(); err != nil {
			return err
		}
		reader, err := run.Open(defaultMaxSpillRecord, growReader)
		if err != nil {
			return err
		}
		heads[i].reader = reader
		if err := readNext(i); err != nil {
			return err
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		best := -1
		for i := range heads {
			if !heads[i].valid {
				continue
			}
			if best < 0 {
				best = i
				continue
			}
			c, err := cmp(items[heads[i].ordinal], items[heads[best].ordinal])
			if err != nil {
				return err
			}
			if c < 0 || (c == 0 && heads[i].ordinal < heads[best].ordinal) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		if err := emit(items[heads[best].ordinal]); err != nil {
			return err
		}
		if err := readNext(best); err != nil {
			return err
		}
	}
	return nil
}

type indexedTagEntry struct {
	ordinal int
	entry   tagEntry
}

func stableSortIndexedTags(items []indexedTagEntry, cmp func(tagEntry, tagEntry) (int, error)) ([]indexedTagEntry, error) {
	n := len(items)
	if n <= 1 {
		return items, nil
	}
	src := items
	dst := make([]indexedTagEntry, n)

	for width := 1; width < n; width *= 2 {
		for left := 0; left < n; left += 2 * width {
			mid := min(left+width, n)
			right := min(left+2*width, n)
			i, j, k := left, mid, left
			for i < mid && j < right {
				c, err := cmp(src[i].entry, src[j].entry)
				if err != nil {
					return nil, err
				}
				if c <= 0 {
					dst[k] = src[i]
					i++
				} else {
					dst[k] = src[j]
					j++
				}
				k++
			}
			for i < mid {
				dst[k] = src[i]
				i++
				k++
			}
			for j < right {
				dst[k] = src[j]
				j++
				k++
			}
		}
		src, dst = dst, src
	}
	return src, nil
}
