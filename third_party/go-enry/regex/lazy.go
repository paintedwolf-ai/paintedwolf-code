//go:build !oniguruma
// +build !oniguruma

package regex

import (
	"regexp"
	"sync"
)

// Lazy is a regular expression that is compiled at its first use. The data
// package declares hundreds, and most processes that link it use none.
type Lazy struct {
	expr     string
	once     sync.Once
	compiled *regexp.Regexp
}

func (l *Lazy) regexp() *regexp.Regexp {
	l.once.Do(func() { l.compiled = regexp.MustCompile(l.expr) })
	return l.compiled
}

func (l *Lazy) String() string { return l.expr }

func (l *Lazy) Match(b []byte) bool { return l.regexp().Match(b) }

func (l *Lazy) MatchString(s string) bool { return l.regexp().MatchString(s) }

func (l *Lazy) FindAll(b []byte, n int) [][]byte { return l.regexp().FindAll(b, n) }

func (l *Lazy) FindSubmatch(b []byte) [][]byte { return l.regexp().FindSubmatch(b) }

func (l *Lazy) FindStringSubmatch(s string) []string { return l.regexp().FindStringSubmatch(s) }

func (l *Lazy) FindAllSubmatch(b []byte, n int) [][][]byte { return l.regexp().FindAllSubmatch(b, n) }

func (l *Lazy) FindAllStringSubmatch(s string, n int) [][]string {
	return l.regexp().FindAllStringSubmatch(s, n)
}

func (l *Lazy) ReplaceAll(src, repl []byte) []byte { return l.regexp().ReplaceAll(src, repl) }
