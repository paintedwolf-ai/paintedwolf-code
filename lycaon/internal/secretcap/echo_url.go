package secretcap

import (
	"slices"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// ReferenceURL checks the literal URL and both percent-decoding conventions.
// When decoding reveals an echo, only the rewritten representation is returned.
func ReferenceURL(raw string, rewrite func(string) string) string {
	safe := rewrite(raw)
	for _, query := range []bool{false, true} {
		if decoded := secretmatch.DecodeURLText(safe, query); decoded != safe {
			if screened := rewrite(decoded); screened != decoded {
				safe = screened
			}
		}
	}
	return safe
}

// ReferenceEchoes screens a complete diagnostic or response field with all
// versions encountered by this run, including older versions of the same ID.
func (s *EchoScreen) ReferenceEchoes(text string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rewrite(text)
}

// ScreenableEnd returns where text, which was cut off at its end, has to stop: at
// end, or before a binding that end would split or the cut left unfinished.
func (s *EchoScreen) ScreenableEnd(text string, end int) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.exact) == 0 {
		return end
	}
	buf := []byte(text)
	for at := 0; at < end; {
		literal, step := s.next(buf, at, end-at, false)
		switch {
		case literal > 0:
			at += literal
		case step == moreInput || at+step.size > end:
			return at
		default:
			at += step.size
		}
	}
	return end
}

// attribute adds to found every binding that text holds, also one that another
// binding hides in the rewritten text.
func (s *EchoScreen) attribute(text string, found map[string]bool) {
	for key := range s.known {
		if ref := secretmatch.ReferenceToken(key.id); !found[ref] {
			var one echoSet
			one.add(key)
			one.ready()
			if len(one.hidden(text)) > 0 {
				found[ref] = true
			}
		}
	}
}

// ReviewURL identifies the bindings responsible for a refused destination.
func (s *EchoScreen) ReviewURL(raw string) (string, []string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	found := make(map[string]bool)
	safe := ReferenceURL(raw, func(field string) string {
		s.attribute(field, found)
		return s.rewrite(field)
	})
	// A raw plus can match one binding literally and another as a space.
	// Rewriting the first match must not hide the second from the refusal.
	if len(found) > 0 && len(found) < len(s.known) {
		path := secretmatch.DecodeURLText(raw, false)
		if path != raw {
			s.attribute(path, found)
		}
		if query := secretmatch.DecodeURLText(raw, true); query != path {
			s.attribute(query, found)
		}
	}
	refs := make([]string, 0, len(found))
	for ref := range found {
		refs = append(refs, ref)
	}
	slices.Sort(refs)
	return safe, refs
}
