package logview

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
)

const (
	// MaxJSONLLineBytes matches ReadJSONL's 16 MiB scanner token ceiling so follow
	// and prompt lookup share the same oversized-line boundary.
	MaxJSONLLineBytes = 16 * 1024 * 1024
	// DefaultFollowChunkBytes bounds unread bytes consumed per PollChunk call.
	DefaultFollowChunkBytes int64 = 4 * 1024 * 1024
	// DefaultFollowChunkRecords bounds decoded records returned per PollChunk call.
	DefaultFollowChunkRecords = 256
)

// PollChunkStatus reports cursor state from a bounded PollChunk read.
type PollChunkStatus struct {
	Reset    bool  // true when observable truncation or file replacement reset offset to 0
	More     bool  // true when additional complete bytes remain past the current chunk cap
	Offset   int64 // cursor byte offset after this chunk
	FileSize int64 // observed file size during this poll
}

// Tailer yields JSONL records appended to a growing capture file across polls. It
// tracks a single byte offset and file identity, only advancing past complete
// (newline-terminated) lines or discarded oversized lines (> MaxLineBytes), so a
// half-written trailing line is re-read whole once its newline arrives.
//
// Observable truncation (size < offset) and atomic file replacement (!os.SameFile)
// reset the cursor to 0. Note: an in-place truncate-and-regrow to size >= offset
// on the same inode between polls cannot be distinguished by stat metadata alone.
type Tailer[T any] struct {
	path                string
	offset              int64
	lastInfo            os.FileInfo
	maxLineBytes        int
	discardingOversized bool
}

// NewTailer starts a tailer at the end of the current file, so Poll returns only
// records written after construction. Pass fromStart to replay existing content
// first.
func NewTailer[T any](path string, fromStart bool) *Tailer[T] {
	t := &Tailer[T]{path: path, maxLineBytes: MaxJSONLLineBytes}
	if !fromStart {
		if info, err := os.Stat(path); err == nil {
			t.offset = info.Size()
			t.lastInfo = info
		}
	}
	return t
}

// SetMaxLineBytes overrides the per-line byte ceiling (primarily for unit tests).
func (t *Tailer[T]) SetMaxLineBytes(limit int) {
	if limit > 0 {
		t.maxLineBytes = limit
	}
}

// Offset returns the current committed byte offset.
func (t *Tailer[T]) Offset() int64 {
	return t.offset
}

// Poll returns records appended since the previous Poll. A missing file yields no
// records and no error; a truncated/rotated file resets to the new start.
func (t *Tailer[T]) Poll() ([]T, error) {
	recs, _, err := t.PollReset()
	return recs, err
}

// PollReset behaves like Poll and also reports reset=true when the underlying
// file was observably truncated or replaced since the previous poll.
func (t *Tailer[T]) PollReset() ([]T, bool, error) {
	var all []T
	anyReset := false
	for {
		recs, st, err := t.PollChunk(DefaultFollowChunkBytes, DefaultFollowChunkRecords)
		if st.Reset {
			anyReset = true
			all = nil
		}
		if err != nil {
			return all, anyReset, err
		}
		all = append(all, recs...)
		if !st.More {
			return all, anyReset, nil
		}
	}
}

