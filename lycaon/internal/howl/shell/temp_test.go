package shell

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
)

// peakHost records the most the invocation held at once.
type peakHost struct {
	*testHost
	peak int64
}

func (h *peakHost) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	release, err := h.testHost.Reserve(ctx, root, n)
	h.peak = max(h.peak, h.bytes)
	return release, err
}

// The session holds the configured SQLite ceilings: the temp schema's full
// ceiling only while a statement writes it, then the pages it still holds.
// A temp write past the ceiling is a typed budget limit.
func TestTempStoreChargeFollowsItsCeiling(t *testing.T) {
	const row = 1000
	fill := func(rows int) string {
		return fmt.Sprintf("INSERT INTO temp.t SELECT zeroblob(%d) FROM (WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<%d) SELECT x FROM n)", row, rows)
	}
	held := func(statements ...string) (*peakHost, error) {
		h := &peakHost{testHost: fixtureHost(t)}
		var stderr bytes.Buffer
		_, err := Run(t.Context(), Invocation{Broker: h, Budget: h, OperationID: "temp", Stderr: &stderr, Args: []string{mainPath, strings.Join(statements, ";")}, AdmitWrite: func(context.Context, Write) error { return nil }})
		if err != nil {
			err = fmt.Errorf("%w (%s)", err, stderr.String())
		}
		return h, err
	}
	read, err := held("SELECT count(*) FROM (WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<5000) SELECT x FROM n ORDER BY x DESC)")
	if err != nil || read.peak != sessionBytes {
		t.Fatalf("read statement held %d, want %d: %v", read.peak, sessionBytes, err)
	}
	grown, err := held("CREATE TEMP TABLE t(b)", fill(4000))
	// At its ceiling a session holds exactly sessionCeiling.
	if err != nil || grown.peak != sessionCeiling {
		t.Fatalf("temp write held %d, want %d: %v", grown.peak, sessionCeiling, err)
	}
	// After the write the session keeps the temp pages, so a later write
	// reserves only the growth beyond them and the peak is unchanged.
	again, err := held("CREATE TEMP TABLE t(b)", fill(4000), "SELECT count(*) FROM temp.t", fill(4000))
	if err != nil || again.peak != grown.peak {
		t.Fatalf("second temp write held %d, want %d: %v", again.peak, grown.peak, err)
	}
	spill, err := held("CREATE TEMP TABLE t(b)", fill(tempBytes/row+1))
	if Kind(err) != BudgetExceeded || spill.peak != grown.peak {
		t.Fatalf("temp spill held %d: %v", spill.peak, err)
	}
}

// A write needs room for the temp ceiling before it runs; without it the
// write is a typed budget limit and reads still answer.
func TestTempWriteWithoutRoomIsABudgetLimit(t *testing.T) {
	h := &filled{testHost: fixtureHost(t)}
	var out bytes.Buffer
	r, err := Run(t.Context(), Invocation{Broker: h, Budget: h, OperationID: "temp", Stdout: &out, Args: []string{mainPath, "SELECT 1; CREATE TEMP TABLE t(b)"}, AdmitWrite: func(context.Context, Write) error { return nil }})
	if Kind(err) != BudgetExceeded || r.Status != 1 || out.String() != "1\n" || h.bytes != 0 {
		t.Fatalf("status=%d output=%q retained=%d err=%v", r.Status, out.String(), h.bytes, err)
	}
}

// takenBudget gives released memory to someone else once a write was admitted.
type takenBudget struct {
	held, limit int64
	admitted    bool
}

func (b *takenBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if b.admitted && b.held+n > b.limit {
		return nil, fail(BudgetExceeded, "taken")
	}
	b.held += n
	return func() {
		b.held -= n
		if b.admitted {
			b.limit = b.held
		}
	}, nil
}

// Once a change is saved, nothing the run still has to do can need memory
// that another run may have taken.
func TestSavedChangeNeedsNoMoreMemory(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE saved(n)")
	b := &takenBudget{}
	r, err := Run(t.Context(), Invocation{Args: []string{mainPath, "INSERT INTO saved VALUES(1)"}, Broker: h, Budget: b, OperationID: "write", Stdout: io.Discard, Stderr: io.Discard, AdmitWrite: func(context.Context, Write) error {
		b.admitted, b.limit = true, b.held
		return nil
	}})
	if err != nil || len(r.Commits) != 1 || b.held != 0 {
		t.Fatalf("commits %+v, held %d: %v", r.Commits, b.held, err)
	}
}
