package secretcap

import (
	"net/url"
	"strings"
)

// ReferenceURL checks the literal URL and both percent-decoding conventions.
// When decoding reveals an echo, only the rewritten representation is returned.
func ReferenceURL(raw string, rewrite func(string) string) string {
	safe := rewrite(raw)
	for _, unescape := range []func(string) (string, error){url.PathUnescape, url.QueryUnescape} {
		if decoded, err := unescape(safe); err == nil && decoded != safe {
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
	if len(s.known) == 0 || text == "" {
		return text
	}
	text = base64Run.ReplaceAllStringFunc(text, func(run string) string {
		return rewriteBase64Echo(run, func(yield func(string, string) bool) {
			for binding := range s.known {
				if !yield(binding.id, binding.value) {
					return
				}
			}
		})
	})
	for _, p := range s.exact {
		text = strings.ReplaceAll(text, p.text, p.reference)
	}
	return text
}
