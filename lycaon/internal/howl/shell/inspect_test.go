package shell

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestInspectAuthority(t *testing.T) {
	h := graphHost(t)
	in := Invocation{Args: []string{mainPath}, Broker: h}
	m, err := Inspect(t.Context(), in)
	if err != nil || m != (Metadata{}) || h.loads != 0 {
		t.Fatalf("fresh %+v %v", m, err)
	}
	if entries, err := os.ReadDir(h.dir); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected files %v %v", entries, err)
	}

	h.facts["coverage"] = nil
	invoke(t, h, "save", 3, "", mainPath, "ATTACH '/db/peer.db' AS peer; CREATE TABLE partial AS SELECT count(*) n FROM peer.calls")
	in.Budget = h
	check := func(generation int64) {
		t.Helper()
		loads := h.loads
		m, err := Inspect(t.Context(), in)
		if err != nil || m.Generation != generation || m.Size <= 0 || m.UpdatedAt.IsZero() || !m.Partial {
			t.Fatalf("existing %+v %v", m, err)
		}
		h.blocked["rootB"] = true
		m, err = Inspect(t.Context(), in)
		if err == nil || m != (Metadata{}) {
			t.Fatalf("revealed historical dependency %+v %v", m, err)
		}
		delete(h.blocked, "rootB")
		if h.loads != loads || h.holds != 0 || h.bytes != 0 {
			t.Fatalf("loads %d -> %d, leases %d bytes %d", loads, h.loads, h.holds, h.bytes)
		}
	}
	check(1)
	invoke(t, h, "drop", 3, "", mainPath, "DROP TABLE partial")
	check(2)
}

type limitBroker struct {
	*testHost
	limit int64
}

func (b limitBroker) Open(ctx context.Context, operand string, ro bool) (*Lease, error) {
	l, err := b.testHost.Open(ctx, operand, ro)
	if err == nil {
		l.Publish = func(ctx context.Context, n int64, commit func() error) error {
			if n > b.limit {
				return ErrQuota
			}
			return commit()
		}
	}
	return l, err
}
func TestPublicationRollbackOnQuota(t *testing.T) {
	h := graphHost(t)
	in := Invocation{Args: []string{mainPath, "CREATE TABLE q(n)"}, Broker: limitBroker{h, 1}, Budget: h, OperationID: "initial", AdmitWrite: func(context.Context, Write) error { return nil }}
	if r, err := Run(t.Context(), in); Kind(err) != BudgetExceeded || len(r.Commits) != 0 || h.ready["rootA"] {
		t.Fatalf("bootstrap %+v %v", r, err)
	}
	invoke(t, h, "initial", 0, "", in.Args...)
	in.Args[1] = "BEGIN;INSERT INTO q VALUES(1);COMMIT"
	in.OperationID = "retry"
	if r, err := Run(t.Context(), in); Kind(err) != BudgetExceeded || len(r.Commits) != 0 {
		t.Fatalf("quota %+v %v", r, err)
	}
	invoke(t, h, "zero", 0, "0\n", mainPath, "SELECT count(*) FROM q")
	r := invoke(t, h, "retry", 0, "", in.Args...)
	if len(r.Commits) != 1 || r.Commits[0].Generation != 2 {
		t.Fatalf("recovered receipt %+v", r)
	}
}

// Whatever a statement was allowed to make can be inspected. A name over the
// limit is refused before it exists, and one that exists anyway is listed and
// can be dropped.
func TestEveryAllowedNameIsListed(t *testing.T) {
	longest, over := strings.Repeat("n", maxObjectName), strings.Repeat("o", maxObjectName+1)
	h := graphHost(t)
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE "+longest+"(n); CREATE TABLE short(n)")
	for _, text := range []string{
		"CREATE TABLE " + over + "(n)",
		"CREATE TABLE " + over + " AS SELECT 1",
		"CREATE VIEW " + over + " AS SELECT 1 AS n",
		"CREATE INDEX " + over + " ON short(n)",
		"ALTER TABLE short RENAME TO " + over,
	} {
		in := transferOwner(h, "refused", mainPath)
		in.Args = append(in.Args, text)
		if r, err := Run(t.Context(), in); Kind(err) != BudgetExceeded || len(r.Commits) != 0 {
			t.Fatalf("%.30s: %v", text, err)
		}
	}
	names := func() []string {
		t.Helper()
		_, names, err := InspectTables(t.Context(), Invocation{Args: []string{mainPath}, Broker: h, Budget: h})
		testutil.FailErr(t, "inspect", err)
		return names
	}
	if got := names(); !slices.Equal(got, []string{longest, "short"}) {
		t.Fatalf("%d names", len(got))
	}
	s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h}, mainPath, false)
	testutil.FailErr(t, "open", err)
	_, err = s.store.c.ExecContext(t.Context(), "ALTER TABLE short RENAME TO "+over+"; UPDATE howl_objects SET name='"+over+"' WHERE name='short'")
	testutil.FailErr(t, "earlier name", err)
	testutil.FailErr(t, "close", s.close(t.Context()))
	if got := names(); !slices.Contains(got, over) {
		t.Fatalf("%d names", len(got))
	}
	invoke(t, h, "drop", 0, "", mainPath, "DROP TABLE "+over)
}
