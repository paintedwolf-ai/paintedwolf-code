package call_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

func openCallTestDB(t *testing.T) *db.Store {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "call.db")
	dir := "/tmp/a"
	rootID := testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root", dir)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, sid := range []string{"sess-a", "sess-b"} {
		_, err := sqlDB.ExecContext(t.Context(), `
			INSERT INTO sessions (id, project_id, owner_person_id, workspace_root_id, posture, status, created_at, activity_at, updated_at, root_session_id, mode)
			VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), ?, 'build', 'idle', ?, ?, ?, ?1, 'agent')
		`, sid, testdbseed.DefaultProjectID, rootID, now, now, now)
		testutil.FailErr(t, "insert session", err)
	}
	return sqlDB
}

func TestReserveConflictDifferentAgent(t *testing.T) {
	ctx := context.Background()
	sqlDB := openCallTestDB(t)

	mgr := call.NewSQLManager(sqlDB)

	out, err := mgr.Reserve(ctx, "sess-a", []string{"src/main.go"}, "job-a")
	testutil.FailErr(t, "reserve a", err)
	if len(out.Reserved) != 1 {
		t.Fatalf("reserved = %#v", out.Reserved)
	}
	out, err = mgr.Reserve(ctx, "sess-b", []string{"src/main.go"}, "job-b")
	testutil.FailErr(t, "reserve b", err)
	if len(out.Blocked) != 1 {
		t.Fatalf("blocked = %#v", out.Blocked)
	}
}

func TestReserveIdempotentSameAgent(t *testing.T) {
	ctx := context.Background()
	sqlDB := openCallTestDB(t)

	mgr := call.NewSQLManager(sqlDB)
	_, err := mgr.Reserve(ctx, "sess-a", []string{"src/a.go"}, "job-a")
	testutil.FailErr(t, "reserve first", err)
	out, err := mgr.Reserve(ctx, "sess-a", []string{"src/a.go"}, "job-a")
	testutil.FailErr(t, "reserve second", err)
	if len(out.Reserved) != 1 || len(out.Blocked) != 0 {
		t.Fatalf("out = %#v", out)
	}
}

func TestReserveRejectsPathEscape(t *testing.T) {
	ctx := context.Background()
	sqlDB := openCallTestDB(t)
	mgr := call.NewSQLManager(sqlDB)
	_, err := mgr.Reserve(ctx, "sess-a", []string{"../escape.go"}, "job-a")
	if err == nil {
		t.Fatal("expected path escape error")
	}
}

func TestListActiveReservations(t *testing.T) {
	ctx := context.Background()
	sqlDB := openCallTestDB(t)

	mgr := call.NewSQLManager(sqlDB)
	_, err := mgr.Reserve(ctx, "sess-a", []string{"pkg/registry.py"}, "job-a")
	testutil.FailErr(t, "reserve", err)
	got, err := mgr.ListActiveReservations(ctx, "sess-a")
	testutil.FailErr(t, "list", err)
	if len(got) != 1 || got[0].Path != "pkg/registry.py" || got[0].Agent != "job-a" {
		t.Fatalf("list = %+v", got)
	}
}

