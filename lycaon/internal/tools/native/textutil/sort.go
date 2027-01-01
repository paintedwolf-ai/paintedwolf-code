package textutil

import (
	"bufio"
	"context"
	"errors"
	"io"
	"slices"

	"github.com/lycaon/lycaon/internal/tools/native/nativeutility"
)

// recordOverhead conservatively covers one retained record's slice header and
// sort bookkeeping beyond its bytes.
const recordOverhead = 48

// runSort sorts every input record in bounded memory. A missing input is
// status 2 with no output. -c checks order instead; -o publishes the complete
// output, staged before any input is pinned so it may name an input.
func runSort(inv *invocation) error {
	order, err := parseSortOrder(inv)
	if err != nil {
		return err
	}
	delimiter := byte('\n')
	if inv.flag("-z") {
		delimiter = 0
	}
	if inv.flag("-c") {
		return checkSorted(inv, order, delimiter)
	}
	output, ok := inv.value("-o")
	if !ok {
		if err := sortInto(inv, order, delimiter, inv.out); !errors.Is(err, errMissingInput) {
			return err
		}
		return nil
	}
	stage, err := inv.openDestination(output, false)
	if err != nil {
		return err
	}
	err = sortInto(inv, order, delimiter, nativeutility.NewOutput(inv.ctx, stage, "stream_bytes", inv.limit("stream_bytes")))
	if errors.Is(err, errMissingInput) {
		return stage.Abandon(context.WithoutCancel(inv.ctx))
	}
	return inv.settleStage(stage, err)
}

func sortInto(inv *invocation, order sortOrder, delimiter byte, out io.Writer) error {
	sources, err := inv.openInputs(inv.operands())
	if err != nil {
		return err
	}
	defer closeSources(sources)
	if inv.status != 0 {
		inv.status = 2
		return errMissingInput
	}
	sorted := NewExternalSort(inv.ctx, SortResources{
		Memory: inv.ports.Memory, Admission: inv.ports.Admission, Spills: inv.ports.Spills, Limit: inv.limit,
	}, SortValues[[]byte]{
		Compare: func(a, b []byte) (int, error) { return order.compare(a, b), nil },
		Size:    func(record []byte) int64 { return int64(len(record)) + recordOverhead },
		Encode:  func(dst, record []byte) ([]byte, error) { return append(dst, record...), nil },
		Decode:  func(record []byte) ([]byte, error) { return record, nil },
	})
	defer sorted.Close()
	for _, source := range sources {
		if err := addRecords(inv, sorted, source.reader, delimiter); err != nil {
			return err
		}
		if inv.status != 0 {
			inv.status = 2
			return errMissingInput
		}
	}
	buffered := bufio.NewWriterSize(out, sortOutputBytes)
	var previous []byte
	first := true
	err = sorted.Visit(func(record []byte) error {
		if order.unique {
			if !first && order.compareKeys(previous, record) == 0 {
				return nil
			}
			first, previous = false, append(previous[:0], record...)
		}
		return writeRecord(buffered, record, delimiter)
	})
	if err != nil {
		_ = buffered.Flush()
		return err
	}
	return buffered.Flush()
}

// sortOutputBytes spares each sorted record a pipe rendezvous. Sort reads all
// input before it writes, so held output cannot delay a live consumer.
const sortOutputBytes = 64 << 10

// errMissingInput abandons -o output when an input could not be read; the
// status and stderr already describe the failure.
var errMissingInput = errors.New("sort input missing")

func addRecords(inv *invocation, sorted *ExternalSort[[]byte], r io.Reader, delimiter byte) error {
	records, err := inv.records(r, delimiter)
	if err != nil {
		return err
	}
	defer records.Close()
	for {
		record, err := records.next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := sorted.Add(slices.Clone(record)); err != nil {
			return err
		}
	}
}
