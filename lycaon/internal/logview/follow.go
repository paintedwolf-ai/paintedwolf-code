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
// tracks a byte offset and file identity, only advancing past complete
// (newline-terminated) lines, so a half-written trailing line is re-read whole on
// the next poll rather than being decoded truncated.
type Tailer[T any] struct {
	path     string
	offset   int64
	fileInfo os.FileInfo
}

// NewTailer starts a tailer at the last complete newline boundary of the current
// file, so Poll returns only records completed after construction (including any
// partial trailing line in flight at attachment once its newline lands). Pass
// fromStart to replay existing content first.
func NewTailer[T any](path string, fromStart bool) *Tailer[T] {
	t := &Tailer[T]{path: path}
	if !fromStart {
		f, err := os.Open(path) // #nosec G304 -- capture file path resolved from the debug session dir
		if err == nil {
			defer func() { _ = f.Close() }()
			if info, err := f.Stat(); err == nil {
				t.fileInfo = info
				t.offset = lastCompleteLineOffset(f, info.Size())
			}
		}
	}
	return t
}

// lastCompleteLineOffset finds the byte offset immediately after the last '\n' in
// f[0:size], scanning backward in bounded chunks so a partial trailing line at
// attachment is preserved for the next Poll.
func lastCompleteLineOffset(f *os.File, size int64) int64 {
	const chunkSize int64 = 4096
	end := size
	buf := make([]byte, chunkSize)
	for end > 0 {
		start := end - chunkSize
		if start < 0 {
			start = 0
		}
		n := int(end - start)
		readN, err := f.ReadAt(buf[:n], start)
		if readN == 0 && err != nil {
			return 0
		}
		if idx := bytes.LastIndexByte(buf[:readN], '\n'); idx >= 0 {
			return start + int64(idx) + 1
		}
		end = start
	}
	return 0
}

// Prime reads up to maxBytes of complete JSONL lines immediately preceding the
// tailer's current attach offset without advancing the offset. It reports whether
// the scan reached byte 0 (completeScan == true).
func (t *Tailer[T]) Prime(maxBytes int64) ([]T, bool, error) {
	if t.offset == 0 {
		return nil, true, nil
	}
	f, err := os.Open(t.path) // #nosec G304 -- capture file path resolved from the debug session dir
	if os.IsNotExist(err) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()

	start := int64(0)
	if maxBytes > 0 && t.offset > maxBytes {
		start = t.offset - maxBytes
	}
	completeScan := start == 0
	length := t.offset - start
	chunk := make([]byte, length)
	if _, err := io.ReadFull(io.NewSectionReader(f, start, length), chunk); err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, false, err
	}
	if !completeScan {
		// Discard the leading partial line when starting mid-file.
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
		t.fileInfo = info
	} else if info.Size() < t.offset {
		rotated = true
		t.offset = 0 // file was truncated in place
		t.fileInfo = info
	} else if t.fileInfo == nil {
		t.fileInfo = info
	}
	if info.Size() == t.offset {
		return nil, rotated, nil
	}

	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return nil, rotated, err
	}
	chunk, err := io.ReadAll(f)
	if err != nil {
		return nil, rotated, err
	}
	// Only consume through the last newline; keep any partial tail for next poll.
	lastNL := bytes.LastIndexByte(chunk, '\n')
	if lastNL < 0 {
		return nil, rotated, nil
	}
	complete := chunk[:lastNL+1]
	t.offset += int64(len(complete))
	return decodeJSONLLines[T](complete), rotated, nil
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