// A worker's earlier round holds its paths for the worker: its next round
// may write them, while another worker is still blocked.
func TestReserveLetsAWorkerKeepItsPathsAcrossRounds(t *testing.T) {
	ctx := context.Background()
	sqlDB := openCallTestDB(t)
	records := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "sess-a", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-a"}
	w, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "fixer", AgentType: "implementer", ScopeMode: "write"})
	testutil.FailErr(t, "create worker", err)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, job := range []string{"job-1", "job-2", "job-other"} {
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, 'sess-a', 'implementer', 'running', 'p', 'b', ?)`, job, testdbseed.DefaultProjectID, now)
		testutil.FailErr(t, "insert job", err)
	}
	for _, job := range []string{"job-1", "job-2"} {
		_, err := records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-" + job}, w.WorkerID, workerrecords.RoundSpec{JobID: job, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit "+job, err)
		if job == "job-1" {
			_, err = db.New(sqlDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(now), JobID: job})
			testutil.FailErr(t, "settle", err)
		}
	}

	mgr := call.NewSQLManager(sqlDB)
	_, err = mgr.Reserve(ctx, "sess-a", []string{"src/main.go"}, "job-1")
	testutil.FailErr(t, "reserve in round 1", err)
	out, err := mgr.Reserve(ctx, "sess-a", []string{"src/main.go"}, "job-2")
	testutil.FailErr(t, "reserve in round 2", err)
	if len(out.Blocked) != 0 {
		t.Fatalf("round 2 blocked by its own worker: %#v", out.Blocked)
	}
	out, err = mgr.Reserve(ctx, "sess-a", []string{"src/main.go"}, "job-other")
	testutil.FailErr(t, "reserve another worker", err)
	if len(out.Blocked) != 1 {
		t.Fatalf("another worker was not blocked: %#v", out)
	}
}

func TestReserveAndReleaseAreAtomicAcrossPaths(t *testing.T) {
	ctx := context.Background()
	sqlDB := openCallTestDB(t)

	mgr := call.NewSQLManager(sqlDB)

	// A later invalid path must not leave earlier paths reserved.
	if _, err := mgr.Reserve(ctx, "sess-a", []string{"src/good.go", "../escape.go"}, "job-a"); err == nil {
		t.Fatal("expected error for invalid later path")
	}
	active, err := mgr.ListActiveReservations(ctx, "sess-a")
	testutil.FailErr(t, "list after failed reserve", err)
	if len(active) != 0 {
		t.Fatalf("partial reservation leaked after error: %+v", active)
	}

	// A write failure on the second path must roll back the first inserted row.
	_, err = sqlDB.ExecContext(ctx, `
		CREATE TRIGGER fail_second_reserve BEFORE INSERT ON call_reservations
		WHEN NEW.path = 'src/fail.go'
		BEGIN
			SELECT RAISE(ABORT, 'inject reserve failure');
		END
	`)
	testutil.FailErr(t, "install reserve failure trigger", err)
	if _, err := mgr.Reserve(ctx, "sess-a", []string{"src/first.go", "src/fail.go"}, "job-a"); err == nil {
		t.Fatal("expected error when second reservation insert fails")
	}
	_, err = sqlDB.ExecContext(ctx, `DROP TRIGGER fail_second_reserve`)
	testutil.FailErr(t, "drop reserve failure trigger", err)
	active, err = mgr.ListActiveReservations(ctx, "sess-a")
	testutil.FailErr(t, "list after mid-tx failed reserve", err)
	if len(active) != 0 {
		t.Fatalf("first reservation was not rolled back after second write failed: %+v", active)
	}

	// Seed two valid reservations, then fail a multi-path release on a later invalid path.
	out, err := mgr.Reserve(ctx, "sess-a", []string{"src/a.go", "src/b.go"}, "job-a")
	testutil.FailErr(t, "seed reservations", err)
	if len(out.Reserved) != 2 {
		t.Fatalf("seeded = %+v", out)
	}
	if err := mgr.Release(ctx, "sess-a", []string{"src/a.go", "../escape.go"}, "job-a"); err == nil {
		t.Fatal("expected error for invalid later release path")
	}
	active, err = mgr.ListActiveReservations(ctx, "sess-a")
	testutil.FailErr(t, "list after failed release", err)
	if len(active) != 2 {
		t.Fatalf("partial release leaked after error: %+v", active)
	}

	// A delete failure on the second path must roll back the first delete.
	_, err = sqlDB.ExecContext(ctx, `
		CREATE TRIGGER fail_second_release BEFORE DELETE ON call_reservations
		WHEN OLD.path = 'src/b.go'
		BEGIN
			SELECT RAISE(ABORT, 'inject release failure');
		END
	`)
	testutil.FailErr(t, "install release failure trigger", err)
	if err := mgr.Release(ctx, "sess-a", []string{"src/a.go", "src/b.go"}, "job-a"); err == nil {
		t.Fatal("expected error when second reservation delete fails")
	}
	_, err = sqlDB.ExecContext(ctx, `DROP TRIGGER fail_second_release`)
	testutil.FailErr(t, "drop release failure trigger", err)
	active, err = mgr.ListActiveReservations(ctx, "sess-a")
	testutil.FailErr(t, "list after mid-tx failed release", err)
	if len(active) != 2 {
		t.Fatalf("first release was not rolled back after second delete failed: %+v", active)
	}
}

func TestConcurrentReserveOnlyOneAgentWinsPath(t *testing.T) {
	ctx := context.Background()
	sqlDB := openCallTestDB(t)

	mgr := call.NewSQLManager(sqlDB)

	for i := range 20 {
		path := fmt.Sprintf("src/contended-%d.go", i)
		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make([]*call.ReservationResult, 2)
		errs := make([]error, 2)
		agents := []struct{ session, agent string }{
			{"sess-a", "job-a"},
			{"sess-b", "job-b"},
		}
		for idx, a := range agents {
			wg.Add(1)
			go func(idx int, session, agent string) {
				defer wg.Done()
				<-start
				results[idx], errs[idx] = mgr.Reserve(ctx, session, []string{path}, agent)
			}(idx, a.session, a.agent)
		}
		close(start)
		wg.Wait()
		for idx, err := range errs {
			testutil.FailErr(t, fmt.Sprintf("iter %d agent %d reserve", i, idx), err)
		}
		reservedCount := len(results[0].Reserved) + len(results[1].Reserved)
		blockedCount := len(results[0].Blocked) + len(results[1].Blocked)
		if reservedCount != 1 || blockedCount != 1 {
			t.Fatalf("iter %d: reservedCount=%d blockedCount=%d (r0=%+v r1=%+v)",
				i, reservedCount, blockedCount, results[0], results[1])
		}
	}
}

func TestReservePreservesExactPathSpaces(t *testing.T) {
	ctx := context.Background()
	sqlDB := openCallTestDB(t)

	mgr := call.NewSQLManager(sqlDB)

	outA, err := mgr.Reserve(ctx, " sess-a ", []string{"x"}, " job-a ")
	testutil.FailErr(t, "reserve x", err)
	if len(outA.Reserved) != 1 || outA.Reserved[0] != "x" {
		t.Fatalf("outA = %+v", outA)
	}
	outB, err := mgr.Reserve(ctx, "sess-b", []string{"x "}, "job-b")
	testutil.FailErr(t, "reserve trailing-space x", err)
	if len(outB.Reserved) != 1 || outB.Reserved[0] != "x " || len(outB.Blocked) != 0 {
		t.Fatalf("trailing-space path collided with x: %+v", outB)
	}
	active, err := mgr.ListActiveReservations(ctx, "sess-b")
	testutil.FailErr(t, "list trailing-space reservation", err)
	if len(active) != 1 || active[0].Path != "x " || active[0].Agent != "job-b" {
		t.Fatalf("active = %+v, want exact path \"x \"", active)
	}
}

func TestReservationsUseFolderIdentityAcrossActiveFolders(t *testing.T) {
	ctx := t.Context()
	database := openCallTestDB(t)
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "other", "/tmp/b ")
	_, err := database.ExecContext(ctx, "UPDATE sessions SET workspace_root_id='other' WHERE id='sess-b'")
	testutil.FailErr(t, "switch active folder", err)
	m := call.NewSQLManager(database)
	a, err := m.Reserve(ctx, "sess-a", []string{"same", "./@other/same", "@other/ spaced "}, "a")
	testutil.FailErr(t, "reserve first", err)
	b, err := m.Reserve(ctx, "sess-b", []string{"same", "@root/same", " spaced "}, "b")
	testutil.FailErr(t, "reserve second", err)
	if len(a.Reserved) != 3 || !slices.Equal(b.Reserved, []string{"same"}) || !slices.Equal(b.Blocked, []string{"@root/same", " spaced "}) {
		t.Fatalf("reservations a=%+v b=%+v", a, b)
	}
	rows, err := m.ListActiveReservations(ctx, "sess-a")
	testutil.FailErr(t, "held files", err)
	paths := map[string]bool{}
	for _, r := range rows {
		paths[r.Path] = true
	}
	if !paths["same"] || !paths["./@other/same"] || !paths["@other/ spaced "] {
		t.Fatalf("bad display paths: %v", rows)
	}
	testutil.FailErr(t, "release with qualified reference", m.Release(ctx, "sess-a", []string{"@root/same"}, "a"))
	got, err := m.Reserve(ctx, "sess-b", []string{"@root/same"}, "b")
	testutil.FailErr(t, "reserve after release", err)
	if !slices.Equal(got.Reserved, []string{"@root/same"}) {
		t.Fatalf("released path still held: %+v", got)
	}
}

func TestAFolderAndWhatIsBelowItHoldAgainstEachOther(t *testing.T) {
	for _, tc := range []struct {
		held, asked string
		blocked     bool
	}{
		{"src/game/rules.go", "src/game", true},
		{"src/game/rules.go", "src", true},
		{"src/game", "src/game/rules.go", true},
		{"src", "src/game/rules.go", true},
		{"src/game", "src/game2/rules.go", false},
		{"src/game2/rules.go", "src/game", false},
		{"src/g_me/rules.go", "src/game", false},
		{"src/spiel-für/a.go", "src/spiel-für", true},
	} {
		t.Run(tc.held+" then "+tc.asked, func(t *testing.T) {
			mgr := call.NewSQLManager(openCallTestDB(t))
			_, err := mgr.Reserve(t.Context(), "sess-a", []string{tc.held}, "job-a")
			testutil.FailErr(t, "reserve first", err)
			own, err := mgr.Reserve(t.Context(), "sess-a", []string{tc.asked}, "job-a")
			testutil.FailErr(t, "reserve for the holder", err)
			testutil.FailErr(t, "release", mgr.Release(t.Context(), "sess-a", []string{tc.asked}, "job-a"))
			other, err := mgr.Reserve(t.Context(), "sess-b", []string{tc.asked}, "job-b")
			testutil.FailErr(t, "reserve for another", err)
			if len(own.Blocked) != 0 || (len(other.Blocked) == 1) != tc.blocked {
				t.Fatalf("holder %+v, another %+v", own, other)
			}
			if want := map[bool]string{true: tc.held}[tc.blocked]; other.Files[0].Nested != want {
				t.Fatalf("named %q as held, want %q", other.Files[0].Nested, want)
			}
		})
	}
}
