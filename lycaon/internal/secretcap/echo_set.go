package secretcap

import (
	"cmp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// echoSet is what every screen of resolved values looks for: each value, the
// single lines of one that secretmatch hides, every spelling of either, and what
// base64 makes of either inside a longer text.
type echoSet struct {
	echoPatterns
	index *echoIndex
}

type echoPatterns struct {
	exact    []echoSpelling
	embedded []embeddedEcho
}

// echoSpelling is a text to hide. Only the spelling of a whole value has a
// reference, and a line counts only where it stands alone.
type echoSpelling struct {
	text, reference string
	line            bool
}

type echoBinding struct{ id, value string }

func (s *echoSet) add(key echoBinding) {
	if key.value == "" {
		return
	}
	s.spell(key.value, secretmatch.ReferenceToken(key.id), false)
	for _, line := range secretmatch.ManagedLines(key.value) {
		s.spell(line, "", true)
	}
}

func (s *echoSet) spell(text, reference string, line bool) {
	for _, form := range append(secretmatch.EncodedForms(text), text) {
		s.exact = append(s.exact, echoSpelling{form, reference, line})
	}
	for offset := range 3 {
		s.embedded = append(s.embedded, newEmbeddedEcho(text, offset))
	}
}

// note adds a text that this host made from a value and knows by its place.
func (s *echoSet) note(id, text string) {
	s.exact = append(s.exact, echoSpelling{text: text, reference: secretmatch.ReferenceToken(id)})
}

// ready orders the patterns, so that the longest spelling at a place wins.
func (s *echoSet) ready() {
	slices.SortFunc(s.exact, func(a, b echoSpelling) int {
		// Among equal texts, one that a reference can replace comes first.
		return cmp.Or(cmp.Compare(len(b.text), len(a.text)), cmp.Compare(a.text, b.text), cmp.Compare(len(b.reference), len(a.reference)), cmp.Compare(a.reference, b.reference))
	})
	slices.SortStableFunc(s.embedded, func(a, b embeddedEcho) int { return cmp.Compare(len(b.bits), len(a.bits)) })
	s.index = indexEchoes(s.echoPatterns)
}

// echoStep is what the walk does at one position: pass size bytes on, or hide
// them behind replacement. Size zero asks for more input.
type echoStep struct {
	size        int
	replacement string
}

var moreInput = echoStep{}

// match decides the position at of buf, whose bytes before at are context only.
func (p *echoPatterns) match(buf []byte, at int, final bool) echoStep {
	src := buf[at:]
	switch size, whole := referenceAt(src); {
	case whole:
		return echoStep{size: size}
	case size > 0 && !final:
		return moreInput
	}
	for _, e := range p.exact {
		n := min(len(src), len(e.text))
		if string(src[:n]) != e.text[:n] {
			continue
		}
		if n < len(e.text) {
			if !final {
				return moreInput
			}
			continue
		}
		if e.line {
			if n == len(src) && !final {
				return moreInput
			}
			from := max(0, at-secretmatch.EscapeContext)
			to := min(len(buf), at+n+1)
			if !secretmatch.StandsAlone(string(buf[from:to]), at-from, at-from+n) {
				continue
			}
		}
		return echoStep{n, cmp.Or(e.reference, executionRedaction)}
	}
	for _, e := range p.embedded {
		switch n := e.match(src, final); {
		case n > 0:
			return echoStep{n, executionRedaction}
		case n == 0:
			return moreInput
		}
	}
	return echoStep{size: 1}
}

// referenceForm is a reference in which every 0 stands for any hex digit.
var referenceForm = secretmatch.ReferenceToken("00000000-0000-0000-0000-000000000000")

// referenceAt reports how much of a reference src begins with, and whether it
// is whole. A reference says nothing of a value and passes unchanged.
func referenceAt(src []byte) (size int, whole bool) {
	for size < len(src) && size < len(referenceForm) {
		want, got := referenceForm[size], src[size]
		if want != got && !(want == '0' && (got >= '0' && got <= '9' || got >= 'a' && got <= 'f')) {
			return 0, false
		}
		size++
	}
	return size, size == len(referenceForm)
}

// next is match for the patterns that can start at this position, after the
// bytes before it, at most limit, at which none can.
func (s *echoSet) next(buf []byte, at, limit int, final bool) (literal int, step echoStep) {
	patterns := &s.echoPatterns
	if src := buf[at:]; len(src) >= 4 && s.index != nil {
		if literal = s.index.literalPrefix(src, limit); literal > 0 {
			return literal, echoStep{}
		}
		patterns = s.index.candidates[echoPair(src[2], src[3])]
	}
	return 0, patterns.match(buf, at, final)
}

// hiddenPlace is a part of a text and what the screen shows in its stead.
type hiddenPlace struct {
	start, end int
	shown      string
}

// hidden lists, in order, what the screen hides of a complete text.
func (s *echoSet) hidden(text string) []hiddenPlace {
	if len(s.exact) == 0 {
		return nil
	}
	var places []hiddenPlace
	buf := []byte(text)
	for at := 0; at < len(buf); {
		literal, step := s.next(buf, at, len(buf)-at, true)
		if literal > 0 {
			at += literal
			continue
		}
		if step.replacement != "" {
			places = append(places, hiddenPlace{at, at + step.size, step.replacement})
		}
		at += step.size
	}
	return places
}

func (s *echoSet) rewrite(text string) string {
	places := s.hidden(text)
	if len(places) == 0 {
		return text
	}
	var out strings.Builder
	at := 0
	for _, place := range places {
		out.WriteString(text[at:place.start])
		out.WriteString(place.shown)
		at = place.end
	}
	out.WriteString(text[at:])
	return out.String()
}
