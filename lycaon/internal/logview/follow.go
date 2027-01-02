package logview

import (
	"bytes"
	"encoding/json"
	"io"
	"os"

	"github.com/lycaon/lycaon/internal/debugretention"
)

const (
	// DefaultPrimeBytes bounds how much trailing pre-attach capture history is scanned
	// when priming a live follow session.
	DefaultPrimeBytes int64 = 4 << 20
	// MaxJSONLLineBytes bounds one line for ReadJSONL and Tailer alike, so follow
	// and prompt lookup skip the same oversized lines.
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
// tracks a byte offset, last observed file size, file identity, and bounded
// incremental line state so each PollChunk enforces a hard maxBytes ceiling
// without re-reading prior bytes from offset 0. Valid lines up to MaxLineBytes
// (excluding '\n') are decoded; lines exceeding MaxLineBytes without '\n' are
// discarded incrementally until their terminating '\n' (or rotation) without
// counting as decoded.
//
// Observable truncation (size < offset or size < lastSize) and atomic file
// replacement (!os.SameFile) reset the cursor and incremental line state to 0.
// Note: an in-place truncate-and-regrow to size >= offset on the same inode
// between polls cannot be distinguished by stat metadata alone.
type Tailer[T any] struct {
	basePath            string
	path                string
	activePart          int
	partBaseOffset      int64
	partOffset          int64
	offset              int64
	lastSize            int64
	fileInfo            os.FileInfo
	unfinishedMidRecord bool
	bytesRead           int64
	maxLineBytes        int
	pendingLine         []byte
	discardingOversized bool
}

// NewTailer starts a tailer at the last complete newline boundary within
// DefaultPrimeBytes of the current end of file, so Poll returns only records
// completed after construction (including any partial trailing line in flight at
// attachment once its newline lands). Pass fromStart to replay existing content
// first.
func NewTailer[T any](path string, fromStart bool) *Tailer[T] {
	if fromStart {
		return &Tailer[T]{basePath: path, path: path, maxLineBytes: MaxJSONLLineBytes}
	}
	t, _, _, _ := newBoundedTailer[T](path, DefaultPrimeBytes, false)
	return t
}

func (t *Tailer[T]) switchPart(p debugretention.PartFile) {
	t.partBaseOffset = t.offset
	t.partOffset = 0
	t.activePart = p.Number
	t.path = p.Path
	t.lastSize = 0
	t.fileInfo = nil
	t.pendingLine = nil
	t.discardingOversized = false
	t.unfinishedMidRecord = false
}

func (t *Tailer[T]) ensureActivePart() {
	if t.activePart > 0 {
		return
	}
	base := t.basePath
	if base == "" {
		base = t.path
	}
	parts, err := debugretention.PartNumbers(base)
	if err == nil && len(parts) > 0 {
		t.activePart = parts[0].Number
		t.path = parts[0].Path
	}
}

func (t *Tailer[T]) nextPart() (next debugretention.PartFile, newerBytes int64, ok bool) {
	base := t.basePath
	if base == "" {
		base = t.path
	}
	parts, err := debugretention.PartNumbers(base)
	if err != nil || len(parts) == 0 {
		return debugretention.PartFile{}, 0, false
	}
	for _, p := range parts {
		if p.Number <= t.activePart {
			continue
		}
		if !ok {
			next = p
			ok = true
		}
		if info, err := os.Stat(p.Path); err == nil {
			newerBytes += info.Size()
		}
	}
	return next, newerBytes, ok
}

func (t *Tailer[T]) openActivePart() (*os.File, error) {
	t.ensureActivePart()
	f, err := os.Open(t.path) // #nosec G304 -- capture file path resolved from the debug session dir
	if os.IsNotExist(err) {
		if next, _, ok := t.nextPart(); ok {
			t.switchPart(next)
			return os.Open(t.path) // #nosec G304 -- capture file path resolved from the debug session dir
		}
	}
	return f, err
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
	t := &Tailer[T]{basePath: path, path: path, maxLineBytes: MaxJSONLLineBytes}
	parts, err := debugretention.PartNumbers(path)
	if err != nil {
		return t, nil, false, err
	}
	if len(parts) == 0 {
		return t, nil, true, nil
	}
	last := parts[len(parts)-1]
	t.path = last.Path
	t.activePart = last.Number
	for _, p := range parts[:len(parts)-1] {
		if info, statErr := os.Stat(p.Path); statErr == nil {
			t.partBaseOffset += info.Size()
		}
	}

	f, err := os.Open(t.path) // #nosec G304 -- capture file path resolved from the debug session dir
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

	var lastRecs []T
	completeLast := true
	var readFromLast int64
	if fileSize > 0 {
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
		readFromLast = int64(n)
		if err != nil {
			// Never mark an incomplete/short read as a complete scan.
			return t, nil, false, err
		}
		completeLast = windowStart == 0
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
			t.partOffset = windowStart
			t.offset = t.partBaseOffset + t.partOffset
			t.unfinishedMidRecord = !precededByNL
			return t, nil, completeLast && len(parts) == 1 && parts[0].Number == 1, nil
		}
		t.partOffset = windowStart + int64(lastNL) + 1
		t.offset = t.partBaseOffset + t.partOffset
		if decodePrimed {
			completeSlice := window[:lastNL+1]
			if !precededByNL {
				// Started mid-line; drop the leading partial line.
				firstNL := bytes.IndexByte(completeSlice, '\n')
				if firstNL >= 0 && firstNL+1 < len(completeSlice) {
					completeSlice = completeSlice[firstNL+1:]
					lastRecs = decodeJSONLLines[T](completeSlice)
				}
			} else {
				lastRecs = decodeJSONLLines[T](completeSlice)
			}
		}
	} else {
		t.offset = t.partBaseOffset
	}

	if !decodePrimed || len(parts) == 1 {
		return t, lastRecs, completeLast && parts[0].Number == 1, nil
	}
	if !completeLast {
		return t, lastRecs, false, nil
	}

	// Read earlier parts backwards within the remaining prime byte budget so
	// cross-part body definitions and pre-attach message IDs are primed.
	remBudget := maxBytes - readFromLast
	completeAll := parts[0].Number == 1
	var earlierChunks [][]T
	for i := len(parts) - 2; i >= 0; i-- {
		if maxBytes > 0 && remBudget <= 0 {
			completeAll = false
			break
		}
		recs, partComplete, readN, rErr := readTailWindow[T](parts[i].Path, remBudget)
		t.bytesRead += readN
		remBudget -= readN
		if rErr != nil {
			completeAll = false
			break
		}
		if len(recs) > 0 {
			earlierChunks = append(earlierChunks, recs)
		}
		if !partComplete {
			completeAll = false
			break
		}
	}
	var all []T
	for i := len(earlierChunks) - 1; i >= 0; i-- {
		all = append(all, earlierChunks[i]...)
	}
	all = append(all, lastRecs...)
	return t, all, completeAll, nil
}

