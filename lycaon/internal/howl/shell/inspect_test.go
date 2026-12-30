package shell

import (
	"context"
	"os"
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
	check := func() {
		t.Helper()
		loads := h.loads
		m, err := Inspect(t.Context(), in)
		if err != nil || m.Size <= 0 || m.UpdatedAt.IsZero() {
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
	check()
	invoke(t, h, "drop", 3, "", mainPath, "DROP TABLE partial")
	check()
}

func TestInspectDamagedHistory(t *testing.T) {
	for name, damage := range map[string]string{
		"missing first": "DELETE FROM howl_commits WHERE generation=1",
		"missing last":  "DELETE FROM howl_commits WHERE generation=2",
		"unreadable":    "UPDATE howl_commits SET inputs='{'",
		"host table":    "UPDATE howl_commits SET inputs='{}'",
		"unknown peer":  `UPDATE howl_commits SET inputs='{"rootA":0,"rootB":null}' WHERE generation=1`,
	} {
		t.Run(name, func(t *testing.T) {
			h := graphHost(t)
			invoke(t, h, "save", 0, "", mainPath, "CREATE TABLE t(x); DROP TABLE t")
			in := Invocation{Args: []string{mainPath}, Broker: h, Budget: h}
			ctx := t.Context()
			s, err := openWorkspace(ctx, in, mainPath, false)
			testutil.FailErr(t, "open saved history", err)
			_, err = s.store.c.ExecContext(ctx, damage)
			if closeErr := s.close(ctx); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			if m, err := Inspect(ctx, in); Kind(err) != Recovery || m != (Metadata{}) {
				t.Fatalf("damaged history: %+v %v", m, err)
			}
		})
	}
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
	in := Invocation{Args: []string{mainPath, "CREATE TABLE q(n)"}, Broker: limitBroker{h, 1}, Budget: h, OperationID: "initial"}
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
		"ALTER TABLE main.short RENAME TO [" + over + "];",
	} {
		in := Invocation{Broker: h, Budget: h, OperationID: "refused", Args: []string{mainPath}}
		in.Args = append(in.Args, text)
		if r, err := Run(t.Context(), in); Kind(err) != BudgetExceeded || len(r.Commits) != 0 {
			t.Fatalf("%.30s: %v", text, err)
		}
	}
	invoke(t, h, "listed", 0, longest+"\nshort\n", mainPath, "SELECT name FROM sqlite_schema WHERE name IN ('"+longest+"','short') ORDER BY name")
	s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h}, mainPath, false)
	testutil.FailErr(t, "open", err)
	_, err = s.store.c.ExecContext(t.Context(), "ALTER TABLE short RENAME TO "+over+"; UPDATE main.howl_objects SET name='"+over+"' WHERE name='short'")
	testutil.FailErr(t, "earlier name", err)
	testutil.FailErr(t, "close", s.close(t.Context()))
	invoke(t, h, "earlier", 0, over+"\n", mainPath, "SELECT name FROM sqlite_schema WHERE name='"+over+"'")
	invoke(t, h, "drop", 0, "", mainPath, "DROP TABLE "+over)
}
