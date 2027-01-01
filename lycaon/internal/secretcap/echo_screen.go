package secretcap

import (
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// EchoScreen shares the resolutions of one run across its open response bodies.
// Its zero value is ready for use.
type EchoScreen struct {
	mu    sync.RWMutex
	known map[echoBinding]bool
	echoSet
}

func (*EchoScreen) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, "<echo screen>") }

// Add makes newly resolved versions, and the texts a call made from them, visible
// on subsequent reads, including bytes buffered while deciding a partial match.
func (s *EchoScreen) Add(r *Resolution) {
	bindings := r.echoBindings()
	if len(bindings) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.known == nil {
		s.known = make(map[echoBinding]bool)
	}
	previous := len(s.known)
	for _, key := range bindings {
		if key.value == "" || s.known[key] {
			continue
		}
		s.known[key] = true
		s.add(key)
	}
	for id, texts := range r.spellings {
		for _, text := range texts {
			if noted := (echoBinding{id, text}); !s.known[noted] {
				s.known[noted] = true
				s.note(id, text)
			}
		}
	}
	if len(s.known) != previous {
		s.ready()
	}
}

// Reader rewrites decoded bytes as they arrive, finishing a held prefix even
// when the source terminates with a transfer error.
func (s *EchoScreen) Reader(source io.Reader) io.Reader {
	return &echoReader{source: source, screen: s}
}

type echoReader struct {
	source      io.Reader
	screen      *EchoScreen
	buf         []byte
	at          int
	replacement string
	end         error
}

func (*echoReader) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, "<screened reader>") }

const echoChunk = 16 * 1024

func (r *echoReader) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	for {
		n := r.release(dst)
		if n != 0 {
			return n, nil
		}
		if r.end != nil {
			return 0, r.end
		}
		// What was passed on last still decides whether a line stands alone.
		context := min(r.at, secretmatch.EscapeContext)
		pending := copy(r.buf, r.buf[r.at-context:])
		r.buf = slices.Grow(r.buf[:pending], echoChunk)
		n, err := r.source.Read(r.buf[pending : pending+echoChunk])
		r.end, r.at = err, context
		r.buf = r.buf[:pending+n]
		if n == 0 && err == nil {
			return 0, nil
		}
	}
}

func (r *echoReader) release(dst []byte) int {
	s := r.screen
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.exact) == 0 {
		n := copy(dst, r.buf[r.at:])
		r.at += n
		return n
	}
	written := copy(dst, r.replacement)
	r.replacement = r.replacement[written:]
	for r.at < len(r.buf) && written < len(dst) {
		literal, step := s.next(r.buf, r.at, len(dst)-written, r.end != nil)
		if literal > 0 {
			written += copy(dst[written:], r.buf[r.at:r.at+literal])
			r.at += literal
			continue
		}
		if step == moreInput {
			break
		}
		if step.replacement == "" {
			step.replacement = string(r.buf[r.at : r.at+step.size])
		}
		n := copy(dst[written:], step.replacement)
		written += n
		r.replacement = step.replacement[n:]
		r.at += step.size
	}
	return written
}
