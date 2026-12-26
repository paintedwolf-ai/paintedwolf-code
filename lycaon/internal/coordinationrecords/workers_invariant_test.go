package coordinationrecords_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

type realRosterSource struct {
	records        *workerrecords.Store
	roster         workerroster.Source
	roundsCalls    int
	countsCalls    int
	sessionProject string
}

func (s *realRosterSource) BoardWorkers(ctx context.Context, sessionID string) ([]api.BoardWorker, error) {
	return s.roster.Board(ctx, sessionID)
}

func (s *realRosterSource) BoardWorker(ctx context.Context, sessionID, workerID string) (api.BoardWorker, bool, error) {
	return s.roster.BoardWorker(ctx, sessionID, workerID)
}

func (s *realRosterSource) WorkerStates(ctx context.Context, sessionID string) ([]coordinationrecords.WorkerStateRecord, error) {
	rows, err := s.roster.AllRecords(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]coordinationrecords.WorkerStateRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, coordinationrecords.WorkerStateRecord{Worker: r.Worker, Board: r.Board})
	}
	return out, nil
}

func (s *realRosterSource) WorkerState(ctx context.Context, sessionID, workerID string) (coordinationrecords.WorkerStateRecord, bool, error) {
	rec, ok, err := s.roster.Record(ctx, sessionID, workerID)
	if err != nil || !ok {
		return coordinationrecords.WorkerStateRecord{}, false, err
	}
	return coordinationrecords.WorkerStateRecord{Worker: rec.Worker, Board: rec.Board}, true, nil
}

func (s *realRosterSource) WorkerTasks(context.Context, string) ([]api.WorkerTask, error) {
	return nil, nil
}

func (s *realRosterSource) WorkerTasksForWorker(context.Context, string, string) ([]api.WorkerTask, error) {
	return nil, nil
}

func (s *realRosterSource) WorkerRecords(ctx context.Context, sessionID string) ([]workerrecords.Worker, error) {
	return s.records.Workers(ctx, workerrecords.Actor{
		SessionID:   sessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: sessionID,
	})
}

func (s *realRosterSource) WorkerRecord(ctx context.Context, sessionID, workerID string) (workerrecords.Worker, bool, error) {
	w, err := s.records.Worker(ctx, workerrecords.Actor{
		SessionID:   sessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: sessionID,
	}, workerID)
	if errors.Is(err, workerrecords.ErrWorkerNotFound) {
		return workerrecords.Worker{}, false, nil
	}
	if err != nil {
		return workerrecords.Worker{}, false, err
	}
	return w, true, nil
}

func (s *realRosterSource) WorkerRounds(ctx context.Context, actor workerrecords.Actor, workerID string) (workerrecords.WorkerSnapshot, error) {
	s.roundsCalls++
	return s.records.WorkerSnapshot(ctx, actor, workerID)
}

func (s *realRosterSource) WorkerMessageCounts(ctx context.Context, actor workerrecords.Actor, workerID string) (workerrecords.MessageCounts, error) {
	s.countsCalls++
	return s.records.MessageCounts(ctx, actor, workerID)
}

func (s *realRosterSource) Reservations(context.Context, string) ([]api.BoardReservationEntry, error) {
	return nil, nil
}

type noopJobs struct{}

func (noopJobs) Get(string) (*api.WorkerTask, bool) { return nil, false }

type noopDecisions struct{}

func (noopDecisions) Get(context.Context, string) (api.WorkerDecisionRequest, bool, error) {
	return api.WorkerDecisionRequest{}, false, nil
}

type noopTouches struct{}

func (noopTouches) Paths(string) []string { return nil }

type staticOverlaySource struct {
	bySession map[string][]coordinationrecords.OverlayPathEntry
}

func (s staticOverlaySource) OverlayPaths(_ context.Context, sessionID string) ([]coordinationrecords.OverlayPathEntry, error) {
	return s.bySession[sessionID], nil
}

