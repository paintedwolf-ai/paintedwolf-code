package scan

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// pauseDriver wraps the real sqlite driver to pause deterministically right
// after a matching query returns, allowing a concurrent writer on a second
// connection to commit between two reads without any timers or production hooks.
type pauseConnector struct {
	base       driver.Driver
	dsn        string
	mu         sync.Mutex
	armed      bool
	matchQuery func(string) bool
	hit        chan struct{}
	release    chan struct{}
}

func (c *pauseConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &pauseConn{Conn: conn, ctrl: c}, nil
}

func (c *pauseConnector) Driver() driver.Driver { return c.base }

func (c *pauseConnector) arm(match func(string) bool) (hit <-chan struct{}, release chan<- struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armed = true
	c.matchQuery = match
	c.hit = make(chan struct{})
	c.release = make(chan struct{})
	return c.hit, c.release
}

func (c *pauseConnector) maybePause(query string) {
	c.mu.Lock()
	if !c.armed || c.matchQuery == nil || !c.matchQuery(query) {
		c.mu.Unlock()
		return
	}
	c.armed = false
	hit := c.hit
	release := c.release
	c.mu.Unlock()
	close(hit)
	<-release
}

type pauseConn struct {
	driver.Conn
	ctrl *pauseConnector
}

func (c *pauseConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	qc, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := qc.QueryContext(ctx, query, args)
	if err == nil {
		c.ctrl.maybePause(query)
	}
	return rows, err
}

func (c *pauseConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	ec, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return ec.ExecContext(ctx, query, args)
}

func (c *pauseConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	bt, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, driver.ErrSkip
	}
	return bt.BeginTx(ctx, opts)
}

func TestFullPassAndEvaluatePassStateDoNotRaceWithConcurrentScanBind(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "race.db")
	writerDB := testdbfixture.OpenPath(t, dbPath)
	writerStore := NewSQLStore(writerDB)

	rawSQLite, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open raw sqlite", err)
	defer func() { _ = rawSQLite.Close() }()

	connector := &pauseConnector{base: rawSQLite.Driver(), dsn: dbPath}
	readerDB := sql.OpenDB(connector)
	readerDB.SetMaxOpenConns(4)
	defer func() { _ = readerDB.Close() }()
	readerStore := NewSQLStore(readerDB)

	dir, err := CanonicalPath(t.TempDir())
	testutil.FailErr(t, "canonical dir", err)
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	seedWaitingPass := func(passID string) {
		testutil.FailErr(t, "insert pass "+passID, writerStore.FullPasses.InsertFullPass(ctx, FullPassDraft{
			ID:            passID,
			CanonicalPath: dir,
			Scanners:      []string{"lycaon-sast"},
			Trigger:       api.ScanTriggerPhaseEnter,
			RequestedAt:   t0,
			RequiredRoots: []RequiredRoot{
				{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-1", CanonicalPath: dir, Scanners: []string{"lycaon-sast"}},
			},
		}))
		testutil.FailErr(t, "upsert series "+passID, writerStore.Series.UpsertSeries(ctx, SeriesRow{
			CanonicalPath:  dir,
			ScannerID:      "lycaon-sast",
			Categories:     []api.ScanCategory{api.ScanCategorySAST},
			DesiredPassID:  passID,
			DesiredTrigger: api.ScanTriggerPhaseEnter,
			DueAt:          t0,
			UpdatedAt:      t0,
		}))
	}

	bindActiveScan := func(passID, scanID string) {
		sc := authorityScan(scanID, passID, dir, "snap-"+scanID, "lycaon-sast", api.ScanTargetFull, nil)
		testutil.FailErr(t, "insert active scan "+scanID, writerStore.Runs.Insert(ctx, sc, nil, ""))
		testutil.FailErr(t, "bind pass scan "+scanID, writerStore.FullPasses.BindFullPassScan(ctx, passID, scanID))
		testutil.FailErr(t, "mark pass started "+passID, writerStore.FullPasses.MarkFullPassStarted(ctx, passID, t0.Add(time.Second)))
		testutil.FailErr(t, "clear series desire "+passID, writerStore.Series.UpsertSeries(ctx, SeriesRow{
			CanonicalPath: dir,
			ScannerID:     "lycaon-sast",
			Categories:    []api.ScanCategory{api.ScanCategorySAST},
			ActiveScanID:  scanID,
			UpdatedAt:     t0.Add(time.Second),
		}))
	}

	t.Run("FullPass_read_snapshot", func(t *testing.T) {
		seedWaitingPass("pass-race-full")

		// Pause right after the first of the two reads (scans or obligations) inside readFullPass.
		hit, release := connector.arm(func(q string) bool {
			return strings.Contains(q, "FROM code_scans AS scan") || strings.Contains(q, "obligation_state")
		})
		type res struct {
			pass *FullPass
			err  error
		}
		done := make(chan res, 1)
		go func() {
			p, err := readerStore.FullPasses.FullPass(ctx, "pass-race-full")
			done <- res{p, err}
		}()

		<-hit
		bindActiveScan("pass-race-full", "scan-race-full")
		close(release)

		got := <-done
		testutil.FailErr(t, "FullPass", got.err)
		if got.pass == nil || len(got.pass.Members) != 1 {
			t.Fatalf("FullPass = %+v, want 1 member", got.pass)
		}
		if got.pass.Finished() {
			t.Fatalf("FullPass falsely reported Finished() == true while scan was being bound: %+v", got.pass.Members)
		}
		if got.pass.Members[0].Phase == api.FullPassMemberNotStarted {
			t.Fatalf("FullPass falsely reported NotStarted while scan was being bound: %+v", got.pass.Members)
		}
	})

	t.Run("evaluatePassState_read_snapshot", func(t *testing.T) {
		seedWaitingPass("pass-race-eval")

		hit, release := connector.arm(func(q string) bool {
			return strings.Contains(q, "obligation_state")
		})
		type res struct {
			rec *PassRecord
			err error
		}
		done := make(chan res, 1)
		go func() {
			rec, err := readerStore.FullPasses.PassRecord(ctx, "pass-race-eval")
			done <- res{rec, err}
		}()

		<-hit
		bindActiveScan("pass-race-eval", "scan-race-eval")
		close(release)

		got := <-done
		testutil.FailErr(t, "PassRecord", got.err)
		if got.rec == nil || got.rec.State != PassStateRunning {
			t.Fatalf("PassRecord = %+v, want state=%q while scan was being bound", got.rec, PassStateRunning)
		}
	})
}

func TestLoadScanPathsWithPropagatesQueryError(t *testing.T) {
	closed := testdbfixture.Open(t, "closed-paths.db")
	testutil.FailErr(t, "close db", closed.Close())

	paths, err := loadScanPathsWith(t.Context(), db.New(closed), "scan-1")
	if !errors.Is(err, sql.ErrConnDone) || paths != nil {
		t.Fatalf("loadScanPathsWith = (%v, %v), want (nil, sql.ErrConnDone)", paths, err)
	}
}
