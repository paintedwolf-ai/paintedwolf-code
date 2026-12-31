package declindex

import (
	"cmp"
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// ErrSecretMatcherUnavailable reports that declaration persistence refused a
// write because secret screening rules are not loaded.
var ErrSecretMatcherUnavailable = errors.New("sourcecatalog: declaration secret screener unavailable")

// SetSecretMatcher installs the host's secret matcher for screening all text
// persisted to declaration stores (including WAL writes).
func (m *Manager) SetSecretMatcher(matcher *secretmatch.Matcher) {
	if m == nil {
		return
	}
	m.secretMatcher.Store(matcher)
}

// ReleaseSecretMatcher clears matcher if it is still installed.
func (m *Manager) ReleaseSecretMatcher(matcher *secretmatch.Matcher) {
	if m == nil {
		return
	}
	m.secretMatcher.CompareAndSwap(matcher, nil)
}

func (m *Manager) screenFunc(ctx context.Context) (func(string) string, error) {
	if m == nil {
		return nil, ErrSecretMatcherUnavailable
	}
	matcher := m.secretMatcher.Load()
	if matcher == nil {
		return nil, cmp.Or(m.secretMatcherErr, ErrSecretMatcherUnavailable)
	}
	return func(s string) string {
		if s == "" {
			return s
		}
		return matcher.RedactString(ctx, s)
	}, nil
}

func screenString(screen func(string) string, s string) string {
	if screen == nil || s == "" {
		return s
	}
	return screen(s)
}
