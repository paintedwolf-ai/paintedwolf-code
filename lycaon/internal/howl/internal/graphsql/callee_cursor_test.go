package graphsql

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/evidence"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type calleeLeaseFixture struct {
	fixture
	byCallee map[string][][]any
	pinned   map[string]int
	released map[string]int
}

func (f *calleeLeaseFixture) LoadQuestion(_ context.Context, _ []string, q relation.Question) (relation.Snapshot, bool, error) {
	name := q.Callee
	f.loads++
	rows := slices.Clone(f.byCallee[name])
	snap := relation.Snapshot{
		ID: "gen1",
		Tables: map[string][][]any{
			"calls":    rows,
			"coverage": {{"use.py", "calls", int64(1), int64(1), int64(0)}},
		},
	}
	snap.Retain = func() func() {
		f.pinned[name]++
		return func() {
			f.pinned[name]--
			if f.pinned[name] == 0 {
				f.released[name]++
				clear(rows)
			}
		}
	}
	return snap, true, nil
}

func (*calleeLeaseFixture) TooLarge() error { return nil }

// A live SQLite virtual-table cursor over callee = A fetches one row;
// a statement for B runs and closes; the cursor for A resumes and reads the
// remaining rows intact, then releases both image and source leases on close.
func TestCalleeCursorPinsSnapshotAcrossInterleavedQuery(t *testing.T) {
	f := &calleeLeaseFixture{
		byCallee: map[string][][]any{
			"lib.alpha": {
				{"use.a1", "lib.alpha", "use.py", int64(2), int64(1), "s1", "c1", "d1", int64(10), "return", "python"},
				{"use.a2", "lib.alpha", "use.py", int64(3), int64(1), "s2", "c2", "d1", int64(10), "return", "python"},
				{"use.a3", "lib.alpha", "use.py", int64(4), int64(1), "s3", "c3", "d1", int64(10), "return", "python"},
			},
			"lib.beta": {
				{"use.b1", "lib.beta", "use.py", int64(5), int64(1), "s4", "c4", "d2", int64(10), "return", "python"},
				{"use.b2", "lib.beta", "use.py", int64(6), int64(1), "s5", "c5", "d2", int64(10), "return", "python"},
			},
		},
		pinned:   map[string]int{},
		released: map[string]int{},
	}
	m, c := setup(t, f)
	ctx := t.Context()

	// Statement 1: open cursor over lib.alpha without ORDER BY so SQLite
	// streams directly from the virtual-table cursor across Next calls.
	m.Begin(ctx)
	if _, err := m.Load(ctx, "main", []string{"calls"}, evidence.Scope{Callee: "lib.alpha"}); err != nil {
		t.Fatalf("load alpha: %v", err)
	}
	rowsA, err := c.QueryContext(ctx, "SELECT caller, callee FROM calls WHERE callee = 'lib.alpha'")
	if err != nil {
		t.Fatalf("query alpha: %v", err)
	}
	defer rowsA.Close()
	if !rowsA.Next() {
		t.Fatalf("expected first row for alpha: %v", rowsA.Err())
	}
	var caller, callee string
	if err := rowsA.Scan(&caller, &callee); err != nil {
		t.Fatalf("scan alpha[0]: %v", err)
	}
	gotA := []string{caller + "|" + callee}
	m.End()

	// Statement 2 while rowsA is open: query lib.beta.
	m.Begin(ctx)
	if _, err := m.Load(ctx, "main", []string{"calls"}, evidence.Scope{Callee: "lib.beta"}); err != nil {
		t.Fatalf("load beta: %v", err)
	}
	rowsB, err := c.QueryContext(ctx, "SELECT caller, callee FROM calls WHERE callee = 'lib.beta'")
	if err != nil {
		t.Fatalf("query beta: %v", err)
	}
	defer rowsB.Close()
	var gotB []string
	for rowsB.Next() {
		if err := rowsB.Scan(&caller, &callee); err != nil {
			t.Fatalf("scan beta: %v", err)
		}
		gotB = append(gotB, caller+"|"+callee)
	}
	if err := rowsB.Err(); err != nil {
		t.Fatalf("rowsB err: %v", err)
	}
	if err := rowsB.Close(); err != nil {
		t.Fatalf("close beta: %v", err)
	}
	m.End()

	if f.pinned["lib.alpha"] != 1 || f.released["lib.alpha"] != 0 {
		t.Fatalf("alpha lease dropped while cursor open: pinned=%d released=%d", f.pinned["lib.alpha"], f.released["lib.alpha"])
	}

	// Resume rowsA and read the remaining rows.
	for rowsA.Next() {
		if err := rowsA.Scan(&caller, &callee); err != nil {
			t.Fatalf("scan resumed alpha: %v", err)
		}
		gotA = append(gotA, caller+"|"+callee)
	}
	if err := rowsA.Err(); err != nil {
		t.Fatalf("rowsA err: %v", err)
	}
	if err := rowsA.Close(); err != nil {
		t.Fatalf("close rowsA: %v", err)
	}

	if f.pinned["lib.alpha"] != 0 || f.released["lib.alpha"] != 1 {
		t.Fatalf("alpha lease not released on cursor close: pinned=%d released=%d", f.pinned["lib.alpha"], f.released["lib.alpha"])
	}
	wantA := []string{"use.a1|lib.alpha", "use.a2|lib.alpha", "use.a3|lib.alpha"}
	wantB := []string{"use.b1|lib.beta", "use.b2|lib.beta"}
	if !slices.Equal(gotA, wantA) {
		t.Fatalf("resumed alpha rows=%v want=%v", gotA, wantA)
	}
	if !slices.Equal(gotB, wantB) {
		t.Fatalf("interleaved beta rows=%v want=%v", gotB, wantB)
	}
}
