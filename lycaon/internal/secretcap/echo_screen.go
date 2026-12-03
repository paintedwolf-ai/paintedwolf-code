package secretcap

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// EchoScreen shares the resolutions of one run across its open response bodies.
// Its zero value is ready for use.
type EchoScreen struct {
	mu    sync.RWMutex
	known map[echoBinding]bool
	echoPatterns
	index *echoIndex
}

type echoPatterns struct {
	exact    []echoSpelling
	embedded []embeddedEcho
}

type echoBinding struct{ id, value string }
type echoSpelling struct{ text, reference string }

func (*EchoScreen) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, "<echo screen>") }

// Add makes newly resolved versions visible on subsequent reads, including bytes
// buffered while deciding a partial match.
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
		ref := secretmatch.ReferenceToken(key.id)
		for _, form := range append(secretmatch.EncodedForms(key.value), key.value) {
			s.exact = append(s.exact, echoSpelling{form, ref})
		}
		for offset := 0; offset < 3; offset++ {
			s.embedded = append(s.embedded, newEmbeddedEcho(key.value, offset))
		}
	}
	if len(s.known) == previous {
		return
	}
	slices.SortFunc(s.exact, func(a, b echoSpelling) int {
		if n := len(b.text) - len(a.text); n != 0 {
			return n
		}
		return strings.Compare(a.reference, b.reference)
	})
	slices.SortFunc(s.embedded, func(a, b embeddedEcho) int { return len(b.bits) - len(a.bits) })
	s.index = indexEchoes(s.echoPatterns)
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
		pending := copy(r.buf, r.buf[r.at:])
		r.buf = slices.Grow(r.buf[:pending], echoChunk)
		n, err := r.source.Read(r.buf[pending : pending+echoChunk])
		r.end, r.at = err, 0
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
		src := r.buf[r.at:]
		candidates := &s.echoPatterns
		if len(src) >= 4 && s.index != nil {
			literal := s.index.literalPrefix(src, len(dst)-written)
			if literal > 0 {
				written += copy(dst[written:], src[:literal])
				r.at += literal
				continue
			}
			candidates = s.index.candidates[echoPair(src[2], src[3])]
		}
		consumed, replacement := candidates.match(src, r.end != nil)
		if consumed == 0 {
			break
		}
		if replacement == "" {
			dst[written] = r.buf[r.at]
			written++
		} else {
			n := copy(dst[written:], replacement)
			written += n
			r.replacement = replacement[n:]
		}
		r.at += consumed
	}
	return written
}

func (s *echoPatterns) match(src []byte, final bool) (int, string) {
	for _, p := range s.exact {
		n := min(len(src), len(p.text))
		if string(src[:n]) != p.text[:n] {
			continue
		}
		if n == len(p.text) {
			return n, p.reference
		}
		if !final {
			return 0, ""
		}
	}
	for _, p := range s.embedded {
		switch n := p.match(src, final); {
		case n > 0:
			return n, executionRedaction
		case n == 0:
			return 0, ""
		}
	}
	return 1, ""
}