func readTailWindow[T any](path string, maxBytes int64) ([]T, bool, int64, error) {
	f, err := os.Open(path) // #nosec G304 -- capture file path resolved from the debug session dir
	if err != nil {
		return nil, false, 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, false, 0, err
	}
	fileSize := info.Size()
	if fileSize == 0 {
		return nil, true, 0, nil
	}
	windowStart := int64(0)
	if maxBytes > 0 && fileSize > maxBytes {
		windowStart = fileSize - maxBytes
	}
	readStart := windowStart
	hasPrefixByte := windowStart > 0
	if hasPrefixByte {
		readStart = windowStart - 1
	}
	expectedLen := fileSize - readStart
	buf := make([]byte, expectedLen)
	n, err := io.ReadFull(io.NewSectionReader(f, readStart, expectedLen), buf)
	if err != nil {
		return nil, false, int64(n), err
	}
	precededByNL := !hasPrefixByte || buf[0] == '\n'
	window := buf
	if hasPrefixByte {
		window = buf[1:]
	}
	lastNL := bytes.LastIndexByte(window, '\n')
	if lastNL < 0 {
		return nil, windowStart == 0, int64(n), nil
	}
	completeSlice := window[:lastNL+1]
	if !precededByNL {
		firstNL := bytes.IndexByte(completeSlice, '\n')
		if firstNL < 0 || firstNL+1 >= len(completeSlice) {
			return nil, false, int64(n), nil
		}
		completeSlice = completeSlice[firstNL+1:]
	}
	return decodeJSONLLines[T](completeSlice), windowStart == 0, int64(n), nil
}