// TestRecordsWorkerIDsAlwaysAppearInWorkers enforces the schema-driven
// invariant that every worker_id appearing in any records relation also
// appears in records.workers for the same reader, using the real workerroster
// with one open, one closed, and one nested worker.
func TestRecordsWorkerIDsAlwaysAppearInWorkers(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "workers-invariant.db")
	testdbseed.InsertSession(t, sqlDB, "root", testdbseed.DefaultProjectID)
	insertChildSession := func(id, parentID, agent string) {
		t.Helper()
		ts := timelayout.Format(time.Now().UTC())
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
			VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, ?, ?, ?, ?, 'root', NULL)`,
			id, testdbseed.DefaultProjectID, parentID, agent, ts, ts, ts)
		testutil.FailErr(t, "insert child session "+id, err)
	}
	insertChildSession("sess-open", "root", "implementer")
	insertChildSession("sess-closed", "root", "reviewer")
	insertChildSession("sess-nested", "sess-open", "explorer")

	records := workerrecords.New(sqlDB)
	rootCoord := workerrecords.Actor{SessionID: "root", Role: workerrecords.RoleCoordinator, PrincipalID: "root"}
	admitRound := func(actor workerrecords.Actor, parentSess, workerID, jobID string) {
		t.Helper()
		ts := timelayout.Format(time.Now().UTC())
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, ?, (SELECT child_session_id FROM workers WHERE id = ?), 'implementer', 'running', 'p', 'b', ?)`,
			jobID, testdbseed.DefaultProjectID, parentSess, workerID, ts)
		testutil.FailErr(t, "insert job "+jobID, err)
		_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-" + jobID}, workerID, workerrecords.RoundSpec{
			JobID: jobID, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit round "+jobID, err)
	}

	wOpen, err := records.CreateWorker(ctx, rootCoord, workerrecords.Op{ID: "create-open"}, workerrecords.WorkerSpec{
		Name: "open-worker", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "sess-open",
		Charter: api.WorkerTaskCharter{Goal: "coordinate nested work"},
	})
	testutil.FailErr(t, "create open worker", err)
	admitRound(rootCoord, "root", wOpen.WorkerID, "job-open")
	_, err = records.AppendMessage(ctx, rootCoord, workerrecords.Op{ID: "msg-open"}, wOpen.WorkerID, workerrecords.MessageSpec{
		Body: "please start",
	})
	testutil.FailErr(t, "send to open worker", err)

	wClosed, err := records.CreateWorker(ctx, rootCoord, workerrecords.Op{ID: "create-closed"}, workerrecords.WorkerSpec{
		Name: "closed-worker", AgentType: "reviewer", ScopeMode: "read", ChildSessionID: "sess-closed",
		Charter: api.WorkerTaskCharter{Goal: "finished audit"},
	})
	testutil.FailErr(t, "create closed worker", err)
	admitRound(rootCoord, "root", wClosed.WorkerID, "job-closed")
	_, err = records.AppendMessage(ctx, rootCoord, workerrecords.Op{ID: "msg-closed"}, wClosed.WorkerID, workerrecords.MessageSpec{
		Body: "audit done",
	})
	testutil.FailErr(t, "send to closed worker", err)
	_, err = db.New(sqlDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(timelayout.Format(time.Now().UTC())),
		JobID:     "job-closed",
	})
	testutil.FailErr(t, "settle closed round", err)
	_, err = records.Close(ctx, rootCoord, workerrecords.Op{ID: "close-worker"}, wClosed.WorkerID, "completed")
	testutil.FailErr(t, "close worker", err)

	openCoord := workerrecords.Actor{SessionID: "sess-open", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-open"}
	wNested, err := records.CreateWorker(ctx, openCoord, workerrecords.Op{ID: "create-nested"}, workerrecords.WorkerSpec{
		Name: "nested-worker", AgentType: "explorer", ScopeMode: "read", ChildSessionID: "sess-nested",
		Charter: api.WorkerTaskCharter{Goal: "inspect submodule"},
	})
	testutil.FailErr(t, "create nested worker", err)
	admitRound(openCoord, "sess-open", wNested.WorkerID, "job-nested")
	_, err = records.AppendMessage(ctx, openCoord, workerrecords.Op{ID: "msg-nested"}, wNested.WorkerID, workerrecords.MessageSpec{
		Body: "check submodule",
	})
	testutil.FailErr(t, "send to nested worker", err)

	roster := workerroster.Source{
		Reader:  workerops.Reader{Records: records, Jobs: noopJobs{}, Decisions: noopDecisions{}},
		Touches: noopTouches{},
		Shown:   workerroster.NewShownQuestions(),
	}
	src := &realRosterSource{records: records, roster: roster, sessionProject: testdbseed.DefaultProjectID}
	overlays := staticOverlaySource{
		bySession: map[string][]coordinationrecords.OverlayPathEntry{
			"root": {
				{OverlayID: "ov-open", WorkerID: wOpen.WorkerID, RootID: "r1", Path: "a.go", ChangeKind: "modified", Complete: true},
				{OverlayID: "ov-closed", WorkerID: wClosed.WorkerID, RootID: "r1", Path: "b.go", ChangeKind: "modified", Complete: true},
			},
			"sess-open": {
				{OverlayID: "ov-nested", WorkerID: wNested.WorkerID, RootID: "r1", Path: "c.go", ChangeKind: "modified", Complete: true},
			},
		},
	}

	readersToCheck := []struct {
		name         string
		deps         coordinationrecords.Deps
		wantWorkers  []string
		wantClosedID string
	}{
		{
			name: "root_coordinator",
			deps: coordinationrecords.Deps{
				SessionID: "root",
				Workers:   src,
				Overlays:  overlays,
			},
			wantWorkers:  []string{wOpen.WorkerID, wClosed.WorkerID},
			wantClosedID: wClosed.WorkerID,
		},
		{
			name: "coordinating_worker",
			deps: coordinationrecords.Deps{
				SessionID:       "sess-open",
				ParentSessionID: "root",
				RootSessionID:   "root",
				IsWorker:        true,
				WorkerID:        wOpen.WorkerID,
				Workers:         src,
				Overlays:        overlays,
			},
			wantWorkers: []string{wOpen.WorkerID, wNested.WorkerID},
		},
		{
			name: "nested_leaf_worker",
			deps: coordinationrecords.Deps{
				SessionID:       "sess-nested",
				ParentSessionID: "sess-open",
				RootSessionID:   "root",
				IsWorker:        true,
				WorkerID:        wNested.WorkerID,
				Workers:         src,
				Overlays:        overlays,
			},
			wantWorkers: []string{wNested.WorkerID},
		},
	}

	// Discover every records relation that names worker_id from the schema.
	var workerNamingRels []recordrelations.Relation
	for _, rel := range recordrelations.All() {
		if rel.Database == "records" && slices.Contains(rel.Columns, "worker_id") {
			workerNamingRels = append(workerNamingRels, rel)
		}
	}
	if len(workerNamingRels) < 2 {
		t.Fatalf("expected at least 2 records relations naming worker_id, got %d", len(workerNamingRels))
	}

	for _, tc := range readersToCheck {
		t.Run(tc.name, func(t *testing.T) {
			assertReaderWorkersInvariant(t, ctx, records, roster, src, tc.deps, tc.wantWorkers, tc.wantClosedID, workerNamingRels)
		})
	}
}

