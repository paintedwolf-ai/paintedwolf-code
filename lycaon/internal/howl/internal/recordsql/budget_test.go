package recordsql

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

type rowBudget struct {
	held, limit int64
}

var errRowBudget = errors.New("no room")

func (b *rowBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if b.held+n > b.limit {
		return nil, errRowBudget
	}
	b.held += n
	return func() { b.held -= n }, nil
}

// A join that gives the reader a new argument for each outer row keeps every
// answer until the statement ends.
func TestRowsAStatementKeepsAreChargedUntilItEnds(t *testing.T) {
	const size = 1000
	text := strings.Repeat("x", size)
	readers := &recordrelations.Readers{ObservationLines: func(_ context.Context, req recordrelations.Request) ([]recordrelations.ObservationLinesRow, []recordrelations.Incomplete, error) {
		handle, _ := req.Equal["handle_id"].(string)
		return []recordrelations.ObservationLinesRow{{HandleId: handle, LineNo: 1, Text: text}}, nil, nil
	}}
	m, c := openRecordsWithReaders(t, readers)
	const join = "WITH h(id) AS (VALUES('a'),('b'),('c')) SELECT count(l.text) FROM h JOIN observation_lines l ON l.handle_id=h.id"
	read := func(b *rowBudget) (int64, error) {
		m.SetBudget(b)
		m.Begin(t.Context())
		defer m.End()
		var n int
		err := c.QueryRowContext(t.Context(), join).Scan(&n)
		return b.held, err
	}
	roomy := &rowBudget{limit: 1 << 20}
	held, err := read(roomy)
	testutil.FailErr(t, "join with room", err)
	if held < 3*size || roomy.held != 0 {
		t.Fatalf("held %d bytes during the statement and %d after it, want at least %d and none", held, roomy.held, 3*size)
	}
	tight := &rowBudget{limit: 2 * size}
	if _, err := read(tight); err == nil || !errors.Is(m.failure, errRowBudget) || tight.held != 0 {
		t.Fatalf("join without room: err=%v failure=%v held=%d, want the budget's refusal and nothing held", err, m.failure, tight.held)
	}
}
