package declindex

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

var (
	defaultDeclMatcherOnce sync.Once
	defaultDeclMatcher     *secretmatch.Matcher
)

func defaultSecretMatcher() *secretmatch.Matcher {
	defaultDeclMatcherOnce.Do(func() {
		if m, err := secretmatch.BuildMatcher(); err == nil {
			defaultDeclMatcher = m
		}
	})
	return defaultDeclMatcher
}

// SetSecretMatcher installs the host's secret matcher for screening all text
// persisted to declaration stores (including WAL writes).
func (m *Manager) SetSecretMatcher(matcher *secretmatch.Matcher) {
	if m == nil {
		return
	}
	m.secretMatcher.Store(matcher)
}

func (m *Manager) matcher() *secretmatch.Matcher {
	if m != nil {
		if matcher := m.secretMatcher.Load(); matcher != nil {
			return matcher
		}
	}
	return defaultSecretMatcher()
}

func (m *Manager) screenFunc(ctx context.Context) func(string) string {
	return screenFuncFor(ctx, m.matcher())
}

func defaultScreenFunc(ctx context.Context) func(string) string {
	return screenFuncFor(ctx, defaultSecretMatcher())
}

func screenFuncFor(ctx context.Context, matcher *secretmatch.Matcher) func(string) string {
	if matcher == nil {
		return nil
	}
	return func(s string) string {
		if s == "" {
			return s
		}
		return matcher.RedactString(ctx, s)
	}
}

func screenString(screen func(string) string, s string) string {
	if screen == nil || s == "" {
		return s
	}
	return screen(s)
}