// PollChunk reads at most maxBytes of input and decodes at most maxRecords valid
// records from the single cursor. Valid lines up to maxLineBytes (excluding '\n')
// are decoded; lines exceeding maxLineBytes without '\n' are discarded until their
// terminating '\n' (or rotation) without wedging the cursor or counting as decoded.
func (t *Tailer[T]) PollChunk(maxBytes int64, maxRecords int) ([]T, PollChunkStatus, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultFollowChunkBytes
	}
	if maxRecords <= 0 {
		maxRecords = DefaultFollowChunkRecords
	}
	lineCap := t.maxLineBytes
	if lineCap <= 0 {
		lineCap = MaxJSONLLineBytes
	}

	f, err := os.Open(t.path) // #nosec G304 -- capture file path resolved from the debug session dir
	if os.IsNotExist(err) {
		return nil, PollChunkStatus{Offset: t.offset}, nil
	}
	if err != nil {
		return nil, PollChunkStatus{Offset: t.offset}, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, PollChunkStatus{Offset: t.offset}, err
	}
	st := PollChunkStatus{FileSize: info.Size()}
	if (t.lastInfo != nil && !os.SameFile(t.lastInfo, info)) || info.Size() < t.offset {
		t.offset = 0
		t.discardingOversized = false
		st.Reset = true
	}
	t.lastInfo = info
	if info.Size() == t.offset {
		st.Offset = t.offset
		return nil, st, nil
	}

	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		st.Offset = t.offset
		return nil, st, err
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	var (
		out      []T
		consumed int64
		hitEOF   bool
	)

	for len(out) < maxRecords && (consumed < maxBytes || len(out) == 0 && consumed == 0) {
		if t.discardingOversized {
			n, foundNL, readErr := discardUntilNewline(reader, maxBytes-consumed)
			t.offset += n
			consumed += n
			if foundNL {
				t.discardingOversized = false
			}
			if readErr == io.EOF {
				hitEOF = true
				break
			}
			if readErr != nil {
				st.Offset = t.offset
				return out, st, readErr
			}
			if !foundNL {
				break
			}
			continue
		}

		line, rawLen, foundNL, oversized, readErr := readBoundedLine(reader, lineCap)
		if oversized {
			t.offset += rawLen
			consumed += rawLen
			if !foundNL {
				t.discardingOversized = true
			}
			if readErr == io.EOF {
				hitEOF = true
				break
			}
			if readErr != nil {
				st.Offset = t.offset
				return out, st, readErr
			}
			continue
		}
		if !foundNL {
			// Incomplete trailing line within lineCap: keep t.offset unchanged for next poll.
			hitEOF = true
			if readErr != nil && readErr != io.EOF {
				st.Offset = t.offset
				return out, st, readErr
			}
			break
		}
		t.offset += rawLen
		consumed += rawLen
		if len(line) > 0 {
			var rec T
			if json.Unmarshal(line, &rec) == nil {
				out = append(out, rec)
			}
		}
		if readErr == io.EOF {
			hitEOF = true
			break
		}
		if readErr != nil {
			st.Offset = t.offset
			return out, st, readErr
		}
	}

	st.Offset = t.offset
	st.More = !hitEOF && t.offset < info.Size()
	return out, st, nil
}

func discardUntilNewline(r *bufio.Reader, budget int64) (int64, bool, error) {
	if budget <= 0 {
		budget = 64 * 1024
	}
	var total int64
	for total < budget {
		slice, err := r.ReadSlice('\n')
		total += int64(len(slice))
		if err == nil {
			return total, true, nil
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return total, false, err
	}
	return total, false, nil
}

// readBoundedLine reads one '\n'-terminated line up to maxLineBytes (excluding '\n').
// If the line exceeds maxLineBytes before '\n', oversized is true and rawLen reports
// the bytes already consumed from r.
func readBoundedLine(r *bufio.Reader, maxLineBytes int) (line []byte, rawLen int64, foundNL bool, oversized bool, err error) {
	var buf []byte
	for {
		frag, rerr := r.ReadSlice('\n')
		rawLen += int64(len(frag))
		if rerr == nil {
			// Strip trailing '\n' (and optional '\r' matching bufio.Scanner).
			content := frag[:len(frag)-1]
			if len(buf)+len(content) > maxLineBytes {
				return nil, rawLen, true, true, nil
			}
			buf = append(buf, content...)
			if len(buf) > 0 && buf[len(buf)-1] == '\r' {
				buf = buf[:len(buf)-1]
			}
			return buf, rawLen, true, false, nil
		}
		if rerr == bufio.ErrBufferFull {
			if len(buf)+len(frag) > maxLineBytes {
				return nil, rawLen, false, true, nil
			}
			buf = append(buf, frag...)
			continue
		}
		// EOF or other error before '\n'.
		if len(buf)+len(frag) > maxLineBytes {
			return nil, rawLen, false, true, rerr
		}
		return nil, rawLen, false, false, rerr
	}
}
