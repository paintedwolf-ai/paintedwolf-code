package shell

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Model append-only transactions as lists of values grouped by publication.
// Expected rows, RETURNING output and counters come from the retained lists,
// never the database, driver's change counts or implementation savepoint state.
func TestPublicationHistory(t *testing.T) {
	for bits := 0; bits < 16; bits++ {
		t.Run(fmt.Sprintf("%04b", bits), func(t *testing.T) {
			h := fixtureHost(t)
			invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE logbook(n INTEGER PRIMARY KEY)")
			var sql strings.Builder
			var groups [][]int
			insert := func(n int) {
				fmt.Fprintf(&sql, "INSERT INTO logbook VALUES(%d) RETURNING n;", n)
			}
			insert(1)
			groups = append(groups, []int{1})
			if bits&1 != 0 {
				sql.WriteString("BEGIN;")
			} else {
				sql.WriteString("SAVEPOINT outermost;")
			}
			insert(2)
			group := []int{2}
			sql.WriteString("SAVEPOINT mark;")
			insert(3)
			sql.WriteString("SAVEPOINT MARK;")
			insert(4)
			if bits&2 != 0 {
				sql.WriteString("ROLLBACK TO mArk;")
			}
			sql.WriteString("RELEASE mark;")
			insert(5)
			if bits&4 != 0 {
				sql.WriteString("ROLLBACK TO mark;")
			} else {
				group = append(group, 3)
				if bits&2 == 0 {
					group = append(group, 4)
				}
				group = append(group, 5)
			}
			sql.WriteString("RELEASE MARK;")
			insert(6)
			if bits&8 != 0 {
				sql.WriteString("ROLLBACK;")
			} else {
				groups = append(groups, append(group, 6))
				if bits&1 != 0 {
					sql.WriteString("COMMIT;")
				} else {
					sql.WriteString("RELEASE outermost;")
				}
			}
			insert(7)
			groups = append(groups, []int{7})
			sql.WriteString("BEGIN;")
			insert(8)
			insert(1) // conflict after a durable prefix
			var rows strings.Builder
			for _, g := range groups {
				for _, n := range g {
					fmt.Fprintln(&rows, n)
				}
			}
			r := invoke(t, h, "history", 1, rows.String(), mainPath, sql.String())
			if len(r.Commits) != len(groups) {
				t.Fatal(r.Commits)
			}
			for i, c := range r.Commits {
				if c.Generation != int64(i+2) || c.Ordinal != i+1 || c.Partial || !c.AffectedKnown || c.Affected != int64(len(groups[i])) {
					t.Fatal(c)
				}
			}
			retry := invoke(t, h, "history", 1, "", mainPath, sql.String())
			if !slices.Equal(retry.Commits, r.Commits) {
				t.Fatal(retry.Commits)
			}
			invoke(t, h, "verify", 0, rows.String(), "-readonly", mainPath, "SELECT n FROM logbook ORDER BY n")
		})
	}
}

type cancelPublication struct {
	*testHost
	cancel   context.CancelFunc
	after    bool
	attempts int
}

func (b *cancelPublication) Open(ctx context.Context, path string, ro bool) (*Lease, error) {
	l, err := b.testHost.Open(ctx, path, ro)
	if err != nil {
		return nil, err
	}
	l.Publish = func(_ context.Context, _ int64, commit func() error) error {
		b.attempts++
		if b.attempts == 2 {
			if b.after {
				defer b.cancel()
			} else {
				b.cancel()
			}
		}
		return commit()
	}
	return l, nil
}

