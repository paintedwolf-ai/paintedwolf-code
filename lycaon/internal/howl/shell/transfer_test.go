package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"

	"github.com/lycaon/lycaon/internal/testutil"
)

func transferOwner(h *testHost, op, path string) Invocation {
	return Invocation{Broker: h, Budget: h, OperationID: op, Args: []string{path}, AdmitWrite: func(context.Context, Write) error { return nil }}
}

func TestTableHandoff(t *testing.T) {
	h := graphHost(t)
	key := [32]byte{1, 2, 3}
	invoke(t, h, "seed", 0, "", mainPath, `
 BEGIN;
 CREATE TABLE queue(id INTEGER PRIMARY KEY AUTOINCREMENT,n TEXT UNIQUE,value,created TIMESTAMP,nlen AS(length(n)));
 CREATE INDEX reviewer ON queue(value);
 INSERT INTO queue VALUES (1,'José',x'00ff','2024-01-01'),(3,NULL,NULL,NULL),(8,'drop',1,'old');
 DELETE FROM queue WHERE id=8;
 CREATE TABLE private_notes AS SELECT 'excluded-content' AS note;
 COMMIT;`)
	var image bytes.Buffer
	tfr, err := Export(t.Context(), transferOwner(h, "export", mainPath), "queue", &image, key)
	if err != nil || !strings.HasPrefix(image.String(), "SQLite format 3") || strings.Contains(image.String(), "excluded-content") || strings.Contains(image.String(), tfr.RootID) || tfr.Generation != 1 {
		t.Fatalf("export %+v %v", tfr, err)
	}
	corrupted := bytes.Clone(image.Bytes())
	corrupted[0]++
	described := bytes.Clone(image.Bytes())
	described[len(described)-40]++
	longer := bytes.Clone(image.Bytes())
	longer[len(longer)-1]++
	for _, data := range [][]byte{corrupted, described, longer, image.Bytes()[1:], image.Bytes()[:image.Len()-1], nil} {
		r, err := Import(t.Context(), transferOwner(h, "deny", peer), bytes.NewReader(data), key, 0)
		if err == nil || len(r.Commits) > 0 {
			t.Fatalf("unverified import %+v", r)
		}
	}
	rejected := func(gen int64, id string, key [32]byte) {
		t.Helper()
		r, err := Import(t.Context(), transferOwner(h, id, peer), bytes.NewReader(image.Bytes()), key, gen)
		if err == nil || len(r.Commits) > 0 {
			t.Fatalf("forbidden import %+v", r)
		}
	}
	rejected(0, "another chat", [32]byte{3, 2, 1})
	h.blocked["rootA"] = true
	rejected(0, "revoked", key)
	h.blocked["rootA"] = false
	invoke(t, h, "other", 0, "", peer, "CREATE TABLE existing(x)")
	rejected(0, "stale", key)
	r, err := Import(t.Context(), transferOwner(h, "ok", peer), bytes.NewReader(image.Bytes()), key, 1)
	if err != nil || len(r.Commits) != 1 || r.Commits[0].Generation != 2 {
		t.Fatalf("import %+v %v", r, err)
	}
	rejected(2, "collision", key)
	invoke(t, h, "check", 0, "1|José|blob|00FF|2024-01-01|4\n3||null|||\n9\n", peer, "SELECT id,n,typeof(value),hex(value),+created,nlen FROM queue INDEXED BY reviewer ORDER BY id; INSERT INTO queue(n) VALUES('new') RETURNING id")
	h.blocked["rootA"] = true
	invoke(t, h, "hidden", 1, "", peer, "SELECT count(*) FROM queue")
}

// Every table that cannot be exported has its own reason, so the caller never
// mistakes a refusal for a failure to read the database.
func TestRefusedExportHasAReason(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "seed", 0, "", mainPath, `
 BEGIN;
 CREATE TABLE parent(id INTEGER PRIMARY KEY);
 CREATE TABLE child(id INTEGER PRIMARY KEY,p REFERENCES parent(id));
 CREATE TABLE payload AS SELECT zeroblob(8388609) AS v;
 COMMIT;`)
	for table, want := range map[string]ErrorKind{"absent": UnknownObject, "calls": Unsupported, "child": Unsupported, "payload": BudgetExceeded} {
		var image bytes.Buffer
		_, err := Export(t.Context(), transferOwner(h, "export-"+table, mainPath), table, &image, [32]byte{1})
		if Kind(err) != want || image.Len() != 0 {
			t.Errorf("%s: %v, want kind %v, %d bytes", table, err, want, image.Len())
		}
	}
}