func assertReaderWorkersInvariant(
	t *testing.T,
	ctx context.Context,
	records *workerrecords.Store,
	roster workerroster.Source,
	src *realRosterSource,
	deps coordinationrecords.Deps,
	wantWorkers []string,
	wantClosedID string,
	workerNamingRels []recordrelations.Relation,
) {
	t.Helper()
	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, deps)

	src.roundsCalls = 0
	src.countsCalls = 0
	workerRows, _, err := readers.Workers(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read workers", err)
	if src.roundsCalls != 0 {
		t.Errorf("readWorkers called WorkerRounds %d times; want 0 (must use narrow WorkerMessageCounts)", src.roundsCalls)
	}
	inWorkers := map[string]recordrelations.WorkersRow{}
	for _, row := range workerRows {
		inWorkers[row.WorkerId] = row
	}
	for _, wantID := range wantWorkers {
		if _, ok := inWorkers[wantID]; !ok {
			t.Errorf("expected worker %q in records.workers, got %v", wantID, inWorkers)
		}
	}
	if wantClosedID != "" {
		closedRow := inWorkers[wantClosedID]
		if closedRow.State != string(api.WorkerStateClosed) {
			t.Errorf("closed worker state = %q, want %q", closedRow.State, api.WorkerStateClosed)
		}
		if closedRow.EndedAt == nil || *closedRow.EndedAt == "" {
			t.Errorf("closed worker ended_at = %v, want non-empty timestamp", closedRow.EndedAt)
		}
		if closedRow.AttentionRank != nil {
			t.Errorf("closed worker attention_rank = %v, want nil", *closedRow.AttentionRank)
		}
	}

	// Verify every worker's state in records.workers equals workerstate's
	// answer from the roster reader.
	for wid, row := range inWorkers {
		ownerSession := deps.SessionID
		if deps.IsWorker && wid == deps.WorkerID {
			ownerSession = deps.ParentSessionID
		}
		actor := workerrecords.Actor{SessionID: ownerSession, Role: workerrecords.RoleCoordinator, PrincipalID: ownerSession}
		w, err := records.Worker(ctx, actor, wid)
		testutil.FailErr(t, "load worker "+wid, err)
		snap, err := roster.Reader.ReadBounded(ctx, actor, w, workerroster.MaxRoundPathScan)
		testutil.FailErr(t, "ReadBounded "+wid, err)
		if row.State != string(snap.View.State) {
			t.Errorf("worker %s state = %q, want workerstate %q", wid, row.State, snap.View.State)
		}
	}

	for _, rel := range workerNamingRels {
		if rel.Name == recordrelations.Workers {
			continue
		}
		rows, _, err := readers.Read(ctx, rel.Name, recordrelations.Request{})
		if err != nil {
			continue // Unbound session-owned relations (messages/observations) are outside coordinationrecords.
		}
		col := slices.Index(rel.Columns, "worker_id")
		for _, row := range rows {
			wid, _ := row[col].(string)
			if wid == "" {
				continue
			}
			if _, ok := inWorkers[wid]; !ok {
				t.Errorf("relation %s returned worker_id %q not present in records.workers", rel.Name, wid)
			}
		}
	}
}