// Prime reads up to maxBytes of complete JSONL lines immediately preceding the
// tailer's current attach offset without advancing the offset. If the path was
// replaced or truncated since construction, Prime refuses to seed from the new
// file and returns completeScan == false.
func (t *Tailer[T]) Prime(maxBytes int64) ([]T, bool, error) {
	if t.partOffset == 0 {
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
	if (t.fileInfo != nil && !os.SameFile(t.fileInfo, info)) || info.Size() < t.partOffset {
		// File was replaced or truncated between construction and Prime; do not
		// seed seenMsg from the replacement file.
		return nil, false, nil
	}

	windowStart := int64(0)
	if maxBytes > 0 && t.partOffset > maxBytes {
		windowStart = t.partOffset - maxBytes
	}
	readStart := windowStart
	hasPrefixByte := windowStart > 0
	if hasPrefixByte {
		readStart = windowStart - 1
	}
	expectedLen := t.partOffset - readStart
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

	f, err := t.openActivePart()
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
	newerNext, newerBytes, hasNewer := t.nextPart()
	st := PollChunkStatus{FileSize: t.partBaseOffset + info.Size() + newerBytes}
	if (t.fileInfo != nil && !os.SameFile(t.fileInfo, info)) || info.Size() < t.partOffset || info.Size() < t.lastSize {
		t.partOffset = 0
		t.offset = t.partBaseOffset
		t.lastSize = 0
		t.pendingLine = nil
		t.discardingOversized = false
		t.unfinishedMidRecord = false
		st.Reset = true
	}
	t.fileInfo = info
	t.lastSize = info.Size()

	partEnd := info.Size()
	if endOffset >= 0 {
		relEnd := endOffset - t.partBaseOffset
		if relEnd < 0 {
			relEnd = 0
		}
		if relEnd < partEnd {
			partEnd = relEnd
		}
	}
	if t.partOffset >= partEnd {
		if t.partOffset >= info.Size() && hasNewer && (endOffset < 0 || t.offset < endOffset) {
			t.switchPart(newerNext)
			st.Offset = t.offset
			st.More = true
			return nil, st, nil
		}
		st.Offset = t.offset
		return nil, st, nil
	}

	if _, err := f.Seek(t.partOffset, io.SeekStart); err != nil {
		st.Offset = t.offset
		return nil, st, err
	}

	budget := maxBytes
	if rem := partEnd - t.partOffset; rem < budget {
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
						t.partOffset += step
						t.offset = t.partBaseOffset + t.partOffset
						consumed += step
						break
					}
					step := int64(nl + 1)
					t.partOffset += step
					t.offset = t.partBaseOffset + t.partOffset
					consumed += step
					t.discardingOversized = false
					chunk = chunk[nl+1:]
					continue
				}

				nl := bytes.IndexByte(chunk, '\n')
				if nl < 0 {
					step := int64(len(chunk))
					t.partOffset += step
					t.offset = t.partBaseOffset + t.partOffset
					consumed += step
					if len(t.pendingLine)+len(chunk) > lineCap+1 ||
						(len(t.pendingLine)+len(chunk) == lineCap+1 && chunk[len(chunk)-1] != '\r') {
						t.pendingLine = nil
						t.discardingOversized = true
					} else {
						t.pendingLine = append(t.pendingLine, chunk...)
					}
					break
				}

				part := chunk[:nl]
				step := int64(nl + 1)
				t.partOffset += step
				t.offset = t.partBaseOffset + t.partOffset
				consumed += step
				chunk = chunk[nl+1:]

				out = t.appendCompletedLine(out, part, lineCap)
			}
		}

		if readErr == io.EOF {
			hitEOF = true
			break
		}
		if readErr != nil {
			t.bytesRead += consumed
			st.Offset = t.offset
			st.BytesRead = consumed
			return out, st, readErr
		}
		if n == 0 {
			hitEOF = true
			break
		}
	}

	t.bytesRead += consumed
	if t.partOffset >= info.Size() && hasNewer && (endOffset < 0 || t.offset < endOffset) {
		t.switchPart(newerNext)
		st.Offset = t.offset
		st.BytesRead = consumed
		st.More = true
		return out, st, nil
	}
	st.Offset = t.offset
	st.BytesRead = consumed
	st.More = !hitEOF && t.partOffset < partEnd
	return out, st, nil
}