func TestCheckpointRestore(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "seed", 0, "", mainPath, `
 BEGIN;
 CREATE TABLE queue(id INTEGER PRIMARY KEY,n,note);
 CREATE INDEX on_n ON queue(n);
 INSERT INTO queue VALUES(3,1,'precious');
 COMMIT;`)
	seen := false
	owner := transferOwner(h, "destructive", mainPath)
	owner.Args = append(owner.Args, "DROP TABLE IF EXISTS queue")
	owner.AdmitWrite = func(ctx context.Context, w Write) error {
		if !w.Destructive || w.PriorRows["queue"] != 1 || w.Generation != 1 || w.Digest == "" {
			t.Fatalf("unreviewed %+v", w)
		}
		seen = true
		return context.Canceled
	}
	if r, err := Run(t.Context(), owner); err == nil || !seen || len(r.Commits) != 0 {
		t.Fatalf("refusal %+v %v", r, err)
	}
	invoke(t, h, "retained", 0, "precious\n", mainPath, "SELECT note FROM queue")
	invoke(t, h, "drop", 0, "", mainPath, "BEGIN; UPDATE queue SET note='changed'; DROP TABLE queue; COMMIT;")
	invoke(t, h, "missing", 1, "", mainPath, "SELECT note FROM queue")
	invoke(t, h, "later", 0, "", mainPath, "CREATE TABLE other(x)")
	if r, err := Restore(t.Context(), transferOwner(h, "stale", mainPath), 2); err == nil || len(r.Commits) != 0 {
		t.Fatalf("stale restore %+v", r)
	}
	r, err := Restore(t.Context(), transferOwner(h, "restore", mainPath), 3)
	if err != nil || len(r.Commits) != 1 || r.Commits[0].Generation != 4 {
		t.Fatalf("restore %+v %v", r, err)
	}
	invoke(t, h, "recovered", 0, "3|1|precious\n0\n", mainPath, "SELECT * FROM queue INDEXED BY on_n; SELECT count(*) FROM other")
	if r, err := Restore(t.Context(), transferOwner(h, "replay", mainPath), 4); err == nil || len(r.Commits) != 0 {
		t.Fatalf("reused checkpoint %+v", r)
	}
}

func TestCheckpointTierAndCascades(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "seed-fk", 0, "", mainPath, `
 BEGIN;
 CREATE TABLE parent(id INTEGER PRIMARY KEY AUTOINCREMENT,n TEXT);
 CREATE TABLE child(id INTEGER PRIMARY KEY,p REFERENCES parent(id) ON DELETE CASCADE);
 INSERT INTO parent(n) VALUES('ok');
 INSERT INTO child VALUES(4,1);
 COMMIT;`)
	invoke(t, h, "cascade", 0, "0\n", mainPath, "DELETE FROM parent; SELECT count(*) FROM child")
	if r, err := Restore(t.Context(), transferOwner(h, "revert", mainPath), 2); err != nil || len(r.Commits) != 1 {
		t.Fatalf("cascade recovery %+v %v", r, err)
	}
	invoke(t, h, "reopened", 0, "4|ok\n", mainPath, "SELECT child.id,parent.n FROM child JOIN parent ON parent.id=child.p")
	invoke(t, h, "big", 0, "", mainPath, "CREATE TABLE payload AS SELECT zeroblob(8388609) AS v")
	var b bytes.Buffer
	if _, err := Export(t.Context(), transferOwner(h, "too-big", mainPath), "payload", &b, [32]byte{1}); err == nil || b.Len() != 0 {
		t.Fatal("oversized portable output")
	}
	invoke(t, h, "remove", 0, "", mainPath, "DELETE FROM payload")
	if r, err := Restore(t.Context(), transferOwner(h, "repair", mainPath), 5); err != nil || len(r.Commits) != 1 {
		t.Fatalf("large checkpoint %+v %v", r, err)
	}
	invoke(t, h, "verify", 0, "8388609\n", mainPath, "SELECT length(v) FROM payload")
}

