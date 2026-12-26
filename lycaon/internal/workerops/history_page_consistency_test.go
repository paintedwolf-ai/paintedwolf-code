package workerops_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type observedHistoryConnector struct {
	base       driver.Driver
	dsn        string
	afterQuery func(query string, args []driver.NamedValue)
}

func (c *observedHistoryConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &observedHistoryConn{Conn: conn, afterQuery: c.afterQuery}, nil
}

func (c *observedHistoryConnector) Driver() driver.Driver { return c.base }

type observedHistoryConn struct {
	driver.Conn
	afterQuery func(query string, args []driver.NamedValue)
}

func (c *observedHistoryConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.Conn.Begin() //nolint:staticcheck // fallback for drivers without ConnBeginTx
}

func (c *observedHistoryConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	qc, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := qc.QueryContext(ctx, query, args)
	if err == nil && c.afterQuery != nil {
		c.afterQuery(query, args)
	}
	return rows, err
}

func openObservedHistoryDB(t *testing.T, dbPath string, afterQuery func(string, []driver.NamedValue)) *sql.DB {
	t.Helper()
	base, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open base sqlite", err)
	drv := base.Driver()
	_ = base.Close()
	dsn := "file:" + dbPath + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)"
	obs := sql.OpenDB(&observedHistoryConnector{base: drv, dsn: dsn, afterQuery: afterQuery})
	t.Cleanup(func() { _ = obs.Close() })
	return obs
}