// appendCompletedLine checks the content length before joining the fragments.
// A CR from a split CRLF can be the last byte of the pending fragment.
func (t *Tailer[T]) appendCompletedLine(out []T, part []byte, lineCap int) []T {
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
		return out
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
	return out
}

// PollWithStatus returns newly appended records (following part rollovers in
// order) and reports whether the current part was truncated or replaced (by
// file identity or size shrink) since the last observation.
func (t *Tailer[T]) PollWithStatus() ([]T, bool, error) {
	var all []T
	anyRotated := false
	for {
		recs, rotated, advanced, err := t.pollActivePartOnce()
		if rotated {
			anyRotated = true
			all = nil
		}
		all = append(all, recs...)
		if err != nil {
			return all, anyRotated, err
		}
		if !advanced {
			return all, anyRotated, nil
		}
	}
}

func (t *Tailer[T]) pollActivePartOnce() ([]T, bool, bool, error) {
	f, err := t.openActivePart()
	if os.IsNotExist(err) {
		return nil, false, false, nil
	}
	if err != nil {
		return nil, false, false, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, false, false, err
	}
	rotated := false
	if t.fileInfo != nil && !os.SameFile(t.fileInfo, info) {
		rotated = true
		t.partOffset = 0
		t.offset = t.partBaseOffset
		t.lastSize = 0
		t.pendingLine = nil
		t.discardingOversized = false
		t.unfinishedMidRecord = false
		t.fileInfo = info
	} else if info.Size() < t.partOffset || info.Size() < t.lastSize {
		rotated = true
		t.partOffset = 0 // file was truncated in place
		t.offset = t.partBaseOffset
		t.lastSize = 0
		t.pendingLine = nil
		t.discardingOversized = false
		t.unfinishedMidRecord = false
		t.fileInfo = info
	} else if t.fileInfo == nil {
		t.fileInfo = info
	}
	// Skip reading when no bytes have been appended since the last observation
	// (including when an unchanged unfinished trailing line sits past t.partOffset).
	if info.Size() == t.partOffset || (!rotated && info.Size() == t.lastSize) {
		if info.Size() == t.partOffset {
			if next, _, ok := t.nextPart(); ok {
				t.switchPart(next)
				return nil, rotated, true, nil
			}
		}
		return nil, rotated, false, nil
	}

	if _, err := f.Seek(t.partOffset, io.SeekStart); err != nil {
		return nil, rotated, false, err
	}
	chunk, err := io.ReadAll(f)
	t.bytesRead += int64(len(chunk))
	if err != nil {
		return nil, rotated, false, err
	}
	// Only consume through the last newline; keep any partial tail for next poll.
	lastNL := bytes.LastIndexByte(chunk, '\n')
	if lastNL < 0 {
		// Advance lastSize only after Seek/ReadAll succeeded so failures remain retryable.
		t.lastSize = info.Size()
		return nil, rotated, false, nil
	}
	completeEnd := t.partOffset + int64(lastNL) + 1
	complete := chunk[:lastNL+1]
	if t.unfinishedMidRecord {
		// A newline finally completed the oversized record that started before the
		// attach window. Locate its exact start without replaying earlier records.
		lineStart, err := t.findPrecedingLineStart(f, t.partOffset)
		if err != nil {
			return nil, rotated, false, err
		}
		prefixLen := t.partOffset - lineStart
		if prefixLen > 0 {
			prefix := make([]byte, prefixLen)
			n, err := io.ReadFull(io.NewSectionReader(f, lineStart, prefixLen), prefix)
			t.bytesRead += int64(n)
			if err != nil {
				return nil, rotated, false, err
			}
			complete = append(prefix, complete...)
		}
		t.unfinishedMidRecord = false
	}
	t.lastSize = info.Size()
	t.partOffset = completeEnd
	t.offset = t.partBaseOffset + t.partOffset
	recs := decodeJSONLLines[T](complete)
	if t.partOffset >= info.Size() {
		if next, _, ok := t.nextPart(); ok {
			t.switchPart(next)
			return recs, rotated, true, nil
		}
	}
	return recs, rotated, false, nil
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