func TestCheckpointIdentity(t *testing.T) {
	for _, mutation := range []string{"", "c0=1", "c0=x'31'", "rowid=8"} {
		h := graphHost(t)
		invoke(t, h, "prepare", 0, "", mainPath, `BEGIN; CREATE TABLE q(v,score REAL); CREATE UNIQUE INDEX by_value ON q(v); INSERT INTO q(rowid,v,score) VALUES(7,'1',-1.5),(40,NULL,2); COMMIT;`)
		invoke(t, h, "discard", 0, "", mainPath, "CREATE TEMP TABLE q(v); DROP TABLE main.q")
		in := transferOwner(h, "recover", mainPath)
		if mutation != "" {
			s, err := openWorkspace(t.Context(), in, mainPath, false)
			testutil.FailErr(t, "open workspace", err)
			if _, err = s.store.c.ExecContext(t.Context(), "UPDATE main."+backupName("q")+" SET "+mutation+" WHERE rowid=7"); err != nil {
				testutil.FailErr(t, "exec context", err)
			}
			if err := s.close(t.Context()); err != nil {
				testutil.FailErr(t, "close", err)
			}
			in.AdmitWrite = func(context.Context, Write) error { t.Fatal("approved tampered data"); return nil }
		}
		r, err := Restore(t.Context(), in, 2)
		if mutation != "" {
			if Kind(err) != Recovery || len(r.Commits) != 0 {
				t.Fatalf("tamper %s %+v %v", mutation, r, err)
			}
			continue
		}
		if err != nil || len(r.Commits) != 1 {
			t.Fatalf("restore %+v %v", r, err)
		}
		invoke(t, h, "values", 0, "7|text|1|-1.5\n40|null||2.0\n", mainPath, "SELECT rowid,typeof(v),v,score FROM q INDEXED BY by_value ORDER BY rowid")
	}
}

// TestImportIntoFullDestinationReportsDatabaseLimitNotImageTooLarge verifies
// that SQLITE_FULL while writing into a full destination database reports
// BudgetExceeded without ErrImageTooLarge, while exporting >8 MiB keeps
// ErrImageTooLarge.
func TestImportIntoFullDestinationReportsDatabaseLimitNotImageTooLarge(t *testing.T) {
	h := graphHost(t)
	ctx := t.Context()
	key := [32]byte{9, 8, 7}

	// Small table (~3 MiB) well under the 8 MiB transfer image limit.
	invoke(t, h, "seed-small", 0, "", mainPath, `
 BEGIN;
 CREATE TABLE small_pack(id INTEGER PRIMARY KEY, data BLOB);
 INSERT INTO small_pack(data) VALUES (zeroblob(1048576)), (zeroblob(1048576)), (zeroblob(1048576));
 COMMIT;`)
	var small bytes.Buffer
	if _, err := Export(ctx, transferOwner(h, "export-small", mainPath), "small_pack", &small, key); err != nil {
		testutil.FailErr(t, "export small", err)
	}

	// Oversized table (>8 MiB) must still report ErrImageTooLarge on export.
	invoke(t, h, "seed-huge", 0, "", mainPath, `CREATE TABLE huge_pack AS SELECT zeroblob(8388609) AS v`)
	var huge bytes.Buffer
	if _, err := Export(ctx, transferOwner(h, "export-huge", mainPath), "huge_pack", &huge, key); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("oversized export err = %v, want ErrImageTooLarge", err)
	}

	// Fill destination peer near its 64 MiB RootBytes page ceiling.
	var fill strings.Builder
	fill.WriteString("BEGIN; CREATE TABLE filler(id INTEGER PRIMARY KEY, data BLOB);")
	for range 62 {
		fill.WriteString(" INSERT INTO filler(data) VALUES(zeroblob(1048576));")
	}
	fill.WriteString(" COMMIT;")
	invoke(t, h, "fill-peer", 0, "", peer, fill.String())

	// Importing the 3 MiB image hits the destination's page limit, not the
	// transfer image limit.
	r, err := Import(ctx, transferOwner(h, "import-full", peer), bytes.NewReader(small.Bytes()), key, 1)
	var sqErr *sqlite.Error
	if err == nil || len(r.Commits) != 0 {
		t.Fatalf("import into full destination succeeded: result=%+v err=%v", r, err)
	}
	if errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("full destination import misclassified as ErrImageTooLarge: %v", err)
	}
	if Kind(err) != BudgetExceeded || !errors.As(err, &sqErr) || sqErr.Code()&0xff != lib.SQLITE_FULL {
		t.Fatalf("full destination import err = %v (kind=%q), want BudgetExceeded/SQLITE_FULL (sqlite=%v)", err, Kind(err), fmt.Sprint(sqErr))
	}
}
