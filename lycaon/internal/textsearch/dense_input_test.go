package textsearch

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

var errReadTooFar = errors.New("scan read past its bound")

// repeatedLines never ends: it fails the scan instead once it has served limit
// buffers. onRead runs before each buffer.
type repeatedLines struct {
	line   string
	limit  int
	served int
	onRead func(served int)
}

func (r *repeatedLines) Read(p []byte) (int, error) {
	if r.onRead != nil {
		r.onRead(r.served)
	}
	if r.served >= r.limit {
		return 0, errReadTooFar
	}
	r.served++
	n := 0
	for n+len(r.line) <= len(p) {
		n += copy(p[n:], r.line)
	}
	return n, nil
}

// A file in which every line matches costs one buffer when a match count
// bounds it, whatever its size.
func TestMatchCountBoundsWorkOnADenseFile(t *testing.T) {
	for _, dialect := range []Dialect{Fixed, RE2, Basic} {
		m, err := Compile(t.Context(), Spec{Patterns: []string{"hit"}, Dialect: dialect}, catalogLimits(t))
		testutil.FailErr(t, "compile pattern", err)
		for _, around := range []int{0, 2} {
			input := &repeatedLines{line: "hit\n", limit: 1}
			yielded := 0
			selected, err := ScanReader(t.Context(), input, 0, nil, m, ScanOptions{MaxSelected: 7, Before: around, After: around}, func(Line) error {
				yielded++
				return nil
			})
			if err != nil || selected != 7 || yielded != 7+around {
				t.Fatalf("%s with %d lines around: selected %d, yielded %d, err %v", dialect, around, selected, yielded, err)
			}
		}
	}
}

// A search that is busy inside one file ends when its caller leaves, whether
// or not its lines match.
func TestCancellationEndsAScanInsideAFile(t *testing.T) {
	m, err := Compile(t.Context(), Spec{Patterns: []string{"hit"}, Dialect: Fixed}, catalogLimits(t))
	testutil.FailErr(t, "compile pattern", err)
	for _, line := range []string{"hit\n", "other\n"} {
		ctx, cancel := context.WithCancel(t.Context())
		input := &repeatedLines{line: line, limit: 4, onRead: func(served int) {
			if served == 2 {
				cancel()
			}
		}}
		_, err := ScanReader(ctx, input, 0, nil, m, ScanOptions{MaxSelected: -1}, func(Line) error { return nil })
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("scan of %q after cancellation: %v", line, err)
		}
	}
}
