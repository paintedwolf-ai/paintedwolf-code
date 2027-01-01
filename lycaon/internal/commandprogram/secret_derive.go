package commandprogram

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// Derive is a mark for the text that build makes from text, whose marks stand
// for secrets. build runs at the program's edge, after the approval.
func (m *SecretMarks) Derive(text string, build func(string) (string, error)) string {
	source := m.Public(text)
	m.mu.Lock()
	defer m.mu.Unlock()
	id := uuid.NewString()
	mark, reference := secretMarkPrefix+uuid.NewString()+"}}", secretmatch.ReferenceToken(id)
	if m.derived == nil {
		m.derived = map[string]secretmatch.DerivedText{}
	}
	m.derived[id] = secretmatch.DerivedText{Source: source, Make: build}
	m.marks[reference], m.references[mark] = mark, reference
	return mark
}

// Encode is Derive for an encoding whose line breaks are its own, not the
// secret's.
func (m *SecretMarks) Encode(text string, build func(string) (string, error)) string {
	mark := m.Derive(text, build)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.encoded == nil {
		m.encoded = map[string]bool{}
	}
	m.encoded[mark] = true
	return mark
}

// DeleteBreaks deletes the bytes of breaks, which are line breaks, from text
// and from what its marks stand for. A secret that has line breaks inside
// fails with refusal: nothing would recognize its joined lines afterwards.
func (m *SecretMarks) DeleteBreaks(text, breaks string, refusal error) string {
	remove := func(text string) string {
		for _, c := range []byte(breaks) {
			text = strings.ReplaceAll(text, string(rune(c)), "")
		}
		return text
	}
	return secretMarkPattern.ReplaceAllStringFunc(remove(text), func(mark string) string {
		m.mu.RLock()
		encoded := m.encoded[mark]
		m.mu.RUnlock()
		return m.Derive(mark, func(value string) (string, error) {
			if !encoded && strings.ContainsAny(strings.TrimRight(value, "\r\n"), breaks) {
				return "", refusal
			}
			return remove(value), nil
		})
	})
}

// MapText writes what each makes of the pieces of r as they arrive. No piece
// cuts a mark.
func (m *SecretMarks) MapText(w io.Writer, r io.Reader, each func(text string) string) error {
	var tail []byte
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		data, keep := slices.Concat(tail, buf[:n]), 0
		if err == nil {
			keep = partialMark(data)
		}
		tail = slices.Clone(data[len(data)-keep:])
		if _, failed := io.WriteString(w, each(string(data[:len(data)-keep]))); failed != nil {
			return failed
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// Derived finds a text that this program made from secrets.
func (m *SecretMarks) Derived(id string) (secretmatch.DerivedText, bool) {
	if m == nil {
		return secretmatch.DerivedText{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	derived, ok := m.derived[id]
	return derived, ok
}

// Shown is text as a person or the model reads it: a derived text appears as
// the secret it is made from, because its own reference ends with the program.
func (m *SecretMarks) Shown(text string) string {
	if !m.Used() {
		return text
	}
	return secretmatch.ReplaceReferenceTokens(m.Public(text), func(id string) string {
		if sources := m.sources(id); len(sources) > 0 {
			id = sources[0]
		}
		return secretmatch.ReferenceToken(id)
	})
}

// sources lists the stored secrets that the reference id stands for.
func (m *SecretMarks) sources(id string) []string {
	derived, ok := m.Derived(id)
	if !ok {
		return []string{id}
	}
	var ids []string
	for _, from := range secretmatch.ReferenceIDs(derived.Source) {
		for _, source := range m.sources(from) {
			if !slices.Contains(ids, source) {
				ids = append(ids, source)
			}
		}
	}
	return ids
}

// CompareWith sets what answers comparisons for the program's commands.
func (m *SecretMarks) CompareWith(compare SecretComparison) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.comparison = compare
}

// Comparison answers whether texts are equal once their secrets are in them.
func (m *SecretMarks) Comparison() SecretComparison {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.comparison
}

// PlainStart reads a stream up to its first mark, where it ends.
type PlainStart struct {
	r       io.Reader
	pending []byte
	err     error
	// Found reports that a mark ended it; Rest then begins with that mark.
	Found bool
}

// NewPlainStart reads r up to its first mark.
func NewPlainStart(r io.Reader) *PlainStart { return &PlainStart{r: r} }

// Rest is what follows the plain start.
func (s *PlainStart) Rest() io.Reader { return io.MultiReader(bytes.NewReader(s.pending), s.r) }

func (s *PlainStart) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		ready := len(s.pending)
		at := secretMarkPattern.FindIndex(s.pending)
		switch {
		case at != nil:
			ready = at[0]
		case s.err == nil:
			ready -= partialMark(s.pending)
		}
		if ready > 0 {
			n := copy(p, s.pending[:ready])
			s.pending = s.pending[n:]
			return n, nil
		}
		if at != nil {
			s.Found = true
			return 0, io.EOF
		}
		if s.err != nil {
			return 0, s.err
		}
		buf := make([]byte, 32<<10)
		n, err := s.r.Read(buf)
		s.pending, s.err = append(slices.Clone(s.pending), buf[:n]...), err
	}
}