func insertWorkerJobRow(t *testing.T, sqlDB interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, jobID, parentSess, childSess, status string) {
	t.Helper()
	now := timelayout.Format(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs (
		id, project_id, parent_session_id, child_session_id, agent_type,
		status, prompt, brief, created_at
	) VALUES (?, ?, ?, ?, 'implementer', ?, 'prompt', 'brief', ?)`,
		jobID, testdbseed.DefaultProjectID, parentSess, childSess, status, now)
	testutil.FailErr(t, "insert worker_job "+jobID, err)
}

func TestReadHistoryPageIsolatesConcurrentRoundSettlement(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "history-page-concurrent.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, sqlDB, "child-1", "coord")

	writer := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	wRec, err := writer.CreateWorker(ctx, coord, workerrecords.Op{ID: "create-w1"}, workerrecords.WorkerSpec{
		Name: "w1", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-1",
	})
	testutil.FailErr(t, "create worker", err)
	w, err := writer.Worker(ctx, coord, wRec.WorkerID)
	testutil.FailErr(t, "load worker", err)

	insertWorkerJobRow(t, sqlDB, "job-r1", "coord", "child-1", "running")
	_, err = writer.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-r1"}, w.ID, workerrecords.RoundSpec{
		JobID: "job-r1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	_, err = writer.AppendMessage(ctx, coord, workerrecords.Op{ID: "msg-r1"}, w.ID, workerrecords.MessageSpec{
		Body: "round 1 instruction",
	})
	testutil.FailErr(t, "append round 1 instruction", err)

	// Settle round 1 and open round 2 with a new message right after ReadHistoryPage
	// reads the rounds list, before it reads messages.
	settled := false
	var injectErr error
	obsDB := openObservedHistoryDB(t, dbPath, func(query string, args []driver.NamedValue) {
		if settled || !strings.Contains(query, "FROM worker_rounds") || !strings.Contains(query, "ORDER BY r.ordinal DESC") {
			return
		}
		if len(args) < 3 || args[2].Value != int64(workerops.MaxHistoryRounds+1) {
			return
		}
		settled = true
		done := make(chan error, 1)
		go func() {
			bg := context.Background()
			now := timelayout.Format(time.Now().UTC())
			if _, err := db.New(sqlDB).SettleWorkerRoundByJob(bg, db.SettleWorkerRoundByJobParams{
				SettledAt: db.NullString(now), JobID: "job-r1",
			}); err != nil {
				done <- err
				return
			}
			if _, err := sqlDB.ExecContext(bg, `INSERT INTO worker_jobs (
				id, project_id, parent_session_id, child_session_id, agent_type,
				status, prompt, brief, created_at
			) VALUES ('job-r2', ?, 'coord', 'child-1', 'implementer', 'running', 'prompt', 'brief', ?)`,
				testdbseed.DefaultProjectID, now); err != nil {
				done <- err
				return
			}
			if _, err := writer.AdmitRound(bg, coord, workerrecords.Op{ID: "admit-r2"}, w.ID, workerrecords.RoundSpec{
				JobID: "job-r2", ExecutionTarget: "local",
			}); err != nil {
				done <- err
				return
			}
			_, err := writer.AppendMessage(bg, coord, workerrecords.Op{ID: "msg-r2"}, w.ID, workerrecords.MessageSpec{
				Body: "round 2 instruction",
			})
			done <- err
		}()
		injectErr = <-done
	})

	svc := &workerops.Service{
		Reader: workerops.Reader{
			Records:   workerrecords.New(obsDB),
			Jobs:      jobs{"job-r1": {ID: "job-r1", Status: api.WorkerStatusRunning}, "job-r2": {ID: "job-r2", Status: api.WorkerStatusRunning}},
			Decisions: decisions{},
		},
	}

	page, err := svc.ReadHistoryPage(ctx, coord, w, workerops.HistoryQuery{})
	testutil.FailErr(t, "ReadHistoryPage during concurrent settlement", err)
	testutil.FailErr(t, "concurrent round settlement", injectErr)
	if !settled {
		t.Fatal("rounds query hook never fired")
	}

	// Because ReadHistoryPage reads rounds and messages from one snapshot, a page
	// showing only open round 1 must not include round 2's message.
	if len(page.Rounds) != 1 || page.Rounds[0].Ordinal != 1 || page.Rounds[0].SettledAt != "" {
		t.Fatalf("page rounds = %+v, want only open round 1", page.Rounds)
	}
	for _, m := range page.Messages {
		if m.Body == "round 2 instruction" {
			t.Fatalf("torn history page: saw round 2 message alongside only open round 1: rounds=%+v messages=%+v", page.Rounds, page.Messages)
		}
	}

	// Next ReadHistoryPage sees the committed settlement and round 2 together.
	after, err := svc.ReadHistoryPage(ctx, coord, w, workerops.HistoryQuery{})
	testutil.FailErr(t, "ReadHistoryPage after settlement", err)
	if len(after.Rounds) != 2 || after.Rounds[0].SettledAt == "" || after.Rounds[1].Ordinal != 2 {
		t.Fatalf("post-settlement rounds = %+v, want settled round 1 and open round 2", after.Rounds)
	}
	sawR2 := false
	for _, m := range after.Messages {
		if m.Body == "round 2 instruction" {
			sawR2 = true
		}
	}
	if !sawR2 {
		t.Fatalf("post-settlement messages missing round 2 instruction: %+v", after.Messages)
	}
}

func TestReadHistoryPageCursorForOlderRounds(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "history-page-cursor.db")
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, sqlDB, "child-1", "coord")

	records := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	wRec, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "create-w1"}, workerrecords.WorkerSpec{
		Name: "w1", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-1",
	})
	testutil.FailErr(t, "create worker", err)
	w, err := records.Worker(ctx, coord, wRec.WorkerID)
	testutil.FailErr(t, "load worker", err)

	total := workerops.MaxHistoryRounds + 5
	allJobs := jobs{}
	for i := 1; i <= total; i++ {
		jobID := fmt.Sprintf("job-%02d", i)
		status := api.WorkerStatusComplete
		if i == total {
			status = api.WorkerStatusRunning
		}
		insertWorkerJobRow(t, sqlDB, jobID, "coord", "child-1", string(api.WorkerStatusRunning))
		allJobs[jobID] = &api.WorkerTask{ID: jobID, Status: status}
		_, err := records.AdmitRound(ctx, coord, workerrecords.Op{ID: fmt.Sprintf("admit-%02d", i)}, w.ID, workerrecords.RoundSpec{
			JobID: jobID, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit round", err)
		if i < total {
			_, err := db.New(sqlDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
				SettledAt: db.NullString(timelayout.Format(time.Now().UTC())), JobID: jobID,
			})
			testutil.FailErr(t, "settle round", err)
		}
	}

	svc := &workerops.Service{
		Reader: workerops.Reader{Records: records, Jobs: allJobs, Decisions: decisions{}},
	}
	page1, err := svc.ReadHistoryPage(ctx, coord, w, workerops.HistoryQuery{})
	testutil.FailErr(t, "page 1", err)
	if len(page1.Rounds) != workerops.MaxHistoryRounds {
		t.Fatalf("page 1 rounds = %d, want %d", len(page1.Rounds), workerops.MaxHistoryRounds)
	}
	if page1.Rounds[0].Ordinal != 6 || page1.Rounds[len(page1.Rounds)-1].Ordinal != int64(total) {
		t.Fatalf("page 1 ordinals = %d..%d, want 6..%d", page1.Rounds[0].Ordinal, page1.Rounds[len(page1.Rounds)-1].Ordinal, total)
	}
	if page1.BeforeRound != 6 {
		t.Fatalf("page 1 BeforeRound = %d, want 6", page1.BeforeRound)
	}

	page2, err := svc.ReadHistoryPage(ctx, coord, w, workerops.HistoryQuery{BeforeRound: page1.BeforeRound})
	testutil.FailErr(t, "page 2", err)
	if len(page2.Rounds) != 5 {
		t.Fatalf("page 2 rounds = %d, want 5", len(page2.Rounds))
	}
	if page2.Rounds[0].Ordinal != 1 || page2.Rounds[4].Ordinal != 5 {
		t.Fatalf("page 2 ordinals = %d..%d, want 1..5", page2.Rounds[0].Ordinal, page2.Rounds[4].Ordinal)
	}
	if page2.BeforeRound != 0 {
		t.Fatalf("page 2 BeforeRound = %d, want 0", page2.BeforeRound)
	}
}