type failingStateSource struct {
	realRosterSource
	err error
}

func (s *failingStateSource) WorkerStates(context.Context, string) ([]coordinationrecords.WorkerStateRecord, error) {
	return nil, s.err
}

type emptyStateSource struct {
	realRosterSource
}

func (s *emptyStateSource) WorkerStates(ctx context.Context, sessionID string) ([]coordinationrecords.WorkerStateRecord, error) {
	rows, err := s.realRosterSource.WorkerStates(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].Board.State = ""
	}
	return rows, nil
}

type observedConnector struct {
	base    driver.Driver
	dsn     string
	onQuery func(query string)
}

func (c *observedConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &observedConn{Conn: conn, onQuery: c.onQuery}, nil
}

func (c *observedConnector) Driver() driver.Driver { return c.base }

type observedConn struct {
	driver.Conn
	onQuery func(query string)
}

func (c *observedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	qc, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := qc.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return &observedRows{Rows: rows, query: query, onQuery: c.onQuery}, nil
}

func (c *observedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.Conn.Begin() //nolint:staticcheck // fallback for drivers without ConnBeginTx
}

type observedRows struct {
	driver.Rows
	query   string
	onQuery func(query string)
	fired   bool
}

func (r *observedRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err == nil && !r.fired && r.onQuery != nil {
		r.fired = true
		r.onQuery(r.query)
	}
	return err
}

func openObservedWorkerDB(t *testing.T, dbPath string, onQuery func(string)) *sql.DB {
	t.Helper()
	base, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open base sqlite", err)
	drv := base.Driver()
	_ = base.Close()
	dsn := "file:" + dbPath + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)"
	obs := sql.OpenDB(&observedConnector{base: drv, dsn: dsn, onQuery: onQuery})
	t.Cleanup(func() { _ = obs.Close() })
	return obs
}

