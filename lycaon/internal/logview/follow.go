package logview

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
)

// DefaultPrimeBytes bounds how much trailing pre-attach capture history is scanned
// when priming a live follow session.
const DefaultPrimeBytes int64 = 4 << 20

// Tailer yields JSONL records appended to a growing capture file across polls. It
// tracks a byte offset, last observed file size, and file identity, only advancing
// past complete (newline-terminated) lines, so a half-written trailing line is
// re-read whole once more bytes arrive rather than being decoded truncated or
// re-read on idle polls.
type Tailer[T any] struct {
	path                string
	offset              int64
	lastSize            int64
	fileInfo            os.FileInfo
	unfinishedMidRecord bool
	bytesRead           int64
}

// NewTailer starts a tailer at the last complete newline boundary within
// DefaultPrimeBytes of the current end of file, so Poll returns only records
// completed after construction (including any partial trailing line in flight at
// attachment once its newline lands). Pass fromStart to replay existing content
// first.
func NewTailer[T any](path string, fromStart bool) *Tailer[T] {
	if fromStart {
		return &Tailer[T]{path: path}
	}
	t, _, _, _ := newBoundedTailer[T](path, DefaultPrimeBytes, false)
	return t
}

// NewPrimedTailer opens path once, aligns the tailer to the last complete newline
// boundary within maxPrimeBytes of EOF, and returns the decoded pre-attach records
// from that exact same file descriptor snapshot. It reports completeScan == true
// only when the bounded scan reached byte 0 with a complete read.
func NewPrimedTailer[T any](path string, maxPrimeBytes int64) (*Tailer[T], []T, bool, error) {
	if maxPrimeBytes <= 0 {
		maxPrimeBytes = DefaultPrimeBytes
	}
	return newBoundedTailer[T](path, maxPrimeBytes, true)
}

func newBoundedTailer[T any](path string, maxBytes int64, decodePrimed bool) (*Tailer[T], []T, bool, error) {
	t := &Tailer[T]{path: path}
	f, err := os.Open(path) // #nosec G304 -- capture file path resolved from the debug session dir
	if os.IsNotExist(err) {
		return t, nil, true, nil
	}
	if err != nil {
		return t, nil, false, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return t, nil, false, err
	}
	fileSize := info.Size()
	t.fileInfo = info
	t.lastSize = fileSize
	if fileSize == 0 {
		return t, nil, true, nil
	}

	windowStart := int64(0)
	if maxBytes > 0 && fileSize > maxBytes {
		windowStart = fileSize - maxBytes
	}
	// Read one preceding byte when windowStart > 0 to detect an exact newline-aligned cap boundary.
	readStart := windowStart
	hasPrefixByte := windowStart > 0
	if hasPrefixByte {
		readStart = windowStart - 1
	}
	expectedLen := fileSize - readStart
	buf := make([]byte, expectedLen)
	n, err := io.ReadFull(io.NewSectionReader(f, readStart, expectedLen), buf)
	t.bytesRead += int64(n)
	if err != nil {
		// Never mark an incomplete/short read as a complete scan.
		return t, nil, false, err
	}
	completeScan := windowStart == 0
	precededByNL := !hasPrefixByte || buf[0] == '\n'
	window := buf
	if hasPrefixByte {
		window = buf[1:]
	}

	lastNL := bytes.LastIndexByte(window, '\n')
	if lastNL < 0 {
		// Unfinished line with no newline in the bounded window. Defer backward
		// line-start discovery until a newline actually arrives if windowStart
		// landed mid-record, keeping attach work bounded and idle polls zero-read.
		t.offset = windowStart
		t.unfinishedMidRecord = !precededByNL
		return t, nil, completeScan, nil
	}
	t.offset = windowStart + int64(lastNL) + 1
	if !decodePrimed {
		return t, nil, completeScan, nil
	}
	completeSlice := window[:lastNL+1]
	if !precededByNL {
		// Started mid-line; drop the leading partial line.
		firstNL := bytes.IndexByte(completeSlice, '\n')
		if firstNL < 0 || firstNL+1 >= len(completeSlice) {
			return t, nil, false, nil
		}
		completeSlice = completeSlice[firstNL+1:]
	}
	return t, decodeJSONLLines[T](completeSlice), completeScan, nil
}

