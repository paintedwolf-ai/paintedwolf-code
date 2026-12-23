package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"

	"github.com/lycaon/lycaon/internal/testutil"
)

type pageWork struct {
	misses, writes int
}

func pages(t *testing.T, s *session) (p pageWork) {
	t.Helper()
	err := s.store.c.Raw(func(conn any) error {
		status := conn.(sqlite.DBStatus)
		var err error
		if p.misses, _, err = status.Status(sqlite.DBStatusCacheMiss, true); err != nil {
			return err
		}
		p.writes, _, err = status.Status(sqlite.DBStatusCacheWrite, true)
		return err
	})
	testutil.FailErr(t, "storage io", err)
	return p
}

// Keep schema, graph and query constant. Increase only the bytes in an
// unrelated user table, then compare cold-open and warm statement I/O.
func TestScopedReadPageWork(t *testing.T) {
	h := graphHost(t)
	ctx := t.Context()
	invoke(t, h, "seed", 0, "", mainPath, `BEGIN;
 CREATE TABLE payload(id INTEGER PRIMARY KEY, data BLOB);
 CREATE TABLE notes(id INTEGER PRIMARY KEY, value TEXT);
 INSERT INTO notes VALUES(7,'kept'); COMMIT;`)
	measure := func() [3]pageWork {
		t.Helper()
		h.loads = 0
		db, err := OpenReader(ctx, Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
		testutil.FailErr(t, "open reader", err)
		defer func() {
			if err := db.Close(); err != nil {
				testutil.FailErr(t, "close", err)
			}
		}()
		var work [3]pageWork
		work[0] = pages(t, db.s)
		if h.loads != 0 || work[0].misses == 0 {
			t.Fatal("invalid open control", h.loads, work[0])
		}
		for i := 1; i < len(work); i++ {
			c, err := db.Execute("SELECT caller FROM calls WHERE path=?", Parameters{Positional: []any{"a.py"}})
			testutil.FailErr(t, "execute", err)
			row, err := c.Next()
			if err != nil || len(row) != 1 || row[0] != "x" {
				t.Fatal(row, err)
			}
			if extra, err := c.Next(); err != nil || extra != nil {
				t.Fatal(extra, err)
			}
			if err := c.Close(); err != nil {
				testutil.FailErr(t, "close", err)
			}
			work[i] = pages(t, db.s)
		}
		return work
	}
	empty := measure()
	const mb = RootBytes/(1<<20) - 2
	fill := fmt.Sprintf("WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<%d) INSERT INTO payload SELECT i,zeroblob(1048576) FROM seq", mb)
	invoke(t, h, "fill", 0, "", mainPath, fill)
	image, err := h.Open(ctx, mainPath, true)
	testutil.FailErr(t, "open", err)
	info, err := os.Stat(image.Path)
	if e := image.Close(); e != nil {
		testutil.FailErr(t, "close", e)
	}
	if err != nil || info.Size() < mb<<20 || info.Size() > RootBytes {
		t.Fatal(info, err)
	}
	full := measure()
	t.Logf("image=%d bytes, (open, first, repeat) pager work empty=%+v full=%+v", info.Size(), empty, full)
	for i, p := range full {
		if p.writes != 0 || empty[i].writes != 0 || p.misses > empty[i].misses+1 {
			t.Fatalf("read I/O amplified at step %d", i)
		}
	}
	// Force SQLITE_FULL against the real page ceiling after a buffered DML
	// result. Neither that row nor the oversized insert can survive rollback.
	var out bytes.Buffer
	const exceed = `BEGIN;INSERT INTO notes VALUES(8,'lost') RETURNING value;
 INSERT INTO payload(data) VALUES(zeroblob(4194304)); COMMIT;`
	r, err := Run(ctx, Invocation{Args: []string{mainPath, exceed}, Budget: h, Broker: h, OperationID: "quota", Binding: "quota-bound", Stdout: &out, AdmitWrite: func(context.Context, Write) error { return nil }})
	var failure *sqlite.Error
	if !errors.As(err, &failure) || failure.Code()&255 != lib.SQLITE_FULL || Kind(err) != BudgetExceeded || len(r.Commits) != 0 || r.Status != 1 || out.Len() != 0 {
		t.Fatalf("quota result %+v err %v cause %v output %q", r, err, failure, out.String())
	}
	invoke(t, h, "verify", 0, fmt.Sprintf("7|kept\n%d\n", mb), "-readonly", mainPath, "SELECT id,value FROM notes; SELECT max(id) FROM payload")
	retry := invoke(t, h, "quota", 0, "8\n", mainPath, "INSERT INTO notes VALUES(8,'new') RETURNING id")
	if len(retry.Commits) != 1 || retry.Commits[0].Generation != 3 {
		t.Fatal(retry.Commits)
	}
}