// TestReadWorkersStateNeverGuessesIdle verifies that (1) a working worker that
// settles and closes between the initial Workers list query and state
// derivation inside one readers.Workers call is returned consistently as closed
// with ended_at (never torn open+idle), and (2) a missing or empty state source
// returns an error instead of substituting idle.
func TestReadWorkersStateNeverGuessesIdle(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "workers-state-race.db")
	writerDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertSession(t, writerDB, "root", testdbseed.DefaultProjectID)
	ts := timelayout.Format(time.Now().UTC())
	_, err := writerDB.ExecContext(ctx, `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('sess-w1', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'root', 'implementer', ?, ?, ?, 'root', NULL)`,
		testdbseed.DefaultProjectID, ts, ts, ts)
	testutil.FailErr(t, "insert child session", err)

	writerStore := workerrecords.New(writerDB)
	rootActor := workerrecords.Actor{SessionID: "root", Role: workerrecords.RoleCoordinator, PrincipalID: "root"}
	w1, err := writerStore.CreateWorker(ctx, rootActor, workerrecords.Op{ID: "create-racer"}, workerrecords.WorkerSpec{
		Name:           "racer",
		AgentType:      "implementer",
		ScopeMode:      "write",
		ChildSessionID: "sess-w1",
		Charter:        api.WorkerTaskCharter{Goal: "race test"},
	})
	testutil.FailErr(t, "create worker", err)
	_, err = writerDB.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-racer', ?, 'root', 'sess-w1', 'implementer', 'running', 'p', 'b', ?)`,
		testdbseed.DefaultProjectID, ts)
	testutil.FailErr(t, "insert running job", err)
	_, err = writerStore.AdmitRound(ctx, rootActor, workerrecords.Op{ID: "admit-racer"}, w1.WorkerID, workerrecords.RoundSpec{
		JobID: "job-racer", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit running round", err)

	var closeOnce sync.Once
	var closedBetweenReads bool
	obsDB := openObservedWorkerDB(t, dbPath, func(query string) {
		// Intercept right after ListWorkersBySession returns the open worker
		// row, before ReadStateSummary derives its state, and settle + close it.
		if strings.Contains(query, "FROM workers") && strings.Contains(query, "session_id = ?") {
			closeOnce.Do(func() {
				_, sErr := db.New(writerDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
					SettledAt: db.NullString(timelayout.Format(time.Now().UTC())),
					JobID:     "job-racer",
				})
				testutil.FailErr(t, "settle round between reads", sErr)
				_, cErr := writerStore.Close(ctx, rootActor, workerrecords.Op{ID: "close-racer"}, w1.WorkerID, "done")
				testutil.FailErr(t, "close worker between reads", cErr)
				closedBetweenReads = true
			})
		}
	})

	obsStore := workerrecords.New(obsDB)
	roster := workerroster.Source{
		Reader: workerops.Reader{
			Records:   obsStore,
			Jobs:      noopJobs{},
			Decisions: noopDecisions{},
		},
		Touches: noopTouches{},
	}
	src := &realRosterSource{records: obsStore, roster: roster}
	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, coordinationrecords.Deps{
		SessionID:     "root",
		RootSessionID: "root",
		Workers:       src,
	})

	afterRows, _, err := readers.Workers(ctx, recordrelations.Request{})
	testutil.FailErr(t, "read workers with close between reads", err)
	if !closedBetweenReads {
		t.Fatal("interleaving hook did not fire on Workers query")
	}
	if len(afterRows) != 1 || afterRows[0].State != string(api.WorkerStateClosed) || afterRows[0].EndedAt == nil {
		t.Fatalf("after close between reads: got %+v, want 1 closed worker with ended_at", afterRows)
	}

	// Missing/failing state source must fail the read rather than substituting idle.
	errBoom := errors.New("state source unavailable")
	failReaders := &recordrelations.Readers{}
	coordinationrecords.Bind(failReaders, coordinationrecords.Deps{
		SessionID:     "root",
		RootSessionID: "root",
		Workers:       &failingStateSource{realRosterSource: *src, err: errBoom},
	})
	if rows, _, err := failReaders.Workers(ctx, recordrelations.Request{}); !errors.Is(err, errBoom) {
		t.Fatalf("missing state source: rows=%+v err=%v, want %v", rows, err, errBoom)
	}

	// Empty derived state must also fail rather than substituting idle.
	emptyReaders := &recordrelations.Readers{}
	coordinationrecords.Bind(emptyReaders, coordinationrecords.Deps{
		SessionID:     "root",
		RootSessionID: "root",
		Workers:       &emptyStateSource{realRosterSource: *src},
	})
	if rows, _, err := emptyReaders.Workers(ctx, recordrelations.Request{}); err == nil {
		t.Fatalf("empty derived state: expected error, got rows=%+v", rows)
	}
}