// Prime reads up to maxBytes of complete JSONL lines immediately preceding the
// tailer's current attach offset without advancing the offset. If the path was
// replaced or truncated since construction, Prime refuses to seed from the new
// file and returns completeScan == false.
func (t *Tailer[T]) Prime(maxBytes int64) ([]T, bool, error) {
	if t.offset == 0 {
		return nil, t.fileInfo == nil || t.lastSize == 0, nil
	}
	f, err := os.Open(t.path) // #nosec G304 -- capture file path resolved from the debug session dir
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if (t.fileInfo != nil && !os.SameFile(t.fileInfo, info)) || info.Size() < t.offset {
		// File was replaced or truncated between construction and Prime; do not
		// seed seenMsg from the replacement file.
		return nil, false, nil
	}

	windowStart := int64(0)
	if maxBytes > 0 && t.offset > maxBytes {
		windowStart = t.offset - maxBytes
	}
	readStart := windowStart
	hasPrefixByte := windowStart > 0
	if hasPrefixByte {
		readStart = windowStart - 1
	}
	expectedLen := t.offset - readStart
	buf := make([]byte, expectedLen)
	n, err := io.ReadFull(io.NewSectionReader(f, readStart, expectedLen), buf)
	t.bytesRead += int64(n)
	if err != nil {
		return nil, false, err
	}
	completeScan := windowStart == 0
	precededByNL := !hasPrefixByte || buf[0] == '\n'
	chunk := buf
	if hasPrefixByte {
		chunk = buf[1:]
	}
	if !precededByNL {
		nl := bytes.IndexByte(chunk, '\n')
		if nl < 0 {
			return nil, false, nil
		}
		chunk = chunk[nl+1:]
	}
	return decodeJSONLLines[T](chunk), completeScan, nil
}

// Poll returns records appended since the previous Poll. A missing file yields no
// records and no error; a truncated or replaced file resets to the new start.
func (t *Tailer[T]) Poll() ([]T, error) {
	recs, _, err := t.PollWithStatus()
	return recs, err
}

// PollReset behaves like Poll and also reports reset=true when the underlying
// file was observably truncated or replaced since the previous poll.
func (t *Tailer[T]) PollReset() ([]T, bool, error) {
	return t.PollWithStatus()
}

// PollWithStatus returns newly appended records and reports whether the underlying
// file was truncated or replaced (by file identity or size shrink) since the last
// observation.
func (t *Tailer[T]) PollWithStatus() ([]T, bool, error) {
	f, err := os.Open(t.path) // #nosec G304 -- capture file path resolved from the debug session dir
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	rotated := false
	if t.fileInfo != nil && !os.SameFile(t.fileInfo, info) {
		rotated = true
		t.offset = 0
		t.lastSize = 0
		t.unfinishedMidRecord = false
		t.fileInfo = info
	} else if info.Size() < t.offset || info.Size() < t.lastSize {
		rotated = true
		t.offset = 0 // file was truncated in place
		t.lastSize = 0
		t.unfinishedMidRecord = false
		t.fileInfo = info
	} else if t.fileInfo == nil {
		t.fileInfo = info
	}
	// Skip reading when no bytes have been appended since the last observation
	// (including when an unchanged unfinished trailing line sits past t.offset).
	if info.Size() == t.offset || (!rotated && info.Size() == t.lastSize) {
		return nil, rotated, nil
	}

	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return nil, rotated, err
	}
	chunk, err := io.ReadAll(f)
	t.bytesRead += int64(len(chunk))
	if err != nil {
		return nil, rotated, err
	}
	// Only consume through the last newline; keep any partial tail for next poll.
	lastNL := bytes.LastIndexByte(chunk, '\n')
	if lastNL < 0 {
		// Advance lastSize only after Seek/ReadAll succeeded so failures remain retryable.
		t.lastSize = info.Size()
		return nil, rotated, nil
	}
	completeEnd := t.offset + int64(lastNL) + 1
	complete := chunk[:lastNL+1]
	if t.unfinishedMidRecord {
		// A newline finally completed the oversized record that started before the
		// attach window. Locate its exact start without replaying earlier records.
		lineStart, err := t.findPrecedingLineStart(f, t.offset)
		if err != nil {
			return nil, rotated, err
		}
		prefixLen := t.offset - lineStart
		if prefixLen > 0 {
			prefix := make([]byte, prefixLen)
			n, err := io.ReadFull(io.NewSectionReader(f, lineStart, prefixLen), prefix)
			t.bytesRead += int64(n)
			if err != nil {
				return nil, rotated, err
			}
			complete = append(prefix, complete...)
		}
		t.unfinishedMidRecord = false
	}
	t.lastSize = info.Size()
	t.offset = completeEnd
	return decodeJSONLLines[T](complete), rotated, nil
}

func (t *Tailer[T]) findPrecedingLineStart(f *os.File, beforeOffset int64) (int64, error) {
	const chunkSize int64 = 4096
	end := beforeOffset
	buf := make([]byte, chunkSize)
	for end > 0 {
		start := end - chunkSize
		if start < 0 {
			start = 0
		}
		n := int(end - start)
		readN, err := f.ReadAt(buf[:n], start)
		t.bytesRead += int64(readN)
		if err != nil && err != io.EOF {
			return 0, err
		}
		if idx := bytes.LastIndexByte(buf[:readN], '\n'); idx >= 0 {
			return start + int64(idx) + 1, nil
		}
		end = start
	}
	return 0, nil
}

func decodeJSONLLines[T any](complete []byte) []T {
	var out []T
	for _, line := range bytes.Split(complete, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var rec T
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		out = append(out, rec)
	}
	return out
}
