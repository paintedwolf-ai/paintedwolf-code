package bgprocess

import (
	"cmp"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const DefaultRingBufferBytes = 256 << 10

// DefaultTailBytes is the tail a settled command result carries inline.
const DefaultTailBytes = 8192

// OutputChunk is one stdout/stderr slice with a monotonic cursor.
type OutputChunk struct {
	Cursor     int64  `json:"cursor"`
	Stream     string `json:"stream"`
	Text       string `json:"text"`
	HostOrigin bool   `json:"-"`
	// Seq numbers the chunk among all chunks of its session.
	Seq uint64 `json:"-"`
}

// RingBuffer stores recent process output with a byte cap.
type RingBuffer struct {
	mu         sync.Mutex
	chunks     []OutputChunk
	nextCursor int64
	totalBytes int
	maxBytes   int
	truncated  bool
	// evicted is the number of the last chunk dropped.
	evicted uint64
	// screened is the end of the last window screening saw. The buffer keeps
	// everything until screening has seen it.
	screened int64
	sequence *outputSequence
	mono     func() time.Duration
	// lastWrite is when the program last wrote, and nil before it has. Text the
	// host adds is not the program's.
	lastWrite *time.Duration
	// partial holds the incomplete last character of each writer.
	partial map[outputWriter]string
	// closed means the writers have ended.
	closed bool
}

type outputWriter struct {
	stream     string
	hostOrigin bool
}

func newRingBuffer(maxBytes int, sequence *outputSequence, mono func() time.Duration) *RingBuffer {
	return &RingBuffer{maxBytes: maxBytes, sequence: sequence, mono: mono, partial: map[outputWriter]string{}}
}

// Append records process-origin output for stream and returns the chunk start cursor.
func (b *RingBuffer) Append(stream string, p []byte) int64 {
	return b.AppendWithOrigin(stream, p, false)
}

// AppendWithOrigin records output tagged with whether the host generated it. A
// character the write leaves incomplete is held for the writer's next write. A
// closed buffer takes nothing more.
func (b *RingBuffer) AppendWithOrigin(stream string, p []byte, hostOrigin bool) int64 {
	if len(p) == 0 {
		return b.NextCursor()
	}
	writer := outputWriter{stream: stream, hostOrigin: hostOrigin}
	b.sequence.mu.Lock()
	b.mu.Lock()
	if b.closed {
		// Rows already read as the whole output cannot grow.
		end := b.nextCursor
		b.mu.Unlock()
		b.sequence.mu.Unlock()
		slog.Error("process output after its writers ended", "stream", stream, "bytes", len(p))
		return end
	}
	text := b.partial[writer] + string(p)
	whole := len(text) - incompleteRune(text)
	b.partial[writer] = text[whole:]
	start := b.appendLocked(writer, text[:whole])
	if !hostOrigin {
		at := b.mono()
		b.lastWrite = &at
	}
	b.mu.Unlock()
	b.sequence.mu.Unlock()
	return start
}

// Close records the characters still held once the writers have ended, and
// reports whether there were any. The buffer takes nothing after it.
func (b *RingBuffer) Close() bool {
	b.sequence.mu.Lock()
	defer b.sequence.mu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	before := b.nextCursor
	for _, writer := range slices.SortedFunc(maps.Keys(b.partial), func(x, y outputWriter) int {
		return cmp.Compare(x.stream, y.stream)
	}) {
		b.appendLocked(writer, b.partial[writer])
	}
	clear(b.partial)
	b.closed = true
	return b.nextCursor > before
}

// appendLocked numbers and stores a chunk. Callers hold sequence.mu, so a
// reader never sees a later number before an earlier one is stored.
func (b *RingBuffer) appendLocked(writer outputWriter, text string) int64 {
	if text == "" {
		return b.nextCursor
	}
	// Dropping the start of a protected value that no window contained whole
	// would leave its end unrecognizable.
	if b.screened >= b.nextCursor {
		b.evictLocked()
	}
	start := b.nextCursor
	b.nextCursor += int64(len(text))
	b.sequence.last++
	b.chunks = append(b.chunks, OutputChunk{
		Cursor:     start,
		Stream:     writer.stream,
		Text:       text,
		HostOrigin: writer.hostOrigin,
		Seq:        b.sequence.last,
	})
	b.totalBytes += len(text)
	return start
}

// incompleteRune returns how many trailing bytes begin an unfinished character.
func incompleteRune(text string) int {
	for n := 1; n < utf8.UTFMax && n <= len(text); n++ {
		tail := text[len(text)-n:]
		if utf8.RuneStart(tail[0]) {
			if utf8.FullRuneInString(tail) {
				return 0
			}
			return n
		}
	}
	return 0
}

// Head returns the cursor of the oldest retained byte.
func (b *RingBuffer) Head() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.chunks) == 0 {
		return b.nextCursor
	}
	return b.chunks[0].Cursor
}

