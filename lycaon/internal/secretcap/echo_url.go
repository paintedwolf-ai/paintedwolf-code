package secretcap

import (
	"slices"
	"strings"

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
	return s.rewriteField(text, nil)
}

func (s *EchoScreen) rewriteField(text string, found map[string]bool) string {
	if len(s.known) == 0 || text == "" {
		return text
	}
	original := text
	text = base64Run.ReplaceAllStringFunc(text, func(run string) string {
		return rewriteBase64Matches(run, found, func(yield func(string, string) bool) {
			for binding := range s.known {
				if !yield(binding.id, binding.value) {
					return
				}
			}
		})
	})
	for _, p := range s.exact {
		if found != nil && strings.Contains(original, p.text) {
			found[p.reference] = true
		}
		text = strings.ReplaceAll(text, p.text, p.reference)
	}
	return text
}

// ReviewURL identifies the bindings responsible for a refused destination.
func (s *EchoScreen) ReviewURL(raw string) (string, []string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	found := make(map[string]bool)
	safe := ReferenceURL(raw, func(field string) string { return s.rewriteField(field, found) })
	// A raw plus can match one binding literally and another as a space.
	// Rewriting the first match must not hide the second from the refusal.
	if len(found) > 0 && len(found) < len(s.known) {
		path := secretmatch.DecodeURLText(raw, false)
		if path != raw {
			s.rewriteField(path, found)
		}
		if query := secretmatch.DecodeURLText(raw, true); query != path {
			s.rewriteField(query, found)
		}
	}
	refs := make([]string, 0, len(found))
	for ref := range found {
		refs = append(refs, ref)
	}
	slices.Sort(refs)
	return safe, refs
}
