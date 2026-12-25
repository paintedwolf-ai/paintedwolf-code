// Package tsparsetest counts tree-sitter parses by operation and runs code
// inside one.
package tsparsetest

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/odvcencio/gotreesitter"
)

// Counter counts parses under an operation of its own. The zero value is ready.
type Counter struct {
	once      sync.Once
	operation string
}

// Count makes the parses run under the returned context count here.
func (c *Counter) Count(ctx context.Context) context.Context {
	return workcount.Operation(ctx, c.label())
}

// Load returns the parses counted so far.
func (c *Counter) Load() uint64 {
	return uint64(Total(c.label())) //nolint:gosec // a count is never negative
}

func (c *Counter) label() string {
	c.once.Do(func() { c.operation = uuid.NewString() })
	return c.operation
}

// Parses returns the parses of lang counted under operation.
func Parses(operation string, lang *gotreesitter.Language) int64 {
	return tsparse.Parses.Count(tsparse.ParseKey(operation, lang))
}

// Total returns the parses of every grammar counted under operation.
func Total(operation string) int64 {
	prefix := tsparse.ParseKey(operation, &gotreesitter.Language{})
	var total int64
	for key, n := range workcount.Snapshot()["tree_sitter_parses"] {
		if strings.HasPrefix(key, prefix) {
			total += n
		}
	}
	return total
}

// AtStart runs fn as each parse of lang begins, until the test ends. The
// parser creates its grammar's scanner there. Grammars are shared by the
// process, so tests that use it must not run in parallel.
func AtStart(t testing.TB, lang *gotreesitter.Language, fn func()) {
	t.Helper()
	previous := lang.ExternalScanner
	lang.ExternalScanner = startingScanner{previous, fn}
	t.Cleanup(func() { lang.ExternalScanner = previous })
}

// startingScanner scans as the grammar's own scanner does; a grammar without
// one has no external tokens to scan.
type startingScanner struct {
	gotreesitter.ExternalScanner
	start func()
}

func (s startingScanner) Create() any {
	s.start()
	if s.ExternalScanner == nil {
		return nil
	}
	return s.ExternalScanner.Create()
}

func (s startingScanner) Destroy(payload any) {
	if s.ExternalScanner != nil {
		s.ExternalScanner.Destroy(payload)
	}
}

func (s startingScanner) Serialize(payload any, buf []byte) int {
	if s.ExternalScanner == nil {
		return 0
	}
	return s.ExternalScanner.Serialize(payload, buf)
}

func (s startingScanner) Deserialize(payload any, buf []byte) {
	if s.ExternalScanner != nil {
		s.ExternalScanner.Deserialize(payload, buf)
	}
}

func (s startingScanner) Scan(payload any, lexer *gotreesitter.ExternalLexer, valid []bool) bool {
	return s.ExternalScanner != nil && s.ExternalScanner.Scan(payload, lexer, valid)
}