func (b *RingBuffer) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

func (b *RingBuffer) lastEvicted() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.evicted
}

// unfinished counts the bytes held of incomplete characters, or none when more
// was recorded after next.
func (b *RingBuffer) unfinished(next int64) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.nextCursor != next {
		return 0
	}
	held := 0
	for _, text := range b.partial {
		held += len(text)
	}
	return int64(held)
}

// Overflowing reports whether the next append will evict retained bytes.
func (b *RingBuffer) Overflowing() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.totalBytes > b.maxBytes
}

func (b *RingBuffer) markScreened(through int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.screened = max(b.screened, through)
}

func (b *RingBuffer) evictLocked() {
	for b.totalBytes > b.maxBytes && len(b.chunks) > 0 {
		drop := b.chunks[0]
		b.chunks = b.chunks[1:]
		b.totalBytes -= len(drop.Text)
		b.truncated, b.evicted = true, drop.Seq
	}
}

// ReadSince returns chunks with cursor >= since and the next cursor for polling.
func (b *RingBuffer) ReadSince(since int64) (chunks []OutputChunk, nextCursor int64, truncated bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.chunks {
		if c.Cursor >= since {
			chunks = append(chunks, c)
		}
	}
	return chunks, b.nextCursor, b.truncated
}

// ReadPage returns the next lossless byte page at since. Pages may start and end
// inside buffered chunks. Valid UTF-8 remains rune-aligned.
func (b *RingBuffer) ReadPage(since int64, maxBytes int) (text string, nextCursor, availableThrough, evictedBytes int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	availableThrough = b.nextCursor
	if maxBytes <= 0 || len(b.chunks) == 0 {
		return "", since, availableThrough, 0
	}
	first := b.chunks[0].Cursor
	if since < first {
		evictedBytes = first - since
		since = first
	}
	if since > availableThrough {
		since = availableThrough
	}
	nextCursor = since
	remaining := maxBytes
	var out strings.Builder
	for _, chunk := range b.chunks {
		chunkEnd := chunk.Cursor + int64(len(chunk.Text))
		if chunkEnd <= nextCursor {
			continue
		}
		start := 0
		if nextCursor > chunk.Cursor {
			start = int(nextCursor - chunk.Cursor)
		}
		part := chunk.Text[start:]
		if len(part) > remaining {
			part = safeUTF8Prefix(part, remaining)
		}
		if part == "" {
			break
		}
		out.WriteString(part)
		nextCursor += int64(len(part))
		remaining -= len(part)
		if remaining == 0 {
			break
		}
	}
	return out.String(), nextCursor, availableThrough, evictedBytes
}

func safeUTF8Prefix(text string, maxBytes int) string {
	if maxBytes <= 0 || text == "" {
		return ""
	}
	if len(text) <= maxBytes {
		return text
	}
	if !utf8.ValidString(text) {
		return text[:maxBytes]
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

// NextCursor returns the cursor value for the next append.
func (b *RingBuffer) NextCursor() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.nextCursor
}

// Render preserves adjacent writes so screening can match across boundaries.
func (b *RingBuffer) Render() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return RenderChunks(b.chunks)
}

// Tail returns the newest complete rendered chunks within maxBytes.
func (b *RingBuffer) Tail(maxBytes int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if maxBytes <= 0 {
		maxBytes = DefaultTailBytes
	}
	start := len(b.chunks)
	used := 0
	for start > 0 {
		chunk := b.chunks[start-1]
		need := len(chunk.Stream) + 2 + len(chunk.Text)
		if start < len(b.chunks) {
			need++
		}
		if used > 0 && used+need > maxBytes {
			break
		}
		used += need
		start--
		if used >= maxBytes {
			break
		}
	}
	var out strings.Builder
	for i := start; i < len(b.chunks); i++ {
		if i > start {
			out.WriteByte('\n')
		}
		out.WriteString(b.chunks[i].Stream)
		out.WriteString(": ")
		out.WriteString(b.chunks[i].Text)
	}
	return CutTail(out.String(), maxBytes)
}

// RenderChunks renders an already-selected window.
func RenderChunks(chunks []OutputChunk) string {
	var out strings.Builder
	stream := ""
	for i, chunk := range chunks {
		if i == 0 || chunk.Stream != stream {
			if i > 0 {
				out.WriteString("\n")
			}
			out.WriteString(chunk.Stream + ": ")
			stream = chunk.Stream
		}
		out.WriteString(chunk.Text)
	}
	return out.String()
}

// CutTail keeps the newest maxBytes of screened output.
func CutTail(text string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = DefaultTailBytes
	}
	if len(text) <= maxBytes {
		return text
	}
	cut := len(text) - maxBytes
	for cut < len(text) && !utf8.RuneStart(text[cut]) {
		cut++
	}
	return text[cut:]
}
