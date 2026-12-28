package logview

import (
	"bytes"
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
	Reset     bool  // true when observable truncation or file replacement reset offset to 0
	More      bool  // true when additional bytes remain past the current chunk cap (within endOffset if bounded)
	Offset    int64 // cursor byte offset after this chunk
	BytesRead int64 // exact bytes consumed from the file during this chunk (<= maxBytes)
	FileSize  int64 // observed file size during this poll
}

// Tailer yields JSONL records appended to a growing capture file across polls. It
// tracks a single byte offset, file identity, and bounded incremental line state
// so each PollChunk enforces a hard maxBytes ceiling without re-reading prior
// bytes from offset 0. Valid lines up to MaxLineBytes (excluding '\n') are
// decoded; lines exceeding MaxLineBytes without '\n' are discarded incrementally
// until their terminating '\n' (or rotation) without counting as decoded.
//
// Observable truncation (size < offset) and atomic file replacement (!os.SameFile)
// reset the cursor and incremental line state to 0. Note: an in-place
// truncate-and-regrow to size >= offset on the same inode between polls cannot
// be distinguished by stat metadata alone.
type Tailer[T any] struct {
	path                string
	offset              int64
	lastInfo            os.FileInfo
	maxLineBytes        int
	pendingLine         []byte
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
// records from the single cursor, advancing incremental state without re-reading
// prior bytes.
func (t *Tailer[T]) PollChunk(maxBytes int64, maxRecords int) ([]T, PollChunkStatus, error) {
	return t.PollChunkUpTo(maxBytes, maxRecords, -1)
}

// PollChunkUpTo behaves like PollChunk and, when endOffset >= 0, never reads
// bytes at or beyond endOffset. This allows callers to drain a captured initial
// backlog up to an exact byte boundary before switching to live streaming.
func (t *Tailer[T]) PollChunkUpTo(maxBytes int64, maxRecords int, endOffset int64) ([]T, PollChunkStatus, error) {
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
		t.pendingLine = nil
		t.discardingOversized = false
		st.Reset = true
	}
	t.lastInfo = info

	targetEnd := info.Size()
	if endOffset >= 0 && endOffset < targetEnd {
		targetEnd = endOffset
	}
	if t.offset >= targetEnd {
		st.Offset = t.offset
		return nil, st, nil
	}

	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		st.Offset = t.offset
		return nil, st, err
	}

	budget := maxBytes
	if rem := targetEnd - t.offset; rem < budget {
		budget = rem
	}

	scratchSize := int64(32 * 1024)
	if budget < scratchSize {
		scratchSize = budget
	}
	scratch := make([]byte, scratchSize)

	var (
		out      []T
		consumed int64
		hitEOF   bool
	)

	for consumed < budget && len(out) < maxRecords {
		toRead := budget - consumed
		if int64(len(scratch)) < toRead {
			toRead = int64(len(scratch))
		}
		n, readErr := f.Read(scratch[:toRead])
		if n > 0 {
			chunk := scratch[:n]
			for len(chunk) > 0 && len(out) < maxRecords {
				if t.discardingOversized {
					nl := bytes.IndexByte(chunk, '\n')
					if nl < 0 {
						step := int64(len(chunk))
						t.offset += step
						consumed += step
						chunk = nil
						break
					}
					step := int64(nl + 1)
					t.offset += step
					consumed += step
					t.discardingOversized = false
					chunk = chunk[nl+1:]
					continue
				}

				nl := bytes.IndexByte(chunk, '\n')
				if nl < 0 {
					step := int64(len(chunk))
					t.offset += step
					consumed += step
					if len(t.pendingLine)+len(chunk) > lineCap+1 ||
						(len(t.pendingLine)+len(chunk) == lineCap+1 && chunk[len(chunk)-1] != '\r') {
						t.pendingLine = nil
						t.discardingOversized = true
					} else {
						t.pendingLine = append(t.pendingLine, chunk...)
					}
					chunk = nil
					break
				}

				part := chunk[:nl]
				step := int64(nl + 1)
				t.offset += step
				consumed += step
				chunk = chunk[nl+1:]

				rawLen := len(t.pendingLine) + len(part)
				hasCR := false
				if len(part) > 0 {
					hasCR = part[len(part)-1] == '\r'
				} else if len(t.pendingLine) > 0 {
					hasCR = t.pendingLine[len(t.pendingLine)-1] == '\r'
				}
				contentLen := rawLen
				if hasCR {
					contentLen--
				}
				if contentLen > lineCap {
					t.pendingLine = nil
					continue
				}

				var line []byte
				if len(t.pendingLine) == 0 {
					line = part
				} else {
					t.pendingLine = append(t.pendingLine, part...)
					line = t.pendingLine
				}
				if hasCR && len(line) > 0 {
					line = line[:len(line)-1]
				}
				if len(line) > 0 {
					var rec T
					if json.Unmarshal(line, &rec) == nil {
						out = append(out, rec)
					}
				}
				t.pendingLine = nil
			}
		}

		if readErr == io.EOF {
			hitEOF = true
			break
		}
		if readErr != nil {
			st.Offset = t.offset
			st.BytesRead = consumed
			return out, st, readErr
		}
		if n == 0 {
			hitEOF = true
			break
		}
	}

	st.Offset = t.offset
	st.BytesRead = consumed
	st.More = !hitEOF && t.offset < targetEnd
	return out, st, nil
}