// Place the interrupt immediately on either side of SQLite's COMMIT. No
// output for the interrupted unit can escape even on a lost acknowledgement.
func TestCancelPublication(t *testing.T) {
	for _, after := range []bool{false, true} {
		h := fixtureHost(t)
		invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE q(n)")
		ctx, cancel := context.WithCancel(t.Context())
		host := &cancelPublication{testHost: h, cancel: cancel, after: after}
		const script = "INSERT INTO q VALUES(1) RETURNING n; BEGIN; INSERT INTO q VALUES(2) RETURNING n; COMMIT; INSERT INTO q VALUES(3);"
		var out bytes.Buffer
		r, err := Run(ctx, Invocation{Args: []string{mainPath, script}, Broker: host, Budget: h, OperationID: "op", Stdout: &out, AdmitWrite: func(context.Context, Write) error { return nil }})
		cancel()
		want := "1\n"
		count := 1
		if after {
			want += "2\n"
			count++
		}
		if Kind(err) != Interrupted || r.Status != 1 || len(r.Commits) != count || out.String() != "1\n" || host.attempts != 2 {
			t.Fatalf("after=%v result=%+v err=%v output=%q attempts=%d", after, r, err, out.String(), host.attempts)
		}
		retry := invoke(t, h, "op", 1, "", mainPath, script)
		if !slices.Equal(retry.Commits, r.Commits) {
			t.Fatal(retry.Commits)
		}
		invoke(t, h, "read", 0, want, "-readonly", mainPath, "SELECT n FROM q ORDER BY n")
		invoke(t, h, "next", 0, "4\n", mainPath, "INSERT INTO q VALUES(4) RETURNING n")
	}
}

func TestRollbackPartialInput(t *testing.T) {
	h := graphHost(t)
	h.facts["coverage"] = nil
	result := invoke(t, h, "nested", 3, "", mainPath, `BEGIN; CREATE TABLE q(x);
       SAVEPOINT a; INSERT INTO q SELECT NOT EXISTS(SELECT 1 FROM calls WHERE caller='unseen');
       ROLLBACK TO a; RELEASE a; INSERT INTO q VALUES(42); COMMIT`)
	if len(result.Commits) != 1 || result.Commits[0].Partial || result.Commits[0].Affected != 1 {
		t.Fatal(result.Commits)
	}
	invoke(t, h, "read", 0, "42\n", "-readonly", mainPath, "SELECT x FROM q")
}

// A transaction SQLite could not end keeps the writer and admits no later
// statement by any way in, so nothing it left behind is published as someone
// else's work.
func TestFailedRollbackHoldsTheWriter(t *testing.T) {
	h := fixtureHost(t)
	ctx := t.Context()
	r, err := OpenSession(ctx, Invocation{Args: []string{mainPath}, Broker: h, Budget: h, OperationID: "rollback", AdmitWrite: func(context.Context, Write) error { return nil }}, false)
	testutil.FailErr(t, "open workspace", err)
	s := r.s
	prepared, err := r.Prepare("SELECT 1")
	testutil.FailErr(t, "prepare", err)
	testutil.FailErr(t, "stage", s.script(ctx, strings.NewReader("BEGIN; CREATE TABLE kept(n);")))
	testutil.FailErr(t, "lose the connection", s.store.c.Close())

	s.rollbackUncommitted(ctx)
	if s.store.writer == nil {
		t.Error("the writer was released while the transaction may be open")
	}
	for way, enter := range map[string]func() error{
		"script":           func() error { return s.script(ctx, strings.NewReader("SELECT 1;")) },
		"dot command":      func() error { return s.script(ctx, strings.NewReader(".tables\n")) },
		"execute":          func() error { _, err := r.Execute("SELECT 1", Parameters{}); return err },
		"prepare":          func() error { _, err := r.Prepare("SELECT 1"); return err },
		"execute prepared": func() error { _, err := prepared.Execute(Parameters{}); return err },
		"host request":     func() error { return r.StageHostRequest(HostRequest{}) },
		"rollback":         r.Rollback,
	} {
		if err := enter(); Kind(err) != Uncertain {
			t.Errorf("%s after a failed rollback = %v, want %s", way, err, Uncertain)
		}
	}
	if err := s.close(ctx); err == nil {
		t.Error("closing hid the lost connection")
	}
	if s.store.writer != nil {
		t.Error("closing kept the writer")
	}
}
